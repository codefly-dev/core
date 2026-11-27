package manager

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codefly-dev/core/localsource"
	"github.com/codefly-dev/core/resources"
)

func TestLocalAgentBuildRejectsChangedDependencyAndReleaseCache(t *testing.T) {
	root := t.TempDir()
	for _, repo := range []string{"service-go", "core", "unrelated"} {
		dir := filepath.Join(root, repo)
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"init", "-qb", "test"}, {"remote", "add", "origin", "https://github.com/codefly-dev/" + repo}, {"-c", "user.name=test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "base"}} {
			cmd := exec.CommandContext(t.Context(), "git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatal(err, string(out))
			}
		}
	}
	for _, repo := range []string{"service-go", "core", "unrelated"} {
		content := "module github.com/codefly-dev/" + repo + "\n\ngo 1.25\n"
		if repo == "service-go" {
			content += "require github.com/codefly-dev/core v0.0.1\n"
		}
		if err := os.WriteFile(filepath.Join(root, repo, "go.mod"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	sel, err := localsource.Discover(t.Context(), root, "test")
	if err != nil {
		t.Fatal(err)
	}
	ctx := localsource.WithSelection(context.Background(), sel)
	agent := &resources.Agent{Publisher: "codefly.dev", Kind: resources.ServiceAgent, Name: "go", Version: "0.1.0"}
	dir := filepath.Join(root, "service-go")
	manifest := []byte("publisher: codefly.dev\nkind: codefly:service\nname: go\nversion: 0.2.0\n")
	if err = os.WriteFile(filepath.Join(dir, "agent.codefly.yaml"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	if src, err := ResolveLatest(ctx, agent); err != nil || src != "local" || agent.Version != "0.2.0" {
		t.Fatalf("resolve=%s version=%s error=%v", src, agent.Version, err)
	}
	base := t.TempDir()
	path, err := agent.PathUnderBase(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defaultPath, err := agent.PathUnderBase(context.Background(), base)
	if err != nil || path == defaultPath {
		t.Fatalf("local cache not isolated: %s / %s", path, defaultPath)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("test executable"), 0700); err != nil {
		t.Fatal(err)
	}
	digest, _, err := executableIdentity(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err = verifyLocalBuild(ctx, sel, agent, path, digest); err == nil {
		t.Fatal("accepted missing receipt")
	}
	dependency := filepath.Join(root, "core", "dirty.go")
	if err = os.WriteFile(dependency, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	inputs, err := LocalBuildInputs(ctx, agent, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = RecordLocalBuild(ctx, agent, dir, path, path, inputs); err != nil {
		t.Fatal(err)
	}
	if err = verifyLocalBuild(ctx, sel, agent, path, digest); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "unrelated", "application.go"), []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = verifyLocalBuild(ctx, sel, agent, path, digest); err != nil {
		t.Fatal("unrelated application edit invalidated build", err)
	}
	if err = os.WriteFile(dependency, []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = verifyLocalBuild(ctx, sel, agent, path, digest); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("changed dirty dependency accepted: %v", err)
	}
	if err = RecordLocalBuild(ctx, agent, dir, path, path, inputs); err == nil {
		t.Fatal("stamped a changed build")
	}
}
