package localsource

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/version"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/codefly-dev/core/shared"
	"golang.org/x/mod/modfile"
)

// GoWorkspace resolves the active module's Go dependencies against the selected
// working trees. Its go.work lives in the user cache, leaving project files alone.
// Only the source project's modules are workspace main modules. Replacements do
// not expand the package set of a service's build, tests or lint.
func (s *Selection) GoWorkspace(ctx context.Context, sourceDir string) (string, error) {
	sourceDir, err := filepath.Abs(sourceDir)
	if err != nil {
		return "", err
	}
	// Keep the spelling the Go command uses for its working directory. Go
	// compares module roots lexically (on macOS /var and /private/var
	// otherwise name different workspace members).
	work, err := sourceWorkFile(sourceDir, s.Root)
	if err != nil {
		return "", err
	}
	index, err := s.goModules(ctx)
	if err != nil {
		return "", err
	}
	if err = index.resolve(work); err != nil {
		return "", err
	}
	work.Cleanup()
	work.SortBlocks()
	content := modfile.Format(work.Syntax)
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(cache, "codefly", "local-sources", "go", fmt.Sprintf("%x", sha256.Sum256(content)), "go.work")
	// #nosec G304 -- the filename is fixed and the only dynamic path component under the user cache is a SHA-256 digest.
	if existing, readErr := os.ReadFile(path); readErr == nil && bytes.Equal(content, existing) {
		return path, nil
	}
	if err = shared.WriteFileAtomic(ctx, path, content, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// Prefer a project-owned go.work or the nearest go.mod, ignoring ambient
// parent workspaces outside the project such as a developer's collection root.
func sourceWorkFile(dir, collection string) (*modfile.WorkFile, error) {
	start := dir
	var nearestModule string
	for dir != collection {
		path := filepath.Join(dir, "go.work")
		data, err := readGoFile(dir, "go.work")
		if err == nil {
			work, parseErr := modfile.ParseWork(path, data, nil)
			if parseErr != nil {
				return nil, parseErr
			}
			for _, use := range append([]*modfile.Use(nil), work.Use...) {
				name := use.Path
				if !filepath.IsAbs(name) {
					if addErr := work.AddUse(filepath.Join(dir, name), use.ModulePath); addErr != nil {
						return nil, addErr
					}
					if dropErr := work.DropUse(name); dropErr != nil {
						return nil, dropErr
					}
				}
			}
			for _, r := range work.Replace {
				if r.New.Version == "" && !filepath.IsAbs(r.New.Path) {
					if addErr := work.AddReplace(r.Old.Path, r.Old.Version, filepath.Join(dir, r.New.Path), ""); addErr != nil {
						return nil, addErr
					}
				}
			}
			work.Cleanup()
			if len(work.Use) == 0 {
				return nil, fmt.Errorf("%s contains no main modules", path)
			}
			if nearestModule != "" {
				// Independent nested modules can live beneath a workspace that
				// does not list them. Keep their package scope intact.
				for _, use := range work.Use {
					if use.Path == nearestModule {
						return work, nil
					}
				}
				break
			}
			return work, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if _, err = os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if nearestModule == "" {
				nearestModule = dir
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		parent := filepath.Dir(dir)
		_, repoErr := os.Lstat(filepath.Join(dir, ".git"))
		if parent == dir || repoErr == nil {
			break
		}
		dir = parent
	}
	if nearestModule != "" {
		work := &modfile.WorkFile{Syntax: &modfile.FileSyntax{}}
		return work, work.AddUse(nearestModule, "")
	}
	return nil, fmt.Errorf("no project go.work or go.mod for %s", start)
}

func readGoFile(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(name)
}

type localGoModules struct {
	owners map[string]bool
	dirs   map[string][]string
}

func (s *Selection) goModules(ctx context.Context) (*localGoModules, error) {
	index := &localGoModules{owners: map[string]bool{}, dirs: map[string][]string{}}
	for _, checkout := range s.Checkouts {
		owner, _, _ := strings.Cut(checkout.Repository, "/")
		index.owners["github.com/"+strings.ToLower(owner)] = true
		// Git excludes ignored build outputs and module caches, and includes
		// untracked go.mod files intentionally added on the selected branch.
		cmd := exec.CommandContext(ctx, "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "go.mod", ":(glob)**/go.mod")
		cmd.Dir = checkout.Path
		paths, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("list Go modules in %s: %w", checkout.Path, err)
		}
		if err := index.addCheckout(checkout.Path, paths); err != nil {
			return nil, err
		}
	}
	return index, nil
}

func (i *localGoModules) addCheckout(dir string, paths []byte) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for _, file := range strings.Split(string(paths), "\x00") {
		if file == "" || strings.Contains("/"+file, "/testdata/") || strings.Contains("/"+file, "/vendor/") {
			continue
		}
		file = filepath.FromSlash(file)
		data, readErr := root.ReadFile(file)
		if errors.Is(readErr, os.ErrNotExist) { // deleted in the working tree
			continue
		}
		if readErr != nil {
			return readErr
		}
		if name := modfile.ModulePath(data); name != "" {
			i.dirs[name] = append(i.dirs[name], filepath.Join(dir, filepath.Dir(file)))
		}
	}
	return nil
}

func (i *localGoModules) resolve(work *modfile.WorkFile) error {
	var pending []string
	mains := map[string]bool{}
	seen := map[string]bool{}
	for _, use := range work.Use {
		pending = append(pending, use.Path)
		data, err := readGoFile(use.Path, "go.mod")
		if err != nil {
			return err
		}
		mains[modfile.ModulePath(data)] = true
	}
	for len(pending) != 0 {
		dir := pending[0]
		pending = pending[1:]
		if seen[dir] {
			continue
		}
		seen[dir] = true
		path := filepath.Join(dir, "go.mod")
		data, err := readGoFile(dir, "go.mod")
		if err != nil {
			return err
		}
		mod, err := modfile.Parse(path, data, nil)
		if err != nil {
			return err
		}
		if mod.Go != nil && (work.Go == nil || version.Compare("go"+work.Go.Version, "go"+mod.Go.Version) < 0) {
			if err = work.AddGoStmt(mod.Go.Version); err != nil {
				return err
			}
		}
		for _, req := range mod.Require {
			name := req.Mod.Path
			if mains[name] {
				continue
			}
			dirs := i.dirs[name]
			if len(dirs) == 0 {
				parts := strings.SplitN(strings.ToLower(name), "/", 3)
				if len(parts) == 3 && i.owners[parts[0]+"/"+parts[1]] {
					return fmt.Errorf("%s requires first-party Go module %s with no selected checkout declaring it", path, name)
				}
				continue
			}
			if len(dirs) > 1 {
				return fmt.Errorf("%s requires ambiguous local Go module %s declared in %v", path, name, dirs)
			}
			// Override even version-specific replacements from the original
			// workspace. A selected working tree takes precedence locally.
			for _, r := range work.Replace {
				if r.Old.Path == name && r.Old.Version != "" {
					if err = work.DropReplace(name, r.Old.Version); err != nil {
						return err
					}
				}
			}
			if err = work.AddReplace(name, "", dirs[0], ""); err != nil {
				return err
			}
			pending = append(pending, dirs[0])
		}
	}
	return nil
}
