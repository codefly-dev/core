// Package gitsource fetches immutable git dependencies on the host for isolated runners.
package gitsource

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	coreservices "github.com/codefly-dev/core/agents/services"
	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
)

// Prefetch resolves declared Git revisions with host authentication. Each
// instance owns a directory of bare mirrors shared by its consumers. Callers
// choose its lifetime and scope, then close it after the last reader exits.
//
// Each fetched commit is verified by object ID and recorded under
// GitSourceMirrorRef. Servers that refuse fetches by object ID require
// fetching their advertised branches and tags to reach the requested commit.
type Prefetch struct {
	parent  string
	mu      sync.Mutex
	root    string
	fetched map[[2]string]bool
	// formats is the object format each repository's mirror was created with.
	formats map[string]string
}

// New stages mirrors in a private temporary directory under parent, or the
// system temporary directory when parent is empty. Close removes it.
func New(parent string) *Prefetch {
	return &Prefetch{parent: parent, fetched: map[[2]string]bool{}, formats: map[string]string{}}
}

// fetch places commit of repository in its mirror and returns the directory
// holding every mirror. A commit fetched earlier in the flow is not fetched
// again.
func (p *Prefetch) fetch(ctx context.Context, repository, commit string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fetched[[2]string{repository, commit}] {
		return p.root, nil
	}
	// A 40-digit id is SHA-1 and a 64-digit one SHA-256; a repository has one.
	format := "sha1"
	if len(commit) == 64 {
		format = "sha256"
	}
	if known, ok := p.formats[repository]; ok && known != format {
		return "", fmt.Errorf("a git source is declared with both %s and %s commit ids", known, format)
	}
	if p.root == "" {
		root, err := os.MkdirTemp(p.parent, "codefly-git-sources-*")
		if err != nil {
			return "", fmt.Errorf("cannot stage the git source prefetch: %w", err)
		}
		p.root = root
	}
	mirror := filepath.Join(p.root, coreservices.GitSourceMirrorPath(repository))
	env := gitSourcePrefetchEnv(os.Environ())
	if _, known := p.formats[repository]; !known {
		// An empty template: a host template's hooks or configuration would
		// otherwise be copied into the mirror, and so into the build context.
		if _, err := runGitCommand(ctx, env, "init", "--quiet", "--bare", "--template=", "--object-format="+format, mirror); err != nil {
			return "", fmt.Errorf("cannot create the git source mirror: %w", err)
		}
		p.formats[repository] = format
	}
	git := func(args ...string) (string, error) {
		return runGitCommand(ctx, env, append([]string{"--git-dir=" + mirror}, args...)...)
	}
	ref := coreservices.GitSourceMirrorRef(commit)
	// A host that serves a commit by id gives just that commit. One that refuses
	// an unadvertised commit (protocol v0 without allowAnySHA1InWant) gives it
	// with its branches and tags, which is how any git client then reaches it.
	if _, err := git("fetch", "--no-write-fetch-head", "--depth=1", "--end-of-options", repository, "+"+commit+":"+ref); err != nil {
		full := []string{"fetch", "--no-write-fetch-head"}
		if _, shallow := os.Stat(filepath.Join(mirror, "shallow")); shallow == nil {
			full = append(full, "--unshallow")
		}
		full = append(full, "--end-of-options", repository, "+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*")
		if _, fullErr := git(full...); fullErr != nil {
			return "", fmt.Errorf("cannot fetch commit %s of a declared git source: %w", commit, errors.Join(err, fullErr))
		}
		// The branches and tags arrived but none reaches the commit: the
		// source no longer holds it, whatever git's own wording was.
		if _, err := git("update-ref", ref, commit); err != nil {
			return "", fmt.Errorf("%s: the declared git source does not hold commit %s", gitCommitUnavailable, commit)
		}
	}
	// The mirror ref must name exactly the locked commit: a branch spelled like
	// a commit id is never taken for it.
	resolved, err := git("rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("%s: the declared git source does not hold commit %s", gitCommitUnavailable, commit)
	}
	if resolved != commit {
		return "", fmt.Errorf("%s: the mirror ref of commit %s resolves to %s", gitCommitUnavailable, commit, resolved)
	}
	p.fetched[[2]string{repository, commit}] = true
	return p.root, nil
}

