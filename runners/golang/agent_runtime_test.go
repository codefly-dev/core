package golang

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
)

func TestGoAgentSettingsRejectEscapingSourceDir(t *testing.T) {
	for _, sourceDir := range []string{"../outside", "/absolute", `nested\windows`} {
		settings := &GoAgentSettings{SourceDir: sourceDir}
		if err := settings.Validate(); err == nil {
			t.Errorf("Validate(%q) succeeded", sourceDir)
		}
	}
	for _, sourceDir := range []string{"", ".", "cmd/server"} {
		settings := &GoAgentSettings{SourceDir: sourceDir}
		if err := settings.Validate(); err != nil {
			t.Errorf("Validate(%q): %v", sourceDir, err)
		}
	}
}

func TestCreateRunnerRejectsNilAndEscapingInputs(t *testing.T) {
	ctx := context.Background()
	if _, err := CreateRunner(ctx, nil, RunnerConfig{}); err == nil {
		t.Fatal("nil runtime context succeeded")
	}
	if _, err := CreateRunner(ctx, resources.NewRuntimeContextNative(), RunnerConfig{}); err == nil {
		t.Fatal("nil settings succeeded")
	}
	if _, err := CreateRunner(ctx, resources.NewRuntimeContextNative(), RunnerConfig{
		Settings: &GoAgentSettings{SourceDir: "../outside"},
	}); err == nil {
		t.Fatal("escaping source dir succeeded")
	}
}

func TestGoTestArgs_BoundsPackageParallelism(t *testing.T) {
	args := buildTestArgs(TestOptions{})
	if joined := strings.Join(args, " "); !strings.Contains(joined, " -p 4 ") {
		t.Fatalf("default package parallelism is not bounded: %q", joined)
	}

	args = buildTestArgs(TestOptions{ExtraArgs: []string{"-p=1"}})
	if got := args[len(args)-1]; got != "-p=1" {
		t.Fatalf("explicit package parallelism override = %q, want -p=1", got)
	}
}

func TestGoTestArgs_DisablesSuccessfulResultCaching(t *testing.T) {
	args := strings.Join(buildTestArgs(TestOptions{}), " ")
	if !strings.Contains(args, " -count=1 ") {
		t.Fatalf("each Test RPC must execute exactly once: %q", args)
	}
}

func TestGoTestArgs_OwnsExplicitDefaultTimeout(t *testing.T) {
	defaultArgs := strings.Join(buildTestArgs(TestOptions{}), " ")
	if !strings.Contains(defaultArgs, " -timeout 30m ") {
		t.Fatalf("default test timeout is not explicit: %q", defaultArgs)
	}

	overrideArgs := strings.Join(buildTestArgs(TestOptions{Timeout: "90m"}), " ")
	if !strings.Contains(overrideArgs, " -timeout 90m ") {
		t.Fatalf("typed test timeout override was not honored: %q", overrideArgs)
	}
}

func TestGoTestArgs_CoverageOptIn(t *testing.T) {
	cases := []struct {
		name     string
		opt      TestOptions
		wantCov  bool
		wantRace bool
	}{
		{"default: no cover", TestOptions{}, false, false},
		{"coverage only", TestOptions{Coverage: true}, true, false},
		{"race only", TestOptions{Race: true}, false, true},
		{"coverage + race", TestOptions{Coverage: true, Race: true}, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := buildTestArgs(tc.opt)
			joined := strings.Join(args, " ")
			if got := strings.Contains(joined, " -cover"); got != tc.wantCov {
				t.Errorf("args=%q: -cover present=%v, want=%v", joined, got, tc.wantCov)
			}
			if got := strings.Contains(joined, " -race"); got != tc.wantRace {
				t.Errorf("args=%q: -race present=%v, want=%v", joined, got, tc.wantRace)
			}
		})
	}
}

func TestGoTestArgs_FailFastOptIn(t *testing.T) {
	defaultArgs := strings.Join(buildTestArgs(TestOptions{}), " ")
	if strings.Contains(defaultArgs, " -failfast") {
		t.Fatalf("fail-fast must remain opt-in: %q", defaultArgs)
	}

	failFastArgs := strings.Join(buildTestArgs(TestOptions{FailFast: true}), " ")
	if !strings.Contains(failFastArgs, " -failfast") {
		t.Fatalf("typed fail-fast was not mapped to go test: %q", failFastArgs)
	}
}

