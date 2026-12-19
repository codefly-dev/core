package manifest_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codefly-dev/core/solution/manifest"
	"github.com/stretchr/testify/require"
)

const bindingsFile = "solution.app-bindings.codefly.yaml"

func removeReadBinding(t *testing.T, root string) {
	t.Helper()
	changeAppFile(t, root, bindingsFile, `  item.read:
    audience: inventory
    binding: items
    procedure: /example.v1.InventoryService/GetItem
    input: organization
    scopes: [thing.item:read]
`, "")
}

func TestLoadAppRuntime(t *testing.T) {
	root := appFixture(t)
	app, err := manifest.LoadAppRuntime(root, "sample", "editor")
	require.NoError(t, err)
	data, err := json.Marshal(app)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"solution":"sample","name":"editor","title":"Edit items",
		"actions":[
			{"label":"Read","operation":"item.read","call":{
				"audience":"inventory","binding":"items","procedure":"/example.v1.InventoryService/GetItem",
				"input":"organization","scopes":["thing.item:read"]}},
			{"label":"Update","operation":"item.update"}
		]
	}`, string(data))

	// Only the reader has a callable action. The editor needs no mapping.
	changeAppFile(t, root, readerFile, "item.read", "item.list")
	changeAppFile(t, root, viewFile, "item.read", "item.list")
	removeReadBinding(t, root)
	changeAppFile(t, root, bindingsFile, "thing.item:list", "thing.item:list, thing.category:read")
	app, err = manifest.LoadAppRuntime(root, "sample", "reader")
	require.NoError(t, err)
	require.Len(t, app.Actions, 1)
	require.Equal(t, &manifest.AppCall{
		Audience: "inventory", Binding: "items", Procedure: "/example.v1.InventoryService/ListItems",
		Input: "empty", Scopes: []string{"thing.item:list", "thing.category:read"},
	}, app.Actions[0].Call)
	refuseRuntime(t, root, "sample", "editor", "no callable")
}

func refuseRuntime(t *testing.T, root, solution, name, detail string) {
	t.Helper()
	app, err := manifest.LoadAppRuntime(root, solution, name)
	require.Nil(t, app)
	require.ErrorContains(t, err, detail)
}

func TestLoadAppRuntimeSelection(t *testing.T) {
	root := appFixture(t)
	refuseRuntime(t, t.TempDir(), "sample", "reader", indexFile)
	refuseRuntime(t, root, "other", "reader", indexFile)
	refuseRuntime(t, root, "sample", "missing", indexFile)
	refuseRuntime(t, root, "sample", "../reader", "slug")
	refuseRuntime(t, root, "", "reader", "slug")
	changeAppFile(t, root, viewFile, `"label"`, `"call":{},"label"`)
	refuseRuntime(t, root, "sample", "reader", "call")
	refuseRuntime(t, root, "sample", "editor", "call")
}

func TestLoadAppRuntimeRequiresVisibleCall(t *testing.T) {
	root := appFixture(t)
	// A mapping approved by the index but absent from the view cannot help.
	changeAppFile(t, root, readerFile, "item.read", "item.read, item.list")
	removeReadBinding(t, root)
	refuseRuntime(t, root, "sample", "reader", "no callable")
	changeAppFile(t, root, viewFile, `{"label":"Read","operation":"item.read"}`, "")
	refuseRuntime(t, root, "sample", "reader", "no callable")
}

func TestLoadAppRuntimeStrictBindings(t *testing.T) {
	for _, tt := range []struct{ name, old, replacement, want string }{
		{"schema", "v1", "v2", "schema"},
		{"solution", "sample", "other", "solution"},
		{"unknown field", "bindings:", "fallback: item.list\nbindings:", "fallback"},
		{"unapproved", "item.list:", "item.delete:", "not approved"},
		{"duplicate operation", "item.list:", "item.read:", "duplicate"},
		{"duplicate field", "input: empty", "input: empty\n    input: organization", "duplicate"},
		{"extra document", "sample", "sample\n---", "one YAML"},
		{"null", "organization", "null", "line"},
		{"alias", "audience: inventory", "audience: &slug inventory\n    extra: *slug", "aliases"},
		{"merge", "audience: inventory", "<<: {audience: inventory}", "line"},
		{"nested", "thing.item:read", "[thing.item:read]", "nesting"},
		{"scalar", "item.read:", "item.read: invalid\n  item.update:", "mapping"},
		{"argument", "input: empty", "input: empty\n    args: {}", "args"},
		{"audience", "inventory", "other.module", "audience"},
		{"binding", "binding: items", "binding: " + strings.Repeat("a", 64), "binding"},
		{"absent input", "input: organization", "", "input"},
		{"untrusted input", "organization", "browser", "input"},
		{"write on unused operation", "ListItems", "DeleteItems", "procedure"},
		{"wrong prefix", "GetItem", "Getter", "procedure"},
		{"malformed package", "example.v1", "example..v1", "procedure"},
		{"no package", "example.v1.", "", "procedure"},
		{"procedure path", "GetItem", "GetItem/Update", "procedure"},
		{"procedure query", "GetItem", "GetItem?write", "procedure"},
		{"absent scopes", "scopes: [thing.item:read]", "", "scopes"},
		{"empty scopes", "[thing.item:read]", "[]", "scopes"},
		{"unbounded kind", "thing.item:read", `"*:read"`, "scope"},
		{"empty segment", "thing.item:read", "thing..item:read", "scope"},
		{"action missing", "thing.item:read", "thing.item", "scope"},
		{"write", "thing.item:read", "thing.item:read, thing.item:write", "scope"},
		{"suffix", "thing.item:read", "thing.item:read:write", "scope"},
		{"duplicate scope", "thing.item:read", "thing.item:read, thing.item:read", "duplicate"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := appFixture(t)
			changeAppFile(t, root, bindingsFile, tt.old, tt.replacement)
			refuseRuntime(t, root, "sample", "reader", tt.want)
		})
	}
}

func TestLoadAppRuntimeBindingsFile(t *testing.T) {
	root := appFixture(t)
	path := filepath.Join(root, bindingsFile)
	require.NoError(t, os.Rename(path, path+".original"))
	refuseRuntime(t, root, "sample", "reader", bindingsFile)
	_, err := manifest.LoadApps(root)
	require.NoError(t, err)
	require.NoError(t, os.Symlink(bindingsFile+".original", path))
	refuseRuntime(t, root, "sample", "reader", "symlink")
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.WriteFile(path, []byte("schema: codefly/solution-app-bindings/v1\nsolution: sample\nbindings: {}\n"), 0600))
	refuseRuntime(t, root, "sample", "reader", "non-empty")
	require.NoError(t, os.Truncate(path, (256<<10)+1))
	refuseRuntime(t, root, "sample", "reader", "exceeds")
	_, err = manifest.LoadApps(root)
	require.NoError(t, err)
}
