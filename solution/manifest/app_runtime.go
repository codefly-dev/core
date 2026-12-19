package manifest

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	appBindingsFile   = "solution.app-bindings.codefly.yaml"
	appBindingsSchema = "codefly/solution-app-bindings/v1"
)

// AppRuntime is the selected view and its solution-approved calls for a local edge.
type AppRuntime struct {
	Solution string      `json:"solution"`
	Name     string      `json:"name"`
	Title    string      `json:"title"`
	Actions  []AppAction `json:"actions"`
}

// AppAction preserves view order. A nil Call means the action is unavailable.
type AppAction struct {
	Label     string   `json:"label"`
	Operation string   `json:"operation"`
	Call      *AppCall `json:"call,omitempty"`
}

// AppCall specifies a read and how the edge constructs its entire input.
type AppCall struct {
	Audience  string   `json:"audience"`
	Binding   string   `json:"binding"`
	Procedure string   `json:"procedure"`
	Input     string   `json:"input"`
	Scopes    []string `json:"scopes"`
}

// LoadAppRuntime resolves one operator-selected app. The caller must also
// check the calls against the composed module contracts and routes.
func LoadAppRuntime(root, solution, name string) (*AppRuntime, error) {
	if !appSlug(solution) || !appSlug(name) {
		return nil, fmt.Errorf("invalid solution or app slug %q/%q", solution, name)
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()

	sources, err := loadAppSources(dir, name)
	if err != nil {
		return nil, err
	}
	if sources == nil || sources.index.Solution != solution || sources.index.Apps[name] == nil {
		return nil, fmt.Errorf("%s: no declared app %q in solution %q", appIndexFile, name, solution)
	}
	data, err := readAppFile(dir, appBindingsFile)
	if err != nil {
		return nil, err
	}
	calls, err := sources.index.decodeBindings(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", appBindingsFile, err)
	}

	app := &AppRuntime{Solution: solution, Name: name, Title: sources.view.Title}
	callable := false
	for _, action := range sources.view.Actions {
		call := calls[action.Operation]
		callable = callable || call != nil
		app.Actions = append(app.Actions, AppAction{Label: action.Label, Operation: action.Operation, Call: call})
	}
	if !callable {
		return nil, fmt.Errorf("%s: app %q has no callable actions", appBindingsFile, name)
	}
	return app, nil
}

func (index *appIndex) decodeBindings(data []byte) (map[string]*AppCall, error) {
	var schema, solution string
	var bindings map[string]yaml.Node
	if err := decodeAppYAML(data, 4, map[string]any{
		"schema": &schema, "solution": &solution, "bindings": &bindings,
	}); err != nil {
		return nil, err
	}
	if schema != appBindingsSchema {
		return nil, fmt.Errorf("schema must be %q", appBindingsSchema)
	}
	if solution != index.Solution {
		return nil, fmt.Errorf("solution must be %q", index.Solution)
	}
	if len(bindings) == 0 {
		return nil, errors.New("bindings must be a non-empty mapping")
	}
	approved := make(map[string]bool)
	for _, operations := range index.Apps {
		for _, op := range operations {
			approved[op] = true
		}
	}
	calls := make(map[string]*AppCall, len(bindings))
	for _, op := range slices.Sorted(maps.Keys(bindings)) {
		if !approved[op] {
			return nil, fmt.Errorf("operation %q is not approved in %s", op, appIndexFile)
		}
		call := new(AppCall)
		node := bindings[op]
		if err := call.decode(&node); err != nil {
			return nil, fmt.Errorf("bindings.%s: %w", op, err)
		}
		calls[op] = call
	}
	return calls, nil
}

var appReadProcedure = regexp.MustCompile(`^/(?:[A-Za-z_][A-Za-z0-9_]*\.)+[A-Za-z_][A-Za-z0-9_]*/(?:List|Get)[A-Z][A-Za-z0-9_]*$`)

func (call *AppCall) decode(node *yaml.Node) error {
	if err := decodeAppFields(node, map[string]any{
		"audience": &call.Audience, "binding": &call.Binding, "procedure": &call.Procedure,
		"input": &call.Input, "scopes": &call.Scopes,
	}); err != nil {
		return err
	}
	if !appSlug(call.Audience) || !appSlug(call.Binding) {
		return errors.New("audience and binding must be slugs")
	}
	if !appReadProcedure.MatchString(call.Procedure) {
		return errors.New("procedure must be a fully qualified /package.Service/List… or /package.Service/Get… read")
	}
	if call.Input != "organization" && call.Input != "empty" {
		return errors.New("input must be organization or empty")
	}
	if len(call.Scopes) == 0 {
		return errors.New("scopes must be a non-empty list")
	}
	seen := make(map[string]bool)
	for _, scope := range call.Scopes {
		kind, action, _ := strings.Cut(scope, ":")
		if !idPattern.MatchString(kind) || (action != "read" && action != "list") {
			return fmt.Errorf("invalid scope %q, expected kind:read or kind:list", scope)
		}
		if seen[scope] {
			return fmt.Errorf("duplicate scope %q", scope)
		}
		seen[scope] = true
	}
	return nil
}
