package localsource

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func testGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func testCheckout(t *testing.T, root, name, origin string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	testGit(t, root, "init", "-q", "-b", "feature/local", name)
	testGit(t, dir, "remote", "add", "origin", origin)
	testGit(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "base")
	return dir
}

func TestDiscoveryRequiresAtLeastOneCheckoutWithOrigin(t *testing.T) {
	root := t.TempDir()
	testGit(t, root, "init", "-q", "-b", "feature/local", "lib")
	_, err := Discover(t.Context(), root, "feature/local")
	require.ErrorContains(t, err, "no Git checkouts")
}

func TestDiscoveryIgnoresCheckoutWithoutRemotes(t *testing.T) {
	root := t.TempDir()
	testGit(t, root, "init", "-q", "-b", "other", "lib")
	app := testCheckout(t, root, "app", "https://github.com/example/app.git")
	// Even a matching name and module declaration cannot supply a missing checkout.
	require.NoError(t, os.WriteFile(filepath.Join(root, "lib", "go.mod"), []byte("module github.com/example/lib\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(app, "go.mod"), []byte("module github.com/example/app\ngo 1.24.0\nrequire github.com/example/lib v1.0.0\n"), 0600))
	s, err := Discover(t.Context(), root, "feature/local")
	require.NoError(t, err)
	require.Len(t, s.Checkouts, 1)
	require.Equal(t, "example/app", s.Checkouts[0].Repository)
	_, err = s.Find("example/lib")
	require.ErrorContains(t, err, "required local source example/lib is missing")
	_, err = s.GoWorkspace(t.Context(), app)
	require.ErrorContains(t, err, "requires first-party Go module github.com/example/lib")

	lib := testCheckout(t, root, "renamed", "https://github.com/example/lib.git")
	require.NoError(t, os.WriteFile(filepath.Join(lib, "go.mod"), []byte("module github.com/example/lib\n"), 0600))
	s, err = Discover(t.Context(), root, "feature/local")
	require.NoError(t, err)
	selected, err := s.Find("example/lib")
	require.NoError(t, err)
	path, err := s.GoWorkspace(t.Context(), app)
	require.NoError(t, err)
	work, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(work), selected.Path)
}

func TestDiscoveryRejectsInvalidRemotesAndGitFailures(t *testing.T) {
	t.Run("broken Git directory", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("GIT_CEILING_DIRECTORIES", root)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "broken", ".git"), 0700))
		_, err := Discover(t.Context(), root, "feature/local")
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
	})

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"other remote only", []string{"remote", "add", "upstream", "https://github.com/example/lib.git"}, "read config"},
		{"origin without URL", []string{"config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"}, "read config"},
		{"empty origin", []string{"config", "remote.origin.url", ""}, "requires a GitHub repository origin"},
		{"malformed origin", []string{"config", "remote.origin.url", "invalid"}, "requires a GitHub repository origin"},
		{"unborn HEAD", []string{"remote", "add", "origin", "https://github.com/example/lib.git"}, "read rev-parse"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			testGit(t, root, "init", "-q", "-b", "feature/local", "lib")
			testGit(t, filepath.Join(root, "lib"), tc.args...)
			_, err := Discover(t.Context(), root, "feature/local")
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestSelectionUsesIdentityAndReportsLocalEdits(t *testing.T) {
	root := t.TempDir()
	testCheckout(t, root, ".previous-run", "git@github.com:Example/Producer.git")
	dir := testCheckout(t, root, "arbitrary-name", "git@github.com:Example/Producer.git")
	if err := os.WriteFile(filepath.Join(dir, "change.txt"), []byte("not published"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(RootEnv, root)
	t.Setenv(BranchEnv, "feature/local")
	s, err := FromEnv(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Find("example/PRODUCER")
	if err != nil || !r.Dirty || len(r.Commit) != 40 || filepath.Base(r.Path) != "arbitrary-name" {
		t.Fatalf("checkout=%+v err=%v", r, err)
	}
	_, err = s.Find("example/absent")
	if err == nil || !strings.Contains(err.Error(), "example/absent") {
		t.Fatal(err)
	}
	ctx := WithSelection(context.Background(), s)
	t.Setenv(RootEnv, "")
	t.Setenv(BranchEnv, "")
	if cached, err := FromEnv(ctx); err != nil || cached != s {
		t.Fatal("lost selected inventory")
	}
	if disabled, err := FromEnv(t.Context()); err != nil || disabled != nil {
		t.Fatal("default changed")
	}
}

func TestSelectionRejectsAmbiguousOrWrongBranch(t *testing.T) {
	root := t.TempDir()
	testCheckout(t, root, "first", "https://github.com/example/producer.git")
	_, err := Discover(t.Context(), root, "main")
	if err == nil || !strings.Contains(err.Error(), "example/producer is on feature/local") {
		t.Fatal(err)
	}
	testCheckout(t, root, "second", "ssh://git@github.com/example/producer.git")
	_, err = Discover(t.Context(), root, "feature/local")
	if err == nil || !strings.Contains(err.Error(), "ambiguous local source example/producer") {
		t.Fatal(err)
	}
}
