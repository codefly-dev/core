package usage

import (
	"regexp"
	"sort"
	"strings"

	"github.com/codefly-dev/core/code"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
)

// The two kinds of finding, one per detect clause field.
const (
	// FindingCall is a call a rule forbids.
	FindingCall = "call"
	// FindingImport is an import a rule forbids.
	FindingImport = "import"
)

// Finding is one place in a consumer where a rule's detect clause matched.
type Finding struct {
	// RuleID is the rule that matched; the rule itself carries what to tell
	// whoever wrote the code.
	RuleID string `json:"rule_id"`
	// Severity is the rule's severity when it matched.
	Severity string `json:"severity"`
	// Language is the language of the file and of the clause.
	Language string `json:"language"`
	// Kind is FindingCall or FindingImport.
	Kind string `json:"kind"`
	// Symbol is the forbidden symbol, as the contract spells it.
	Symbol string `json:"symbol"`
	// Path is the file, relative to the root the index was taken from.
	Path string `json:"path"`
	// Line and Column locate a call, 1-based. They are zero for an import:
	// the index records which modules a file imports, not where.
	Line   int32 `json:"line,omitempty"`
	Column int32 `json:"column,omitempty"`
}

// Detect reports every place in a consumer's source where one of the
// contract's detect clauses matches. The source is read through its semantic
// index — the body-free projection a language agent already produces — so
// this function parses no language and reads no file.
//
// It reports what it can be sure of and nothing else:
//
//   - An import matches when a file imports the forbidden package or module,
//     or anything beneath it.
//   - A call matches when it resolves, through the file's import bindings
//     (SemanticFile.import_bindings), to the forbidden function: pg.New with
//     import pg "github.com/jackc/pgx/v5/pgxpool" is
//     github.com/jackc/pgx/v5/pgxpool.New, and cp() with
//     from asyncpg import create_pool as cp is asyncpg.create_pool. A Go
//     import without an alias binds its package's own name, which the file
//     does not state: the name the clause declares for it (Detect.Names), or
//     else the path's last element (pgxpool, pgx for …/pgx/v5).
//
// A qualifier that no import binds is a local value, not the package, and is
// not matched even when it is spelled like the package's name. A qualifier
// two imports could bind is ambiguous and missed. An unqualified call reaches
// an unqualified import (import . "…"; from X import *) only when the file has
// one such import and does not declare the name itself. Missed, never guessed:
// a finding that might be the consumer's own function would teach people to
// stop reading findings. An owner that needs the module kept out entirely says
// so with forbid-import, which has no such gap.
//
// A file whose analyzer did not project its bindings (an index built before
// they existed, or a language the analyzer reads no bindings for) is matched
// the way the bindings replaced: the file imports what owns the function and
// calls it the way that import is ordinarily named, or the name the clause
// declares; a call through an alias or of a name imported on its own is then
// missed, and a qualifier another import of the file is also ordinarily
// written as is ambiguous.
//
// A call is found wherever it sits: inside a function or method, or outside
// every one of them, in a module's top-level statements or a package-level
// initializer. The second kind is only there to find when the index's
// analyzer projected it; Unread says when it did not.
//
// A file matching one of the rule's except-paths is skipped for that rule.
// Findings are sorted by path, position, rule and symbol.
func (contract *Contract) Detect(index *basev1.SemanticIndex) []Finding {
	if contract == nil || index == nil {
		return nil
	}
	// A call is on the function or method it sits in, or, outside every one
	// of them, on its file: a module's top-level statements and a
	// package-level initializer are read like any other code.
	calls := map[string][]*basev1.SemanticUse{}
	for _, symbol := range index.GetSymbols() {
		for _, call := range symbol.GetCalls() {
			if path := call.GetLocation().GetPath(); path != "" {
				calls[path] = append(calls[path], call)
			}
		}
	}
	for _, file := range index.GetFiles() {
		calls[file.GetPath()] = append(calls[file.GetPath()], file.GetCalls()...)
	}
	// What a file declares itself, so an unqualified call of one of its own
	// functions is never taken for a member of an unqualified import.
	declared := map[string]map[string]bool{}
	for _, symbol := range index.GetSymbols() {
		path := symbol.GetLocation().GetPath()
		if declared[path] == nil {
			declared[path] = map[string]bool{}
		}
		declared[path][symbol.GetName()] = true
	}
	var findings []Finding
	for _, rule := range contract.Rules {
		if len(rule.Detect) == 0 {
			continue
		}
		excepted := exceptions(rule.ExceptPaths)
		for _, file := range index.GetFiles() {
			clause := rule.Detects(file.GetLanguage())
			if clause == nil || excepted(file.GetPath()) {
				continue
			}
			finding := Finding{RuleID: rule.ID, Severity: rule.Severity, Language: clause.Language, Path: file.GetPath()}
			for _, forbidden := range clause.ForbidImport {
				if imports(file, forbidden) {
					found := finding
					found.Kind, found.Symbol = FindingImport, forbidden
					findings = append(findings, found)
				}
			}
			var resolve func(call string) string
			if file.GetImportBindingsProjected() {
				resolve = resolver(file, clause.Names, declared[file.GetPath()])
			}
			for _, forbidden := range clause.ForbidCall {
				var matches func(call string) bool
				if resolve != nil {
					matches = func(call string) bool { return resolve(call) == forbidden }
				} else {
					matches = guessed(file, clause.Names, forbidden)
				}
				seen := map[[2]int32]bool{}
				for _, call := range calls[file.GetPath()] {
					at := [2]int32{call.GetLocation().GetStartLine(), call.GetLocation().GetStartColumn()}
					if seen[at] || !matches(call.GetName()) {
						continue
					}
					seen[at] = true
					found := finding
					found.Kind, found.Symbol, found.Line, found.Column = FindingCall, forbidden, at[0], at[1]
					findings = append(findings, found)
				}
			}
		}
	}
	sort.SliceStable(findings, func(i, j int) bool {
		a, b := findings[i], findings[j]
		switch {
		case a.Path != b.Path:
			return a.Path < b.Path
		case a.Line != b.Line:
			return a.Line < b.Line
		case a.Column != b.Column:
			return a.Column < b.Column
		case a.RuleID != b.RuleID:
			return a.RuleID < b.RuleID
		}
		return a.Symbol < b.Symbol
	})
	return findings
}

