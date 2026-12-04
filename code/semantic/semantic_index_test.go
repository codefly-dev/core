package semantic

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/codefly-dev/core/code"
	"github.com/codefly-dev/core/code/semanticcontract"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	codev1 "github.com/codefly-dev/core/generated/go/codefly/services/code/v1"
	toolingv1 "github.com/codefly-dev/core/generated/go/codefly/services/tooling/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestSemanticIndexProjectsSupportedLanguagesWithoutBodies(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"go/main.go": `package api
import "fmt"
const DefaultPrefix = "prefix-body-must-not-cross"
var Current = DefaultPrefix
type Server struct{}
func (s *Server) Handle(value string) string { return fmt.Sprint(value) }
`,
		"python/app.py": `import requests
class Client:
    def fetch(self, url: str):
        return requests.get(url, headers={"X-Body-Secret": "never-cross"})
`,
		"web/service.ts": `import {load} from "./loader";
export class Service { run(id: string): string { return load(id); } }
`,
		"jvm/Worker.java": `package demo.worker;
import java.time.Instant;
class Worker { Instant run() { return Instant.now(); } }
`,
		"jvm/Queue.kt": `package demo.queue
import java.util.UUID
class Queue
`,
		"dotnet/Cart.cs": `using System;
namespace Shop.Cart;
public class Cart { public string Id() { return Guid.NewGuid().ToString(); } }
`,
		"rust/lib.rs": `use std::collections::HashMap;