func TestGoTestArgs_TargetAndVerbose(t *testing.T) {
	args := buildTestArgs(TestOptions{Target: "./handlers", Verbose: true})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, " -v") {
		t.Errorf("-v should be present: %q", joined)
	}
	if !strings.HasSuffix(joined, " ./handlers") {
		t.Errorf("target ./handlers should be the last arg: %q", joined)
	}
	if strings.Contains(joined, " -run") {
		t.Errorf("package path target should NOT trigger -run: %q", joined)
	}
}

func TestGoTestArgs_TargetPattern(t *testing.T) {
	args := buildTestArgs(TestOptions{Target: "TestFoo.*"})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, " -run TestFoo.*") {
		t.Errorf("non-path target should map to -run: %q", joined)
	}
	if !strings.HasSuffix(joined, " ./...") {
		t.Errorf("pkg should default to ./... when target is a pattern: %q", joined)
	}
}

func TestGoTestArgs_SingleFilter(t *testing.T) {
	args := buildTestArgs(TestOptions{Filters: []string{"TestAuth"}})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, " -run TestAuth") {
		t.Errorf("single filter should map to bare -run TestAuth: %q", joined)
	}
}

func TestGoTestArgs_MultipleFilters(t *testing.T) {
	args := buildTestArgs(TestOptions{Filters: []string{"TestAuth", "TestAPI"}})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, " -run (TestAuth|TestAPI)") {
		t.Errorf("multi filter should OR-join into -run regex: %q", joined)
	}
}

func TestGoTestArgs_FiltersOverrideTargetPattern(t *testing.T) {
	// When both Target (name pattern) and Filters are given, only Filters
	// drive -run — Target's name-pattern back-compat falls away. Target
	// as a package path still scopes the package though.
	args := buildTestArgs(TestOptions{Target: "TestFoo", Filters: []string{"TestBar"}})
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "-run TestFoo") {
		t.Errorf("target name-pattern should be ignored when filters present: %q", joined)
	}
	if !strings.Contains(joined, "-run TestBar") {
		t.Errorf("filters should drive -run when both set: %q", joined)
	}
}

func TestGoTestArgs_PackageTargetWithFilters(t *testing.T) {
	// Package-path Target + Filters — Target scopes packages, Filters
	// scope test names. Both should appear.
	args := buildTestArgs(TestOptions{Target: "./pkg/auth", Filters: []string{"TestLogin"}})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "-run TestLogin") {
		t.Errorf("filter should be present: %q", joined)
	}
	if !strings.HasSuffix(joined, " ./pkg/auth") {
		t.Errorf("package target should be the last positional arg: %q", joined)
	}
}

func TestGoTestArgs_ExtraArgs(t *testing.T) {
	// Verbatim passthrough — arrives after the package, in order.
	args := buildTestArgs(TestOptions{ExtraArgs: []string{"-count=3", "-shuffle=on"}})
	joined := strings.Join(args, " ")
	if !strings.HasSuffix(joined, "./... -count=3 -shuffle=on") {
		t.Errorf("extra args should follow the package, in order: %q", joined)
	}
}

func TestGoTestWorkDirUsesNearestModuleRoot(t *testing.T) {
	root := t.TempDir()
	cmdDir := filepath.Join(root, "cmd", "server")
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		t.Fatalf("mkdir cmd dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/app\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	if got := goTestWorkDir(cmdDir); got != root {
		t.Fatalf("goTestWorkDir(%q) = %q, want %q", cmdDir, got, root)
	}
}

func TestGoTestWorkDirFallsBackWithoutModule(t *testing.T) {
	root := t.TempDir()
	cmdDir := filepath.Join(root, "cmd", "server")
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		t.Fatalf("mkdir cmd dir: %v", err)
	}

	if got := goTestWorkDir(cmdDir); got != cmdDir {
		t.Fatalf("goTestWorkDir(%q) = %q, want %q", cmdDir, got, cmdDir)
	}
}

