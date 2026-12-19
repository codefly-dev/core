package manifest

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/codefly-dev/core/wire"
	"gopkg.in/yaml.v3"
)

const (
	appIndexFile = "solution.apps.codefly.yaml"
	appFile      = "app.codefly.yaml"
	appSchema    = "codefly/solution-apps/v1"
	maxAppBytes  = 256 << 10
	maxAppOps    = 256
)

// AppSet describes local app sources for one solution, sorted by app name.
// It carries neither deployment instructions nor runtime grants.
type AppSet struct {
	Solution string `json:"solution"`
	Apps     []App  `json:"apps"`
}

// App lists only the operations requested by this app, in author order.
type App struct {
	Name       string   `json:"name" yaml:"name"`
	Solution   string   `json:"solution" yaml:"solution"`
	Kind       string   `json:"kind" yaml:"kind"`
	UI         string   `json:"ui" yaml:"ui"`
	Operations []string `json:"operations" yaml:"operations"`
}

type appIndex struct {
	Schema   string
	Solution string
	Apps     map[string][]string
}

type appSources struct {
	index appIndex
	set   AppSet
	view  appView
}

// Only the solution can supply calls. Keep the view input narrower than AppAction.
type appView struct {
	Title   string `json:"title"`
	Actions []struct {
		Label     string `json:"label"`
		Operation string `json:"operation"`
	} `json:"actions"`
}

// LoadApps validates the optional solution app index, app manifests and views.
// It returns (nil, nil) only when neither index nor app manifests exist.
func LoadApps(root string) (*AppSet, error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()

	sources, err := loadAppSources(dir, "")
	if err != nil || sources == nil {
		return nil, err
	}
	return &sources.set, nil
}

// Keep the selected view from the same read that validated it.
func loadAppSources(dir *os.Root, selected string) (*appSources, error) {
	var sources appSources
	index := &sources.index
	data, err := readAppFile(dir, appIndexFile)
	if err == nil {
		if err = index.decode(data); err != nil {
			return nil, fmt.Errorf("%s: %w", appIndexFile, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	names, err := discoverApps(dir)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if _, ok := index.Apps[name]; !ok {
			return nil, fmt.Errorf("apps/%s/%s: app %q is not declared in %s", name, appFile, name, appIndexFile)
		}
	}
	if index.Apps == nil {
		return nil, nil
	}
	sources.set.Solution = index.Solution
	for _, name := range slices.Sorted(maps.Keys(index.Apps)) {
		if _, found := slices.BinarySearch(names, name); !found {
			return nil, fmt.Errorf("%s: declared app %q is missing apps/%s/%s", appIndexFile, name, name, appFile)
		}
		var view appView
		app, err := index.loadApp(dir, name, &view)
		if err != nil {
			return nil, fmt.Errorf("apps/%s: %w", name, err)
		}
		if name == selected {
			sources.view = view
		}
		sources.set.Apps = append(sources.set.Apps, app)
	}
	return &sources, nil
}

// Discover independently of the index so an unlisted manifest cannot disappear.
func discoverApps(dir *os.Root) ([]string, error) {
	info, err := dir.Lstat("apps")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, errors.New("apps: symlink not allowed")
	}
	if !info.IsDir() {
		return nil, nil
	}
	entries, err := fs.ReadDir(dir.FS(), "apps")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("apps/%s: symlink not allowed", name)
		}
		if !entry.IsDir() {
			if name == appFile {
				return nil, fmt.Errorf("apps/%s must be under apps/<name>/", appFile)
			}
			continue
		}
		_, err := dir.Lstat(filepath.Join("apps", name, appFile))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, nil
}

func (index *appIndex) decode(data []byte) error {
	if err := decodeAppYAML(data, 3, map[string]any{
		"schema": &index.Schema, "solution": &index.Solution, "apps": &index.Apps,
	}); err != nil {
		return err
	}
	if index.Schema != appSchema {
		return fmt.Errorf("schema must be %q", appSchema)
	}
	if !appSlug(index.Solution) {
		return fmt.Errorf("invalid solution slug %q", index.Solution)
	}
	if len(index.Apps) == 0 {
		return errors.New("apps must be a non-empty mapping")
	}
	for _, name := range slices.Sorted(maps.Keys(index.Apps)) {
		if !appSlug(name) {
			return fmt.Errorf("invalid app slug %q", name)
		}
		if err := checkAppOperations(index.Apps[name], nil); err != nil {
			return fmt.Errorf("apps.%s: %w", name, err)
		}
	}
	return nil
}

func (index *appIndex) loadApp(root *os.Root, name string, view *appView) (App, error) {
	dir, err := root.OpenRoot(filepath.Join("apps", name))
	if err != nil {
		return App{}, err
	}
	defer func() { _ = dir.Close() }()
	data, err := readAppFile(dir, appFile)
	if err != nil {
		return App{}, err
	}
	var app App
	if err := decodeAppYAML(data, 3, map[string]any{
		"kind": &app.Kind, "name": &app.Name, "solution": &app.Solution,
		"operations": &app.Operations, "ui": &app.UI,
	}); err != nil {
		return App{}, fmt.Errorf("%s: %w", appFile, err)
	}
	if app.Kind != "app" || app.Name != name || app.Solution != index.Solution {
		return App{}, fmt.Errorf("%s: expected kind %q, name %q and solution %q", appFile, "app", name, index.Solution)
	}
	if err := checkAppOperations(app.Operations, index.Apps[name]); err != nil {
		return App{}, fmt.Errorf("%s: %w", appFile, err)
	}
	if err := app.loadView(dir, view); err != nil {
		return App{}, err
	}
	return app, nil
}

