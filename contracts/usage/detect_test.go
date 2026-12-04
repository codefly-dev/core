package usage

import (
	"reflect"
	"strings"
	"testing"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
)

// source is a consumer's semantic index, written the way an analyzer
// projects it: imports per file, calls as written inside declarations.
type source struct {
	path, language string
	imports        []string
	calls          []string
}

func indexOf(files ...source) *basev1.SemanticIndex {
	index := &basev1.SemanticIndex{}
	for _, file := range files {
		index.Files = append(index.Files, &basev1.SemanticFile{Path: file.path, Language: file.language, Imports: file.imports})
		symbol := &basev1.SemanticSymbol{Name: "f", Location: &basev1.SemanticLocation{Path: file.path}}
		for line, call := range file.calls {
			symbol.Calls = append(symbol.Calls, &basev1.SemanticUse{Name: call, Location: &basev1.SemanticLocation{Path: file.path, StartLine: int32(line + 10), StartColumn: 2}})
		}
		index.Symbols = append(index.Symbols, symbol)
	}
	return index
}

func call(rule, language, symbol, path string, line int32) Finding {
	return Finding{RuleID: rule, Severity: SeverityError, Language: language, Kind: FindingCall, Symbol: symbol, Path: path, Line: line, Column: 2}
}

func imported(rule, language, symbol, path string) Finding {
	return Finding{RuleID: rule, Severity: SeverityError, Language: language, Kind: FindingImport, Symbol: symbol, Path: path}
}

func TestDetectFindsWhatTheFullContractForbids(t *testing.T) {
	contract := full(t)
	findings := contract.Detect(indexOf(
		source{path: "pkg/store/open.go", language: "go", imports: []string{"context", "database/sql"}, calls: []string{"context.Background", "sql.Open", "fmt.Println"}},
		source{path: "pkg/store/raw.go", language: "go", imports: []string{"github.com/example/rawdriver"}},
		source{path: "pkg/store/sub.go", language: "go", imports: []string{"github.com/example/rawdriver/pool"}},
		source{path: "pkg/store/clean.go", language: "go", imports: []string{"database/sql"}, calls: []string{"sql.Named"}},
		source{path: "pkg/migrationtest/setup.go", language: "go", imports: []string{"database/sql"}, calls: []string{"sql.Open"}},
		source{path: "app/db.py", language: "python", imports: []string{"psycopg"}, calls: []string{"psycopg.connect", "psycopg.connect"}},
		source{path: "app/main.rs", language: "rust", imports: []string{"sqlx::query"}, calls: []string{"sqlx::connect"}},
	))
	want := []Finding{
		call("STORE-CONN-001", "python", "psycopg.connect", "app/db.py", 10),
		call("STORE-CONN-001", "python", "psycopg.connect", "app/db.py", 11),
		call("STORE-CONN-001", "go", "database/sql.Open", "pkg/store/open.go", 11),
		imported("STORE-CONN-001", "go", "github.com/example/rawdriver", "pkg/store/raw.go"),
		imported("STORE-CONN-001", "go", "github.com/example/rawdriver", "pkg/store/sub.go"),
	}
	if !reflect.DeepEqual(findings, want) {
		t.Fatalf("got  %+v\nwant %+v", findings, want)
	}
}

