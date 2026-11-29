package base

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/codefly-dev/core/internal/racehelper"
)

// termResistantGroupScript backgrounds a shell that ignores SIGTERM and
// announces its PID once the trap is installed, then execs `sleep` so the
// group leader itself dies promptly on SIGTERM. Terminating this group is
// only possible by escalating on group liveness rather than on the leader.
const termResistantGroupScript = `
sh -c 'trap "" TERM; echo $$; while :; do sleep 1; done' &
exec sleep 300
`

func startTermResistantGroup(t *testing.T) (*OwnedProcessGroup, int) {
	t.Helper()
	cmd := exec.Command("sh", "-c", termResistantGroupScript)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	group, err := StartOwnedProcessGroup(cmd)
	if err != nil {
		t.Fatalf("StartOwnedProcessGroup: %v", err)
	}

	// The leader has to be reaped by somebody, exactly as the SDK's
	// supervisor goroutine does, or its zombie keeps the group alive.
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()

	// The last-resort reap runs even when an assertion fails, so a broken
	// implementation fails the test instead of stranding a resistant
	// descendant or blocking the test on cmd.Wait. Signalling the bare pgid
	// is safe here in a way it is not in production: the group was started
	// moments ago in this same test, and recycling the pgid would take a full
	// pid-space wrap (~100k forks on Darwin, ~4M on Linux) in that window.
	t.Cleanup(func() {
		_ = syscall.Kill(-group.PGID(), syscall.SIGKILL)
		select {
		case <-waited:
		case <-time.After(10 * time.Second):
			t.Error("leader was never reaped")
		}
	})

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read descendant announcement: %v", err)
	}
	descendant, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("parse descendant pid %q: %v", line, err)
	}
	return group, descendant
}

func TestOwnedProcessGroupTerminatesTermResistantDescendant(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	group, descendant := startTermResistantGroup(t)

	if !IsProcessAlive(descendant) {
		t.Fatalf("descendant %d not alive after announcing itself", descendant)
	}

	if err := group.Terminate(context.Background(), sigtermGrace); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if IsProcessAlive(descendant) {
		t.Errorf("term-resistant descendant %d survived Terminate", descendant)
	}
	if isProcessGroupAlive(group.PGID()) {
		t.Errorf("process group %d still alive after Terminate", group.PGID())
	}
}