// Unread reports the places Detect could not look in this index for this
// contract, one sentence each, so that finding nothing is never mistaken for
// there being nothing. It is empty when every place one of the contract's
// detect clauses could match was read.
//
// A place is a gap only for a contract that could have matched in it:
//
//   - A file the analyzer could not read (SemanticIndex.issues) is a gap when
//     it holds code in a language one of the contract's clauses names, judged
//     by its name (code.SourceLanguages). A file without code — data, text,
//     documents, fixtures, binaries — is never one, and neither is source in
//     a language no clause names. A file whose name does not say what it
//     holds may be a script in any language, so it is a gap for every
//     contract that detects anything.
//   - An index that is not complete and names no file it missed is a gap
//     when the languages it found include one a clause names, or when it
//     found none, so cannot say.
//   - An index whose analyzer did not project the calls outside functions
//     and methods (SemanticIndex.file_calls_projected) leaves module and
//     package initializers unread, which matters only to a forbid-call clause
//     for a language the index holds.
//
// When any of the first two is reported, the index's state comes first.
func (contract *Contract) Unread(index *basev1.SemanticIndex) []string {
	if contract == nil || index == nil {
		return nil
	}
	targets := map[string]bool{}
	for i := range contract.Rules {
		for _, clause := range contract.Rules[i].Detect {
			targets[clause.Language] = true
		}
	}
	if len(targets) == 0 {
		return nil
	}
	found := map[string]bool{}
	for _, file := range index.GetFiles() {
		found[file.GetLanguage()] = true
	}
	for _, language := range index.GetLanguages() {
		found[language] = true
	}
	var unread []string
	for _, issue := range index.GetIssues() {
		if couldMatchIn(issue.GetPath(), targets) {
			unread = append(unread, issue.GetPath()+": "+issue.GetMessage())
		}
	}
	if state := index.GetState(); state != basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE {
		unknown := len(index.GetIssues()) == 0 && (len(found) == 0 || anyOf(found, targets))
		if len(unread) > 0 || unknown {
			unread = append([]string{"the semantic index is " + state.String()}, unread...)
		}
	}
	if !index.GetFileCallsProjected() {
		for i := range contract.Rules {
			for _, clause := range contract.Rules[i].Detect {
				if len(clause.ForbidCall) > 0 && found[clause.Language] {
					return append(unread, "calls outside functions and methods (module top-level statements, package-level initializers, class bodies) were not read: the plugin's analyzer does not project them")
				}
			}
		}
	}
	return unread
}