func appSlug(s string) bool {
	return len(s) <= 63 && compositionNamePattern.MatchString(s)
}

func checkAppOperations(ops, approved []string) error {
	if len(ops) == 0 || len(ops) > maxAppOps {
		return fmt.Errorf("expected 1 to %d operations", maxAppOps)
	}
	seen := make(map[string]bool, len(ops))
	for i, op := range ops {
		if !strings.Contains(op, ".") {
			return fmt.Errorf("operations[%d] %q needs at least two dot-separated segments", i, op)
		}
		for segment := range strings.SplitSeq(op, ".") {
			if !appSlug(segment) {
				return fmt.Errorf("operations[%d] %q has invalid segment %q", i, op, segment)
			}
		}
		if seen[op] {
			return fmt.Errorf("duplicate operation %q", op)
		}
		seen[op] = true
		if approved != nil && !slices.Contains(approved, op) {
			return fmt.Errorf("operation %q is not approved for this app in %s", op, appIndexFile)
		}
	}
	return nil
}

// Match the host's definition of blank text, including a byte order mark.
func blankAppText(text string) bool {
	return strings.TrimFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || r == '\uFEFF'
	}) == ""
}

func (app App) loadView(dir *os.Root, view *appView) error {
	ui := strings.TrimPrefix(app.UI, "./")
	if ui == "." || !fs.ValidPath(ui) || strings.ContainsAny(ui, "\\:") {
		return fmt.Errorf("%s: ui %q must be a relative directory below this app", appFile, app.UI)
	}
	path := ""
	for part := range strings.SplitSeq(ui, "/") {
		path = filepath.Join(path, part)
		info, err := dir.Lstat(path)
		if err != nil {
			return fmt.Errorf("ui: %w", err)
		}
		if !info.IsDir() {
			return fmt.Errorf("ui %q must be a directory, not a symlink or file", path)
		}
	}
	file := filepath.Join(path, "view.json")
	data, err := readAppFile(dir, file)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, view, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	if blankAppText(view.Title) {
		return fmt.Errorf("%s: title must be nonblank", file)
	}
	if view.Actions == nil {
		return fmt.Errorf("%s: actions must be an array", file)
	}
	seen := make(map[string]bool)
	for i, action := range view.Actions {
		if blankAppText(action.Label) {
			return fmt.Errorf("%s: actions[%d].label must be nonblank", file, i)
		}
		if !slices.Contains(app.Operations, action.Operation) {
			return fmt.Errorf("%s: actions[%d].operation %q is not declared in %s", file, i, action.Operation, appFile)
		}
		if seen[action.Operation] {
			return fmt.Errorf("%s: duplicate action operation %q", file, action.Operation)
		}
		seen[action.Operation] = true
	}
	return nil
}

func readAppFile(dir *os.Root, name string) ([]byte, error) {
	info, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file, not a symlink or directory", name)
	}
	file, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, fmt.Errorf("%s changed while opening", name)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxAppBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxAppBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", name, maxAppBytes)
	}
	return data, nil
}

// Parse once. Validate the source types before YAML can coerce a scalar
// into a string, then decode fields directly from the checked nodes.
func decodeAppYAML(data []byte, maxDepth int, fields map[string]any) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil {
		return err
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return errors.New("expected one YAML mapping")
	}
	if err := checkAppTypes(doc.Content[0], maxDepth); err != nil {
		return err
	}
	if defect := wire.Check(&doc); defect.Kind != wire.NoDefect {
		return fmt.Errorf("%s: invalid or duplicate key %q", defect.Path, defect.Detail)
	}
	if err := decoder.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return errors.New("expected exactly one YAML document")
	}
	return decodeAppFields(doc.Content[0], fields)
}

func decodeAppFields(node *yaml.Node, fields map[string]any) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: expected a mapping", node.Line)
	}
	result := wire.ReadMapping(node, func(key string, value *yaml.Node) (bool, error) {
		dest, ok := fields[key]
		if !ok {
			return false, nil
		}
		return true, value.Decode(dest)
	})
	if result.HasUnknown {
		return fmt.Errorf("line %d: unknown field %q", node.Line, result.Unknown)
	}
	return result.Err
}

func checkAppTypes(node *yaml.Node, remaining int) error {
	// Bound the walk before wire.Check builds paths for nested mappings.
	if remaining < 0 {
		return fmt.Errorf("line %d: unexpected nesting in app declaration", node.Line)
	}
	switch {
	case node.Kind == yaml.AliasNode:
		return fmt.Errorf("line %d: YAML aliases are not allowed", node.Line)
	case node.Kind == yaml.ScalarNode && node.Tag == "!!str":
		return nil
	case node.Kind == yaml.MappingNode && node.Tag == "!!map",
		node.Kind == yaml.SequenceNode && node.Tag == "!!seq":
		for _, child := range node.Content {
			if err := checkAppTypes(child, remaining-1); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("line %d: expected strings, lists or mappings, got %q", node.Line, node.Tag)
	}
}
