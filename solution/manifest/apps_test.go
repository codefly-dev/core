package manifest_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codefly-dev/core/solution/manifest"
	"github.com/stretchr/testify/require"
)

const (
	indexFile  = "solution.apps.codefly.yaml"
	readerFile = "apps/reader/app.codefly.yaml"
	viewFile   = "apps/reader/ui/view.json"
)

func appFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.CopyFS(root, os.DirFS("testdata/apps")))
	return root
}

func changeAppFile(t *testing.T, root, file, old, replacement string) {
	t.Helper()
	path := filepath.Join(root, file)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), old)
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(data), old, replacement, 1)), 0600))
}

func refuseApps(t *testing.T, root string, details ...string) {
	t.Helper()
	apps, err := manifest.LoadApps(root)
	require.Nil(t, apps)
	require.Error(t, err)
	for _, detail := range details {
		require.ErrorContains(t, err, detail)
	}
}

func TestLoadApps(t *testing.T) {
	root := appFixture(t)
	apps, err := manifest.LoadApps(root)
	require.NoError(t, err)
	data, err := json.Marshal(apps)
	require.NoError(t, err)
	require.JSONEq(t, `{"solution":"sample","apps":[
		{"name":"editor","solution":"sample","kind":"app","ui":"./ui","operations":["item.update","item.read"]},
		{"name":"reader","solution":"sample","kind":"app","ui":"./ui","operations":["item.read"]}
	]}`, string(data))
}

func TestLoadAppsOptional(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "solution.codefly.yaml"), []byte("unrelated"), 0600))
	for _, dir := range []string{".", "apps/other"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0700))
		apps, err := manifest.LoadApps(root)
		require.NoError(t, err)
		require.Nil(t, apps)
	}
	refuseApps(t, filepath.Join(root, "absent"))
}

func TestLoadAppsDiscovery(t *testing.T) {
	for _, tt := range []struct{ remove, want string }{
		{indexFile, "not declared"},
		{readerFile, "missing"},
		{"apps", "missing"},
		{"apps/reader/ui", "ui"},
		{viewFile, "view.json"},
	} {
		t.Run(tt.remove, func(t *testing.T) {
			root := appFixture(t)
			require.NoError(t, os.RemoveAll(filepath.Join(root, tt.remove)))
			refuseApps(t, root, tt.want)
		})
	}
	t.Run("unlisted copy", func(t *testing.T) {
		root := appFixture(t)
		require.NoError(t, os.CopyFS(filepath.Join(root, "apps/copy"), os.DirFS(filepath.Join(root, "apps/reader"))))
		refuseApps(t, root, "copy", "not declared")
	})
	t.Run("misplaced", func(t *testing.T) {
		root := appFixture(t)
		require.NoError(t, os.Rename(filepath.Join(root, readerFile), filepath.Join(root, "apps/app.codefly.yaml")))
		refuseApps(t, root, "apps/<name>")
	})
}

func TestLoadAppsStrictYAML(t *testing.T) {
	for _, tt := range []struct{ name, file, old, replacement, want string }{
		{"wrong schema", indexFile, "v1", "v2", "schema"},
		{"index field", indexFile, "apps:", "grants: []\napps:", "grants"},
		{"duplicate app", indexFile, "apps:", "apps:\n  reader: [item.update]", "duplicate"},
		{"wrong apps type", indexFile, "apps:\n  reader: [item.read, item.list]\n  editor: [item.read, item.update]", "apps: []", "!!seq"},
		{"deep nesting", indexFile, "item.list", "[item.list]", "nesting"},
		{"invalid slug", indexFile, "reader", "Read_er", "slug"},
		{"oversize slug", indexFile, "sample", strings.Repeat("a", 64), "slug"},
		{"solution boolean", indexFile, "sample", "true", "line"},
		{"app boolean", indexFile, "reader", "true", "line"},
		{"unrequested wildcard", indexFile, "item.list", "item.*", "item.*"},
		{"duplicate approval", indexFile, "item.list", "item.read", "duplicate"},
		{"empty approval", indexFile, "[item.read, item.list]", "[]", "operations"},
		{"null approval", indexFile, "item.list", "null", "line"},
		{"oversize approval", indexFile, "item.list", strings.Repeat("item.get, ", 256), "256"},
		{"wrong kind", readerFile, "kind: app", "kind: service", "kind"},
		{"duplicate name across apps", readerFile, "reader", "editor", "reader"},
		{"wrong solution", readerFile, "sample", "other", "sample"},
		{"unknown field", readerFile, "kind:", "store: db\nkind:", "store"},
		{"credentials", readerFile, "kind:", "credentials: {}\nkind:", "credentials"},
		{"duplicate key", readerFile, "kind:", "kind: app\nkind:", "duplicate"},
		{"merge", readerFile, "kind: app", "<<: {kind: app}", "line"},
		{"alias", readerFile, "kind: app", "kind: &app app\n*app : foo", "line"},
		{"malformed", readerFile, "[item.read]", "[", "yaml"},
		{"missing operations", readerFile, "operations: [item.read]", "", "operations"},
		{"missing ui", readerFile, "ui: ./ui", "", "ui"},
		{"operation scalar", readerFile, "[item.read]", "item.read", "item.read"},
		{"duplicate operation", readerFile, "item.read", "item.read, item.read", "duplicate"},
		{"not approved for reader", readerFile, "item.read", "item.update", "not approved"},
		{"single segment", readerFile, "item.read", "read", "two"},
		{"empty segment", readerFile, "item.read", "item..read", "segment"},
		{"invalid segment", readerFile, "item.read", "item.read--all", "segment"},
		{"oversize segment", readerFile, "item.read", "item." + strings.Repeat("a", 64), "segment"},
		{"index document", indexFile, "[item.read, item.update]", "[item.read, item.update]\n---", "one YAML"},
		{"app document", readerFile, "./ui", "./ui\n---\n{}", "one YAML"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := appFixture(t)
			changeAppFile(t, root, tt.file, tt.old, tt.replacement)
			refuseApps(t, root, filepath.Base(tt.file), tt.want)
		})
	}
}

