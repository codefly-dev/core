//go:build !skip_infra

package dockerrun_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/shared"

	"github.com/codefly-dev/core/wool"

	"github.com/codefly-dev/core/runners/base"
	"github.com/codefly-dev/core/runners/dockerrun"
)

func requireDocker(t *testing.T) {
	t.Helper()
	if !dockerrun.DockerEngineRunning(context.Background()) {
		t.Fatal("Docker is not running; bring it up or run with -tags skip_infra to exclude")
	}
}

func TestNewDockerEnvironment(t *testing.T) {
	requireDocker(t)
	wool.SetGlobalLogLevel(wool.DEBUG)
	ctx := context.Background()
	name := fmt.Sprintf("test-%d", time.Now().UnixMilli())
	env, err := dockerrun.NewDockerHeadlessEnvironment(ctx, resources.NewDockerImage("redis:7.2.4-alpine"), name)
	require.NoError(t, err)
	defer func() {
		err = env.Shutdown(ctx)
		require.NoError(t, err)
		deleted, err := env.ContainerDeleted()
		require.NoError(t, err)
		require.True(t, deleted)
	}()

	d := shared.NewSliceWriter()
	output := shared.NewSignalWriter(d)

	env.WithOutput(output)

	err = env.Init(ctx)
	require.NoError(t, err)

	// Check that the redis binary is there
	err = env.WithBinary("redis-server")
	require.NoError(t, err)

	err = env.WithBinary("nooooo")
	require.Error(t, err)

	timeout := time.NewTimer(3 * time.Second)

	for {
		select {
		case <-output.Signal():
			err = env.Stop(ctx)
			require.NoError(t, err)
			testOutput(t, d)
			return
		case <-timeout.C:
			// One second has passed
			t.Fatal("timeout")
		}

	}
}

func testOutput(t *testing.T, data *shared.SliceWriter) {
	// Data has been written to the output. Modern Redis (7.x) can emit
	// operator warnings (e.g. the Linux memory-overcommit nag) BEFORE
	// the startup banner, so the "Redis is starting" and "Redis version="
	// lines aren't guaranteed to land at indexes 0 and 1 anymore. Scan
	// the whole captured output instead of asserting positions.
	//
	// Snapshot under lock — the docker stdcopy goroutine may still be
	// draining the last buffered line when Stop returns.
	snap := data.Snapshot()
	require.True(t, len(snap) > 1, "expected multiple log lines, got %d", len(snap))
	joined := strings.Join(snap, "\n")
	require.Contains(t, joined, "Redis is starting")
	require.Contains(t, joined, "Redis version=")
}

