package localsource

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/mod/modfile"
)

// GoBuildFingerprint identifies the selected producer and its reachable local Go module inputs.
// Git excludes ignored build products. Untracked source files participate.
func (s *Selection) GoBuildFingerprint(ctx context.Context, sourceDir string) (string, error) {
	workPath, err := s.GoWorkspace(ctx, sourceDir)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(workPath) // #nosec G304 -- GoWorkspace returns the file it produced in the user cache.
	if err != nil {
		return "", err
	}
	work, err := modfile.ParseWork(workPath, data, nil)
	if err != nil {
		return "", err
	}
	required, err := s.buildCheckouts(work)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write(data)
	for _, c := range s.Checkouts {
		if !required[c.Path] {
			continue
		}
		git := func(args ...string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", c.Path}, args...)...) // #nosec G204 -- only the read-only Git queries below are accepted.
			cmd.Env = append(cmd.Environ(), "GIT_NO_LAZY_FETCH=1")
			out, err := cmd.Output()
			if err != nil {
				return nil, fmt.Errorf("fingerprint %s: %s: %w", c.Repository, args[0], err)
			}
			return out, nil
		}
		branch, err := git("symbolic-ref", "--short", "HEAD")
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(string(branch)) != s.Branch {
			return "", fmt.Errorf("%s is no longer on %s", c.Repository, s.Branch)
		}
		head, err := git("rev-parse", "HEAD")
		if err != nil {
			return "", err
		}
		_, _ = fmt.Fprintf(h, "%q %q %q %q\n", c.Repository, c.Path, s.Branch, head)
		status, err := git("status", "--porcelain=v1", "--untracked-files=all", "--no-renames", "-z")
		if err != nil {
			return "", err
		}
		for _, record := range bytes.Split(status, []byte{0}) {
			if len(record) == 0 {
				continue
			}
			if len(record) < 4 {
				return "", fmt.Errorf("invalid Git status for %s", c.Path)
			}
			name := string(record[3:])
			path := filepath.Join(c.Path, name)
			info, err := os.Lstat(path)
			if os.IsNotExist(err) {
				_, _ = fmt.Fprintf(h, "deleted %q\n", name)
				continue
			}
			if err != nil {
				return "", err
			}
			_, _ = fmt.Fprintf(h, "%q %s ", name, info.Mode())
			switch {
			case info.Mode().IsRegular():
				f, err := os.OpenInRoot(c.Path, name)
				if err != nil {
					return "", err
				}
				digest := sha256.New()
				_, err = io.Copy(digest, f)
				closeErr := f.Close()
				if closeErr != nil {
					return "", closeErr
				}
				if err != nil {
					return "", err
				}
				_, _ = fmt.Fprintf(h, "%x\n", digest.Sum(nil))
			case info.Mode()&os.ModeSymlink != 0:
				target, err := os.Readlink(path)
				if err != nil {
					return "", err
				}
				_, _ = fmt.Fprintf(h, "%q\n", target)
			default:
				return "", fmt.Errorf("cannot fingerprint modified source %s", path)
			}
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func (s *Selection) buildCheckouts(work *modfile.WorkFile) (map[string]bool, error) {
	var dirs []string
	for _, use := range work.Use {
		dirs = append(dirs, use.Path)
	}
	for _, replace := range work.Replace {
		if replace.New.Version == "" {
			dirs = append(dirs, replace.New.Path)
		}
	}
	required := map[string]bool{}
	for _, dir := range dirs {
		physical, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, err
		}
		found := false
		for _, c := range s.Checkouts {
			rel, err := filepath.Rel(c.Path, physical)
			if err == nil && filepath.IsLocal(rel) {
				required[c.Path] = true
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("agent build dependency %s is outside selected checkouts", dir)
		}
	}

	return required, nil
}