// One clause, one file, one case each: what is reported and what is
// deliberately not.
func TestWhatACallMatches(t *testing.T) {
	for name, c := range map[string]struct {
		forbidden string
		file      source
		found     bool
	}{
		"the package's own name":            {"github.com/jackc/pgx/v5/pgxpool.New", source{language: "go", imports: []string{"github.com/jackc/pgx/v5/pgxpool"}, calls: []string{"pgxpool.New"}}, true},
		"a major-version path element":      {"github.com/jackc/pgx/v5.Connect", source{language: "go", imports: []string{"github.com/jackc/pgx/v5"}, calls: []string{"pgx.Connect"}}, true},
		"a gopkg.in version suffix":         {"gopkg.in/yaml.v3.Unmarshal", source{language: "go", imports: []string{"gopkg.in/yaml.v3"}, calls: []string{"yaml.Unmarshal"}}, true},
		"a dotted python module":            {"asyncpg.pool.create_pool", source{language: "python", imports: []string{"asyncpg.pool"}, calls: []string{"asyncpg.pool.create_pool"}}, true},
		"a dotted call through its parent":  {"asyncpg.pool.create_pool", source{language: "python", imports: []string{"asyncpg"}, calls: []string{"asyncpg.pool.create_pool"}}, true},
		"a submodule by its own name":       {"asyncpg.pool.create_pool", source{language: "python", imports: []string{"asyncpg.pool"}, calls: []string{"pool.create_pool"}}, true},
		"another function of the owner":     {"database/sql.Open", source{language: "go", imports: []string{"database/sql"}, calls: []string{"sql.OpenDB"}}, false},
		"the same name, owner not imported": {"database/sql.Open", source{language: "go", imports: []string{"example.com/own/sql"}, calls: []string{"sql.Open"}}, false},
		"a same-named import beside it":     {"database/sql.Open", source{language: "go", imports: []string{"database/sql", "example.com/own/sql"}, calls: []string{"sql.Open"}}, false},
		"an import alias is missed":         {"database/sql.Open", source{language: "go", imports: []string{"database/sql"}, calls: []string{"stdsql.Open"}}, false},
		"a bare imported name is missed":    {"psycopg.connect", source{language: "python", imports: []string{"psycopg"}, calls: []string{"connect"}}, false},
		"a method on a value is not a call": {"database/sql.Open", source{language: "go", imports: []string{"database/sql"}, calls: []string{"s.sql.Open"}}, false},
		"another language's file":           {"database/sql.Open", source{language: "python", imports: []string{"database/sql"}, calls: []string{"sql.Open"}}, false},
		"a dotted go path element is left":  {"example.com/a.b.New", source{language: "go", imports: []string{"example.com/a.b"}, calls: []string{"b.New"}}, false},
	} {
		// The rule has a clause for one language only, so "another language's
		// file" is a python file read against a go clause.
		clause := c.file.language
		if name == "another language's file" {
			clause = "go"
		}
		contract := &Contract{Schema: SchemaV1, Summary: "s", Rules: []Rule{{
			ID: "X-Y-1", Title: "t", Severity: SeverityError, Since: "1.0.0", Rationale: "r", Do: "d",
			Detect: []Detect{{Language: clause, ForbidCall: []string{c.forbidden}}},
		}}}
		c.file.path = "a/file"
		if err := contract.Validate(); err != nil {
			t.Fatalf("%s: the case's own contract is invalid: %v", name, err)
		}
		if got := len(contract.Detect(indexOf(c.file))) > 0; got != c.found {
			t.Errorf("%s: found %v, want %v", name, got, c.found)
		}
	}
}

// A package whose path does not end in its name is matched by the name its
// owner declares, and then only by that name.
func TestAPackageIsMatchedByTheNameItsOwnerDeclares(t *testing.T) {
	data, err := fixtures.ReadFile("testdata/package-named.yaml")
	if err != nil {
		t.Fatal(err)
	}
	contract, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	const library = "example.com/store/libs/go"
	for written, found := range map[string]bool{"store.NewFactory": true, "go.NewFactory": false, "store.Open": false} {
		findings := contract.Detect(indexOf(source{path: "a.go", language: "go", imports: []string{library}, calls: []string{written}}))
		if got := len(findings) == 1 && findings[0].Symbol == library+".NewFactory"; got != found {
			t.Errorf("%s: found %v, want %v (%+v)", written, got, found, findings)
		}
	}
	// A consumer's own package of the same name, imported beside the library
	// (which it then has to alias), makes postgres.NewFactory its own call as
	// likely as the library's. Found on a real consumer; it is missed, not
	// reported.
	if findings := contract.Detect(indexOf(source{path: "a.go", language: "go", imports: []string{library, "example.com/consumer/pkg/store"}, calls: []string{"store.NewFactory"}})); len(findings) != 0 {
		t.Errorf("an ambiguous qualifier was reported: %+v", findings)
	}
	// The name is the owner's package, not a licence to match the name
	// anywhere: without the import there is nothing to find.
	if findings := contract.Detect(indexOf(source{path: "a.go", language: "go", imports: []string{"example.com/own/store"}, calls: []string{"store.NewFactory"}})); len(findings) != 0 {
		t.Errorf("found without the import: %+v", findings)
	}
}