// couldMatchIn is whether a clause for one of the target languages could
// have matched in the file at path.
func couldMatchIn(path string, targets map[string]bool) bool {
	languages, known := code.SourceLanguages(path)
	if !known {
		return true
	}
	for _, language := range languages {
		if targets[language] {
			return true
		}
	}
	return false
}

func anyOf(found, targets map[string]bool) bool {
	for language := range found {
		if targets[language] {
			return true
		}
	}
	return false
}

// separators are what joins the parts of a package or module path, in the
// languages a clause may name.
var separators = []string{"/", ".", "::"}

// beneath is whether imported is forbidden itself or something under it.
func beneath(imported, forbidden string) bool {
	if imported == forbidden {
		return true
	}
	for _, separator := range separators {
		if strings.HasPrefix(imported, forbidden+separator) {
			return true
		}
	}
	return false
}

func imports(file *basev1.SemanticFile, forbidden string) bool {
	for _, imported := range file.GetImports() {
		if beneath(imported, forbidden) {
			return true
		}
	}
	return false
}

// reaches is whether a file imports what owns a function: the owner itself,
// or a parent module through which a dotted call reaches it (import asyncpg,
// then asyncpg.pool.create_pool).
func reaches(file *basev1.SemanticFile, owner string) bool {
	for _, imported := range file.GetImports() {
		if imported == owner || strings.HasPrefix(owner, imported+".") {
			return true
		}
	}
	return false
}

// splitCall divides a forbidden call into what owns the function and the
// function. The contract's rules guarantee the last separator is there.
func splitCall(symbol string) (owner, function string) {
	at := strings.LastIndexAny(symbol, ".:")
	return symbol[:at], symbol[at+1:]
}

var (
	// majorVersion is the path element Go appends for a module's major
	// version, which is not the package's name.
	majorVersion = regexp.MustCompile(`^v[0-9]+$`)
	// versionSuffix is the gopkg.in spelling of the same thing.
	versionSuffix = regexp.MustCompile(`\.v[0-9]+$`)
)

// guessed matches a call the way an index without import bindings allows:
// the file imports what owns the function, and the call is written the way
// that import is ordinarily named, or the name the clause declares for it.
// A spelling another import of the file shares is ambiguous and missed.
func guessed(file *basev1.SemanticFile, names map[string]string, forbidden string) func(call string) bool {
	owner, function := splitCall(forbidden)
	if !reaches(file, owner) {
		return func(string) bool { return false }
	}
	written := spellings(owner, function)
	if name := names[owner]; name != "" {
		// The owner said what its package is called: that is the
		// spelling, and the path's last element is not.
		written = map[string]bool{name + "." + function: true}
	}
	// Another import of the file that is ordinarily written the same way
	// makes the call ambiguous: postgres.NewStore may be the consumer's own
	// package named postgres. Ambiguous is missed, never reported.
	for _, imported := range file.GetImports() {
		if imported == owner {
			continue
		}
		for spelling := range spellings(imported, function) {
			delete(written, spelling)
		}
	}
	return func(call string) bool { return written[call] }
}

