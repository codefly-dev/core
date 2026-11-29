package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"

	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
)

const PipAuditVersion = "2.10.1"

// Python scans a Python project rooted at dir.
// Vulnerabilities are read from a hashed requirements snapshot exported from
// uv.lock with --frozen. Outdated dependencies are resolved from the same
// frozen uv graph; neither operation inspects the ambient interpreter or
// site-packages.
//
// A direct git requirement pinned to a full commit sha is withheld from
// pip-audit and returned in Result.NotAudited; see splitPythonRequirements.
//
// Required tools must be present. Missing vulnerability tooling is an
// incomplete audit and fails instead of returning a false clean result.
func Python(ctx context.Context, dir string, includeOutdated bool) (*Result, error) {
	res := &Result{Language: "PYTHON"}
	tools := []string{"uv-export"}
	if !have("uv") {
		return nil, fmt.Errorf("python locked audit unavailable: uv is not installed")
	}
	requirements, err := runCmd(ctx, dir, "uv", "export", "--frozen", "--format", "requirements.txt",
		"--no-emit-project", "--no-emit-workspace", "--no-emit-local")
	if err != nil {
		return nil, fmt.Errorf("uv locked requirements export failed: %w", err)
	}
	requirements, notAudited, err := splitPythonRequirements(requirements)
	if err != nil {
		return nil, err
	}
	res.NotAudited = notAudited
	requirementsFile, err := os.CreateTemp("", "codefly-audit-*.requirements.txt")
	if err != nil {
		return nil, fmt.Errorf("create locked audit snapshot: %w", err)
	}
	requirementsPath := requirementsFile.Name()
	defer os.Remove(requirementsPath)
	if _, err := requirementsFile.Write(requirements); err != nil {
		requirementsFile.Close()
		return nil, fmt.Errorf("write locked audit snapshot: %w", err)
	}
	if err := requirementsFile.Close(); err != nil {
		return nil, fmt.Errorf("close locked audit snapshot: %w", err)
	}

	name := "pip-audit"
	args := []string{"--strict", "--progress-spinner", "off", "--require-hashes", "--disable-pip", "-r", requirementsPath, "-f", "json"}
	tool := "pip-audit"
	if !have(name) {
		if !have("uvx") {
			return nil, fmt.Errorf("pip-audit unavailable: neither pip-audit nor uvx is installed")
		}
		name = "uvx"
		args = []string{"--from", "pip-audit==" + PipAuditVersion, "pip-audit", "--strict", "--progress-spinner", "off", "--require-hashes", "--disable-pip", "-r", requirementsPath, "-f", "json"}
		tool = "pip-audit@" + PipAuditVersion
	}
	tools = append(tools, tool)
	// pip-audit exits non-zero on findings, which is normal — output is
	// still returned, so only an empty output means it failed to run.
	out, err := runCmd(ctx, dir, name, args...)
	if err != nil && len(out) == 0 {
		return nil, fmt.Errorf("pip-audit failed: %w", err)
	}
	findings, err := parsePipAudit(out)
	if err != nil {
		return nil, err
	}
	res.Findings = findings

	if includeOutdated {
		tools = append(tools, "uv-tree-outdated")
		o, err := runCmd(ctx, dir, "uv", "tree", "--frozen", "--outdated", "--color", "never")
		if err != nil {
			return nil, fmt.Errorf("uv tree --outdated failed: %w", err)
		}
		res.Outdated = parseUVTreeOutdated(o)
	}

	res.Tool = strings.Join(tools, "+")
	return res, nil
}

// PinnedGitNotAuditedReason is the NotAudited reason for a direct git
// requirement pinned to a full commit sha.
const PinnedGitNotAuditedReason = "direct git requirement pinned to a full commit sha: the commit addresses its content, and no advisory source covers it"

var (
	// name @ url, with optional extras; PEP 508 allows no space around "@".
	pythonDirectReference = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\s*(?:\[[^\]]*\])?\s*@\s*(\S+)`)
	// A bare URL requirement, the legacy "git+https://...#egg=name" form.
	pythonBareURL       = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9+.-]*://\S+)`)
	pythonVCSScheme     = regexp.MustCompile(`^(git|hg|svn|bzr)\+`)
	gitFullCommitSHA    = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	requirementsComment = regexp.MustCompile(`(^|\s)#.*$`)
)