func TestDockerEnvironmentWithPauseAndProcesses(t *testing.T) {
	requireDocker(t)
	wool.SetGlobalLogLevel(wool.DEBUG)
	ctx := context.Background()

	name := fmt.Sprintf("test-%d", time.Now().UnixMilli())
	env, err := dockerrun.NewDockerEnvironment(ctx, resources.NewDockerImage("alpine:3.19.1"), shared.Must(shared.SolvePath("testdata")), name)
	require.NoError(t, err)

	defer func() {
		err = env.Shutdown(ctx)
		require.NoError(t, err)
	}()

	env.WithPause()

	// Nothing created yet
	_, err = env.ContainerID()
	require.Error(t, err)

	err = env.Init(ctx)
	require.NoError(t, err)

	// Nothing created yet
	_, err = env.ContainerID()
	require.NoError(t, err)

	// Now, run something in it
	proc, err := env.NewProcess("ls")
	require.NoError(t, err)

	output := shared.NewSliceWriter()
	proc.WithOutput(output)

	err = proc.Run(ctx)
	require.NoError(t, err)

	require.False(t, shared.Must(proc.IsRunning(ctx)))

	// We should have an ID now
	id, err := env.ContainerID()
	require.NoError(t, err)

	require.Contains(t, output.Snapshot(), "good")
	require.Contains(t, output.Snapshot(), "crashing")

	id2, err := env.ContainerID()
	require.NoError(t, err)
	require.Equal(t, id, id2)

	// Now, run something in it
	proc, err = env.NewProcess("ls")
	require.NoError(t, err)
	output = shared.NewSliceWriter()
	proc.WithOutput(output)

	err = proc.Run(ctx)
	require.NoError(t, err)
	require.False(t, shared.Must(proc.IsRunning(ctx)))

	require.Contains(t, output.Snapshot(), "good")
	require.Contains(t, output.Snapshot(), "crashing")

	// Run a finite script
	proc, err = env.NewProcess("sh", "good/finite_counter.sh")
	require.NoError(t, err)
	output = shared.NewSliceWriter()
	proc.WithOutput(output)

	err = proc.Run(ctx)
	require.NoError(t, err)
	require.Contains(t, output.Snapshot(), "1")

	require.False(t, shared.Must(proc.IsRunning(ctx)))

	// Run an infinite script and stop it after 2 seconds
	proc, err = env.NewProcess("sh", "good/infinite_counter.sh")
	require.NoError(t, err)
	output = shared.NewSliceWriter()
	proc.WithOutput(output)

	err = proc.Start(ctx)
	require.NoError(t, err)

	require.True(t, shared.Must(proc.IsRunning(ctx)))

	wait := time.NewTimer(time.Second)
	<-wait.C
	err = proc.Stop(ctx)
	require.NoError(t, err)

	// Use Snapshot() — the docker stdcopy goroutine may still be draining
	// the last buffered line when Stop returns. Reading Data directly
	// races with SliceWriter.Write under -race.
	require.Contains(t, output.Snapshot(), "1")

	proc, err = env.NewProcess("sh", "good/finite_counter.sh")
	require.NoError(t, err)
	output = shared.NewSliceWriter()
	proc.WithOutput(output)

	err = proc.Run(ctx)
	require.NoError(t, err)
	require.Contains(t, output.Snapshot(), "1")

	require.False(t, shared.Must(proc.IsRunning(ctx)))
}

// TestDockerProcStdinStdout verifies bidirectional pipe communication.
// It starts `cat` in a container, writes to StdinPipe, and reads back
// from StdoutPipe to confirm echo.
func TestDockerProcStdinStdout(t *testing.T) {
	requireDocker(t)
	wool.SetGlobalLogLevel(wool.DEBUG)
	ctx := context.Background()

	name := fmt.Sprintf("test-stdin-%d", time.Now().UnixMilli())
	env, err := dockerrun.NewDockerEnvironment(ctx, resources.NewDockerImage("alpine:3.19.1"), shared.Must(shared.SolvePath("testdata")), name)
	require.NoError(t, err)
	defer func() {
		_ = env.Shutdown(ctx)
	}()

	env.WithPause()
	err = env.Init(ctx)
	require.NoError(t, err)

	proc, err := env.NewProcess("cat")
	require.NoError(t, err)

	stdinW, err := proc.StdinPipe()
	require.NoError(t, err)

	stdoutR, err := proc.StdoutPipe()
	require.NoError(t, err)

	err = proc.Start(ctx)
	require.NoError(t, err)

	// Write a few lines to stdin; cat should echo them back on stdout.
	messages := []string{"hello world", "line two", "goodbye"}
	go func() {
		for _, msg := range messages {
			_, _ = fmt.Fprintf(stdinW, "%s\n", msg)
		}
		stdinW.Close()
	}()

	// Read back from stdout
	scanner := bufio.NewScanner(stdoutR)
	var received []string
	for scanner.Scan() {
		received = append(received, scanner.Text())
	}

	require.Equal(t, messages, received, "cat should echo back every line")
}

