package code

import (
	"slices"
	"testing"
)

// A file is source by its language, never by its directory: data, text,
// documents, fixtures and binaries hold no code a rule could match in,
// whatever their extension, while code is source wherever it sits.
func TestSourceLanguagesNamesOnlyCode(t *testing.T) {
	for name, want := range map[string][]string{
		"main.go": {"go"}, "docs/main.go": {"go"}, "testdata/fixture.go": {"go"},
		"app.py": {"python"}, "notebook.ipynb": {"python"},
		"web/app.tsx": {"typescript"}, "app.config.js": {"javascript"}, "page.mdx": {"javascript", "typescript"},
		"lib.rs": {"rust"}, "Main.java": {"java"}, "main.rb": {"ruby"}, "docs/main.rb": {"ruby"}, "config/main.rb": {"ruby"},
		"schema.sql": {"sql"}, "MIGRATION.SQL": {"sql"}, "run.sh": {"shell"}, ".envrc": {"shell"},
		"Makefile": {"make"}, "Dockerfile": {"dockerfile"}, "Dockerfile.dev": {"dockerfile"}, "Gemfile": {"ruby"},
	} {
		got, known := SourceLanguages(name)
		if !known || !slices.Equal(got, want) {
			t.Errorf("%s: languages %v (known %v), want %v", name, got, known, want)
		}
	}
	// What module-document-store and module-platform-host carry beside their
	// code, and the other common data, fixture, document and binary formats.
	for _, name := range []string{
		"testdata/input.txt", "golden/report.golden", "fixtures/table.xlsx", "fixtures/events.jsonl", "fixtures/letter.docx",
		"src/pkg/__init__.pyi", "src/pkg/py.typed", ".env.example", ".env", "config/local.secret.env",
		"README.md", "docs/guide.rst", "api.proto", "service.codefly.yaml", "settings.jsonc", "pyproject.toml",
		"go.mod", "go.sum", "uv.lock", "requirements.txt", "data.csv", "data.tsv", "data.parquet", "data.avro",
		"page.html", "style.css", "style.xsl", "feed.xml", "logo.png", "logo.svg", "report.pdf", "deck.pptx",
		"archive.tar.gz", "dump.sqlite", "model.onnx", "weights.bin", "cert.pem", "unknown.dat", "snapshot.snap",
		".gitignore", ".dockerignore", "LICENSE", "NOTICE", "CODEOWNERS", "VERSION", "Procfile",
	} {
		if got, known := SourceLanguages(name); !known || got != nil {
			t.Errorf("%s holds no code, got languages %v (known %v)", name, got, known)
		}
	}
	// A name with no extension that is no known file says nothing: only its
	// first line can.
	for _, name := range []string{"start", "bin/deploy", "testdata/golden/case1"} {
		if got, known := SourceLanguages(name); known || got != nil {
			t.Errorf("%s: languages %v (known %v), want unknown", name, got, known)
		}
	}
}

func TestScriptLanguageReadsTheInterpreterLine(t *testing.T) {
	for head, want := range map[string]string{
		"#!/usr/bin/env python3\nprint(1)\n": "python",
		"#!/usr/bin/python3.12\n":            "python",
		"#!/bin/bash -e\n":                   "shell",
		"#!/usr/bin/env -S node --flag\n":    "javascript",
		"#!/usr/bin/env ruby\n":              "ruby",
		"#!/usr/local/bin/rhino\n":           "rhino",
	} {
		if got, ok := ScriptLanguage([]byte(head)); !ok || got != want {
			t.Errorf("%q: %q (%v), want %q", head, got, ok, want)
		}
	}
	for _, head := range []string{"", "plain text\n", "# comment\n", "#!\n", "#!/usr/bin/env\n", "\x00\x01binary"} {
		if got, ok := ScriptLanguage([]byte(head)); ok {
			t.Errorf("%q is no script, got %q", head, got)
		}
	}
}
