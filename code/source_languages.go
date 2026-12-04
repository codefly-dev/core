package code

// ARCHITECTURE: which files are source, and in which language, is decided once
// here by name, so that the semantic index (which reads bytes) and the usage
// check (which reads only the index) draw the same line. A coverage gap is a
// file a rule could have matched in and the analyzer did not read; that needs
// a language, and only a programming language has one.

import (
	"bytes"
	"path"
	"strings"
)

// sourceExtensionLanguages maps the extension of a programming-language file
// to the languages its code is written in, named as a usage contract's detect
// clause names them. It lists languages, not data formats: a format absent
// from it (text, data, fixtures, documents, media, archives) holds no code a
// rule could match in, whatever its extension, so this list never has to
// grow for a new data format.
var sourceExtensionLanguages = map[string][]string{
	".go":  {"go"},
	".py":  {"python"},
	".pyw": {"python"},
	// A notebook is JSON whose cells are Python that runs.
	".ipynb": {"python"},
	".rs":    {"rust"},
	".ts":    {"typescript"}, ".tsx": {"typescript"}, ".mts": {"typescript"}, ".cts": {"typescript"},
	".js": {"javascript"}, ".jsx": {"javascript"}, ".mjs": {"javascript"}, ".cjs": {"javascript"},
	// Component and page formats embed script blocks in either language.
	".vue": {"javascript", "typescript"}, ".svelte": {"javascript", "typescript"},
	".astro": {"javascript", "typescript"}, ".mdx": {"javascript", "typescript"},
	".java": {"java"},
	".kt":   {"kotlin"}, ".kts": {"kotlin"},
	".cs": {"csharp"},
	".fs": {"fsharp"}, ".fsx": {"fsharp"},
	".vb": {"vb"},
	".rb": {"ruby"}, ".rake": {"ruby"}, ".gemspec": {"ruby"},
	".php":   {"php"},
	".swift": {"swift"},
	".c":     {"c"}, ".h": {"c"},
	".cc": {"cpp"}, ".cpp": {"cpp"}, ".cxx": {"cpp"}, ".hpp": {"cpp"}, ".hh": {"cpp"}, ".hxx": {"cpp"},
	".m": {"objective-c"}, ".mm": {"objective-c"},
	".scala": {"scala"}, ".sc": {"scala"},
	".groovy": {"groovy"}, ".gradle": {"groovy"},
	".clj": {"clojure"}, ".cljs": {"clojure"}, ".cljc": {"clojure"},
	".ex": {"elixir"}, ".exs": {"elixir"},
	".erl": {"erlang"}, ".hrl": {"erlang"},
	".hs": {"haskell"},
	".ml": {"ocaml"}, ".mli": {"ocaml"},
	".lua": {"lua"},
	".pl":  {"perl"}, ".pm": {"perl"},
	".r":    {"r"},
	".dart": {"dart"},
	".jl":   {"julia"},
	".zig":  {"zig"},
	".nim":  {"nim"},
	".sh":   {"shell"}, ".bash": {"shell"}, ".zsh": {"shell"}, ".ksh": {"shell"}, ".fish": {"shell"},
	".ps1": {"powershell"}, ".psm1": {"powershell"},
	".sql":        {"sql"},
	".dockerfile": {"dockerfile"},
	".mk":         {"make"},
	".bzl":        {"starlark"}, ".star": {"starlark"}, ".bazel": {"starlark"},
}

// sourceNameLanguages maps the exact (lower-case) names of source files that
// carry no extension.
var sourceNameLanguages = map[string][]string{
	"makefile": {"make"}, "gnumakefile": {"make"},
	"dockerfile": {"dockerfile"}, "containerfile": {"dockerfile"},
	"rakefile": {"ruby"}, "gemfile": {"ruby"}, "vagrantfile": {"ruby"}, "podfile": {"ruby"}, "fastfile": {"ruby"}, "brewfile": {"ruby"},
	"jenkinsfile": {"groovy"},
	"justfile":    {"just"},
	"build":       {"starlark"}, "workspace": {"starlark"},
	".envrc": {"shell"}, ".bashrc": {"shell"}, ".zshrc": {"shell"}, ".profile": {"shell"},
}

// sourceNamesWithoutCode are the extensionless names that are known to hold
// no code: without them, each would be a file only its bytes could classify.
var sourceNamesWithoutCode = map[string]bool{
	"license": true, "licence": true, "copying": true, "notice": true, "readme": true, "authors": true,
	"contributors": true, "codeowners": true, "owners": true, "changelog": true, "version": true, "procfile": true,
}

// SourceLanguages names the programming languages whose code a file holds,
// judged by its name alone: nil for a file whose name says it is data, text,
// a document, a fixture or a binary artifact, which a usage rule cannot match
// in.
//
// known is false when the name does not say: a file without an extension
// that is no well-known build or metadata file may be a script, which only
// its first line tells (see ScriptLanguage). A reader that cannot see that
// line must count such a file as possibly source in any language.
//
// A Python stub (.pyi) is not source: it declares types and never runs, so no
// call a rule forbids happens in it.
func SourceLanguages(name string) (languages []string, known bool) {
	base := strings.ToLower(path.Base(name))
	if languages, ok := sourceNameLanguages[base]; ok {
		return languages, true
	}
	if strings.HasPrefix(base, "dockerfile.") || strings.HasPrefix(base, "containerfile.") {
		return []string{"dockerfile"}, true
	}
	extension := path.Ext(base)
	if extension == "" {
		return nil, sourceNamesWithoutCode[base]
	}
	return sourceExtensionLanguages[extension], true
}

// scriptInterpreterLanguages maps a #! interpreter to its language.
var scriptInterpreterLanguages = map[string]string{
	"python": "python", "ruby": "ruby", "node": "javascript", "deno": "typescript", "bun": "javascript",
	"ts-node": "typescript", "tsx": "typescript", "sh": "shell", "bash": "shell", "zsh": "shell", "ksh": "shell",
	"dash": "shell", "fish": "shell", "perl": "perl", "php": "php", "lua": "lua", "rscript": "r",
	"elixir": "elixir", "escript": "erlang", "groovy": "groovy", "kotlin": "kotlin", "swift": "swift",
	"pwsh": "powershell", "julia": "julia", "make": "make", "dart": "dart",
}

// ScriptLanguage reads a file's first line for a #! interpreter and names
// the language it runs. ok is false when the file is not a script. An
// interpreter this table does not name is reported by its own name, so the
// file is still source to a rule written for that language.
func ScriptLanguage(head []byte) (language string, ok bool) {
	if !bytes.HasPrefix(head, []byte("#!")) {
		return "", false
	}
	line, _, _ := bytes.Cut(head[2:], []byte("\n"))
	fields := strings.Fields(string(line))
	if len(fields) == 0 {
		return "", false
	}
	interpreter := path.Base(fields[0])
	if interpreter == "env" {
		interpreter = ""
		for _, field := range fields[1:] {
			if !strings.HasPrefix(field, "-") && !strings.Contains(field, "=") {
				interpreter = path.Base(field)
				break
			}
		}
		if interpreter == "" {
			return "", false
		}
	}
	interpreter = strings.ToLower(strings.TrimRight(interpreter, "0123456789."))
	if language, found := scriptInterpreterLanguages[interpreter]; found {
		return language, true
	}
	return interpreter, interpreter != ""
}