// TestDockerProcStdoutPipeRawBytes verifies that StdoutPipe delivers raw
// bytes without newline stripping or line-by-line processing.
func TestDockerProcStdoutPipeRawBytes(t *testing.T) {
	requireDocker(t)
	wool.SetGlobalLogLevel(wool.DEBUG)
	ctx := context.Background()

	name := fmt.Sprintf("test-raw-%d", time.Now().UnixMilli())
	env, err := dockerrun.NewDockerEnvironment(ctx, resources.NewDockerImage("alpine:3.19.1"), shared.Must(shared.SolvePath("testdata")), name)
	require.NoError(t, err)
	defer func() {
		_ = env.Shutdown(ctx)
	}()

	env.WithPause()
	err = env.Init(ctx)
	require.NoError(t, err)

	// printf outputs exactly the bytes we specify, including embedded newlines
	proc, err := env.NewProcess("sh", "-c", `printf 'line1\nline2\nline3\n'`)
	require.NoError(t, err)

	stdoutR, err := proc.StdoutPipe()
	require.NoError(t, err)

	// Use Start (not Run) so we can read stdout concurrently.
	err = proc.Start(ctx)
	require.NoError(t, err)

	all, err := io.ReadAll(stdoutR)
	require.NoError(t, err)

	// Verify raw bytes: newlines must be preserved
	require.Equal(t, "line1\nline2\nline3\n", string(all))
}

// TestDockerProcWithoutPipes verifies that existing WithOutput behaviour
// still works when pipes are not used (backward compatibility).
func TestDockerProcWithoutPipes(t *testing.T) {
	requireDocker(t)
	wool.SetGlobalLogLevel(wool.DEBUG)
	ctx := context.Background()

	name := fmt.Sprintf("test-nopp-%d", time.Now().UnixMilli())
	env, err := dockerrun.NewDockerEnvironment(ctx, resources.NewDockerImage("alpine:3.19.1"), shared.Must(shared.SolvePath("testdata")), name)
	require.NoError(t, err)
	defer func() {
		_ = env.Shutdown(ctx)
	}()

	env.WithPause()
	err = env.Init(ctx)
	require.NoError(t, err)

	proc, err := env.NewProcess("echo", "hello from docker")
	require.NoError(t, err)

	output := shared.NewSliceWriter()
	proc.WithOutput(output)

	err = proc.Run(ctx)
	require.NoError(t, err)

	require.Contains(t, output.Snapshot(), "hello from docker")
}

