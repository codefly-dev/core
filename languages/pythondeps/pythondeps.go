// Package pythondeps owns codefly's one rule for Python dependency
// declarations: dependencies live in pyproject.toml and are resolved and
// locked by uv (uv.lock). pip requirements files (requirements*.txt,
// requirements*.in, constraints*.txt, requirements/*.txt) are refused,
// never read as a dependency source.
//
// The test runner, dependency upgrade, the code index and the Python agent's
// lint all call this package, so a requirements file is refused the same way
// on every path instead of half-supported on some.
package pythondeps

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// ErrRequirementFiles is wrapped by every refusal Refuse returns.
var ErrRequirementFiles = errors.New("pip requirements files are not supported")

// IsRequirementFile reports whether rel (a slash- or OS-separated path
// relative to a source root) is a pip requirements or constraints file.
func IsRequirementFile(rel string) bool {
	rel = filepath.ToSlash(rel)
	base := strings.ToLower(path.Base(rel))
	ext := path.Ext(base)
	if ext != ".txt" && ext != ".in" {
		return false
	}
	if strings.Contains(base, "requirements") || (strings.HasPrefix(base, "constraints") && ext == ".txt") {
		return true
	}
	return strings.ToLower(path.Base(path.Dir(rel))) == "requirements"
}

// skippedDirs are environments, caches and vendored trees: files there were
// installed or generated, not declared by the project.
var skippedDirs = map[string]bool{
	".git": true, ".hg": true, ".venv": true, "venv": true, "node_modules": true,
	"__pycache__": true, ".tox": true, ".nox": true, "site-packages": true,
	".mypy_cache": true, ".pytest_cache": true, ".ruff_cache": true,
}

// WalkDirFunc walks a tree the way filepath.WalkDir does. The code server
// passes its virtual filesystem's walk so overlays are checked like disk.
type WalkDirFunc func(root string, fn fs.WalkDirFunc) error

// RequirementFiles returns every requirements file under root on disk,
// relative to root with forward slashes, sorted. A missing root has none.
func RequirementFiles(root string) ([]string, error) {
	return RequirementFilesIn(filepath.WalkDir, root)
}

// RequirementFilesIn is RequirementFiles over the given walk.
func RequirementFilesIn(walk WalkDirFunc, root string) ([]string, error) {
	var found []string
	err := walk(root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			if p == root && errors.Is(err, fs.ErrNotExist) {
				return fs.SkipAll
			}
			return err
		}
		if entry.IsDir() {
			if p != root && skippedDirs[entry.Name()] {
				return fs.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if IsRequirementFile(rel) {
			found = append(found, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("look for requirements files under %s: %w", root, err)
	}
	sort.Strings(found)
	return found, nil
}

// Refuse returns an error wrapping ErrRequirementFiles when root contains any
// requirements file on disk, naming each file and the uv commands that
// replace it.
func Refuse(root string) error {
	return RefuseIn(filepath.WalkDir, root)
}

// RefuseIn is Refuse over the given walk.
func RefuseIn(walk WalkDirFunc, root string) error {
	files, err := RequirementFilesIn(walk, root)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s. %s", ErrRequirementFiles, strings.Join(files, ", "), Remedy)
}

// Remedy is the action every refusal and lint finding gives.
const Remedy = "Declare dependencies in pyproject.toml and lock them with uv: " +
	"`uv init --bare` if there is no pyproject.toml, `uv add -r <file>` " +
	"(`uv add --dev -r <file>` for test/dev files), then delete the requirements files"
