package pythondeps

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func write(t *testing.T, root, rel string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("flask\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestIsRequirementFile(t *testing.T) {
	for rel, want := range map[string]bool{
		"requirements.txt":       true,
		"requirements.in":        true,
		"requirements-dev.txt":   true,
		"dev-requirements.txt":   true,
		"constraints.txt":        true,
		"requirements/tests.txt": true,
		"requirements/base.in":   true,
		"docs/requirements.txt":  true,
		"pyproject.toml":         false,
		"uv.lock":                false,
		"notes.txt":              false,
		"constraints.in":         false,
		"src/requirements.py":    false,
		"requirements/README.md": false,
	} {
		if got := IsRequirementFile(rel); got != want {
			t.Errorf("IsRequirementFile(%q) = %v, want %v", rel, got, want)
		}
	}
}

func TestRefuseNamesEveryRequirementFileAndTheUvRemedy(t *testing.T) {
	root := t.TempDir()
	write(t, root, "pyproject.toml")
	write(t, root, "requirements.txt")
	write(t, root, "requirements/tests.txt")
	write(t, root, ".venv/lib/requirements.txt")
	write(t, root, "node_modules/x/requirements.txt")

	files, err := RequirementFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"requirements.txt", "requirements/tests.txt"}; !reflect.DeepEqual(files, want) {
		t.Fatalf("RequirementFiles = %v, want %v", files, want)
	}
	err = Refuse(root)
	if !errors.Is(err, ErrRequirementFiles) {
		t.Fatalf("Refuse = %v, want ErrRequirementFiles", err)
	}
	for _, part := range []string{"requirements.txt", "requirements/tests.txt", "uv add -r"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("refusal %q does not name %q", err, part)
		}
	}
}

func TestRefuseAcceptsAUvProject(t *testing.T) {
	root := t.TempDir()
	write(t, root, "pyproject.toml")
	write(t, root, "uv.lock")
	if err := Refuse(root); err != nil {
		t.Fatalf("Refuse = %v, want nil", err)
	}
	if err := Refuse(filepath.Join(root, "missing")); err != nil {
		t.Fatalf("Refuse(missing root) = %v, want nil", err)
	}
}