// MirrorsFor fetches every git source a recipe declares and returns the
// directory to supply under each declared mirror context.
func (p *Prefetch) MirrorsFor(ctx context.Context, recipe *builderv1.DockerBuildRecipe) (map[string]string, error) {
	downloads := recipe.GetGitSourceDownloads()
	if len(downloads) == 0 {
		return nil, nil
	}
	mirrors := make(map[string]string, len(downloads))
	for index, download := range downloads {
		if problem := coreservices.GitSourceRepositoryProblem(download.GetRepository()); problem != "" {
			return nil, fmt.Errorf("git source %d: repository %s", index, problem)
		}
		if !coreservices.IsGitSourceCommit(download.GetCommit()) {
			return nil, fmt.Errorf("git source %d: expected a full commit id", index)
		}
		root, err := p.fetch(ctx, download.GetRepository(), download.GetCommit())
		if err != nil {
			return nil, fmt.Errorf("recipe %s git source %d: %w", recipe.GetName(), index, err)
		}
		mirrors[download.GetMirrorContext()] = root
	}
	return mirrors, nil
}

// Close removes every mirror the flow fetched.
func (p *Prefetch) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.root == "" {
		return nil
	}
	err := os.RemoveAll(p.root)
	p.root = ""
	p.fetched = map[[2]string]bool{}
	p.formats = map[string]string{}
	return err
}

// gitSourcePrefetchEnv preserves host credential helpers and URL rewrites,
// suppresses interactive prompts and traces, and detaches Git from any
// inherited worktree, index, object store, or repository template.
func gitSourcePrefetchEnv(base []string) []string {
	env := make([]string, 0, len(base)+2)
	interactive := false
	for _, entry := range base {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_TERMINAL_PROMPT", "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE",
			"GIT_TEMPLATE_DIR", "GIT_CURL_VERBOSE":
			continue
		case "GCM_INTERACTIVE":
			interactive = value != ""
		}
		if strings.HasPrefix(key, "GIT_TRACE") {
			continue
		}
		env = append(env, entry)
	}
	// Trace2 is also enabled from configuration (trace2.*Target), which the
	// environment overrides; turning each target off here covers both.
	env = append(env, "GIT_TERMINAL_PROMPT=0", "GIT_TRACE2=0", "GIT_TRACE2_EVENT=0", "GIT_TRACE2_PERF=0")
	if !interactive {
		env = append(env, "GCM_INTERACTIVE=never")
	}
	return env
}

var errGitMissing = errors.New("fetching a declared git source requires git on the host PATH")

// gitWaitDelay bounds how long a cancelled git may hold its output open: a
// credential helper or askpass it started can outlive it.
const gitWaitDelay = 5 * time.Second

// runGitCommand runs git in its own process group, so cancelling the context
// stops git and every helper it started, and returns its trimmed standard
// output.
//
// A failure never carries git's own output. git prints a credential helper's
// command line, a missing helper's path, and whatever a helper or askpass
// writes to stderr, and none of that is a URL a redaction can recognise. The
// error names the git subcommand, its exit status and a reason classified from
// the output, which is matched here and then dropped.
func runGitCommand(ctx context.Context, env []string, args ...string) (string, error) {
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		return "", errGitMissing
	}
	command := exec.CommandContext(ctx, gitBinary, append([]string{"-c", "maintenance.auto=false", "-c", "gc.auto=0"}, args...)...)
	command.Env = env
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGKILL) }
	command.WaitDelay = gitWaitDelay
	var stdout, output bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &output
	if err := command.Run(); err != nil {
		subcommand := gitSubcommand(args)
		failure := fmt.Errorf("git %s exited with status %d: %s; rerun the same git %s with the host's git to see its own output",
			subcommand, command.ProcessState.ExitCode(), classifyGitFailure(output.String()+stdout.String()), subcommand)
		if ctx.Err() != nil {
			return "", errors.Join(failure, ctx.Err())
		}
		return "", failure
	}
	return strings.TrimSpace(stdout.String()), nil
}

// gitSubcommand is the first argument that is not an option.
func gitSubcommand(args []string) string {
	for _, argument := range args {
		if !strings.HasPrefix(argument, "-") {
			return argument
		}
	}
	return "git"
}

// gitFailureReasons is the fixed set a git failure is reported as, each with
// the output that identifies it, checked in order.
var gitFailureReasons = []struct {
	reason  string
	markers []string
}{
	{gitCommitUnavailable, []string{"not our ref", "couldn't find remote ref", "unadvertised object"}},
	{"authentication failed", []string{"authentication failed", "could not read username", "could not read password",
		"terminal prompts disabled", "permission denied (publickey)", "told us to quit"}},
	{"host unreachable", []string{"could not resolve host", "connection refused", "connection timed out", "failed to connect"}},
	{"repository not found", []string{"repository not found", "does not appear to be a git repository", "not found"}},
}

const gitCommitUnavailable = "commit not available"

// classifyGitFailure reduces git's output to one of gitFailureReasons, or
// "git failed".
func classifyGitFailure(output string) string {
	output = strings.ToLower(output)
	for _, candidate := range gitFailureReasons {
		for _, marker := range candidate.markers {
			if strings.Contains(output, marker) {
				return candidate.reason
			}
		}
	}
	return "git failed"
}