// splitPythonRequirements separates an exported requirements snapshot into
// what pip-audit is given and what it cannot assess.
//
// pip-audit --require-hashes refuses a whole file over one requirement that
// has no hash, and a VCS requirement never has one. A direct git requirement
// pinned to a full commit sha is content-addressed by that commit, and it is
// not a registry release, so there is no advisory source pip-audit could query
// for it: it is removed from the audited snapshot and reported as not audited.
// Its own dependencies are locked registry requirements and stay audited.
//
// Nothing else is excused. A VCS requirement on a branch, a tag, an
// abbreviated sha or no ref at all is not content-addressed: it fails here,
// by name. Any other requirement without a hash is left in the snapshot, so
// pip-audit refuses it exactly as before.
func splitPythonRequirements(exported []byte) ([]byte, []NotAudited, error) {
	var audited []string
	var notAudited []NotAudited
	var refused []string
	lines := strings.Split(string(exported), "\n")
	for i := 0; i < len(lines); {
		// A requirement spans its backslash-continued lines.
		start := i
		var logical strings.Builder
		for {
			line := strings.TrimRight(lines[i], " \t\r")
			i++
			continued := strings.HasSuffix(line, "\\")
			logical.WriteString(strings.TrimSuffix(line, "\\"))
			if !continued || i >= len(lines) {
				break
			}
			logical.WriteString(" ")
		}
		requirement := strings.TrimSpace(requirementsComment.ReplaceAllString(logical.String(), ""))
		url, vcs := pythonVCSRequirementURL(requirement)
		if !vcs || strings.Contains(requirement, "--hash=") {
			audited = append(audited, lines[start:i]...)
			continue
		}
		if ref, pinned := gitFullCommitRef(url); !pinned {
			refused = append(refused, fmt.Sprintf("%q (%s)", requirement, ref))
			continue
		}
		notAudited = append(notAudited, NotAudited{Requirement: requirement, Reason: PinnedGitNotAuditedReason})
	}
	if len(refused) > 0 {
		return nil, nil, fmt.Errorf("python locked audit refused: VCS requirement not pinned to a full 40-character git commit sha: %s; "+
			"a branch, tag or abbreviated sha can move, so it can be neither audited nor excluded from the audit",
			strings.Join(refused, ", "))
	}
	return []byte(strings.Join(audited, "\n")), notAudited, nil
}

// pythonVCSRequirementURL returns the URL of a requirement that installs from
// a version-control system, and whether the requirement is one.
func pythonVCSRequirementURL(requirement string) (string, bool) {
	if requirement == "" || strings.HasPrefix(requirement, "-") {
		return "", false
	}
	var url string
	if match := pythonDirectReference.FindStringSubmatch(requirement); match != nil {
		url = match[1]
	} else if match := pythonBareURL.FindStringSubmatch(requirement); match != nil {
		url = match[1]
	}
	return url, pythonVCSScheme.MatchString(url)
}

// gitFullCommitRef reports whether a VCS URL is a git URL whose ref is a full
// commit sha. The first result describes what was found instead, for the
// refusal message.
func gitFullCommitRef(url string) (string, bool) {
	if !strings.HasPrefix(url, "git+") {
		return "only git commits are content-addressed", false
	}
	location, _, _ := strings.Cut(url, "#")
	// The ref follows the last "@" of the path; an "@" before the first "/"
	// after the scheme belongs to the authority (git+ssh://git@host/...).
	_, afterScheme, found := strings.Cut(location, "://")
	if !found {
		return "no ref", false
	}
	_, path, _ := strings.Cut(afterScheme, "/")
	at := strings.LastIndex(path, "@")
	if at < 0 {
		return "no ref", false
	}
	ref := path[at+1:]
	if !gitFullCommitSHA.MatchString(ref) {
		return fmt.Sprintf("ref %q", ref), false
	}
	return ref, true
}

// pip-audit -f json shape:
// { "dependencies": [{ "name": "...", "version": "...", "vulns": [{id, fix_versions, description}] }] }
type pipAuditOutput struct {
	Dependencies []struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		Vulns   []struct {
			ID          string   `json:"id"`
			FixVersions []string `json:"fix_versions"`
			Description string   `json:"description"`
		} `json:"vulns"`
	} `json:"dependencies"`
}

func parsePipAudit(out []byte) ([]*builderv1.AuditFinding, error) {
	if len(out) == 0 {
		return nil, nil
	}
	var p pipAuditOutput
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, err
	}
	var findings []*builderv1.AuditFinding
	for _, d := range p.Dependencies {
		for _, v := range d.Vulns {
			fixed := ""
			if len(v.FixVersions) > 0 {
				fixed = v.FixVersions[0]
			}
			findings = append(findings, &builderv1.AuditFinding{
				// pip-audit doesn't classify severity; treat all as HIGH so they
				// surface in fail_on_vuln. Severity refinement is a follow-up
				// (would require a second OSV API call per finding).
				Severity:       builderv1.AuditFinding_HIGH,
				Id:             v.ID,
				Package:        d.Name,
				CurrentVersion: d.Version,
				FixedVersion:   fixed,
				Summary:        v.Description,
				Url:            "https://osv.dev/vulnerability/" + v.ID,
			})
		}
	}
	return findings, nil
}

var uvOutdatedPattern = regexp.MustCompile(`(?m)^[\s\p{So}\p{Pd}│├└─]*([^\s]+) v([^\s]+) \(latest: v([^\s\)]+)\)`)

// parseUVTreeOutdated consumes uv's stable human-readable annotation:
// "package v1.2.3 (latest: v1.4.0)". uv currently has no JSON tree output.
func parseUVTreeOutdated(out []byte) []*builderv1.OutdatedDep {
	var deps []*builderv1.OutdatedDep
	for _, match := range uvOutdatedPattern.FindAllSubmatch(out, -1) {
		deps = append(deps, &builderv1.OutdatedDep{
			Package:     string(match[1]),
			Current:     string(match[2]),
			LatestMajor: string(match[3]),
		})
	}
	return deps
}
