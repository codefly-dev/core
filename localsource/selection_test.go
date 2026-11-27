package localsource

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testCheckout(t *testing.T, root, name, origin string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "feature/local"}, {"remote", "add", "origin", origin}, {"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "base"}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	return dir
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
