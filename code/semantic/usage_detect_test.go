package semantic

import (
	"os"
	"path/filepath"
	"reflect"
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