pub struct Store { values: HashMap<String, String> }
impl Store {
    pub fn new() -> Self { panic!("rust-body-secret") }
    pub fn get(&self, key: &str) -> Option<&String> { self.values.get(key) }
}
pub trait Lookup { fn find(&self, key: &str) -> Option<&String>; }
pub const DEFAULT_LIMIT: usize = 10;
pub type Key = String;
`,
	}
	for name, body := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	server := newSemanticServer(root)
	response, err := server.Execute(t.Context(), &codev1.CodeRequest{Operation: &codev1.CodeRequest_GetSemanticIndex{GetSemanticIndex: &codev1.GetSemanticIndexRequest{}}})
	if err != nil {
		t.Fatal(err)
	}
	index := response.GetGetSemanticIndex()
	if index == nil || index.GetState() != basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE {
		encoded, _ := protojson.Marshal(index)
		t.Fatalf("semantic index = %s, failure = %#v", encoded, response.GetFailure())
	}
	wantLanguages := []string{"csharp", "go", "java", "kotlin", "python", "rust", "typescript"}
	if !slices.Equal(index.GetLanguages(), wantLanguages) {
		t.Fatalf("languages = %v, want %v", index.GetLanguages(), wantLanguages)
	}
	for _, file := range index.GetFiles() {
		if file.GetPath() == "" || len(file.GetContentSha256()) != 64 || file.GetByteSize() == 0 {
			t.Fatalf("invalid semantic file: %#v", file)
		}
	}
	for _, symbol := range index.GetSymbols() {
		if !isCanonicalSHA256(symbol.GetDeclarationSha256()) {
			t.Fatalf("symbol %q has no analyzer-owned declaration hash", symbol.GetQualifiedName())
		}
	}
	for _, want := range []string{"api.Server", "api.Server.Handle", "python.app.Client", "python.app.Client.fetch", "web.service.Service", "web.service.Service.run", "demo.worker.Worker", "demo.worker.Worker.run", "demo.queue.Queue", "Shop.Cart.Cart", "Shop.Cart.Cart.Id", "rust.lib.Store", "rust.lib.Store.new", "rust.lib.Store.get", "rust.lib.Lookup", "rust.lib.Lookup.find", "rust.lib.DEFAULT_LIMIT", "rust.lib.Key"} {
		if !hasSemanticQualifiedName(index, want) {
			t.Errorf("missing semantic symbol %q; got %v", want, semanticQualifiedNames(index))
		}
	}
	encoded, err := protojson.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "X-Body-Secret") || strings.Contains(string(encoded), "never-cross") || strings.Contains(string(encoded), "rust-body-secret") {
		t.Fatalf("implementation body crossed semantic boundary: %s", encoded)
	}
	if strings.Contains(string(encoded), "prefix-body-must-not-cross") {
		t.Fatalf("data initializer crossed semantic boundary: %s", encoded)
	}
	for _, want := range []struct{ symbol, call string }{
		{symbol: "api.Server.Handle", call: "fmt.Sprint"},
		{symbol: "python.app.Client.fetch", call: "requests.get"},
		{symbol: "web.service.Service.run", call: "load"},
		{symbol: "demo.worker.Worker.run", call: "Instant.now"},
		{symbol: "Shop.Cart.Cart.Id", call: "Guid.NewGuid"},
	} {
		if !semanticSymbolHasCall(index, want.symbol, want.call) {
			t.Errorf("%s missing call %s", want.symbol, want.call)
		}
	}
	if got := semanticFile(index, "go/main.go").GetImports(); !slices.Equal(got, []string{"fmt"}) {
		t.Fatalf("Go imports = %v", got)
	}
	if got := semanticFile(index, "dotnet/Cart.cs").GetImports(); !slices.Equal(got, []string{"System"}) {
		t.Fatalf("C# imports = %v", got)
	}
	if got := semanticFile(index, "rust/lib.rs").GetImports(); !slices.Equal(got, []string{"std::collections::HashMap"}) {
		t.Fatalf("Rust imports = %v", got)
	}
}

func TestSemanticIndexAcceptsCurrentGoAndECMAScriptSyntax(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"generic/alias.go": `package generic
type Value[T any] struct { Item T }
type Alias[T any] = Value[T]
`,
		"web/banner.tsx": `export function Banner() {
  return <h3>Cookies &amp; terms</h3>;
}
`,
		"scripts/cockpit.mjs": `export class Locator {
  async find(using, value) {
    return this.request(using, value);
  }
}
`,
	}
	for name, body := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	response, err := newSemanticServer(root).Execute(t.Context(), &codev1.CodeRequest{Operation: &codev1.CodeRequest_GetSemanticIndex{GetSemanticIndex: &codev1.GetSemanticIndexRequest{}}})
	if err != nil {
		t.Fatal(err)
	}
	index := response.GetGetSemanticIndex()
	if index.GetState() != basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE {
		encoded, _ := protojson.Marshal(index)
		t.Fatalf("semantic index = %s, want current language syntax to parse completely", encoded)
	}
	for path, language := range map[string]string{
		"generic/alias.go":    "go",
		"web/banner.tsx":      "typescript",
		"scripts/cockpit.mjs": "javascript",
	} {
		file := semanticFile(index, path)
		if file == nil || file.GetLanguage() != language {
			t.Errorf("semantic file %q = %#v, want language %q", path, file, language)
		}
	}
	for _, qualifiedName := range []string{"generic.Alias", "web.banner.Banner", "scripts.cockpit.Locator", "scripts.cockpit.Locator.find"} {
		if !hasSemanticQualifiedName(index, qualifiedName) {
			t.Errorf("missing semantic symbol %q; got %v", qualifiedName, semanticQualifiedNames(index))
		}
	}
}

func TestSemanticIndexReportsDegradedAndNotAttemptedCoverage(t *testing.T) {
	t.Run("degraded", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "broken.py"), []byte("def broken(:\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		response, err := newSemanticServer(root).Execute(t.Context(), &codev1.CodeRequest{Operation: &codev1.CodeRequest_GetSemanticIndex{GetSemanticIndex: &codev1.GetSemanticIndexRequest{}}})
		if err != nil {
			t.Fatal(err)
		}
		index := response.GetGetSemanticIndex()
		if index.GetState() != basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_DEGRADED || len(index.GetIssues()) != 1 || len(index.GetFiles()) != 1 {
			t.Fatalf("index = %#v", index)
		}
		if got := index.GetIssues()[0].GetMessage(); !strings.Contains(got, " at 1:") {
			t.Fatalf("parse diagnostic = %q, want first syntax-error coordinates", got)
		}
	})

	t.Run("not attempted", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "main.rb"), []byte("puts 'hello'\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		response, err := newSemanticServer(root).Execute(t.Context(), &codev1.CodeRequest{Operation: &codev1.CodeRequest_GetSemanticIndex{GetSemanticIndex: &codev1.GetSemanticIndexRequest{}}})
		if err != nil {
			t.Fatal(err)
		}
		index := response.GetGetSemanticIndex()
		if index.GetState() != basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_NOT_ATTEMPTED || index.GetIssues()[0].GetCode() != "unsupported_source" {
			t.Fatalf("index = %#v", index)
		}
	})
}

func TestSemanticIndexDistinguishesEmptyAndUninspectedSource(t *testing.T) {
	for _, tc := range []struct {
		name   string
		files  map[string]string
		state  basev1.SemanticIndexState
		unread string
	}{
		{name: "empty root", state: basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE},
		{name: "declarative service", files: map[string]string{
			"README.md":                             "# Store\n",
			"service.codefly.yaml":                  "name: store\n",
			"proto/api.proto":                       "syntax = \"proto3\";\npackage example;\n",
			"configurations/local/store.secret.env": "EXAMPLE=value\n",
		}, state: basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE},
		{name: "unsupported source", files: map[string]string{"main.rb": "puts 'hello'\n"}, state: basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_NOT_ATTEMPTED, unread: "main.rb"},
		{name: "mixed languages", files: map[string]string{"main.go": "package main\n", "main.rb": "puts 'hello'\n"}, state: basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_DEGRADED, unread: "main.rb"},
		{name: "docs directory is not an exemption", files: map[string]string{"docs/main.rb": "puts 'hello'\n"}, state: basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_NOT_ATTEMPTED, unread: "docs/main.rb"},
		{name: "config directory is not an exemption", files: map[string]string{"config/main.rb": "puts 'hello'\n"}, state: basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_NOT_ATTEMPTED, unread: "config/main.rb"},
		{name: "unknown executable", files: map[string]string{"start": "#!/usr/bin/env ruby\nputs 'hello'\n"}, state: basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_NOT_ATTEMPTED, unread: "start"},
		{name: "markdown with expressions", files: map[string]string{"page.mdx": "export const x = call()\n"}, state: basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_NOT_ATTEMPTED, unread: "page.mdx"},
		{name: "SQL is executable source", files: map[string]string{"migration.sql": "SELECT current_user;\n"}, state: basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_NOT_ATTEMPTED, unread: "migration.sql"},
		{name: "config can execute", files: map[string]string{"app.config.js": "import pg from 'pg';\npg.connect();\n"}, state: basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for name, body := range tc.files {
				filename := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filename, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			response, err := newSemanticServer(root).Execute(t.Context(), &codev1.CodeRequest{Operation: &codev1.CodeRequest_GetSemanticIndex{GetSemanticIndex: &codev1.GetSemanticIndexRequest{}}})
			if err != nil {
				t.Fatal(err)
			}
			index := response.GetGetSemanticIndex()
			if response.GetFailure() != nil || index.GetState() != tc.state {
				t.Fatalf("index = %v; failure = %v", index, response.GetFailure())
			}
			if tc.unread == "" {
				if len(index.GetIssues()) != 0 {
					t.Fatalf("issues = %v", index.GetIssues())
				}
			} else if len(index.GetIssues()) != 1 || index.GetIssues()[0].GetCode() != "unsupported_source" || index.GetIssues()[0].GetPath() != tc.unread {
				t.Fatalf("issues = %v, want unsupported path %s", index.GetIssues(), tc.unread)
			}
			if tc.name == "config can execute" && (len(index.GetFiles()) != 1 || len(index.GetFiles()[0].GetCalls()) == 0) {
				t.Fatalf("executable config was not inspected: %v", index)
			}
		})
	}
}

func TestSemanticIndexDoesNotFollowSymlinkEntries(t *testing.T) {
	for _, name := range []string{"README.md", "api.proto", "linked.go", "directory", "missing.env"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(t.TempDir(), "outside.go")
			switch name {
			case "directory":
				target = t.TempDir()
			case "missing.env": // A dangling link must also remain uninspected.
			default:
				if err := os.WriteFile(target, []byte("package external\nfunc NeverProjectThis() {}\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
			response, err := newSemanticServer(root).Execute(t.Context(), &codev1.CodeRequest{Operation: &codev1.CodeRequest_GetSemanticIndex{GetSemanticIndex: &codev1.GetSemanticIndexRequest{}}})
			if err != nil {
				t.Fatal(err)
			}
			index := response.GetGetSemanticIndex()
			// A link named as source, or named as nothing in particular, may
			// be source and was not followed; one named as data is not.
			if _, data := map[string]bool{"README.md": true, "api.proto": true, "missing.env": true}[name]; data {
				if response.GetFailure() != nil || index.GetState() != basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE || len(index.GetIssues()) != 0 {
					t.Fatalf("a link named as data is no coverage gap: %v; failure: %v", index, response.GetFailure())
				}
			} else if response.GetFailure() != nil || index.GetState() != basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_DEGRADED || len(index.GetIssues()) != 1 || index.GetIssues()[0].GetCode() != "unsupported_source" || index.GetIssues()[0].GetPath() != name {
				t.Fatalf("uninspected symlink: %v; failure: %v", index, response.GetFailure())
			}
			if len(index.GetFiles()) != 1 || index.GetFiles()[0].GetPath() != "main.go" || len(index.GetSymbols()) != 0 {
				t.Fatalf("symlink target was projected: %v", index)
			}
		})
	}
}

func TestSemanticIndexTraversesLocalDirectorySymlinkRoot(t *testing.T) {
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "app.py"), []byte("def run():\n    return 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	logicalRoot := filepath.Join(t.TempDir(), "code")
	if err := os.Symlink(project, logicalRoot); err != nil {
		t.Fatal(err)
	}
	physicalRoot, err := filepath.EvalSymlinks(logicalRoot)
	if err != nil {
		t.Fatal(err)
	}

	server := newSemanticServer(logicalRoot)
	if server.SourceDir != physicalRoot {
		t.Fatalf("source root = %q, want physical root %q", server.SourceDir, physicalRoot)
	}
	response, err := server.Execute(t.Context(), &codev1.CodeRequest{Operation: &codev1.CodeRequest_GetSemanticIndex{GetSemanticIndex: &codev1.GetSemanticIndexRequest{}}})
	if err != nil {
		t.Fatal(err)
	}
	index := response.GetGetSemanticIndex()
	if index.GetState() != basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE || len(index.GetFiles()) != 1 || index.GetFiles()[0].GetPath() != "app.py" {
		t.Fatalf("semantic index = %#v, want one root-relative Python file", index)
	}
	if index.GetAnalyzerVersion() != semanticcontract.Version {
		t.Fatalf("analyzer version = %q, want the symlink-root contract generation", index.GetAnalyzerVersion())
	}

	customRoot := filepath.Join(logicalRoot, "opaque")
	custom := newSemanticServer(customRoot, code.WithVFS(code.NewMemoryVFS()))
	if custom.SourceDir != customRoot {
		t.Fatalf("custom VFS root = %q, want opaque identity %q", custom.SourceDir, customRoot)
	}
}

func TestSemanticIndexExcludesLocalDataAndQualifiesNestedCallables(t *testing.T) {
	root := t.TempDir()
	body := `package main