// TestOwnedProcessGroupLeavesNoRegistryRecord pins the difference from
// StartTrackedProcessGroup: an owned group is reapable by its owner only, so
// releasing it must not leave a record a later reaper would act on.
func TestOwnedProcessGroupLeavesNoRegistryRecord(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	group, _ := startTermResistantGroup(t)

	dir, err := pgidStateDir()
	if err != nil {
		t.Fatalf("pgidStateDir: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, strconv.Itoa(group.PGID())+".pgid")); !os.IsNotExist(err) {
		t.Errorf("owned process group published a registry record: %v", err)
	}

	if err := group.Terminate(context.Background(), sigtermGrace); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
}

func TestTerminateOwnedProcessGroupAfterNaturalExit(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cmd := exec.Command("sh", "-c", "exit 0")
	group, err := StartOwnedProcessGroup(cmd)
	if err != nil {
		t.Fatalf("StartOwnedProcessGroup: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if err := group.Terminate(context.Background(), sigtermGrace); err != nil {
		t.Errorf("Terminate on an exited group: %v", err)
	}
}

// TestAuthenticateOwnedProcessGroupRejectsRecycledLeader covers process
// identity reuse: a live process sitting on our pgid that is not the leader we
// recorded means the pid was recycled, and the group must not be signalled.
func TestAuthenticateOwnedProcessGroupRejectsRecycledLeader(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	group, descendant := startTermResistantGroup(t)
	defer func() {
		if err := group.Terminate(context.Background(), sigtermGrace); err != nil {
			t.Errorf("Terminate: %v", err)
		}
	}()

	if _, authenticated, err := authenticateOwnedProcessGroup(context.Background(), group.record); err != nil || !authenticated {
		t.Fatalf("live owned group did not authenticate: authenticated=%v err=%v", authenticated, err)
	}

	recycled := group.record
	recycled.Leader.StartID++
	_, authenticated, err := authenticateOwnedProcessGroup(context.Background(), recycled)
	if err != nil {
		t.Fatalf("authenticate recycled leader: %v", err)
	}
	if authenticated {
		t.Error("a leader whose start identity changed was accepted as ours")
	}
	if err := signalGroup(context.Background(), recycled, authenticateOwnedProcessGroup, syscall.SIGKILL); err != errProcessGroupIdentityChanged {
		t.Errorf("signalGroup on a recycled pgid = %v, want %v", err, errProcessGroupIdentityChanged)
	}
	// A pgid that provably names a different group means ours emptied: that is
	// a completed teardown, not a failure to report.
	recycledGroup := &OwnedProcessGroup{record: recycled}
	if err := recycledGroup.Terminate(context.Background(), sigtermGrace); err != nil {
		t.Errorf("Terminate on a recycled pgid = %v, want nil", err)
	}
	if !IsProcessAlive(descendant) {
		t.Error("Terminate on a recycled pgid signalled the group it refused to authenticate")
	}
}

// TestOwnedProcessGroupTerminateIsBounded asserts the escalation returns
// within its own budget rather than blocking on a resistant descendant.
func TestOwnedProcessGroupTerminateIsBounded(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	group, _ := startTermResistantGroup(t)

	started := time.Now()
	if err := group.Terminate(context.Background(), sigtermGrace); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	// The slack is deliberately generous. The budget is derived from the real
	// constants, which is right — this test's subject IS boundedness, so it
	// cannot assert a property instead of a duration the way the Go runner's
	// fail-fast test now does.
	//
	// What it can do is not fail for scheduler latency. One second of slack
	// on top of three real waits is thin on a machine running the rest of
	// this suite in parallel, and a test that reds under load teaches people
	// to re-run rather than to read it.
	budget := sigtermGrace + killSweepInterval + sigkillGrace + 5*time.Second
	if elapsed := time.Since(started); elapsed > budget {
		t.Errorf("Terminate took %s, want under %s", elapsed, budget)
	}
}

// unreachableIdentity names a process that openProcessSignalHandle cannot open
// and cannot classify as gone: pid 0 fails the identity read on Darwin and
// pidfd_open with EINVAL on Linux, so it produces the hard error that used to
// abort a whole signal pass.
func unreachableIdentity() processIdentity {
	return processIdentity{pid: 0}
}

// TestSignalProcessIdentitiesDeliversDespiteUnreachableMember is the
// regression for the pass that gave up: one member we cannot open must not
// spare the rest of the group. The old code returned before delivering a
// single signal, so a group containing one unreachable process survived
// cleanup entirely.
func TestSignalProcessIdentitiesDeliversDespiteUnreachableMember(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cmd := exec.Command("sh", "-c", "exec sleep 300")
	group, err := StartOwnedProcessGroup(cmd)
	if err != nil {
		t.Fatalf("StartOwnedProcessGroup: %v", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = syscall.Kill(-group.PGID(), syscall.SIGKILL)
		<-waited
	})

	members, err := inspectProcessGroup(context.Background(), group.PGID())
	if err != nil || len(members) != 1 {
		t.Fatalf("inspectProcessGroup: members=%d err=%v", len(members), err)
	}
	live := members[0]

	signalErr := signalProcessIdentities(context.Background(),
		[]processIdentity{unreachableIdentity(), live}, syscall.SIGKILL)
	if signalErr == nil {
		t.Error("an unreachable member should be reported, got nil")
	}
	if errors.Is(signalErr, errProcessGroupNotSignalable) {
		t.Errorf("a group with one reachable member is signalable, got %v", signalErr)
	}
	if !waitForGroupDeath(context.Background(), group.PGID(), sigkillGrace) {
		t.Errorf("live member %d survived a pass that also held an unreachable member", live.pid)
	}
}

// TestTerminateEscalatesDespiteUnreachableMember is the same regression one
// level up: a partial failure on the SIGTERM pass must not cancel the SIGKILL
// escalation that the resistant descendant depends on.
func TestTerminateEscalatesDespiteUnreachableMember(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	group, descendant := startTermResistantGroup(t)

	unreachable := func(ctx context.Context, rec pgidRecord) ([]processIdentity, bool, error) {
		members, authenticated, err := authenticateOwnedProcessGroup(ctx, rec)
		if !authenticated {
			return members, authenticated, err
		}
		return append([]processIdentity{unreachableIdentity()}, members...), true, err
	}

	if err := terminateGroup(context.Background(), group.record, unreachable, sigtermGrace); err != nil {
		t.Errorf("terminateGroup with an unreachable member: %v", err)
	}
	if IsProcessAlive(descendant) {
		t.Errorf("descendant %d survived because one member could not be opened", descendant)
	}
}

// TestTerminateGroupOfUnreapedZombiesSucceeds covers the leader that exits
// before its supervisor reaps it: the zombie holds the pgid, so the group
// reads as alive while nothing in it can be inspected. That is "nothing to
// signal", not "not our group" — treating it as an identity failure made
// Terminate return an error instantly without escalating.
func TestTerminateGroupOfUnreapedZombiesSucceeds(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cmd := exec.Command("sh", "-c", "exit 0")
	group, err := StartOwnedProcessGroup(cmd)
	if err != nil {
		t.Fatalf("StartOwnedProcessGroup: %v", err)
	}
	// Deliberately unreaped: the leader is a zombie holding the pgid.
	if !waitFor(5*time.Second, func() bool {
		members, _ := inspectProcessGroup(context.Background(), group.PGID())
		return isProcessGroupAlive(group.PGID()) && len(members) == 0
	}) {
		t.Skip("could not observe an unreaped zombie holding the process group")
	}

	terminated := make(chan error, 1)
	go func() { terminated <- group.Terminate(context.Background(), 2*time.Second) }()
	// Reap it the way the SDK's supervisor does, while Terminate is waiting.
	_ = cmd.Wait()
	select {
	case err := <-terminated:
		if err != nil {
			t.Errorf("Terminate over a zombie-only group: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Terminate did not return")
	}
}

// TestProcessGroupCredentialObservability pins what decides whether a
// leaderless group is authenticated by its start credential or accepted on the
// process-group invariant alone. If this is wrong, Linux silently loses the
// credential check and Darwin either loses it too or silently refuses to
// terminate groups it owns.
//
// Darwin scopes the decision to the target executable rather than to the
// caller: kern.procargs2 discloses the environment of an ordinary service
// binary but stops at argv for a code-signing-restricted one such as an Apple
// platform binary. Being root does not widen that, so both cases are reachable
// as an unprivileged user.
func TestProcessGroupCredentialObservability(t *testing.T) {
	tests := []struct {
		name       string
		start      func(t *testing.T) *exec.Cmd
		observable bool
	}{
		{
			name:       "unrestricted service binary",
			start:      startCredentialProbeHelper,
			observable: true,
		},
		{
			name: "apple platform binary",
			start: func(*testing.T) *exec.Cmd {
				return exec.Command("sh", "-c", "exec sleep 300")
			},
			observable: runtime.GOOS != "darwin",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			cmd := test.start(t)
			group, err := StartOwnedProcessGroup(cmd)
			if err != nil {
				t.Fatalf("StartOwnedProcessGroup: %v", err)
			}
			waited := make(chan error, 1)
			go func() { waited <- cmd.Wait() }()
			t.Cleanup(func() {
				_ = syscall.Kill(-group.PGID(), syscall.SIGKILL)
				<-waited
			})

			// The credential read races the child's exec. The credential is in
			// the environment from the gate shell onward and is inherited
			// across each exec, so a read only comes up empty inside the
			// execve window itself: there Darwin can fail the procargs read
			// outright and Linux can report success with no match. What is
			// under test is stable, the read is not, so poll for the
			// credential itself and let the bound elapsing be the "not
			// observable" verdict.
			var value string
			var observed bool
			var readErr error
			matched := waitFor(5*time.Second, func() bool {
				value, observed, readErr = readProcessGroupAuthentication(group.PGID())
				return observed && value == group.record.Authentication
			})
			if matched != test.observable || observed != test.observable {
				t.Errorf("credentialed child's environment observable = %t, credential matched = %t (last read %q, error %v), want both %t",
					observed, matched, value, readErr, test.observable)
			}
		})
	}
}

// startCredentialProbeHelper runs the test binary itself, which — unlike sh or
// sleep — is an ordinary executable carrying no code-signing restriction.
func startCredentialProbeHelper(t *testing.T) *exec.Cmd {
	t.Helper()
	command := registryHelperCommand("member")
	command.Env = append(command.Env, processGroupReadyFileEnv+"="+filepath.Join(t.TempDir(), "ready"))
	return command
}

// TestCredentialEvidenceSkipsVanishedMember pins the disappearance contract a
// termination pass depends on: a member that exits between enumeration and the
// credential read is gone, not a failure to decide. Darwin's kern.procargs2
// reports an unknown pid as EINVAL rather than ESRCH, so mapping only ESRCH
// made the ordinary mid-escalation exit surface as a hard error, which stopped
// the pass before it signalled any of the members that were still alive.
func TestCredentialEvidenceSkipsVanishedMember(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exec sleep 60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	identity, err := inspectProcess(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("inspectProcess: %v", err)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	credentialed, observed, err := credentialEvidence([]processIdentity{identity}, "start-credential")
	if err != nil {
		t.Errorf("a member that vanished must be skipped, got %v", err)
	}
	if credentialed || observed {
		t.Errorf("vanished member reported credentialed=%t observed=%t, want both false", credentialed, observed)
	}
}

// TestAuthenticateOwnedProcessGroupLeaderlessDecision covers the decision this
// package makes once the leader is gone and only descendants hold the pgid,
// which is the branch the start credential exists for.
//
// A descendant whose environment cannot be read leaves the group accepted on
// the process-group invariant alone. On darwin that is the Apple platform
// binary case; on linux every descendant is readable, so that subtest arrives
// at the same decision by carrying the credential instead. CI runs linux only,
// so the unreadable path is exercised on darwin.
func TestAuthenticateOwnedProcessGroupLeaderlessDecision(t *testing.T) {
	helper := "GORACE='" + racehelper.Value() + "' '" + os.Args[0] + "' -test.run=^TestProcessGroupRegistryHelper$ >/dev/null 2>&1"
	tests := []struct {
		name          string
		script        string
		usesHelper    bool
		authenticated bool
		wantErr       error
	}{
		{
			name:          "credentialed descendant",
			script:        helper + " & exit 0",
			usesHelper:    true,
			authenticated: true,
		},
		{
			name:          "descendant stripped of the credential",
			script:        "env -u " + groupAuthEnv + " " + helper + " & exit 0",
			usesHelper:    true,
			authenticated: false,
			wantErr:       errProcessGroupNotCredentialed,
		},
		{
			name:          "apple platform binary descendant",
			script:        "sleep 300 & exit 0",
			authenticated: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			group := startLeaderlessOwnedGroup(t, test.script, test.usesHelper)

			_, authenticated, err := authenticateOwnedProcessGroup(context.Background(), group.record)
			if authenticated != test.authenticated {
				t.Errorf("authenticated = %t, want %t (err %v)", authenticated, test.authenticated, err)
			}
			if test.wantErr != nil && !errors.Is(err, test.wantErr) {
				t.Errorf("err = %v, want %v", err, test.wantErr)
			}
			if test.wantErr == nil && err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			// A group we cannot authenticate must never be retired as a
			// completed teardown, which is what reporting it as an identity
			// change would do.
			if !test.authenticated {
				if termErr := group.Terminate(context.Background(), sigtermGrace); termErr == nil {
					t.Error("Terminate reported success for a group it refused to authenticate")
				}
			}
		})
	}
}

// startLeaderlessOwnedGroup starts an owned group whose leader exits at once,
// leaving a descendant holding the pgid.
//
// A descendant reached through the registry helper announces itself once it has
// finished exec'ing. Waiting for that is what makes the descendant's own
// executable the one under test: until the exec chain settles the member is
// still sh or env, whose environment darwin withholds, and every case would
// take the unobservable branch no matter what the descendant carries.
// The platform binary has no ready-file protocol. Wait for its executable and,
// on Linux, its inherited credential before testing the leaderless decision.
// /proc can expose sleep's executable while environ is still empty during exec.
// This is fixture readiness, not a retry of the authentication under test; a
// missing credential fails setup. Darwin deliberately withholds that evidence.
func startLeaderlessOwnedGroup(t *testing.T, script string, usesHelper bool) *OwnedProcessGroup {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	readyPath := filepath.Join(t.TempDir(), "ready")
	if usesHelper {
		cmd.Env = append(os.Environ(),
			processGroupRoleEnv+"=member",
			processGroupReadyFileEnv+"="+readyPath)
	}
	group, err := StartOwnedProcessGroup(cmd)
	if err != nil {
		t.Fatalf("StartOwnedProcessGroup: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-group.PGID(), syscall.SIGKILL) })
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait for leader: %v", err)
	}
	if usesHelper {
		waitForTestFile(t, readyPath)
	}
	if !waitFor(10*time.Second, func() bool {
		members, _ := inspectProcessGroup(context.Background(), group.PGID())
		if len(members) == 0 {
			return false
		}
		for _, member := range members {
			if member.pid == group.PGID() {
				return false
			}
			if !usesHelper && filepath.Base(member.executable) != "sleep" {
				return false
			}
			if !usesHelper && runtime.GOOS == "linux" {
				value, observed, err := readProcessGroupAuthentication(member.pid)
				if err != nil || !observed || value != group.record.Authentication {
					return false
				}
			}
		}
		return true
	}) {
		t.Fatal("could not observe a ready leaderless group holding the pgid")
	}
	return group
}

// waitFor polls cond until it holds or d elapses.
func waitFor(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return cond()
}