// TestDockerProcPIDFileUmaskDoesNotLeak runs a real exec through the PID
// wrapper. The PID file stays owner-only and holds the PID of the process that
// ends up running, and a file that process creates gets the container's
// default umask (0644 under the usual 0022): the wrapper's 077 used to be inherited through exec, so
// everything a container process wrote (an npm install record, for one) was
// 0600 and unreadable by the host user of a bind mount.
func TestDockerProcPIDFileUmaskDoesNotLeak(t *testing.T) {
	requireDocker(t)
	wool.SetGlobalLogLevel(wool.DEBUG)
	ctx := context.Background()

	name := fmt.Sprintf("test-umask-%d", time.Now().UnixMilli())
	env, err := dockerrun.NewDockerEnvironment(ctx, resources.NewDockerImage("alpine:3.19.1"), shared.Must(shared.SolvePath("testdata")), name)
	require.NoError(t, err)
	defer func() {
		_ = env.Shutdown(ctx)
	}()

	env.WithPause()
	require.NoError(t, env.Init(ctx))

	// The baseline is what this engine gives an exec that does not go through
	// the wrapper (WaitOn skips it): 0022 on a stock Linux engine, 0000 on
	// some desktop engines. It only has to differ from the PID file's 0077.
	baselineOut := shared.NewSliceWriter()
	baselineProc, err := env.NewProcess("sh", "-c", "umask")
	require.NoError(t, err)
	baselineProc.WaitOn("sh")
	baselineProc.WithOutput(baselineOut)
	require.NoError(t, baselineProc.Run(ctx))
	baseline := strings.TrimSpace(strings.Join(baselineOut.Snapshot(), ""))
	mask, err := strconv.ParseUint(baseline, 8, 32)
	require.NoError(t, err, "container default umask %q", baseline)
	require.NotEqual(t, uint64(0o077), mask, "the container default umask equals the PID-file umask; this test cannot tell them apart")
	wantCreatedMode := fmt.Sprintf("%o", 0o666&^mask)

	// This is the first wrapped exec in a fresh container, so the glob matches exactly
	// its own PID file. The trailing sleep keeps the shell (PID "$$") alive
	// for FindPid.
	script := `echo "self=$$"
echo "recorded=$(cat /tmp/.codefly-exec-*.pid)"
echo "pidfile-mode=$(stat -c %a /tmp/.codefly-exec-*.pid)"
: > /tmp/created-by-command
echo "created-mode=$(stat -c %a /tmp/created-by-command)"
echo "umask=$(umask)"
echo done
sleep 30
:`
	proc, err := env.NewProcess("sh", "-c", script)
	require.NoError(t, err)
	output := shared.NewSliceWriter()
	proc.WithOutput(output)
	require.NoError(t, proc.Start(ctx))
	defer func() {
		_ = proc.Stop(ctx)
	}()

	values := map[string]string{}
	require.Eventually(t, func() bool {
		for _, line := range output.Snapshot() {
			for _, entry := range strings.Split(line, "\n") {
				entry = strings.TrimSpace(entry)
				if key, value, ok := strings.Cut(entry, "="); ok {
					values[key] = value
				}
				if entry == "done" {
					return true
				}
			}
		}
		return false
	}, 20*time.Second, 200*time.Millisecond, "the wrapped command did not report")

	require.Equal(t, "600", values["pidfile-mode"], "the PID file must stay owner-only")
	require.Equal(t, baseline, values["umask"], "the PID-file umask leaked into the command")
	require.Equal(t, wantCreatedMode, values["created-mode"], "a file the command creates must get the container's default umask")
	require.NotEmpty(t, values["self"])
	require.Equal(t, values["self"], values["recorded"], "the PID file must hold the PID of the process that ends up running")

	type pidFinder interface {
		FindPid(ctx context.Context) (int, error)
	}
	finder, ok := proc.(pidFinder)
	require.True(t, ok, "docker process exposes FindPid")
	pid, err := finder.FindPid(ctx)
	require.NoError(t, err)
	require.Equal(t, values["self"], fmt.Sprint(pid), "FindPid must resolve the running process from the PID file")
}

// TestDockerProcWaitReturnsExitError verifies Wait honors the Proc.Wait
// contract: nil for a clean exit, non-nil for a non-zero exit. The previous
// implementation polled IsRunning and could only ever return nil, so a
// supervisor Waiting on a crashed exec saw a clean exit.
func TestDockerProcWaitReturnsExitError(t *testing.T) {
	requireDocker(t)
	wool.SetGlobalLogLevel(wool.DEBUG)
	ctx := context.Background()

	name := fmt.Sprintf("test-wait-%d", time.Now().UnixMilli())
	env, err := dockerrun.NewDockerEnvironment(ctx, resources.NewDockerImage("alpine:3.19.1"), shared.Must(shared.SolvePath("testdata")), name)
	require.NoError(t, err)
	defer func() {
		_ = env.Shutdown(ctx)
	}()

	env.WithPause()
	require.NoError(t, env.Init(ctx))

	// Clean exit: Wait returns nil.
	clean, err := env.NewProcess("sh", "-c", "exit 0")
	require.NoError(t, err)
	require.NoError(t, clean.Start(ctx))
	require.NoError(t, clean.Wait(ctx))

	// Non-zero exit: Wait must surface the failure.
	crashing, err := env.NewProcess("sh", "-c", "exit 3")
	require.NoError(t, err)
	require.NoError(t, crashing.Start(ctx))
	require.Error(t, crashing.Wait(ctx))

	// ctx cancellation short-circuits a still-running exec.
	longRun, err := env.NewProcess("sh", "-c", "sleep 30")
	require.NoError(t, err)
	require.NoError(t, longRun.Start(ctx))
	cancelCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	require.ErrorIs(t, longRun.Wait(cancelCtx), context.DeadlineExceeded)
	require.NoError(t, longRun.Stop(ctx))
}