// TestRunGoTestsStandaloneModuleIgnoresParentWorkspace is the regression for
// generated services living in a repository that already has a go.work. A
// standalone service (with-workspace=false) must be tested from its own
// go.mod even when the parent workspace has not opted that new module in.
func TestRunGoTestsStandaloneModuleIgnoresParentWorkspace(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	standalone := filepath.Join(root, "standalone")
	included := filepath.Join(root, "included")
	for _, dir := range []string{standalone, included} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	files := map[string]string{
		filepath.Join(root, "go.work"):               "go 1.24.0\nuse ./included\n",
		filepath.Join(included, "go.mod"):            "module example.com/included\ngo 1.24.0\n",
		filepath.Join(standalone, "go.mod"):          "module example.com/standalone\ngo 1.24.0\n",
		filepath.Join(standalone, "service_test.go"): "package standalone\n\nimport \"testing\"\n\nfunc TestGeneratedService(t *testing.T) {}\n",
	}
	for name, contents := range files {
		if err := os.WriteFile(name, []byte(contents), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	env, err := NewNativeGoRunner(ctx, root, "standalone")
	if err != nil {
		t.Fatalf("new native runner: %v", err)
	}
	env.WithWorkspace(false)
	summary, err := RunGoTests(ctx, env, standalone, nil)
	if err != nil {
		t.Fatalf("RunGoTests: %v (summary: %+v)", err, summary)
	}
	if summary.Passed != 1 || summary.Failed != 0 {
		t.Fatalf("summary = %+v, want one passing test", summary)
	}
	if summary.Structured == nil || len(summary.Structured.Suites) != 1 {
		t.Fatalf("structured summary = %+v, want one package suite", summary.Structured)
	}
	if !strings.Contains(summary.RawOutput, `"Test":"TestGeneratedService"`) {
		t.Fatalf("raw output does not contain the executed test event: %q", summary.RawOutput)
	}
}

func TestRunGoTestsExecutesEveryInvocation(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}))
	t.Cleanup(server.Close)

	root := t.TempDir()
	files := map[string]string{
		filepath.Join(root, "go.mod"): "module example.com/cacheproof\n\ngo 1.24.0\n",
		filepath.Join(root, "cacheproof_test.go"): fmt.Sprintf(`package cacheproof

import (
	"net/http"
	"testing"
)

func TestInvocationReachesCounter(t *testing.T) {
	response, err := http.Get(%q)
	if err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
}
`, server.URL),
	}
	for name, contents := range files {
		if err := os.WriteFile(name, []byte(contents), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	ctx := context.Background()
	env, err := NewNativeGoRunner(ctx, root, ".")
	if err != nil {
		t.Fatalf("new native runner: %v", err)
	}
	env.WithWorkspace(false)
	for attempt := 1; attempt <= 2; attempt++ {
		execution, err := RunGoTests(ctx, env, root, nil)
		if err != nil {
			t.Fatalf("RunGoTests attempt %d: %v (execution: %+v)", attempt, err, execution)
		}
		if execution.Passed != 1 || execution.Failed != 0 {
			t.Fatalf("attempt %d execution = %+v, want one passing test", attempt, execution)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("test binary invocation count = %d, want 2; a successful Test RPC result was reused from Go's cache", got)
	}
}

func TestRunGoTestsFailFastStopsWholeProcessTree(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	for _, dir := range []string{filepath.Join(root, "aaa"), filepath.Join(root, "zzz")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	// The slow package says it is running (its pid) and, a minute later, that
	// it was left to finish. The failing package fails only once the slow one
	// is running.
	//
	// It used to fail at once, and the test then slept nine seconds and
	// checked that the slow package had not finished. But a package that
	// fails at once usually fails before the other has even been built, so
	// there was no slow process to stop and nothing for the wait to observe:
	// the test passed whether or not fail-fast reaches the other package's
	// process.
	started := filepath.Join(root, "slow-test-started")
	marker := filepath.Join(root, "slow-test-completed")
	files := map[string]string{
		filepath.Join(root, "go.mod"): "module example.com/failfast\n\ngo 1.24.0\n",
		filepath.Join(root, "aaa", "failure_test.go"): fmt.Sprintf(`package aaa

import (
	"os"
	"testing"
	"time"
)

func TestFailureOnceTheOtherPackageRuns(t *testing.T) {
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(%q); err == nil {
			t.Fatal("stop now")
		}
	}
	t.Fatal("the slow package never started")
}
`, started),
		filepath.Join(root, "zzz", "slow_test.go"): fmt.Sprintf(`package zzz

import (
	"os"
	"strconv"
	"testing"
	"time"
)

func TestSlowPackage(t *testing.T) {
	// Written under another name first: the reader must never see half a pid.
	if err := os.WriteFile(%[1]q+".tmp", []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(%[1]q+".tmp", %[1]q); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Minute)
	if err := os.WriteFile(%[2]q, []byte("too late"), 0o644); err != nil {
		t.Fatal(err)
	}
}
`, started, marker),
	}
	for name, contents := range files {
		if err := os.WriteFile(name, []byte(contents), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	// Two packages at a time whatever the machine: with one, the slow package
	// is never started while the failing one waits for it.
	t.Setenv("GOFLAGS", "-p=2")

	env, err := NewNativeGoRunner(ctx, root, ".")
	if err != nil {
		t.Fatalf("new native runner: %v", err)
	}
	env.WithWorkspace(false)
	execution, _ := RunGoTests(ctx, env, root, nil, TestOptions{FailFast: true})
	if execution == nil || execution.Failed == 0 {
		t.Fatalf("execution = %+v, want the first failure preserved", execution)
	}

	recorded, err := os.ReadFile(started)
	if err != nil {
		t.Fatalf("the slow package was not running when the failure came, so nothing was there to stop: %v", err)
	}
	pid, err := strconv.Atoi(string(recorded))
	if err != nil {
		t.Fatalf("slow package pid %q: %v", recorded, err)
	}
	slow, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("find slow package process %d: %v", pid, err)
	}
	// The slow package's test binary must be gone, well inside the minute it
	// would otherwise sleep: this is the process fail-fast has to reach.
	gone := false
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if err := slow.Signal(syscall.Signal(0)); err != nil {
			gone = true
			break
		}
	}
	if !gone {
		_ = slow.Kill()
		t.Fatalf("the slow package's test binary (pid %d) survived fail-fast", pid)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("slow package completed after fail-fast: stat error=%v", err)
	}
}

func TestCombineRunRegex(t *testing.T) {
	cases := []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{}, ""},
		{[]string{"TestA"}, "TestA"},
		{[]string{"TestA", "TestB"}, "(TestA|TestB)"},
		{[]string{"TestA", "TestB", "TestC"}, "(TestA|TestB|TestC)"},
	}
	for _, tc := range cases {
		if got := combineRunRegex(tc.in); got != tc.want {
			t.Errorf("combineRunRegex(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestStreamingTestWriter_EmitsEvents feeds realistic `go test -json`
// output through StreamingTestWriter and asserts the callback fires
// once per structured event in order. Non-JSON lines are buffered but
// NOT surfaced — some runners emit leading stderr (e.g. "=== RUN ..."
// from older toolchains) which we don't want as spurious events.
func TestStreamingTestWriter_EmitsEvents(t *testing.T) {
	input := []string{
		`{"Action":"run","Package":"pkg","Test":"TestA"}`,
		`{"Action":"output","Package":"pkg","Test":"TestA","Output":"--- PASS: TestA\n"}`,
		`{"Action":"pass","Package":"pkg","Test":"TestA","Elapsed":0.02}`,
		`garbage not-json line that should not crash us`,
		`{"Action":"fail","Package":"pkg","Test":"TestB","Elapsed":0.05}`,
	}

	var mu sync.Mutex
	var got []string
	w := &StreamingTestWriter{
		OnEvent: func(ev TestEvent) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, ev.Action+":"+ev.Test)
		},
	}
	for _, line := range input {
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}

	wantEvents := []string{
		"run:TestA",
		"output:TestA",
		"pass:TestA",
		"fail:TestB",
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != len(wantEvents) {
		t.Fatalf("event count: got %d (%v), want %d", len(got), got, len(wantEvents))
	}
	for i, want := range wantEvents {
		if got[i] != want {
			t.Errorf("event[%d]: got %q, want %q", i, got[i], want)
		}
	}

	// The buffered output should still contain every line (including the
	// garbage one) so the end-of-run summary parse doesn't miss anything.
	captured := w.LineCapture.String()
	for _, line := range input {
		if !strings.Contains(captured, line) {
			t.Errorf("buffer missing line: %s", line)
		}
	}
}

func TestParseTestJSON_PackageFailurePreservesOutput(t *testing.T) {
	raw := strings.Join([]string{
		`{"Action":"start","Package":"example.com/app/pkg"}`,
		`{"Action":"output","Package":"example.com/app/pkg","Output":"# example.com/app/pkg\n"}`,
		`{"Action":"output","Package":"example.com/app/pkg","Output":"pkg/main.go:3:2: no required module provides package example.com/missing\n"}`,
		`{"Action":"fail","Package":"example.com/app/pkg","Elapsed":0.01}`,
	}, "\n")

	summary := ParseTestJSON(raw)
	if summary.Run != 1 || summary.Failed != 1 {
		t.Fatalf("summary Run=%d Failed=%d, want 1/1", summary.Run, summary.Failed)
	}
	if len(summary.Failures) != 1 {
		t.Fatalf("failure count = %d, want 1: %#v", len(summary.Failures), summary.Failures)
	}
	if !strings.Contains(summary.Failures[0], "no required module provides package") {
		t.Fatalf("package failure output was not preserved:\n%s", summary.Failures[0])
	}
}

func TestParseTestJSON_BuildFailurePreservesImportPathOutput(t *testing.T) {
	raw := strings.Join([]string{
		`{"ImportPath":"./pkg/bench","Action":"build-output","Output":"# ./pkg/bench\n"}`,
		`{"ImportPath":"./pkg/bench","Action":"build-output","Output":"stat /workspace/code/cmd/server/pkg/bench: directory not found\n"}`,
		`{"ImportPath":"./pkg/bench","Action":"build-fail"}`,
		`{"Action":"start","Package":"./pkg/bench"}`,
		`{"Action":"output","Package":"./pkg/bench","Output":"FAIL\t./pkg/bench [setup failed]\n"}`,
		`{"Action":"fail","Package":"./pkg/bench","Elapsed":0,"FailedBuild":"./pkg/bench"}`,
	}, "\n")

	summary := ParseTestJSON(raw)
	if summary.Run != 1 || summary.Failed != 1 {
		t.Fatalf("summary Run=%d Failed=%d, want 1/1", summary.Run, summary.Failed)
	}
	if len(summary.Failures) != 1 {
		t.Fatalf("failure count = %d, want 1: %#v", len(summary.Failures), summary.Failures)
	}
	if !strings.Contains(summary.Failures[0], "directory not found") {
		t.Fatalf("build failure output was not preserved:\n%s", summary.Failures[0])
	}
}

func TestParseTestJSON_DoesNotDoubleCountPackageFailureAfterTestFailure(t *testing.T) {
	raw := strings.Join([]string{
		`{"Action":"run","Package":"example.com/app/pkg","Test":"TestBroken"}`,
		`{"Action":"output","Package":"example.com/app/pkg","Test":"TestBroken","Output":"expected true, got false\n"}`,
		`{"Action":"fail","Package":"example.com/app/pkg","Test":"TestBroken","Elapsed":0.01}`,
		`{"Action":"output","Package":"example.com/app/pkg","Output":"FAIL\n"}`,
		`{"Action":"fail","Package":"example.com/app/pkg","Elapsed":0.01}`,
	}, "\n")

	summary := ParseTestJSON(raw)
	if summary.Run != 1 || summary.Failed != 1 {
		t.Fatalf("summary Run=%d Failed=%d, want 1/1", summary.Run, summary.Failed)
	}
	if len(summary.Failures) != 1 {
		t.Fatalf("failure count = %d, want 1: %#v", len(summary.Failures), summary.Failures)
	}
	if !strings.Contains(summary.Failures[0], "TestBroken") {
		t.Fatalf("test failure missing test name:\n%s", summary.Failures[0])
	}
}

// TestWriteLastTestOutput_PersistsRawJSON exercises the post-mortem
// dump path. The file ends up at <cacheDir>/last-test.json and contains
// the full raw stream — debug surface for failed runs.
func TestWriteLastTestOutput_PersistsRawJSON(t *testing.T) {
	dir := t.TempDir()
	raw := `{"Action":"pass","Test":"X"}` + "\n" + `{"Action":"fail","Test":"Y"}` + "\n"

	if err := writeLastTestOutput(dir, raw); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "last-test.json"))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != raw {
		t.Errorf("content mismatch:\n got: %q\nwant: %q", string(got), raw)
	}
	// Atomic write should leave no .tmp file behind.
	if _, err := os.Stat(filepath.Join(dir, "last-test.json.tmp")); err == nil {
		t.Error(".tmp file should be renamed away after write")
	}
}

// TestWriteLastTestOutput_OverwritesPreviousRun confirms second run
// replaces first — operators should always see the LATEST test, not
// have to dig through history files.
func TestWriteLastTestOutput_OverwritesPreviousRun(t *testing.T) {
	dir := t.TempDir()
	if err := writeLastTestOutput(dir, "first\n"); err != nil {
		t.Fatal(err)
	}
	if err := writeLastTestOutput(dir, "second\n"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "last-test.json"))
	if string(got) != "second\n" {
		t.Errorf("got %q, want second", string(got))
	}
}

// TestWriteLastTestOutput_CreatesMissingDirectory removes the burden on
// callers to mkdir the cache location — this helper handles it so the
// debug dump never silently disappears because of a forgotten setup
// step.
func TestWriteLastTestOutput_CreatesMissingDirectory(t *testing.T) {
	parent := t.TempDir()
	deep := filepath.Join(parent, "a", "b", "c")
	if err := writeLastTestOutput(deep, "x\n"); err != nil {
		t.Fatalf("write into nested missing dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(deep, "last-test.json")); err != nil {
		t.Errorf("expected file to exist: %v", err)
	}
}

// TestStreamingTestWriter_NilCallbackIsSafe allows using the type for
// buffering only (equivalent to LineCapture) without requiring a sink.
func TestStreamingTestWriter_NilCallbackIsSafe(t *testing.T) {
	w := &StreamingTestWriter{OnEvent: nil}
	if _, err := w.Write([]byte(`{"Action":"pass","Test":"X"}`)); err != nil {
		t.Fatalf("Write with nil OnEvent: %v", err)
	}
	if w.LineCapture.String() == "" {
		t.Error("expected line to be buffered even without callback")
	}
}

// TestSetGoRuntimeContext pins the Go plugin's LOCAL-FIRST resolution order
// (native → nix → container) and the host-vs-container hint semantics. The
// availability probes are indirected as package vars, so each row drives an
// exact (hasGo, hasNix) host without touching the real machine.
func TestSetGoRuntimeContext(t *testing.T) {
	origGo, origNix := goToolchainAvailable, nixBackendAvailable
	t.Cleanup(func() { goToolchainAvailable, nixBackendAvailable = origGo, origNix })

	rc := func(kind string) *basev1.RuntimeContext { return &basev1.RuntimeContext{Kind: kind} }

	cases := []struct {
		name   string
		in     *basev1.RuntimeContext
		hasGo  bool
		hasNix bool
		want   string
	}{
		// Explicit container is the only hard pin honored here (Docker isolation).
		{"explicit container honored even with go present", rc(resources.RuntimeContextContainer), true, true, resources.RuntimeContextContainer},

		// Host-based hints all resolve local-first. The regression that broke
		// `codefly run` without Docker: a global `nix` default with the Go
		// toolchain present must run NATIVE, not nix (no flake → no hard fail).
		{"nix hint, go present -> native (the fix)", rc(resources.RuntimeContextNix), true, true, resources.RuntimeContextNative},
		{"native hint, go present -> native", rc(resources.RuntimeContextNative), true, false, resources.RuntimeContextNative},
		{"free hint, go present -> native", rc(resources.RuntimeContextFree), true, true, resources.RuntimeContextNative},
		{"empty hint, go present -> native", rc(""), true, false, resources.RuntimeContextNative},
		{"nil context, go present -> native", nil, true, true, resources.RuntimeContextNative},

		// No local Go: fall to nix when available, else container.
		{"no go, nix available -> nix", rc(resources.RuntimeContextNix), false, true, resources.RuntimeContextNix},
		{"no go, no nix -> container", rc(resources.RuntimeContextNative), false, false, resources.RuntimeContextContainer},
		{"nil, no go, no nix -> container", nil, false, false, resources.RuntimeContextContainer},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			goToolchainAvailable = func() bool { return c.hasGo }
			nixBackendAvailable = func() bool { return c.hasNix }
			got := SetGoRuntimeContext(c.in)
			if got == nil || got.Kind != c.want {
				t.Fatalf("SetGoRuntimeContext(%v) [go=%v nix=%v] = %v, want %s", c.in, c.hasGo, c.hasNix, got, c.want)
			}
		})
	}
}