func TestLoadAppsView(t *testing.T) {
	for _, tt := range []struct{ name, old, replacement, want string }{
		{"blank title", "Items", "  ", "title"},
		{"byte order mark title", "Items", "\\ufeff", "title"},
		{"next line label", "Read", "\\u0085", "label"},
		{"mixed whitespace label", "Read", " \\ufeff\\u0085 ", "label"},
		{"blank label", "Read", `\t`, "label"},
		{"wrong case", "title", "Title", "Title"},
		{"undeclared but approved", "item.read", "item.list", "item.list"},
		{"duplicate operation", "]", `,{"label":"Again","operation":"item.read"}]`, "duplicate"},
		{"duplicate title", `"title"`, `"title":"first","title"`, "duplicate"},
		{"duplicate action key", `"label"`, `"label":"Other","label"`, "duplicate"},
		{"unknown action field", `"label"`, `"href":"/","label"`, "href"},
		{"wrong type", `"Read"`, "10", "label"},
		{"null actions", `[{"label":"Read","operation":"item.read"}]`, "null", "actions"},
		{"extra document", "]}", "]} {}", "json"},
		{"malformed", "]}", "", "json"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := appFixture(t)
			changeAppFile(t, root, viewFile, tt.old, tt.replacement)
			refuseApps(t, root, "view.json", tt.want)
		})
	}
}

func TestLoadAppsPaths(t *testing.T) {
	t.Run("nested ui", func(t *testing.T) {
		root := appFixture(t)
		changeAppFile(t, root, readerFile, "./ui", "./ui/panel")
		panel := filepath.Join(root, "apps/reader/ui/panel")
		require.NoError(t, os.Mkdir(panel, 0700))
		require.NoError(t, os.Rename(filepath.Join(root, viewFile), filepath.Join(panel, "view.json")))
		apps, err := manifest.LoadApps(root)
		require.NoError(t, err)
		require.Equal(t, "./ui/panel", apps.Apps[1].UI)
	})
	t.Run("view symlink within app", func(t *testing.T) {
		root := appFixture(t)
		path := filepath.Join(root, viewFile)
		require.NoError(t, os.Rename(path, path+".original"))
		require.NoError(t, os.Symlink("view.json.original", path))
		refuseApps(t, root, "view.json", "symlink")
	})
	for _, ui := range []string{".", "./", "../editor/ui", "./../editor/ui", "/ui", `..\ui`, "ui/../ui", "app.codefly.yaml"} {
		t.Run(ui, func(t *testing.T) {
			root := appFixture(t)
			changeAppFile(t, root, readerFile, "./ui", ui)
			refuseApps(t, root, "ui")
		})
	}
	for _, path := range []string{indexFile, "apps", "apps/reader", readerFile, "apps/reader/ui", viewFile} {
		t.Run("symlink/"+path, func(t *testing.T) {
			root := appFixture(t)
			source := filepath.Join(root, path)
			target := filepath.Join(t.TempDir(), "outside")
			require.NoError(t, os.Rename(source, target))
			require.NoError(t, os.Symlink(target, source))
			refuseApps(t, root, "symlink")
		})
	}
	for _, path := range []string{indexFile, readerFile, viewFile} {
		t.Run("size/"+path, func(t *testing.T) {
			root := appFixture(t)
			require.NoError(t, os.Truncate(filepath.Join(root, path), (256<<10)+1))
			refuseApps(t, root, "exceeds")
		})
	}
}

func TestLoadAppsLimits(t *testing.T) {
	root := appFixture(t)
	ops := make([]string, 256)
	for i := range ops {
		ops[i] = fmt.Sprintf("item.line-%d.read", i)
	}
	ops[0] = strings.Repeat("a", 63) + ".read"
	changeAppFile(t, root, indexFile, "item.read, item.list", strings.Join(ops, ", "))
	changeAppFile(t, root, readerFile, "item.read", ops[0])
	changeAppFile(t, root, viewFile, "item.read", ops[0])
	_, err := manifest.LoadApps(root)
	require.NoError(t, err)
}