func TestWhatAnImportMatches(t *testing.T) {
	for name, c := range map[string]struct {
		forbidden, imported string
		found               bool
	}{
		"the package itself":          {"github.com/lib/pq", "github.com/lib/pq", true},
		"a package beneath it":        {"github.com/lib/pq", "github.com/lib/pq/oid", true},
		"a python submodule":          {"psycopg", "psycopg.rows", true},
		"a rust path":                 {"sqlx", "sqlx::postgres::PgPool", true},
		"a longer name is another":    {"github.com/lib/pq", "github.com/lib/pqx", false},
		"a parent is not the package": {"github.com/lib/pq/oid", "github.com/lib/pq", false},
		"a prefix of a python name":   {"psycopg", "psycopg2", false},
	} {
		if got := beneath(c.imported, c.forbidden); got != c.found {
			t.Errorf("%s: found %v, want %v", name, got, c.found)
		}
	}
}

func TestExceptedPathsAreSkippedForTheirRuleOnly(t *testing.T) {
	for glob, cases := range map[string]map[string]bool{
		"**/migrationtest/**": {"pkg/migrationtest/a.go": true, "migrationtest/a.go": true, "pkg/migrationtest/deep/a.go": true, "pkg/migrationtests/a.go": false, "pkg/a.go": false},
		"**/*_test.go":        {"a_test.go": true, "pkg/deep/a_test.go": true, "pkg/a_test.gox": false, "pkg/a.go": false},
		"tests/**":            {"tests/a.py": true, "tests/deep/a.py": true, "src/tests/a.py": false},
		"cmd/*/main.go":       {"cmd/tool/main.go": true, "cmd/tool/sub/main.go": false, "cmd/main.go": false},
		"a?.go":               {"ab.go": true, "a/.go": false, "abc.go": false},
		"a.go":                {"a.go": true, "axgo": false},
	} {
		excepted := exceptions([]string{glob})
		for path, want := range cases {
			if got := excepted(path); got != want {
				t.Errorf("%q against %q: excepted %v, want %v", path, glob, got, want)
			}
		}
	}
}

func TestDetectReadsNothingItWasNotGiven(t *testing.T) {
	contract := full(t)
	if findings := contract.Detect(nil); findings != nil {
		t.Fatalf("no index, no findings: %+v", findings)
	}
	var none *Contract
	if findings := none.Detect(indexOf()); findings != nil {
		t.Fatalf("no contract, no findings: %+v", findings)
	}
	judgement := &Contract{Schema: SchemaV1, Summary: "s", Rules: []Rule{*contract.Rule("STORE-MAINT-001")}}
	if findings := judgement.Detect(indexOf(source{path: "a.go", language: "go", imports: []string{"database/sql"}, calls: []string{"sql.Open"}})); findings != nil {
		t.Fatalf("a rule with no detect clause finds nothing: %+v", findings)
	}
}

// A call outside every function is on its file, and is found like any other.
func TestDetectReadsCallsOutsideFunctions(t *testing.T) {
	contract := full(t)
	index := &basev1.SemanticIndex{
		State:              basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE,
		FileCallsProjected: true,
		Files: []*basev1.SemanticFile{{
			Path: "app/db.py", Language: "python", Imports: []string{"psycopg"},
			Calls: []*basev1.SemanticUse{{Name: "psycopg.connect", Location: &basev1.SemanticLocation{Path: "app/db.py", StartLine: 3, StartColumn: 14}}},
		}},
	}
	want := []Finding{{RuleID: "STORE-CONN-001", Severity: SeverityError, Language: "python", Kind: FindingCall, Symbol: "psycopg.connect", Path: "app/db.py", Line: 3, Column: 14}}
	if findings := contract.Detect(index); !reflect.DeepEqual(findings, want) {
		t.Fatalf("got  %+v\nwant %+v", findings, want)
	}
	if unread := contract.Unread(index); len(unread) != 0 {
		t.Fatalf("an index that projected file calls leaves nothing unread: %v", unread)
	}
}