// resolver turns a call as written into what it calls, through the file's
// import bindings: pg.New, with pg bound to github.com/jackc/pgx/v5/pgxpool,
// is github.com/jackc/pgx/v5/pgxpool.New; cp(), with cp bound to member
// create_pool of asyncpg, is asyncpg.create_pool. It returns "" for a call it
// cannot attribute to exactly one import: a qualifier no import binds is a
// local value (a variable named like the package is not the package), and a
// qualifier two imports could bind is ambiguous. Neither is ever guessed.
//
// A Go import without an alias binds its package's declared name, which the
// file does not state; it is the name the clause declares for the path
// (names), or else the path's ordinary name.
func resolver(file *basev1.SemanticFile, names map[string]string, declared map[string]bool) func(call string) string {
	explicit := map[string]map[string]bool{}
	implicit := map[string]map[string]bool{}
	var unqualified []string
	bind := func(into map[string]map[string]bool, name, target string) {
		if into[name] == nil {
			into[name] = map[string]bool{}
		}
		into[name][target] = true
	}
	for _, binding := range file.GetImportBindings() {
		target := binding.GetPath()
		if member := binding.GetMember(); member != "" {
			target += "." + member
		}
		switch binding.GetKind() {
		case basev1.SemanticImportBindingKind_SEMANTIC_IMPORT_BINDING_KIND_LOCAL:
			bind(explicit, binding.GetLocal(), target)
		case basev1.SemanticImportBindingKind_SEMANTIC_IMPORT_BINDING_KIND_PACKAGE_NAME:
			name := names[binding.GetPath()]
			if name == "" {
				name, _ = packageName(binding.GetPath())
			}
			if name != "" {
				bind(implicit, name, target)
			}
		case basev1.SemanticImportBindingKind_SEMANTIC_IMPORT_BINDING_KIND_UNQUALIFIED:
			unqualified = append(unqualified, target)
		}
	}
	only := func(targets map[string]bool) string {
		if len(targets) != 1 {
			return ""
		}
		for target := range targets {
			return target
		}
		return ""
	}
	return func(call string) string {
		head, rest, qualified := strings.Cut(call, ".")
		target := only(explicit[head])
		if target == "" && len(explicit[head]) == 0 {
			target = only(implicit[head])
		}
		if target != "" {
			if qualified {
				return target + "." + rest
			}
			return target
		}
		// An unqualified call reaches an unqualified import's member only
		// when that import is the file's one such and the file does not
		// declare the name itself.
		if !qualified && len(explicit[head]) == 0 && len(implicit[head]) == 0 && len(unqualified) == 1 && !declared[call] {
			return unqualified[0] + "." + call
		}
		return ""
	}
}

// spellings are the ways a call of owner's function is ordinarily written
// when owner is imported without an alias: by the owner's last path element
// (pgxpool.New), and by its whole dotted path (asyncpg.pool.create_pool).
func spellings(owner, function string) map[string]bool {
	out := map[string]bool{}
	if !strings.Contains(owner, "/") {
		out[owner+"."+function] = true
	}
	if name, ok := packageName(owner); ok {
		out[name+"."+function] = true
	}
	return out
}

// packageName is the name a package or module is ordinarily written by when
// imported without an alias: its last path element, without a major-version
// element (…/pgx/v5 is pgx) or a gopkg.in version suffix (yaml.v3 is yaml).
// A Go path element with a dot that is not a version (example.com/a.b) names
// its package by convention only, and has no ordinary name.
func packageName(owner string) (string, bool) {
	parts := strings.Split(owner, "/")
	local := parts[len(parts)-1]
	if majorVersion.MatchString(local) && len(parts) > 1 {
		local = parts[len(parts)-2]
	}
	local = versionSuffix.ReplaceAllString(local, "")
	if at := strings.LastIndex(local, "."); at >= 0 && strings.Contains(owner, "/") {
		return "", false
	} else if at >= 0 {
		local = local[at+1:]
	}
	return local, true
}

// exceptions compiles a rule's except-paths into one test. A glob is matched
// against the whole path: "**" crosses directories, "*" and "?" do not.
func exceptions(globs []string) func(path string) bool {
	patterns := make([]*regexp.Regexp, 0, len(globs))
	for _, glob := range globs {
		patterns = append(patterns, globPattern(glob))
	}
	return func(path string) bool {
		for _, pattern := range patterns {
			if pattern.MatchString(path) {
				return true
			}
		}
		return false
	}
}

func globPattern(glob string) *regexp.Regexp {
	var out strings.Builder
	out.WriteString("^")
	for i := 0; i < len(glob); i++ {
		switch {
		case strings.HasPrefix(glob[i:], "**/"):
			out.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(glob[i:], "**"):
			out.WriteString(".*")
			i++
		case glob[i] == '*':
			out.WriteString("[^/]*")
		case glob[i] == '?':
			out.WriteString("[^/]")
		default:
			out.WriteString(regexp.QuoteMeta(string(glob[i])))
		}
	}
	out.WriteString("$")
	return regexp.MustCompile(out.String())
}
