package dockerrun

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
)

func TestDockerProcMatchUsesExactExecutableBasename(t *testing.T) {
	proc := &DockerProc{cmd: []string{"/bin/sh"}}
	if !proc.Match([]string{"sh", "script.sh"}) {
		t.Fatal("equivalent executable basenames did not match")
	}
	if proc.Match([]string{"/usr/bin/bash"}) || proc.Match([]string{"/tmp/sh-helper"}) {
		t.Fatal("substring-related executable matched")
	}

	proc.waitOn = "server"
	if !proc.Match([]string{"/usr/local/bin/server", "--listen"}) {
		t.Fatal("WaitOn executable basename did not match")
	}
}

func TestDockerProcPIDWrapperPreservesArguments(t *testing.T) {
	proc := &DockerProc{cmd: []string{"printf", "%s", "value with spaces"}}
	command := proc.prepareCommand()

	if len(command) < len(proc.cmd) || proc.pidFile == "" {
		t.Fatalf("missing PID wrapper: command=%#v pidFile=%q", command, proc.pidFile)
	}
	if got := command[len(command)-len(proc.cmd):]; strings.Join(got, "\x00") != strings.Join(proc.cmd, "\x00") {
		t.Fatalf("wrapped args = %#v, want %#v", got, proc.cmd)
	}
}

// TestPIDWrapperScopesUmaskToPIDFile runs the exact wrapper script with the
// local /bin/sh. The PID file must stay owner-only and hold the PID of the
// process that ends up running after exec — "$$" is expanded inside a subshell,
// and must still be the wrapper shell's PID — while the requested process keeps
// the umask the wrapper was started with instead of inheriting 077.
func TestPIDWrapperScopesUmaskToPIDFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the wrapper runs /bin/sh inside a Linux container")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "exec.pid")
	created := filepath.Join(dir, "created-by-command")

	proc := &DockerProc{cmd: []string{"/bin/sh", "-c", `printf '%s\n' "$$"; umask; : > "$1"`, "requested", created}}
	command := proc.prepareCommand()
	// Only the PID file location differs from what the container runs.
	for i, arg := range command {
		if arg == proc.pidFile {
			command[i] = pidFile
		}
	}
	// Start from a known umask: 022 is the default the container process must keep.
	script := `umask 022; exec "$@"`
	cmd := exec.Command("/bin/sh", append([]string{"-c", script, "outer"}, command...)...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("wrapper failed: %v", err)
	}
	lines := strings.Fields(string(out))
	if len(lines) != 2 {
		t.Fatalf("wrapped command output = %q, want its PID and umask", out)
	}
	runningPID, runningUmask := lines[0], lines[1]

	recorded, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(recorded)); got != runningPID {
		t.Fatalf("PID file holds %q, the requested process ran as PID %s", got, runningPID)
	}
	// Every step up to the requested process is an exec, so it is also the PID
	// the caller started.
	if got := strings.TrimSpace(string(recorded)); got != strconv.Itoa(cmd.Process.Pid) {
		t.Fatalf("PID file holds %q, the exec'd process is PID %d", got, cmd.Process.Pid)
	}
	if strings.TrimLeft(runningUmask, "0") != "22" {
		t.Fatalf("requested process umask = %s, want the inherited 022 (the PID-file umask leaked)", runningUmask)
	}
	assertMode(t, pidFile, 0o600)
	assertMode(t, created, 0o644)
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %o, want %o", filepath.Base(path), got, want)
	}
}

func TestRedactedContainerConfigHidesSecretsAndCommandArguments(t *testing.T) {
	config := &container.Config{
		Env: []string{"CLICKHOUSE_PASSWORD=hunter2", "API_TOKEN=token-value", "NORMAL=value"},
		Cmd: []string{"redis-server", "--requirepass", "hunter2"},
	}
	redacted := redactedContainerConfig(config)
	serialized := strings.Join(append(redacted.Env, redacted.Cmd...), " ")
	if strings.Contains(serialized, "hunter2") || strings.Contains(serialized, "token-value") {
		t.Fatalf("redacted config leaked a secret: %s", serialized)
	}
	if !strings.Contains(serialized, "NORMAL=value") || !strings.Contains(serialized, "CLICKHOUSE_PASSWORD=****") {
		t.Fatalf("redacted config lost safe fields or markers: %s", serialized)
	}
	if config.Env[0] != "CLICKHOUSE_PASSWORD=hunter2" || config.Cmd[1] != "--requirepass" {
		t.Fatal("redaction mutated the real container config")
	}
}

func TestPrintDownloadPercentageReturnsRegistryError(t *testing.T) {
	stream := io.NopCloser(strings.NewReader("{\"errorDetail\":{\"message\":\"manifest unknown\"},\"error\":\"manifest unknown\"}\n"))
	err := PrintDownloadPercentage(stream, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Fatalf("registry stream error = %v", err)
	}
}

func TestPrintDownloadPercentageRejectsMalformedStream(t *testing.T) {
	stream := io.NopCloser(strings.NewReader("not-json\n"))
	if err := PrintDownloadPercentage(stream, &bytes.Buffer{}); err == nil {
		t.Fatal("malformed pull stream was reported as success")
	}
}
