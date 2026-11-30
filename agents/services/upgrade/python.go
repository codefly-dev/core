package upgrade

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
)

// Python bumps Python deps in dir.
//
// Strategy: parse requirements.txt, query `pip install --dry-run <pkg>==`
// to find the latest version pip considers installable (respecting
// already-installed constraints). For include_major=false we filter out
// version jumps that cross the major component.
//
// dry_run: report what would change but never invoke pip install.
// non-dry: rewrite requirements.txt with pinned versions and run
// `pip install -r requirements.txt --upgrade` so the venv is also updated.
func Python(ctx context.Context, dir string, opts Options) (*Result, error) {
	if !have("pip") {
		return &Result{}, nil
	}
	// pip list --outdated exits 0 even when packages are outdated (the JSON
	// report is the success signal), so a non-zero exit here is a genuine run
	// failure (pip missing, bad args, broken venv) and must be propagated.
	out, err := runCmd(ctx, dir, "pip", "list", "--outdated", "--format", "json")
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return &Result{}, nil
	}
	var entries []struct {
		Name          string `json:"name"`
		Version       string `json:"version"`
		LatestVersion string `json:"latest_version"`
	}
	if err := json.Unmarshal(out, &entries); err != nil {
		return nil, fmt.Errorf("failed to parse pip output: %w", err)
	}

	var changes []*builderv1.UpgradeChange
	for _, e := range entries {
		if !inOnly(e.Name, opts.Only) {
			continue
		}
		if !opts.IncludeMajor && majorOf(e.Version) != majorOf(e.LatestVersion) {
			continue
		}
		changes = append(changes, &builderv1.UpgradeChange{
			Package: e.Name, From: e.Version, To: e.LatestVersion,
		})
	}

	if !opts.DryRun && len(changes) > 0 {
		if err := rewriteRequirements(dir, changes); err != nil {
			return nil, err
		}
		// Re-install upgraded packages into the venv pip is using.
		args := []string{"install", "--upgrade"}
		for _, c := range changes {
			args = append(args, c.Package+"=="+c.To)
		}
		if _, err := runCmd(ctx, dir, "pip", args...); err != nil {
			return nil, err
		}
	}

	return &Result{
		Changes:      changes,
		LockfileDiff: gitDiffShortstat(ctx, dir, "requirements.txt"),
	}, nil
}

// majorOf returns the leading numeric component of a version, or empty.
// "5.4.5" -> "5", "1.0.0a1" -> "1", "" -> "".
var majorRe = regexp.MustCompile(`^(\d+)`)

func majorOf(v string) string {
	m := majorRe.FindStringSubmatch(v)
	if len(m) >= 2 {
		return m[1]
	}
	return ""
}

// rewriteRequirements updates the version pin for each upgraded package
// in requirements.txt. Lines that don't match a known package are kept
// verbatim (comments, -r, -e, --extra-index-url, etc.). If the file
// doesn't exist, no-op.
func rewriteRequirements(dir string, changes []*builderv1.UpgradeChange) error {
	path := filepath.Join(dir, "requirements.txt")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	pinFor := map[string]string{}
	for _, c := range changes {
		pinFor[strings.ToLower(c.Package)] = c.To
	}

	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		requirement := parseRequirement(trim)
		to, ok := pinFor[strings.ToLower(requirement.name)]
		if !ok {
			continue
		}
		// A hash pins the bytes of the old version. Dropping it would leave a
		// file pip refuses, and keeping it would pin the wrong artifact.
		if requirement.hashed {
			return fmt.Errorf("requirements.txt pins %s by hash; regenerate its hashes for %s with the tool that wrote them", requirement.name, to)
		}
		lines[i] = requirement.pinned(to)
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o644)
}

// requirement is one requirements.txt line, split into what a new pin
// replaces (the version specifier) and what it must keep: the extras, which
// select optional dependencies, the environment marker, and a trailing comment.
type requirement struct {
	name    string
	extras  string // "[standard]", brackets included
	marker  string // "; python_version < '3.9'", separator included
	comment string // "# why", marker included
	hashed  bool
}

func parseRequirement(line string) requirement {
	var r requirement
	// A comment starts at a '#' that follows whitespace.
	if at := strings.Index(line, " #"); at >= 0 {
		r.comment = strings.TrimSpace(line[at:])
		line = strings.TrimSpace(line[:at])
	}
	// pip-compile writes each hash on a continuation line after the pin.
	r.hashed = strings.Contains(line, "--hash") || strings.HasSuffix(line, "\\")
	line = strings.TrimSpace(strings.TrimSuffix(line, "\\"))
	if at := strings.Index(line, ";"); at >= 0 {
		r.marker = "; " + strings.TrimSpace(line[at+1:])
		line = strings.TrimSpace(line[:at])
	}
	r.name = splitOnSpecifier(line)
	rest := strings.TrimSpace(strings.TrimPrefix(line, r.name))
	if strings.HasPrefix(rest, "[") {
		if end := strings.Index(rest, "]"); end >= 0 {
			r.extras = strings.ReplaceAll(rest[:end+1], " ", "")
		}
	}
	return r
}

func (r requirement) pinned(version string) string {
	line := r.name + r.extras + "==" + version
	if r.marker != "" {
		line += " " + r.marker
	}
	if r.comment != "" {
		line += "  " + r.comment
	}
	return line
}

// splitOnSpecifier extracts the bare package name from a requirements line.
// "django==4.2.0" -> "django"; "requests>=2.28" -> "requests"; "uvicorn[standard]" -> "uvicorn".
func splitOnSpecifier(line string) string {
	// The name ends at the first specifier or extras bracket, whichever comes
	// first: "uvicorn[standard]>=0.29" is uvicorn, not "uvicorn[standard]".
	end := len(line)
	for _, sep := range []string{"==", ">=", "<=", "~=", "!=", ">", "<", "[", "@"} {
		if at := strings.Index(line, sep); at >= 0 && at < end {
			end = at
		}
	}
	return strings.TrimSpace(line[:end])
}