// An index whose analyzer did not project calls outside functions leaves
// those places unread, and says so only to a contract that could have
// matched something there.
func TestUnreadSaysWhenInitializersWereNotProjected(t *testing.T) {
	contract := full(t)
	old := func(language string) *basev1.SemanticIndex {
		return &basev1.SemanticIndex{State: basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE, Files: []*basev1.SemanticFile{{Path: "a", Language: language}}}
	}
	if unread := contract.Unread(old("go")); len(unread) != 1 || !strings.Contains(unread[0], "calls outside functions and methods") {
		t.Fatalf("a go clause forbids a call and go initializers went unread: %v", unread)
	}
	// The full contract has no clause for rust, so nothing it could match
	// was missed in a rust-only service.
	if unread := contract.Unread(old("rust")); len(unread) != 0 {
		t.Fatalf("no clause for the language, nothing unread: %v", unread)
	}
	// A contract that forbids only imports reads no call at all.
	importsOnly := &Contract{Schema: SchemaV1, Summary: "s", Rules: []Rule{{
		ID: "X-Y-1", Title: "t", Severity: SeverityError, Since: "1.0.0", Rationale: "r", Do: "d",
		Detect: []Detect{{Language: "go", ForbidImport: []string{"github.com/lib/pq"}}},
	}}}
	if unread := importsOnly.Unread(old("go")); len(unread) != 0 {
		t.Fatalf("imports are always read: %v", unread)
	}
	var none *Contract
	if none.Unread(old("go")) != nil || contract.Unread(nil) != nil {
		t.Fatal("nothing given, nothing unread")
	}
}

// bindings writes the import bindings an analyzer that reads them projects:
// "pg=github.com/jackc/pgx/v5/pgxpool" binds pg, "=database/sql" binds the
// package's own name, "_=…" nothing, ".=…" its members unqualified, and
// "cp=asyncpg:create_pool" the one member create_pool as cp.
func bindings(file source, declared []string, written ...string) *basev1.SemanticIndex {
	index := indexOf(file)
	index.Files[0].ImportBindingsProjected = true
	for _, spec := range written {
		local, target, _ := strings.Cut(spec, "=")
		path, member, _ := strings.Cut(target, ":")
		binding := &basev1.SemanticImportBinding{Kind: basev1.SemanticImportBindingKind_SEMANTIC_IMPORT_BINDING_KIND_LOCAL, Local: local, Path: path, Member: member}
		switch local {
		case "":
			binding.Kind = basev1.SemanticImportBindingKind_SEMANTIC_IMPORT_BINDING_KIND_PACKAGE_NAME
		case "_":
			binding.Kind, binding.Local = basev1.SemanticImportBindingKind_SEMANTIC_IMPORT_BINDING_KIND_BLANK, ""
		case ".":
			binding.Kind, binding.Local = basev1.SemanticImportBindingKind_SEMANTIC_IMPORT_BINDING_KIND_UNQUALIFIED, ""
		}
		index.Files[0].ImportBindings = append(index.Files[0].ImportBindings, binding)
		index.Files[0].Imports = append(index.Files[0].Imports, path)
	}
	for _, name := range declared {
		index.Symbols = append(index.Symbols, &basev1.SemanticSymbol{Name: name, Location: &basev1.SemanticLocation{Path: file.path}})
	}
	return index
}

