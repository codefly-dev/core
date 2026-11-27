package sbom

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"

	agentv1 "github.com/codefly-dev/core/generated/go/codefly/services/agent/v1"
)

type goModule struct {
	Path    string    `json:"Path"`
	Version string    `json:"Version"`
	Main    bool      `json:"Main"`
	Replace *goModule `json:"Replace,omitempty"`
}

// GolangOptions selects the same dependency context used by the owning plugin.
type GolangOptions struct {
	// UseWorkspace keeps the active go.work graph. It must be true when the
	// package/build operation also used that Codefly-managed workspace.
	UseWorkspace bool
	// WorkspaceFile is the exact go.work selected by the build when known.
	WorkspaceFile string
}

// Golang inventories the exact isolated module graph selected by go.mod/go.sum
// without mutating either file. Ambient go.work files are disabled by default.
func Golang(ctx context.Context, dir string) (*Result, error) {
	return GolangWithOptions(ctx, dir, GolangOptions{})
}

// GolangWithOptions inventories the module graph in the dependency context
// explicitly selected by the language plugin.
func GolangWithOptions(ctx context.Context, dir string, options GolangOptions) (*Result, error) {
	modulesOut, err := runGo(ctx, dir, options, "list", "-mod=readonly", "-m", "-json", "all")
	if err != nil {
		return nil, fmt.Errorf("go module inventory: %w", err)
	}
	modules, root, byToken, err := parseGoModules(modulesOut)
	if err != nil {
		return nil, err
	}
	graphOut, err := runGo(ctx, dir, options, "mod", "graph")
	if err != nil {
		return nil, fmt.Errorf("go dependency graph: %w", err)
	}
	dependencies := parseGoGraph(graphOut, byToken)
	return finish(root, modules, dependencies, "go-list", "GO")
}

func runGo(ctx context.Context, dir string, options GolangOptions, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	if options.WorkspaceFile != "" {
		cmd.Env = append(cmd.Env, "GOWORK="+options.WorkspaceFile)
	} else if !options.UseWorkspace {
		cmd.Env = append(cmd.Env, "GOWORK=off")
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func parseGoModules(data []byte) ([]*agentv1.Component, *agentv1.Component, map[string]string, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	var components []*agentv1.Component
	var root *agentv1.Component
	byToken := map[string]string{}
	for decoder.More() {
		var module goModule
		if err := decoder.Decode(&module); err != nil {
			return nil, nil, nil, fmt.Errorf("decode go module graph: %w", err)
		}
		resolvedVersion := module.Version
		if module.Replace != nil && module.Replace.Version != "" {
			resolvedVersion = module.Replace.Version
		}
		componentType := agentv1.ComponentType_LIBRARY
		if module.Main {
			componentType = agentv1.ComponentType_MODULE
		}
		group, name := splitName(module.Path)
		purl := "pkg:golang/" + module.Path
		if resolvedVersion != "" {
			purl += "@" + resolvedVersion
		}
		component := &agentv1.Component{
			Name:    name,
			Group:   group,
			Version: resolvedVersion,
			Type:    componentType,
			Purl:    purl,
			BomRef:  purl,
		}
		token := module.Path
		if module.Version != "" {
			token += "@" + module.Version
		}
		byToken[token] = component.BomRef
		if module.Main {
			root = component
		} else {
			components = append(components, component)
		}
	}
	if root == nil {
		return nil, nil, nil, fmt.Errorf("go list returned no main module")
	}
	return components, root, byToken, nil
}

func parseGoGraph(data []byte, byToken map[string]string) []*agentv1.Dependency {
	edges := map[string][]string{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		from, fromOK := byToken[fields[0]]
		to, toOK := byToken[fields[1]]
		if fromOK && toOK {
			edges[from] = append(edges[from], to)
		}
	}
	refs := make([]string, 0, len(byToken))
	seen := map[string]struct{}{}
	for _, ref := range byToken {
		if _, ok := seen[ref]; !ok {
			seen[ref] = struct{}{}
			refs = append(refs, ref)
		}
	}
	sort.Strings(refs)
	dependencies := make([]*agentv1.Dependency, 0, len(refs))
	for _, ref := range refs {
		dependencies = append(dependencies, &agentv1.Dependency{Ref: ref, DependsOn: edges[ref]})
	}
	return dependencies
}
