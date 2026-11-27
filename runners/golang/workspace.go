package golang

// workspace.go owns discovery of source-root Go workspaces. A go.work that
// lives at the attached source root is project configuration, not an ambient
// parent-workspace preference: the runtime must honor it even when
// with-workspace=false asks the agent to ignore unrelated parent workspaces.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/codefly-dev/core/localsource"
	"golang.org/x/mod/modfile"
)

type sourceGoWorkspace struct {
	workFile       string
	root           string
	moduleDirs     []string
	packageTargets []string
	// externalDirs are the directories the go.work names outside the source
	// root: sibling modules it uses and its own local replacements. Nothing is
	// executed in them, but the toolchain reads them, so a container needs them.
	externalDirs []string
}

// loadSourceGoWorkspace parses a go.work owned by sourceDir and resolves its
// use directives into bounded module directories and package patterns. A
// go.work may explicitly name sibling dependency modules (Codefly's local
// agent-development workflow does this), but default runtime operations only
// execute modules inside the attached source root.
func loadSourceGoWorkspace(sourceDir string) (*sourceGoWorkspace, bool, error) {
	workPath := filepath.Join(sourceDir, "go.work")
	data, err := os.ReadFile(workPath)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, fmt.Errorf("read %s: %w", workPath, err)
	}
	work, err := modfile.ParseWork(workPath, data, nil)
	if err != nil {
		return nil, true, fmt.Errorf("parse %s: %w", workPath, err)
	}

	root, err := canonicalExistingDir(sourceDir)
	if err != nil {
		return nil, true, fmt.Errorf("resolve Go workspace root %s: %w", sourceDir, err)
	}
	result := &sourceGoWorkspace{workFile: filepath.Join(root, "go.work"), root: root}
	seen := make(map[string]struct{}, len(work.Use))
	for _, use := range work.Use {
		if use == nil || strings.TrimSpace(use.Path) == "" {
			continue
		}
		modulePath := use.Path
		if !filepath.IsAbs(modulePath) {
			modulePath = filepath.Join(root, modulePath)
		}
		moduleDir, err := canonicalExistingDir(modulePath)
		if err != nil {
			return nil, true, fmt.Errorf("resolve go.work use %q: %w", use.Path, err)
		}
		rel, err := filepath.Rel(root, moduleDir)
		if err != nil {
			return nil, true, fmt.Errorf("relativize go.work use %q: %w", use.Path, err)
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			// The Go tool may resolve imports from an explicitly declared
			// sibling module, but the attached project's unscoped test/build/
			// lint request must not execute that sibling's packages.
			result.externalDirs = append(result.externalDirs, moduleDir)
			continue
		}
		if _, duplicate := seen[moduleDir]; duplicate {
			continue
		}
		if _, err := os.Stat(filepath.Join(moduleDir, "go.mod")); err != nil {
			return nil, true, fmt.Errorf("go.work use %q does not contain a readable go.mod: %w", use.Path, err)
		}

		target := "./..."
		if rel != "." {
			target = "./" + filepath.ToSlash(rel) + "/..."
		}
		seen[moduleDir] = struct{}{}
		result.moduleDirs = append(result.moduleDirs, moduleDir)
		result.packageTargets = append(result.packageTargets, target)
	}
	for _, replace := range work.Replace {
		if dir, ok := replacementDir(root, replace); ok {
			result.externalDirs = append(result.externalDirs, dir)
		}
	}
	if len(result.moduleDirs) == 0 {
		return nil, true, fmt.Errorf("go.work at %s declares no modules inside the attached source root", workPath)
	}
	return result, true, nil
}

func canonicalExistingDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", resolved)
	}
	return filepath.Clean(resolved), nil
}

// nativeWorkspaceFile combines an attached project's workspace with explicitly
// selected sibling modules. An ambient GOWORK never selects local source mode.
func nativeWorkspaceFile(ctx context.Context, sourceDir string, owned *sourceGoWorkspace) (string, error) {
	selection, err := localsource.FromEnv(ctx)
	if err != nil {
		return "", err
	}
	if selection == nil {
		return workspaceFile(owned), nil
	}
	// Native processes inherit the parent environment's PWD and the Go tool
	// resolves the child working directory through getcwd. Use that same
	// physical path when declaring the workspace's main module.
	physical, err := filepath.EvalSymlinks(sourceDir)
	if err != nil {
		return "", err
	}
	return selection.GoWorkspace(ctx, physical)
}

func requireNativeLocalSources(ctx context.Context, backend, source string) error {
	selection, err := localsource.FromEnv(ctx)
	if err != nil {
		return err
	}
	if selection != nil {
		return fmt.Errorf("%s Go runner for %s cannot build from selected local source branch %s; use the native Go runner", backend, source, selection.Branch)
	}
	return nil
}