// With the file's import bindings, a call is matched by what it calls, not by
// how it is spelled: an alias is found, and a local value spelled like the
// package is not the package.
func TestACallResolvesThroughTheFilesImportBindings(t *testing.T) {
	const pgxpool = "github.com/jackc/pgx/v5/pgxpool"
	for name, c := range map[string]struct {
		forbidden, language string
		calls               []string
		bindings            []string
		declared            []string
		names               map[string]string
		found               bool
	}{
		"an unaliased go import":                 {forbidden: pgxpool + ".New", language: "go", calls: []string{"pgxpool.New"}, bindings: []string{"=" + pgxpool}, found: true},
		"a go alias":                             {forbidden: pgxpool + ".New", language: "go", calls: []string{"pg.New"}, bindings: []string{"pg=" + pgxpool}, found: true},
		"the ordinary name beside a go alias":    {forbidden: pgxpool + ".New", language: "go", calls: []string{"pgxpool.New"}, bindings: []string{"pg=" + pgxpool}},
		"a go alias of another package":          {forbidden: pgxpool + ".New", language: "go", calls: []string{"pg.New"}, bindings: []string{"pg=example.com/own/pg", "=" + pgxpool}},
		"a go dot import":                        {forbidden: "database/sql.Open", language: "go", calls: []string{"Open"}, bindings: []string{".=database/sql"}, found: true},
		"a go dot import, the file's own Open":   {forbidden: "database/sql.Open", language: "go", calls: []string{"Open"}, bindings: []string{".=database/sql"}, declared: []string{"Open"}},
		"two go dot imports":                     {forbidden: "database/sql.Open", language: "go", calls: []string{"Open"}, bindings: []string{".=database/sql", ".=example.com/own/db"}},
		"a go blank import binds nothing":        {forbidden: "database/sql.Open", language: "go", calls: []string{"sql.Open", "Open"}, bindings: []string{"_=database/sql"}},
		"two go imports of one ordinary name":    {forbidden: "database/sql.Open", language: "go", calls: []string{"sql.Open"}, bindings: []string{"=database/sql", "=example.com/own/sql"}},
		"the owner's declared name":              {forbidden: "example.com/store/libs/go.NewFactory", language: "go", calls: []string{"store.NewFactory"}, bindings: []string{"=example.com/store/libs/go"}, names: map[string]string{"example.com/store/libs/go": "store"}, found: true},
		"a method on a value":                    {forbidden: "database/sql.Open", language: "go", calls: []string{"s.sql.Open"}, bindings: []string{"=database/sql"}},
		"a python module":                        {forbidden: "psycopg.connect", language: "python", calls: []string{"psycopg.connect"}, bindings: []string{"psycopg=psycopg"}, found: true},
		"import X as Y":                          {forbidden: "asyncpg.create_pool", language: "python", calls: []string{"pg.create_pool"}, bindings: []string{"pg=asyncpg"}, found: true},
		"from X import f as g":                   {forbidden: "asyncpg.create_pool", language: "python", calls: []string{"cp"}, bindings: []string{"cp=asyncpg:create_pool"}, found: true},
		"from X import f":                        {forbidden: "psycopg.connect", language: "python", calls: []string{"connect"}, bindings: []string{"connect=psycopg:connect"}, found: true},
		"from X import submodule":                {forbidden: "asyncpg.pool.create_pool", language: "python", calls: []string{"pool.create_pool"}, bindings: []string{"pool=asyncpg:pool"}, found: true},
		"a dotted call through its parent":       {forbidden: "asyncpg.pool.create_pool", language: "python", calls: []string{"asyncpg.pool.create_pool"}, bindings: []string{"asyncpg=asyncpg"}, found: true},
		"the module's name beside its alias":     {forbidden: "asyncpg.create_pool", language: "python", calls: []string{"asyncpg.create_pool"}, bindings: []string{"pg=asyncpg"}},
		"from X import *":                        {forbidden: "psycopg.connect", language: "python", calls: []string{"connect"}, bindings: []string{".=psycopg"}, found: true},
		"from X import *, the file's own def":    {forbidden: "psycopg.connect", language: "python", calls: []string{"connect"}, bindings: []string{".=psycopg"}, declared: []string{"connect"}},
		"a name rebound to two modules":          {forbidden: "asyncpg.create_pool", language: "python", calls: []string{"pg.create_pool"}, bindings: []string{"pg=asyncpg", "pg=example.pg"}},
		"another function of the bound member":   {forbidden: "asyncpg.create_pool", language: "python", calls: []string{"cp"}, bindings: []string{"cp=asyncpg:connect"}},
		"an unbound bare call is the file's own": {forbidden: "psycopg.connect", language: "python", calls: []string{"connect"}, bindings: []string{"psycopg=psycopg"}},
	} {
		contract := &Contract{Schema: SchemaV1, Summary: "s", Rules: []Rule{{
			ID: "X-Y-1", Title: "t", Severity: SeverityError, Since: "1.0.0", Rationale: "r", Do: "d",
			Detect: []Detect{{Language: c.language, ForbidCall: []string{c.forbidden}, Names: c.names}},
		}}}
		if err := contract.Validate(); err != nil {
			t.Fatalf("%s: the case's own contract is invalid: %v", name, err)
		}
		findings := contract.Detect(bindings(source{path: "a/file", language: c.language, calls: c.calls}, c.declared, c.bindings...))
		if got := len(findings) > 0; got != c.found {
			t.Errorf("%s: found %v, want %v (%+v)", name, got, c.found, findings)
		}
	}
}

