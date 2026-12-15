//go:build !skip_infra

package dockerrun

import (
	"context"
	"testing"
	"time"

	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

func waitFixture(t *testing.T, command ...string) *DockerEnvironment {
	t.Helper()
	env, err := NewDockerHeadlessEnvironment(t.Context(), resources.NewDockerImage("alpine:latest"), uniqueName(t))
	require.NoError(t, err)
	env.WithCommand(command...)
	t.Cleanup(func() { require.NoError(t, env.Shutdown(context.Background())) })
	require.NoError(t, env.Init(t.Context()))
	return env
}

// exitOnRelease holds the container open until the test releases it, then exits
// with status. Init refuses a container that is already gone, so the exit has
// to happen after it returned, and on the test's word rather than on a sleep.
func exitOnRelease(t *testing.T, status string) *DockerEnvironment {
	t.Helper()
	env := waitFixture(t, "sh", "-c", "while [ ! -f /tmp/release ]; do sleep 0.05; done; exit "+status)
	release, err := env.NewProcess("touch", "/tmp/release")
	require.NoError(t, err)
	require.NoError(t, release.Run(t.Context()))
	return env
}

// A service started from its image has no exec to supervise: the container's
// own process is the service. Its exit status must reach the supervisor, or a
// service that died stays reported as running.
func TestWaitReportsTheContainerProcessExit(t *testing.T) {
	failed := exitOnRelease(t, "7")
	require.ErrorContains(t, failed.Wait(t.Context()), "exited with code 7")
	// A start that lands between the exit and its supervisor asks directly.
	running, err := failed.IsRunning(t.Context())
	require.NoError(t, err)
	require.False(t, running)

	require.NoError(t, exitOnRelease(t, "0").Wait(t.Context()))
}

// A deliberate stop cancels the supervisor's context first. Wait must then
// return that cancellation rather than the exit, which is how a supervisor
// tells a stop it asked for from a crash.
func TestWaitReturnsWhenItsContextEndsWhileTheContainerRuns(t *testing.T) {
	env := waitFixture(t, gracefulWorkload("")...)
	id, err := env.ContainerID()
	require.NoError(t, err)
	waitForWorkload(t, env.client, id)
	running, err := env.IsRunning(t.Context())
	require.NoError(t, err)
	require.True(t, running)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- env.Wait(ctx) }()
	select {
	case err := <-done:
		t.Fatalf("Wait returned while the container was running: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestWaitRefusesAnEnvironmentWithNoContainer(t *testing.T) {
	env := &DockerEnvironment{name: "never-started"}
	require.ErrorContains(t, env.Wait(t.Context()), "no running container")
	running, err := env.IsRunning(t.Context())
	require.NoError(t, err)
	require.False(t, running)
}
