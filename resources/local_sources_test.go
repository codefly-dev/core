package resources

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/codefly-dev/core/localsource"
)

func TestSelectedModuleOverridesCachedArtifact(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "module")
	if err := os.Mkdir(sub, 0755); err != nil {
		t.Fatal(err)
	}
	sel := &localsource.Selection{Branch: "feature", Checkouts: []localsource.Checkout{{Repository: "example/module", Path: dir}}}
	ctx := localsource.WithSelection(t.Context(), sel)
	w := &Workspace{}
	cached := t.TempDir()
	ref := &ModuleReference{Name: "demo", Source: "example/module", Module: "module", PathOverride: &cached}
	got, err := w.ResolveModule(ctx, ref)
	if err != nil || got.Dir != sub || got.Kind != ResolutionWorktree {
		t.Fatalf("resolution %v, error %v", got, err)
	}
	ref.Source = "example/absent"
	if _, err = w.ResolveModule(ctx, ref); err == nil {
		t.Fatal("missing checkout used cache")
	}
	ref.Source = "example/module"
	if err = os.Symlink(cached, filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	ref.Module = "escape"
	if _, err = w.ResolveModule(ctx, ref); err == nil {
		t.Fatal("symlink escaped checkout")
	}

	ref.Source = ""
	if _, err = w.ResolveModule(ctx, ref); err == nil {
		t.Fatal("explicit external cache used in local mode")
	}
	ref.PathOverride = &sub
	if _, err = w.ResolveModule(ctx, ref); err != nil {
		t.Fatal(err)
	}
}
