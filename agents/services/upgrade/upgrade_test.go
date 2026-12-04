package upgrade

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/codefly-dev/core/languages/pythondeps"
)

func TestDiffMods(t *testing.T) {
	before := map[string]string{
		"github.com/foo/bar":   "v1.2.3",
		"github.com/baz/qux":   "v0.1.0",
		"github.com/no/change": "v2.0.0",
	}
	after := map[string]string{
		"github.com/foo/bar":   "v1.2.5", // bumped
		"github.com/baz/qux":   "v0.1.0", // unchanged
		"github.com/no/change": "v2.0.0",
		"github.com/new/dep":   "v0.0.1", // added (treated as a change from "")
	}
	got := diffMods(before, after)
	sort.Slice(got, func(i, j int) bool { return got[i].Package < got[j].Package })
	want := []*builderv1.UpgradeChange{
		{Package: "github.com/foo/bar", From: "v1.2.3", To: "v1.2.5"},
		{Package: "github.com/new/dep", From: "", To: "v0.0.1"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("diffMods mismatch:\n got: %+v\nwant: %+v", got, want)
	}
}

// `go get -u=patch` refuses a module with no required version, so a package
// the module does not require yet, and one naming its own version, are
// fetched without the semver flag; the ones already required are bumped
// under it.
func TestGoGetCommandsAddWhatIsNotRequiredYet(t *testing.T) {
	required := map[string]string{
		"github.com/foo/bar":    "v1.2.3",
		"github.com/jackc/pgx":  "v3.0.0",
		"golang.org/x/net":      "v0.30.0",
		"github.com/foo/barbaz": "v0.1.0",
	}
	for name, tc := range map[string]struct {
		opts     Options
		commands [][]string
		added    []string
	}{
		"everything, patch": {
			opts:     Options{},
			commands: [][]string{{"get", "-u=patch", "./..."}},
		},
		"everything, major": {
			opts:     Options{IncludeMajor: true},
			commands: [][]string{{"get", "-u", "./..."}},
		},
		"one already required": {
			opts:     Options{Only: []string{"github.com/foo/bar"}},
			commands: [][]string{{"get", "-u=patch", "github.com/foo/bar"}},
		},
		"a package inside a required module": {
			opts:     Options{Only: []string{"golang.org/x/net/http2"}},
			commands: [][]string{{"get", "-u=patch", "golang.org/x/net/http2"}},
		},
		// github.com/jackc/pgx/v5 is another module than github.com/jackc/pgx:
		// a major version has its own path, and it is not required yet.
		"a new module": {
			opts:     Options{Only: []string{"github.com/jackc/pgx/v5"}},
			commands: [][]string{{"get", "github.com/jackc/pgx/v5"}},
			added:    []string{"github.com/jackc/pgx/v5"},
		},
		"a new module at a version": {
			opts:     Options{Only: []string{"github.com/new/dep@v1.4.0"}},
			commands: [][]string{{"get", "github.com/new/dep@v1.4.0"}},
			added:    []string{"github.com/new/dep"},
		},
		"a required module at a version is fetched, not added": {
			opts:     Options{Only: []string{"github.com/foo/bar@v1.2.9"}},
			commands: [][]string{{"get", "github.com/foo/bar@v1.2.9"}},
		},
		"a name that only shares a prefix is not required": {
			opts:     Options{Only: []string{"github.com/foo/barista"}},
			commands: [][]string{{"get", "github.com/foo/barista"}},
			added:    []string{"github.com/foo/barista"},
		},
		"mixed, major": {
			opts: Options{IncludeMajor: true, Only: []string{"github.com/foo/bar", "github.com/new/dep", "golang.org/x/net"}},
			commands: [][]string{
				{"get", "-u", "github.com/foo/bar", "golang.org/x/net"},
				{"get", "github.com/new/dep"},
			},
			added: []string{"github.com/new/dep"},
		},
	} {
		commands, added := goGetCommands(tc.opts, required)
		if !reflect.DeepEqual(commands, tc.commands) || !reflect.DeepEqual(added, tc.added) {
			t.Errorf("%s:\n commands %v (want %v)\n added %v (want %v)", name, commands, tc.commands, added, tc.added)
		}
	}
}

func TestInOnly(t *testing.T) {
	if !inOnly("foo", nil) {
		t.Error("empty only should pass everything")
	}
	if !inOnly("foo", []string{"bar", "foo"}) {
		t.Error("foo should be allowed when in list")
	}
	if inOnly("baz", []string{"bar", "foo"}) {
		t.Error("baz should be blocked when not in list")
	}
}

func TestParseNpmOutdatedSupportsWorkspaceArrays(t *testing.T) {
	out := []byte(`{
		"react": [
			{"current":"19.2.4","wanted":"19.2.4","latest":"19.2.7","dependent":"app"},
			{"current":"19.2.4","wanted":"19.2.7","latest":"19.2.7","dependent":"ui"}
		],
		"next": {"current":"16.2.9","wanted":"16.2.10","latest":"16.2.10"}
	}`)
	entries, err := parseNpmOutdated(out)
	if err != nil {
		t.Fatal(err)
	}
	if got := entries["react"][0]; got.Current != "19.2.4" || got.Wanted != "19.2.4" || got.Latest != "19.2.7" || got.Dependent != "app" {
		t.Fatalf("react = %+v", got)
	}
	if got := entries["next"][0]; got.Current != "16.2.9" || got.Wanted != "16.2.10" {
		t.Fatalf("next = %+v", got)
	}
}

func TestNpmLatestInstallGroupsAreAtomicAndWorkspaceAware(t *testing.T) {
	entries := map[string][]npmOutdatedEntry{
		"react-dom": {{Current: "19.2.4", Latest: "19.2.7", Dependent: "app"}},
		"react": {
			{Current: "19.2.4", Latest: "19.2.7", Dependent: "app"},
			{Current: "19.2.4", Latest: "19.2.7", Dependent: "ui"},
		},
		"typescript": {{Current: "5.9.3", Latest: "7.0.0", Dependent: "app"}},
	}
	got := npmLatestInstallGroups(entries, []string{"react", "react-dom"}, map[string]string{"ui": "@scope/ui"})
	want := []npmInstallGroup{
		{Workspace: "@scope/ui", Packages: []string{"react@latest"}},
		{Packages: []string{"react-dom@latest", "react@latest"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("groups = %v, want %v", got, want)
	}
}

func TestMergeUpgradeChangesKeepsWorkspaceOnlyChanges(t *testing.T) {
	planned := []*builderv1.UpgradeChange{
		{Package: "react", From: "19.2.7", To: "19.2.8"},
		{Package: "react-dom", From: "19.2.7", To: "19.2.8"},
	}
	observed := []*builderv1.UpgradeChange{
		{Package: "react-dom", From: "19.2.7", To: "19.2.9"},
	}
	want := []*builderv1.UpgradeChange{
		{Package: "react", From: "19.2.7", To: "19.2.8"},
		{Package: "react-dom", From: "19.2.7", To: "19.2.9"},
	}
	if got := mergeUpgradeChanges(observed, planned); !reflect.DeepEqual(got, want) {
		t.Fatalf("changes = %v, want %v", got, want)
	}
}

func TestMajorOf(t *testing.T) {
	cases := map[string]string{
		"5.4.5":   "5",
		"1.0.0a1": "1",
		"":        "",
		"abc":     "",
		"16":      "16",
		"latest":  "",
	}
	for in, want := range cases {
		if got := majorOf(in); got != want {
			t.Errorf("majorOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseUvLockUpdates(t *testing.T) {
	report := "Using CPython 3.12.7\nResolved 3 packages in 12ms\nUpdate idna v3.3 -> v3.20, v3.21\nUpdated Django v4.2.0 -> v5.0.1\nAdd new-dep v1.0.0\n"
	got := parseUvLockUpdates(report)
	if len(got) != 2 || got[0].Package != "idna" || got[0].From != "3.3" || got[0].To != "3.20, 3.21" ||
		got[1].Package != "Django" || got[1].From != "4.2.0" || got[1].To != "5.0.1" {
		t.Fatalf("parseUvLockUpdates = %+v", got)
	}
	if crossesMajor(got[0]) || !crossesMajor(got[1]) {
		t.Fatalf("crossesMajor: idna=%v django=%v, want false/true", crossesMajor(got[0]), crossesMajor(got[1]))
	}
}

func TestPythonRefusesRequirementFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte("django==4.2.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Python(context.Background(), dir, Options{DryRun: true})
	if !errors.Is(err, pythondeps.ErrRequirementFiles) || !strings.Contains(err.Error(), "requirements.txt") {
		t.Fatalf("Python = %v, want a requirements-file refusal", err)
	}
}

// TestPythonUpgradesTheUvLock runs real uv against PyPI: a project locked at
// idna 3.3 (published 2021) is offered the newest 3.x by a dry run that
// leaves uv.lock untouched, then re-locked to exactly that version.
func TestPythonUpgradesTheUvLock(t *testing.T) {
	if !have("uv") {
		t.Fatal("uv is required for Python dependency upgrades")
	}
	dir := t.TempDir()
	pyproject := "[project]\nname = \"demo\"\nversion = \"0.1.0\"\nrequires-python = \">=3.9\"\ndependencies = [\"idna\"]\n"
	if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte(pyproject), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := uvLock(context.Background(), dir, "--exclude-newer", "2022-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	// Lift the cutoff the lock recorded so the upgrade can see newer releases.
	if _, err := uvLock(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, "uv.lock"))
	if err != nil || !strings.Contains(string(before), "name = \"idna\"\nversion = \"3.3\"") {
		t.Fatalf("fixture lock does not pin idna 3.3 (err=%v):\n%s", err, before)
	}

	plan, err := Python(context.Background(), dir, Options{DryRun: true, Only: []string{"idna"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Changes) != 1 || plan.Changes[0].Package != "idna" || plan.Changes[0].From != "3.3" || crossesMajor(plan.Changes[0]) {
		t.Fatalf("dry-run changes = %+v, want idna 3.3 -> newest 3.x", plan.Changes)
	}
	if after, _ := os.ReadFile(filepath.Join(dir, "uv.lock")); string(after) != string(before) {
		t.Fatal("a dry run rewrote uv.lock")
	}

	applied, err := Python(context.Background(), dir, Options{Only: []string{"idna"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(applied.Changes) != 1 || applied.Changes[0].To != plan.Changes[0].To {
		t.Fatalf("applied changes = %+v, want %+v", applied.Changes, plan.Changes)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "uv.lock"))
	for _, version := range strings.Split(plan.Changes[0].To, ", ") {
		if !strings.Contains(string(after), "name = \"idna\"\nversion = \""+version+"\"") {
			t.Fatalf("uv.lock does not pin idna %s:\n%s", version, after)
		}
	}
	if strings.Contains(string(after), "name = \"idna\"\nversion = \"3.3\"") {
		t.Fatalf("uv.lock still pins idna 3.3:\n%s", after)
	}
}

func TestPickBumpTag(t *testing.T) {
	tags := []string{"16.4.0", "16.3.5", "16.3.4", "15.8.0", "17.0.0", "alpine", "16-bookworm"}
	// patch+minor only: stay within major 16.
	if got := pickBumpTag("16.2.1", tags, false); got != "16.4.0" {
		t.Errorf("patch+minor pick: got %q want 16.4.0", got)
	}
	// include_major: pick highest semver overall.
	if got := pickBumpTag("16.2.1", tags, true); got != "17.0.0" {
		t.Errorf("major pick: got %q want 17.0.0", got)
	}
	// non-semver tags excluded.
	if got := pickBumpTag("alpine", tags, true); got != "17.0.0" {
		// majorOf("alpine") = "" so currentMajor restriction is dropped
		t.Errorf("non-semver current: got %q want 17.0.0", got)
	}
}

func TestSplitImage(t *testing.T) {
	cases := []struct{ in, repo, tag string }{
		{"postgres:16", "library/postgres", "16"},
		{"redis", "library/redis", "latest"},
		{"ghcr.io/codefly-dev/proto:0.0.9", "ghcr.io/codefly-dev/proto", "0.0.9"},
	}
	for _, c := range cases {
		repo, tag := splitImage(c.in)
		if repo != c.repo || tag != c.tag {
			t.Errorf("splitImage(%q) = (%q, %q), want (%q, %q)", c.in, repo, tag, c.repo, c.tag)
		}
	}
}

// A dependency declared at an exact version can never move under `npm update`,
// which only resolves inside the declared range. `pkg@version` moves it.
func TestNpmSelectedInstallsMoveAnExactPin(t *testing.T) {
	names, selected := splitNpmOnly([]string{"react", "next@16.4.6", "@scope/ui@2.0.0"})
	if !reflect.DeepEqual(names, []string{"react"}) {
		t.Fatalf("names = %v", names)
	}
	if !reflect.DeepEqual(selected, map[string]string{"next": "16.4.6", "@scope/ui": "2.0.0"}) {
		t.Fatalf("selected = %v", selected)
	}

	manifests := []npmManifest{
		{Declared: map[string]string{"next": "16.3.6", "@scope/ui": "^1.4.0"}},
		{Workspace: "@scope/site", Declared: map[string]string{"next": "~16.3.6"}},
	}
	groups, changes, err := npmSelectedInstalls(selected, manifests)
	if err != nil {
		t.Fatal(err)
	}
	wantGroups := []npmInstallGroup{
		{Workspace: "@scope/site", Packages: []string{"next@16.4.6"}, Save: "~"},
		{Packages: []string{"@scope/ui@2.0.0"}, Save: "^"},
		{Packages: []string{"next@16.4.6"}, Save: npmSaveExact},
	}
	if !reflect.DeepEqual(groups, wantGroups) {
		t.Fatalf("groups = %+v, want %+v", groups, wantGroups)
	}
	wantChanges := []*builderv1.UpgradeChange{
		{Package: "@scope/ui", From: "1.4.0", To: "2.0.0"},
		{Package: "next", From: "16.3.6", To: "16.4.6"},
	}
	if !reflect.DeepEqual(changes, wantChanges) {
		t.Fatalf("changes = %v, want %v", changes, wantChanges)
	}
	if got := wantGroups[2].installArgs(); !reflect.DeepEqual(got, []string{"install", "next@16.4.6", "--save-exact"}) {
		t.Fatalf("exact install = %v", got)
	}
	if got := wantGroups[0].installArgs(); !reflect.DeepEqual(got, []string{"install", "next@16.4.6", "--save-prefix=~", "--workspace", "@scope/site"}) {
		t.Fatalf("workspace install = %v", got)
	}
}

func TestNpmSelectedInstallsRefuseWhatIsNotDeclared(t *testing.T) {
	_, _, err := npmSelectedInstalls(map[string]string{"left-pad": "1.3.0"}, []npmManifest{{Declared: map[string]string{"next": "16.3.6"}}})
	if err == nil || !strings.Contains(err.Error(), "left-pad") {
		t.Fatalf("err = %v, want a refusal naming left-pad", err)
	}
}

func TestNpmSelectedInstallsSkipWhatIsAlreadyThere(t *testing.T) {
	groups, changes, err := npmSelectedInstalls(map[string]string{"next": "16.4.6"}, []npmManifest{{Declared: map[string]string{"next": "16.4.6"}}})
	if err != nil || len(groups) != 0 || len(changes) != 0 {
		t.Fatalf("groups = %v changes = %v err = %v, want nothing", groups, changes, err)
	}
}
