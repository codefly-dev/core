// Package localsource identifies the independent Git checkouts selected for
// a local development run. A collection need not itself be a Git repository.
//
// Discover considers visible, direct child checkouts and ignores those with
// no remotes. Each remaining checkout must have a unique GitHub origin and
// be on the requested branch. Directory names never establish identity,
// and an empty selection is an error.
//
// Find requires a selected checkout. GoWorkspace requires local declarations
// for dependencies under selected GitHub owners. Other dependencies without
// a selected module follow normal Go resolution.
package localsource

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// Environment variables inherited by nested local builds.
const (
	RootEnv   = "CODEFLY_LOCAL_SOURCE_ROOT"
	BranchEnv = "CODEFLY_LOCAL_SOURCE_BRANCH"
)

// Checkout identifies a working tree. Dirty trees are intentional in development:
// Commit identifies their base, not the content of uncommitted edits.
type Checkout struct {
	Repository string `json:"repository"`
	Path       string `json:"path"`
	Branch     string `json:"branch"`
	Commit     string `json:"commit"`
	Dirty      bool   `json:"dirty"`
}

type Selection struct {
	Root      string     `json:"root"`
	Branch    string     `json:"branch"`
	Checkouts []Checkout `json:"checkouts"`
}

type selectionKey struct{}

// WithSelection reuses an invocation's validated inventory across resolvers.
func WithSelection(ctx context.Context, s *Selection) context.Context {
	if s == nil {
		return ctx
	}
	return context.WithValue(ctx, selectionKey{}, s)
}

// FromEnv returns nil when local source selection has not been requested.
func FromEnv(ctx context.Context) (*Selection, error) {
	if s, ok := ctx.Value(selectionKey{}).(*Selection); ok {
		return s, nil
	}
	root, branch := os.Getenv(RootEnv), os.Getenv(BranchEnv)
	if root == "" && branch == "" {
		return nil, nil
	}
	return Discover(ctx, root, branch)
}

// Discover reads direct sibling checkouts, including linked Git worktrees.
// Repository identity comes from origin. Nothing is fetched or checked out.
func Discover(ctx context.Context, root, branch string) (*Selection, error) {
	if root == "" || branch == "" {
		return nil, fmt.Errorf("local source selection requires both a checkout root and a branch")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	s := &Selection{Root: abs, Branch: branch}
	seen := map[string]string{}
	for _, entry := range entries {
		// Hidden directories are collection metadata or auxiliary worktrees.
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		dir := filepath.Join(abs, entry.Name())
		if _, err := os.Lstat(filepath.Join(dir, ".git")); errors.Is(err, os.ErrNotExist) { //nolint:gosec // dir is an immediate ReadDir entry under the caller-selected collection.
			continue
		} else if err != nil {
			return nil, err
		}
		repo, err := inspect(ctx, dir, branch)
		if errors.Is(err, errNoRemotes) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if prior, ok := seen[repo.Repository]; ok {
			return nil, fmt.Errorf("ambiguous local source %s: %s and %s", repo.Repository, prior, dir)
		}
		seen[repo.Repository] = dir
		s.Checkouts = append(s.Checkouts, repo)
	}
	if len(s.Checkouts) == 0 {
		return nil, fmt.Errorf("no Git checkouts with a GitHub origin directly under %s", abs)
	}
	return s, nil
}

var errNoRemotes = errors.New("checkout has no remotes")

func inspect(ctx context.Context, dir, branch string) (Checkout, error) {
	read := func(args ...string) (string, error) {
		// All Git operations here are local, read-only queries.
		cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-c", "core.fsmonitor=false", "-C", dir}, args...)...) //nolint:gosec // arguments are separate from the executable.
		cmd.Env = append(cmd.Environ(), "GIT_NO_LAZY_FETCH=1")
		output, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("read %s for %s: %w", args[0], dir, err)
		}
		return strings.TrimSpace(string(output)), nil
	}
	raw, err := read("config", "--get", "remote.origin.url")
	if err != nil {
		// A missing key (exit 1) alone doesn't prove this is a valid
		// checkout with no remotes. Another remote still requires origin.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			remotes, listErr := read("remote")
			if listErr != nil {
				return Checkout{}, listErr
			}
			if remotes == "" {
				return Checkout{}, errNoRemotes
			}
		}
		return Checkout{}, err
	}
	repo := originRepository(raw)
	if repo == "" {
		return Checkout{}, fmt.Errorf("checkout %s requires a GitHub repository origin", dir)
	}
	head, err := read("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return Checkout{}, err
	}
	if head != branch || head == "HEAD" {
		return Checkout{}, fmt.Errorf("local source %s is on %s, expected branch %s", repo, head, branch)
	}
	commit, err := read("rev-parse", "HEAD")
	if err != nil {
		return Checkout{}, err
	}
	status, err := read("status", "--porcelain=v1", "--untracked-files=normal")
	if err != nil {
		return Checkout{}, err
	}
	return Checkout{Repository: repo, Path: dir, Branch: head, Commit: commit, Dirty: status != ""}, nil
}

var slug = regexp.MustCompile(`^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$`)

func originRepository(raw string) string {
	var path string
	if after, ok := strings.CutPrefix(raw, "git@github.com:"); ok {
		path = after
	} else {
		u, err := url.Parse(raw)
		if err != nil || !strings.EqualFold(u.Hostname(), "github.com") {
			return ""
		}
		path = strings.TrimPrefix(u.Path, "/")
	}
	path = strings.TrimSuffix(path, ".git")
	if !slug.MatchString(path) {
		return ""
	}
	return strings.ToLower(path)
}

// Find resolves an owner/repository identity without a release fallback.
func (s *Selection) Find(repository string) (Checkout, error) {
	for _, r := range s.Checkouts {
		if strings.EqualFold(r.Repository, repository) {
			return r, nil
		}
	}
	return Checkout{}, fmt.Errorf("required local source %s is missing under %s (branch %s)", repository, s.Root, s.Branch)
}