func first() {
	var output string
	func() { _ = output }()
}
func second() {
	var output string
	_ = output
}
`
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	python := "def outer():\n    local = 1\n    def inner():\n        return local\n    return inner()\n"
	if err := os.WriteFile(filepath.Join(root, "nested.py"), []byte(python), 0o644); err != nil {
		t.Fatal(err)
	}
	response, err := newSemanticServer(root).Execute(t.Context(), &codev1.CodeRequest{Operation: &codev1.CodeRequest_GetSemanticIndex{GetSemanticIndex: &codev1.GetSemanticIndexRequest{}}})
	if err != nil {
		t.Fatal(err)
	}
	index := response.GetGetSemanticIndex()
	if index.GetState() != basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE {
		t.Fatalf("index = %#v", index)
	}
	if hasSemanticQualifiedName(index, "main.output") || hasSemanticQualifiedName(index, "nested.local") {
		t.Fatalf("local variable crossed declaration boundary: %v", semanticQualifiedNames(index))
	}
	if !hasSemanticQualifiedName(index, "main.first") || !hasSemanticQualifiedName(index, "main.second") {
		t.Fatalf("top-level callables missing: %v", semanticQualifiedNames(index))
	}
	if !hasSemanticQualifiedName(index, "nested.outer.inner") {
		t.Fatalf("nested callable has no enclosing identity: %v", semanticQualifiedNames(index))
	}
}

func TestSourceToolingDelegatesSemanticIndex(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	response, err := code.NewSourceTooling(newSemanticServer(root)).GetSemanticIndex(t.Context(), &toolingv1.GetSemanticIndexRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if response.GetFailure() != nil || response.GetIndex().GetState() != basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE || !hasSemanticQualifiedName(response.GetIndex(), "main.main") {
		t.Fatalf("tooling response = %#v", response)
	}
}

func semanticFile(index *basev1.SemanticIndex, path string) *basev1.SemanticFile {
	for _, file := range index.GetFiles() {
		if file.GetPath() == path {
			return file
		}
	}
	return nil
}

func hasSemanticQualifiedName(index *basev1.SemanticIndex, name string) bool {
	for _, symbol := range index.GetSymbols() {
		if symbol.GetQualifiedName() == name {
			return true
		}
	}
	return false
}

func semanticQualifiedNames(index *basev1.SemanticIndex) []string {
	result := make([]string, 0, len(index.GetSymbols()))
	for _, symbol := range index.GetSymbols() {
		result = append(result, symbol.GetQualifiedName())
	}
	return result
}

func semanticSymbolHasCall(index *basev1.SemanticIndex, qualifiedName, call string) bool {
	for _, symbol := range index.GetSymbols() {
		if symbol.GetQualifiedName() != qualifiedName {
			continue
		}
		for _, use := range symbol.GetCalls() {
			if use.GetName() == call {
				return true
			}
		}
	}
	return false
}
