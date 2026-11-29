package localsource

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGoWorkspaceSelectsUnpublishedTransitiveModules(t *testing.T) {
	root := t.TempDir()
	app := testCheckout(t, root, "app", "https://github.com/example/app.git")
	lib := testCheckout(t, root, "renamed", "https://github.com/example/lib.git")
	dep := testCheckout(t, root, "dep", "https://github.com/example/dep.git")
	write := func(dir, name, data string) {
		t.Helper()
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
	}
	write(app, "go.work", "go 1.24.0\nuse ./tool\n")
	write(app, "tool/go.mod", "module demo\ngo 1.24.0\nrequire github.com/example/lib/nested v1.2.3\n")
	write(app, "tool/main.go", "package main\nimport (\"fmt\"; lib \"github.com/example/lib/nested\")\nfunc main(){fmt.Print(lib.Value())}\n")
	write(lib, "nested/go.mod", "module github.com/example/lib/nested\ngo 1.24.0\nrequire github.com/example/dep v1.2.3\n")
	write(lib, "nested/lib.go", "package lib\nimport \"github.com/example/dep\"\nfunc Value() string{return dep.Value}\n")
	write(dep, "go.mod", "module github.com/example/dep\ngo 1.24.0\n")
	write(dep, "value.go", "package dep\nconst Value=\"working tree\"\n")

	s, err := Discover(t.Context(), root, "feature/local")
	require.NoError(t, err)
	path, err := s.GoWorkspace(t.Context(), app)
	require.NoError(t, err)
	testRun := func() string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", "run", "./tool")
		cmd.Dir = app
		cmd.Env = append(cmd.Environ(), "GOPROXY=off", "GOSUMDB=off", "GOWORK="+path)
		out, runErr := cmd.CombinedOutput()
		require.NoError(t, runErr, "%s", out)
		return string(out)
	}
	require.Equal(t, "working tree", testRun())
	write(dep, "value.go", "package dep\nconst Value=\"new local edit\"\n")
	require.Equal(t, "new local edit", testRun())
	work, err := os.ReadFile(filepath.Join(app, "go.work"))
	require.NoError(t, err)
	require.Equal(t, "go 1.24.0\nuse ./tool\n", string(work))

	write(dep, "go.mod", "module github.com/example/moved\ngo 1.24.0\n")
	_, err = s.GoWorkspace(t.Context(), app)
	require.ErrorContains(t, err, "requires first-party Go module github.com/example/dep")

	write(dep, "duplicate/go.mod", "module github.com/example/lib/nested\ngo 1.24.0\n")
	_, err = s.GoWorkspace(t.Context(), app)
	require.ErrorContains(t, err, "ambiguous local Go module github.com/example/lib/nested")
}

func TestGoWorkspaceFromMemberPreservesProjectWorkspace(t *testing.T) {
	root := t.TempDir()
	app := testCheckout(t, root, "app", "https://github.com/example/app.git")
	require.NoError(t, os.WriteFile(filepath.Join(app, "go.work"), []byte("go 1.24.0\nuse (\n ./tool\n ./support\n)\n"), 0600))
	for _, member := range []string{"tool", "support", "independent"} {
		dir := filepath.Join(app, member)
		require.NoError(t, os.Mkdir(dir, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example/"+member+"\ngo 1.24.0\n"), 0600))
	}
	s, err := Discover(t.Context(), root, "feature/local")
	require.NoError(t, err)
	path, err := s.GoWorkspace(t.Context(), filepath.Join(app, "tool"))
	require.NoError(t, err)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(content), filepath.Join(app, "support"))
	path, err = s.GoWorkspace(t.Context(), filepath.Join(app, "independent"))
	require.NoError(t, err)
	content, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(content), filepath.Join(app, "independent"))
	require.NotContains(t, string(content), filepath.Join(app, "support"))
}