// A process that ignores SIGTERM must be gone when Stop returns. Stop once
// returned straight after the SIGTERM and left the SIGKILL to a goroutine
// three seconds later, so a caller that exited first left the process running
// in a container that stays up.
func TestDockerProcStopOutlastsAProcessThatIgnoresTerm(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()

	name := fmt.Sprintf("test-stop-term-%d", time.Now().UnixMilli())
	env, err := dockerrun.NewDockerEnvironment(ctx, resources.NewDockerImage("alpine:3.19.1"), shared.Must(shared.SolvePath("testdata")), name)
	require.NoError(t, err)
	defer func() {
		_ = env.Shutdown(ctx)
	}()
	env.WithPause()
	require.NoError(t, env.Init(ctx))

	proc, err := env.NewProcess("sh", "-c", `trap "" TERM; while true; do sleep 1; done`)
	require.NoError(t, err)
	require.NoError(t, proc.Start(ctx))
	running, err := proc.IsRunning(ctx)
	require.NoError(t, err)
	require.True(t, running)

	// The caller's context ends with the call, as a teardown context does.
	stopCtx, cancel := context.WithCancel(ctx)
	start := time.Now()
	require.NoError(t, proc.Stop(stopCtx))
	cancel()
	require.Less(t, time.Since(start), 20*time.Second, "Stop is bounded")

	type pidFinder interface {
		FindPid(ctx context.Context) (int, error)
	}
	pid, err := proc.(pidFinder).FindPid(ctx)
	require.NoError(t, err)
	require.Negative(t, pid, "the process is gone when Stop returns, with nothing left to a background kill")
}

// TestDockerProcRunCancellation runs a never-ending in-container command
// and cancels the caller's ctx: Run must return promptly (the hijacked
// exec connection is detached from ctx, so it has to be closed explicitly
// for the demux goroutine to drain) and the in-container process must be
// killed rather than leaked.
func TestDockerProcRunCancellation(t *testing.T) {
	requireDocker(t)
	wool.SetGlobalLogLevel(wool.DEBUG)
	ctx := context.Background()

	name := fmt.Sprintf("test-cancel-%d", time.Now().UnixMilli())
	env, err := dockerrun.NewDockerEnvironment(ctx, resources.NewDockerImage("alpine:3.19.1"), shared.Must(shared.SolvePath("testdata")), name)
	require.NoError(t, err)
	defer func() {
		_ = env.Shutdown(ctx)
	}()

	env.WithPause()
	err = env.Init(ctx)
	require.NoError(t, err)

	proc, err := env.NewProcess("sh", "good/infinite_counter.sh")
	require.NoError(t, err)
	proc.WithOutput(shared.NewSliceWriter())

	runCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	start := time.Now()
	err = proc.Run(runCtx)
	elapsed := time.Since(start)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	// Bound must exceed abort's worst case: 2s deadline + 5s FindPid
	// (stopCtx) + 5s kill exec (its own killCtx) = 12s.
	require.Less(t, elapsed, 15*time.Second, "Run must return promptly after the deadline")

	require.Eventually(t, func() bool {
		running, err := proc.IsRunning(ctx)
		return err == nil && !running
	}, 10*time.Second, 500*time.Millisecond, "in-container process must be killed on cancellation")
}

func TestFindFreePort(t *testing.T) {
	port, err := base.FindFreePort()
	require.NoError(t, err)
	require.Greater(t, port, 0)

	// The port should still be free right after (no listener)
	require.True(t, base.IsFreePort(port))
}
