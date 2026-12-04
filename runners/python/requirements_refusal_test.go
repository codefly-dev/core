package python

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/codefly-dev/core/languages/pythondeps"
)

// Both production test paths refuse a pip requirements file before running
// anything: the default pytest adapter and an explicit or derived formula.
// The refusal names the file and the uv commands that replace it.
func TestTestRunsRefuseRequirementFiles(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "pyproject.toml", "[project]\nname = \"demo\"\nversion = \"0.1.0\"\n")
	writeFile(t, dir, "requirements-dev.txt", "pytest\n")
	writeFile(t, dir, "test_demo.py", "def test_demo():\n    assert True\n")

	_, defaultErr := RunPythonTestsStructured(context.Background(), dir, nil)
	_, formulaErr := RunFormulaStructured(context.Background(), dir, SpecFromFormula([]string{"pytest"}, OutputJUnitXML, nil, nil, nil))
	for name, err := range map[string]error{"default adapter": defaultErr, "formula": formulaErr} {
		if !errors.Is(err, pythondeps.ErrRequirementFiles) {
			t.Fatalf("%s: err = %v, want ErrRequirementFiles", name, err)
		}
		if !strings.Contains(err.Error(), "requirements-dev.txt") || !strings.Contains(err.Error(), "uv add") {
			t.Fatalf("%s: refusal %q must name the file and the uv remedy", name, err)
		}
	}
}