// The false positive the bindings remove: a consumer imports the owner's
// library under an alias and holds a local value named like the library's
// package. postgres.Open is that value's method, not the library's function;
// pg.Open is the library's. Without bindings the spelling was all there was
// to go on, so the value was reported and the alias missed.
func TestALocalValueSpelledLikeThePackageIsNotThePackage(t *testing.T) {
	const library = "github.com/example/postgres"
	contract := &Contract{Schema: SchemaV1, Summary: "s", Rules: []Rule{{
		ID: "X-Y-1", Title: "t", Severity: SeverityError, Since: "1.0.0", Rationale: "r", Do: "d",
		Detect: []Detect{{Language: "go", ForbidCall: []string{library + ".Open"}}},
	}}}
	file := source{path: "a.go", language: "go", imports: []string{library}, calls: []string{"postgres.Open", "pg.Open"}}
	want := []Finding{call("X-Y-1", "go", library+".Open", "a.go", 11)}
	if findings := contract.Detect(bindings(source{path: file.path, language: file.language, calls: file.calls}, nil, "pg="+library)); !reflect.DeepEqual(findings, want) {
		t.Fatalf("with bindings: got %+v\nwant %+v", findings, want)
	}
	// The same source through an index without bindings is matched as it
	// always was: by the spelling.
	old := []Finding{call("X-Y-1", "go", library+".Open", "a.go", 10)}
	if findings := contract.Detect(indexOf(file)); !reflect.DeepEqual(findings, old) {
		t.Fatalf("without bindings: got %+v\nwant %+v", findings, old)
	}
}

// What an index missed is a gap only where one of the contract's clauses
// could have matched: unread code in a language it names, or a file whose
// name does not say what it holds.
func TestUnreadCountsOnlyWhatAClauseCouldHaveMatchedIn(t *testing.T) {
	contract := full(t) // clauses for go and python
	degraded := basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_DEGRADED
	index := func(languages []string, issues ...string) *basev1.SemanticIndex {
		out := &basev1.SemanticIndex{State: degraded, FileCallsProjected: true, Languages: languages}
		for _, path := range issues {
			out.Issues = append(out.Issues, &basev1.SemanticIssue{Code: "unsupported_source", Path: path, Message: "unread"})
		}
		return out
	}
	for name, c := range map[string]struct {
		index *basev1.SemanticIndex
		want  []string
	}{
		"data only":                    {index([]string{"go"}, "notes.txt", "case.golden", "schema.sql", "stub.pyi", "py.typed", ".env.example", "sheet.xlsx", "rows.jsonl", "doc.docx"), nil},
		"code in another language":     {index([]string{"go"}, "main.rb", "Dockerfile"), nil},
		"unread go":                    {index([]string{"go"}, "notes.txt", "store/big.go"), []string{"the semantic index is SEMANTIC_INDEX_STATE_DEGRADED", "store/big.go: unread"}},
		"unread python":                {index(nil, "app/broken.py"), []string{"the semantic index is SEMANTIC_INDEX_STATE_DEGRADED", "app/broken.py: unread"}},
		"a name that says nothing":     {index([]string{"go"}, "scripts/start"), []string{"the semantic index is SEMANTIC_INDEX_STATE_DEGRADED", "scripts/start: unread"}},
		"no file named, no language":   {index(nil), []string{"the semantic index is SEMANTIC_INDEX_STATE_DEGRADED"}},
		"no file named, a target":      {index([]string{"python"}), []string{"the semantic index is SEMANTIC_INDEX_STATE_DEGRADED"}},
		"no file named, other targets": {index([]string{"rust"}), nil},
	} {
		if got := contract.Unread(c.index); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
	textOnly := &Contract{Schema: SchemaV1, Summary: "s", Rules: []Rule{{ID: "X-Y-1", Title: "t", Severity: SeverityError, Since: "1.0.0", Rationale: "r", Do: "d"}}}
	if got := textOnly.Unread(index(nil, "store/big.go", "scripts/start")); got != nil {
		t.Fatalf("a contract that detects nothing misses nothing: %q", got)
	}
}
