package code

import "testing"

func TestIsSemanticDataFileDoesNotExemptExecutablePaths(t *testing.T) {
	for _, name := range []string{"README.md", "docs/guide.rst", "api.PROTO", "service.codefly.yaml", "settings.jsonc", "pyproject.toml", "config/local.secret.env", ".env", "go.mod", "go.sum", "package.json", "Cargo.lock", "poetry.lock", "yarn.lock", "requirements.txt", "logo.png", ".gitignore", ".git", "LICENSE"} {
		if !IsSemanticDataFile(name) {
			t.Errorf("data file %q requires a source analyzer", name)
		}
	}
	for _, name := range []string{"main.rb", "docs/main.rb", "config/main.rb", "app.config.js", "app.config.ts", ".env.rb", ".envoy.rb", ".env.example", "requirements.txt.rb", "license.rb", "start", "Makefile", "run.sh", "page.mdx", "page.html", "style.xsl", "schema.sql", "types.pyi", "unknown.dat"} {
		if IsSemanticDataFile(name) {
			t.Errorf("uninspected source %q was exempted", name)
		}
	}
}
