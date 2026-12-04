package semantic

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	usagecontract "github.com/codefly-dev/core/contracts/usage"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	codev1 "github.com/codefly-dev/core/generated/go/codefly/services/code/v1"
)

// A usage contract's detect clauses are matched against the index this
// analyzer produces, so the two are proven together here on real source: the
// matcher's own tests write an index by hand and cannot notice the analyzer
// spelling a call or an import another way.
func TestAUsageContractDetectsViolationsInRealSource(t *testing.T) {
	contract, err := usagecontract.Parse([]byte(`schema: codefly/usage/v1
summary: Reach the store only through its library.
rules:
  - id: STORE-CONN-001
    title: Open the store only through the library
    severity: error
    since: 1.4.0
    rationale: A raw connection bypasses the tenant checks.
    do: Request a scoped reader or writer from the library.
    detect:
      - language: go
        forbid-call: [database/sql.Open, github.com/jackc/pgx/v5/pgxpool.New]
        forbid-import: [github.com/lib/pq]
      - language: python
        forbid-call: [psycopg.connect]
        forbid-import: [asyncpg]
    except-paths: ["**/*_test.go"]
`))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for name, body := range map[string]string{
		"store/open.go": `package store

import (
	"context"
	"database/sql"

	"github.com/jackc/pgx/v5/pgxpool"
)

func Open(ctx context.Context, dsn string) error {
	if _, err := sql.Open("pgx", dsn); err != nil {
		return err
	}
	_, err := pgxpool.New(ctx, dsn)
	return err
}
`,
		"store/driver.go": `package store

import _ "github.com/lib/pq"

func Registered() bool { return true }
`,
		"store/clean.go": `package store

import "database/sql"

func Missing(err error) bool { return err == sql.ErrNoRows }

func Named(name string) sql.NamedArg { return sql.Named(name, 1) }
`,
		"store/open_test.go": `package store

import (
	"database/sql"
	"testing"
)

func TestOpen(t *testing.T) {
	if _, err := sql.Open("pgx", "dsn"); err != nil {
		t.Fatal(err)
	}
}
`,
		"app/db.py": `import psycopg
from asyncpg import pool


def connect(dsn):
    return psycopg.connect(dsn)
`,
		// A call outside every function: a module's top-level statement and
		// a class body in Python, a package-level initializer in Go.
		"app/module_level.py": `import psycopg

connection = psycopg.connect("dsn")


class Holder:
    shared = psycopg.connect("dsn")

    def reconnect(self):
        return psycopg.connect("dsn")
`,
		"store/package_level.go": `package store

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

var pool, poolErr = pgxpool.New(context.Background(), "dsn")

var lazily = func() error {
	_, err := pgxpool.New(context.Background(), "dsn")
	return err
}
`,
		"app/clean.py": `import os


def connect(dsn):
    return os.environ.get(dsn)
`,
	} {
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
	if index == nil || index.GetState() != basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE {
		t.Fatalf("semantic index = %v, failure = %v", index, response.GetFailure())
	}
	type found struct {
		rule, kind, symbol, path string
		line                     int32
	}
	var got []found
	for _, finding := range contract.Detect(index) {
		got = append(got, found{finding.RuleID, finding.Kind, finding.Symbol, finding.Path, finding.Line})
	}
	want := []found{
		{"STORE-CONN-001", usagecontract.FindingImport, "asyncpg", "app/db.py", 0},
		{"STORE-CONN-001", usagecontract.FindingCall, "psycopg.connect", "app/db.py", 6},
		{"STORE-CONN-001", usagecontract.FindingCall, "psycopg.connect", "app/module_level.py", 3},
		{"STORE-CONN-001", usagecontract.FindingCall, "psycopg.connect", "app/module_level.py", 7},
		{"STORE-CONN-001", usagecontract.FindingCall, "psycopg.connect", "app/module_level.py", 10},
		{"STORE-CONN-001", usagecontract.FindingImport, "github.com/lib/pq", "store/driver.go", 0},
		{"STORE-CONN-001", usagecontract.FindingCall, "database/sql.Open", "store/open.go", 11},
		{"STORE-CONN-001", usagecontract.FindingCall, "github.com/jackc/pgx/v5/pgxpool.New", "store/open.go", 14},
		{"STORE-CONN-001", usagecontract.FindingCall, "github.com/jackc/pgx/v5/pgxpool.New", "store/package_level.go", 9},
		{"STORE-CONN-001", usagecontract.FindingCall, "github.com/jackc/pgx/v5/pgxpool.New", "store/package_level.go", 12},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	// This analyzer reads every call site, and says so; an index that does
	// not say so is one a contract reports as partly unread.
	if !index.GetFileCallsProjected() {
		t.Fatal("the analyzer projects calls outside functions and does not say so")
	}
	if unread := contract.Unread(index); len(unread) != 0 {
		t.Fatalf("nothing is unread in this index: %v", unread)
	}
	// A call is projected once: on its function, or on its file.
	seen := map[string]int{}
	for _, file := range index.GetFiles() {
		for _, call := range file.GetCalls() {
			seen[call.GetLocation().String()+call.GetName()]++
		}
	}
	for _, symbol := range index.GetSymbols() {
		for _, call := range symbol.GetCalls() {
			seen[call.GetLocation().String()+call.GetName()]++
		}
	}
	for at, times := range seen {
		if times != 1 {
			t.Errorf("a call site is projected %d times: %s", times, at)
		}
	}
}

// The analyzer projects what each import binds, and a contract resolves a
// call through it: an alias and a name imported on its own are found, a
// local value spelled like the package is not, and a blank import binds
// nothing to call.
func TestAUsageContractResolvesCallsThroughImportBindings(t *testing.T) {
	contract, err := usagecontract.Parse([]byte(`schema: codefly/usage/v1
summary: Reach the store only through its library.
rules:
  - id: STORE-CONN-001
    title: Open the store only through the library
    severity: error
    since: 1.4.0
    rationale: A raw connection bypasses the tenant checks.
    do: Request a scoped reader or writer from the library.
    detect:
      - language: go
        forbid-call: [database/sql.Open, github.com/jackc/pgx/v5/pgxpool.New, github.com/example/postgres.Open]
      - language: python
        forbid-call: [psycopg.connect, asyncpg.create_pool]
`))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for name, body := range map[string]string{
		"store/aliased.go": `package store

import (
	"context"

	pg "github.com/jackc/pgx/v5/pgxpool"
)

func Open(ctx context.Context, dsn string) error {
	_, err := pg.New(ctx, dsn)
	return err
}
`,
		"store/dot.go": `package store

import . "database/sql"

func Dot(dsn string) error {
	_, err := Open("pgx", dsn)
	return err
}
`,
		"store/blank.go": `package store

import _ "database/sql"

func Blank() {}
`,
		// The library is imported as pg; postgres is a local value of the
		// consumer's, whose Open is its own method.
		"store/local.go": `package store

import pg "github.com/example/postgres"

type opener struct{}

func (opener) Open() error { return nil }

func Local() error {
	postgres := opener{}
	if err := postgres.Open(); err != nil {
		return err
	}
	return pg.Open()
}
`,
		"app/aliased.py": `import psycopg as pg
from asyncpg import create_pool as cp


def connect(dsn):
    pg.connect(dsn)
    return cp(dsn)
`,
		"app/local.py": `import psycopg as pg


class Psycopg:
    def connect(self):
        return None


def run():
    psycopg = Psycopg()
    return psycopg.connect()
`,
	} {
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
	if index == nil || index.GetState() != basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE {
		t.Fatalf("semantic index = %v, failure = %v", index, response.GetFailure())
	}
	type found struct {
		symbol, path string
		line         int32
	}
	var got []found
	for _, finding := range contract.Detect(index) {
		got = append(got, found{finding.Symbol, finding.Path, finding.Line})
	}
	want := []found{
		{"psycopg.connect", "app/aliased.py", 6},
		{"asyncpg.create_pool", "app/aliased.py", 7},
		{"github.com/jackc/pgx/v5/pgxpool.New", "store/aliased.go", 10},
		{"database/sql.Open", "store/dot.go", 6},
		{"github.com/example/postgres.Open", "store/local.go", 14},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

// What each import statement binds, as projected.
func TestTheAnalyzerProjectsImportBindings(t *testing.T) {
	const (
		local       = basev1.SemanticImportBindingKind_SEMANTIC_IMPORT_BINDING_KIND_LOCAL
		packageName = basev1.SemanticImportBindingKind_SEMANTIC_IMPORT_BINDING_KIND_PACKAGE_NAME
		blank       = basev1.SemanticImportBindingKind_SEMANTIC_IMPORT_BINDING_KIND_BLANK
		unqualified = basev1.SemanticImportBindingKind_SEMANTIC_IMPORT_BINDING_KIND_UNQUALIFIED
	)
	type binding struct {
		kind                basev1.SemanticImportBindingKind
		local, path, member string
	}
	root := t.TempDir()
	for name, body := range map[string]string{
		"a.go": `package a

import (
	"database/sql"
	pg "github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/lib/pq"
	. "strings"
)
`,
		"a.py": `import os.path
import asyncpg as pg, psycopg
from asyncpg import create_pool as cp, connect
from asyncpg import (pool)
from psycopg.rows import *
from . import sibling
from .local import thing as other
`,
		"a.rs": "use std::io;\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	response, err := newSemanticServer(root).Execute(t.Context(), &codev1.CodeRequest{Operation: &codev1.CodeRequest_GetSemanticIndex{GetSemanticIndex: &codev1.GetSemanticIndexRequest{}}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]binding{}
	projected := map[string]bool{}
	for _, file := range response.GetGetSemanticIndex().GetFiles() {
		projected[file.GetPath()] = file.GetImportBindingsProjected()
		for _, b := range file.GetImportBindings() {
			got[file.GetPath()] = append(got[file.GetPath()], binding{b.GetKind(), b.GetLocal(), b.GetPath(), b.GetMember()})
		}
	}
	want := map[string][]binding{
		"a.go": {
			{packageName, "", "database/sql", ""},
			{local, "pg", "github.com/jackc/pgx/v5/pgxpool", ""},
			{blank, "", "github.com/lib/pq", ""},
			{unqualified, "", "strings", ""},
		},
		"a.py": {
			{local, "os", "os", ""},
			{local, "pg", "asyncpg", ""},
			{local, "psycopg", "psycopg", ""},
			{local, "cp", "asyncpg", "create_pool"},
			{local, "connect", "asyncpg", "connect"},
			{local, "pool", "asyncpg", "pool"},
			{unqualified, "", "psycopg.rows", ""},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	// Rust bindings are not read, and the file says so rather than claiming
	// it binds nothing.
	if want := map[string]bool{"a.go": true, "a.py": true, "a.rs": false}; !reflect.DeepEqual(projected, want) {
		t.Fatalf("projected = %v, want %v", projected, want)
	}
}

// The file mixes that made `codefly lint usage` stop with "not everything
// could be read" and no finding: module-document-store (Go beside SQL, text
// and office fixtures) and module-platform-host (Python beside stubs, a
// py.typed marker and data). Nothing beside the code holds code a Go or Python
// rule could match in, so the check is whole; a Go or Python file the
// analyzer could not read still leaves it partial.
func TestUsageCoverageGapsAreOnlyUnreadSourceARuleTargets(t *testing.T) {
	contract, err := usagecontract.Parse([]byte(`schema: codefly/usage/v1
summary: Reach the store only through its library.
rules:
  - id: STORE-CONN-001
    title: Open the store only through the library
    severity: error
    since: 1.4.0
    rationale: A raw connection bypasses the tenant checks.
    do: Request a scoped reader or writer from the library.
    detect:
      - language: go
        forbid-call: [database/sql.Open]
      - language: python
        forbid-call: [psycopg.connect]
`))
	if err != nil {
		t.Fatal(err)
	}
	fixtures := map[string]string{
		".env.example":                      "DATABASE_URL=\n",
		"README.md":                         "# Store\n",
		"testdata/input.txt":                "plain text\n",
		"testdata/expected.golden":          "golden output\n",
		"testdata/table.xlsx":               "PK\x03\x04\x00\x00binary",
		"testdata/letter.docx":              "PK\x03\x04\x00\x00binary",
		"testdata/events.jsonl":             "{\"a\":1}\n{\"a\":2}\n",
		"testdata/golden/case1":             "no interpreter line\n",
		"migrations/0001_init.sql":          "CREATE TABLE documents (id TEXT);\n",
		"Dockerfile":                        "FROM scratch\n",
		"Makefile":                          "all:\n\ttrue\n",
		"src/platform_host/__init__.pyi":    "def run() -> None: ...\n",
		"src/platform_host/py.typed":        "",
		"src/platform_host/fixtures/a.csv":  "a,b\n1,2\n",
		"src/platform_host/fixtures/b.yaml": "a: 1\n",
	}
	sources := map[string]string{
		"store/store.go":            "package store\n\nfunc Get() string { return \"\" }\n",
		"src/platform_host/host.py": "def serve():\n    return 1\n",
	}
	write := func(t *testing.T, root string, files map[string]string) {
		t.Helper()
		for name, body := range files {
			filename := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filename, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	index := func(t *testing.T, root string) *basev1.SemanticIndex {
		t.Helper()
		response, err := newSemanticServer(root).Execute(t.Context(), &codev1.CodeRequest{Operation: &codev1.CodeRequest_GetSemanticIndex{GetSemanticIndex: &codev1.GetSemanticIndexRequest{}}})
		if err != nil || response.GetFailure() != nil {
			t.Fatalf("index: %v %v", err, response.GetFailure())
		}
		return response.GetGetSemanticIndex()
	}

	t.Run("data and fixtures beside the code are no gap", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, fixtures)
		write(t, root, sources)
		got := index(t, root)
		// SQL, a Dockerfile and a Makefile are code, in languages no clause
		// here names: the index says they went unread, and this contract
		// lost nothing to them. No data file is an issue at all.
		var paths []string
		for _, issue := range got.GetIssues() {
			paths = append(paths, issue.GetPath())
		}
		if !slices.Equal(paths, []string{"Dockerfile", "Makefile", "migrations/0001_init.sql"}) {
			t.Fatalf("issues = %v, want only the code without an analyzer", got.GetIssues())
		}
		if unread := contract.Unread(got); len(unread) != 0 {
			t.Fatalf("data, fixtures and code in other languages are no gap for a Go and Python contract: %v", unread)
		}
		if !slices.Equal(got.GetLanguages(), []string{"go", "python"}) {
			t.Fatalf("languages = %v", got.GetLanguages())
		}
	})

	t.Run("an old index that reported data is read the same way", func(t *testing.T) {
		old := &basev1.SemanticIndex{
			State: basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_DEGRADED, FileCallsProjected: true, Languages: []string{"go"},
			Files: []*basev1.SemanticFile{{Path: "store/store.go", Language: "go"}},
		}
		for name := range fixtures {
			if !strings.Contains(name, "/case1") {
				old.Issues = append(old.Issues, &basev1.SemanticIssue{Code: "unsupported_source", Path: name, Message: "file format has no semantic analyzer and is not classified as data"})
			}
		}
		if unread := contract.Unread(old); len(unread) != 0 {
			t.Fatalf("an index built before this classification reports data; it is still no gap: %v", unread)
		}
	})

	t.Run("a script without an extension is read as its interpreter's language", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, map[string]string{"scripts/migrate": "#!/usr/bin/env python3\nimport psycopg\npsycopg.connect()\n", "scripts/notes": "just text\n"})
		got := index(t, root)
		if len(got.GetIssues()) != 0 || len(contract.Detect(got)) != 1 || contract.Detect(got)[0].Path != "scripts/migrate" {
			t.Fatalf("index = %v; findings = %v", got, contract.Detect(got))
		}
	})

	t.Run("unreadable Go and Python files are gaps", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, fixtures)
		write(t, root, sources)
		write(t, root, map[string]string{"store/broken.go": "package store\nfunc (\n", "src/platform_host/broken.py": "def broken(:\n"})
		got := index(t, root)
		unread := contract.Unread(got)
		want := []string{"the semantic index is SEMANTIC_INDEX_STATE_DEGRADED", "src/platform_host/broken.py: ", "store/broken.go: "}
		if len(unread) != len(want) {
			t.Fatalf("unread = %v, want %v", unread, want)
		}
		for i := range want {
			if !strings.HasPrefix(unread[i], want[i]) {
				t.Fatalf("unread = %v, want %v", unread, want)
			}
		}
	})

	t.Run("a Go file that cannot be opened is a gap", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, sources)
		locked := filepath.Join(root, "store", "locked.go")
		write(t, root, map[string]string{"store/locked.go": "package store\n"})
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o600) })
		if _, err := os.ReadFile(locked); err == nil {
			t.Skip("this user reads a file without permission")
		}
		got := index(t, root)
		if unread := contract.Unread(got); len(unread) != 2 || !strings.HasPrefix(unread[1], "store/locked.go: ") {
			t.Fatalf("unread = %v", unread)
		}
	})

	t.Run("SQL is a gap for a contract with a sql clause", func(t *testing.T) {
		sql, err := usagecontract.Parse([]byte(`schema: codefly/usage/v1
summary: s
rules:
  - id: SQL-RAW-001
    title: t
    severity: warn
    since: 1.0.0
    rationale: r
    do: d
    detect:
      - language: sql
        forbid-import: [pg_catalog]
`))
		if err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		write(t, root, fixtures)
		write(t, root, sources)
		if unread := sql.Unread(index(t, root)); len(unread) != 2 || !strings.HasPrefix(unread[1], "migrations/0001_init.sql: ") {
			t.Fatalf("unread = %v", unread)
		}
	})
}
