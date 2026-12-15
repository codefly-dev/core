//go:build !skip_infra

package dockerrun

import (
	"context"
	"strings"
	"testing"

	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/runners/recoveryscope"
	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/require"
)

func serviceImageFixture(t *testing.T, name string, identity *resources.ServiceIdentity) *DockerEnvironment {
	t.Helper()
	env, err := NewServiceImageEnvironment(t.Context(), resources.NewDockerImage("alpine:latest"), name, identity, false)
	require.NoError(t, err)
	env.WithCommand(gracefulWorkload("")...)
	return env
}

// The image a local run built is promised never to be pulled. A reference the
// engine does not hold must fail here, by name, with the daemon asked nothing
// but to inspect: requireLocalImage is given an interface with no pull on it.
func TestALocalOnlyServiceImageIsNeverPulled(t *testing.T) {
	missing := &resources.DockerImage{
		Name:   "codefly-local/never-built",
		Digest: "sha256:" + strings.Repeat("0", 64),
	}
	identity := &resources.ServiceIdentity{Module: "shop", Name: "api"}

	_, err := NewServiceImageEnvironment(t.Context(), missing, uniqueName(t), identity, true)
	require.ErrorContains(t, err, "is not in this container engine")
	require.ErrorContains(t, err, "never pulled")

	backend := newBackend(t)
	var inspectOnly imageInspector = backend.client
	require.ErrorContains(t, requireLocalImage(t.Context(), inspectOnly, missing), "never pulled")
	// The positive case needs an image the engine holds, and nothing before
	// this line put one there: fetch the fixture here, as the test's own setup,
	// so the check below is asked about an image that is known to be local.
	present := resources.NewDockerImage("alpine:latest")
	fetched, err := NewDockerHeadlessEnvironment(t.Context(), present, uniqueName(t))
	require.NoError(t, err)
	require.NoError(t, fetched.client.Close())
	require.NoError(t, requireLocalImage(t.Context(), inspectOnly, present))
}

// Two services can compose to one container name: shop/api's image container
// and that of a service another agent names differently. The name alone used to
// decide, so the second start replaced the first container and either Destroy
// removed it. Bound to its service, each refuses the other's and leaves it be.
func TestServiceImageContainersBelongToTheirService(t *testing.T) {
	backend := newBackend(t)
	t.Setenv(recoveryscope.EnvironmentVariable, "")
	scope, err := NewContainerRecoveryScope(t.TempDir(), t.TempDir(), "service-image")
	require.NoError(t, err)
	require.NoError(t, SetContainerRecoveryScope(scope))

	name := uniqueName(t)
	api := &resources.ServiceIdentity{Module: "shop", Name: "api"}
	other := &resources.ServiceIdentity{Module: "shop", Name: "orders"}

	first := serviceImageFixture(t, name, api)
	t.Cleanup(func() { _ = first.Shutdown(context.Background()) })
	require.NoError(t, first.Init(t.Context()))
	id, err := first.ContainerID()
	require.NoError(t, err)
	require.Equal(t, "/"+ServiceImageContainerName(name), mustInspect(t, backend, id).Name)
	require.NotEqual(t, ContainerName(name), ServiceImageContainerName(name), "the image container must not take the service's ordinary container name")

	// The other service, under the same name: refused, and its cleanup — the
	// failed start's and a later Destroy's — removes nothing.
	second := serviceImageFixture(t, name, other)
	require.ErrorContains(t, second.Init(t.Context()), "another or unbound parent service")
	require.NoError(t, second.Shutdown(context.Background()))
	require.NoError(t, ShutdownServiceImageContainer(context.Background(), name, other))
	require.True(t, mustInspect(t, backend, id).State.Running, "another service's cleanup stopped this service's container")

	// Its own service removes it.
	require.NoError(t, ShutdownServiceImageContainer(context.Background(), name, api))
	_, err = inspectContainer(t.Context(), backend.client, id)
	require.Error(t, err)
	// Nothing left to remove is not an error.
	require.NoError(t, ShutdownServiceImageContainer(context.Background(), name, api))
}

func mustInspect(t *testing.T, backend *SessionBackend, id string) container.InspectResponse {
	t.Helper()
	inspected, err := inspectContainer(t.Context(), backend.client, id)
	require.NoError(t, err)
	return inspected
}

// A container name is the same in two checkouts of one workspace. Adoption
// refuses the other checkout's container by its recovery scope; cleanup by
// name used to check only the name and the owner label, so a Destroy in one
// checkout removed what the other was running. Both named cleanups are held.
func TestNamedCleanupLeavesAnotherCheckoutsContainerAlone(t *testing.T) {
	backend := newBackend(t)
	t.Setenv(recoveryscope.EnvironmentVariable, "")
	home := t.TempDir()
	scopeOf := func(checkout string) ContainerRecoveryScope {
		scope, err := NewContainerRecoveryScope(home, checkout, "")
		require.NoError(t, err)
		return scope
	}
	mine, theirs := scopeOf(t.TempDir()), scopeOf(t.TempDir())
	identity := &resources.ServiceIdentity{Module: "shop", Name: "api"}

	for _, tc := range []struct {
		name    string
		start   func(name string) *DockerEnvironment
		cleanup func(name string) error
	}{
		{name: "service image", start: func(name string) *DockerEnvironment { return serviceImageFixture(t, name, identity) },
			cleanup: func(name string) error { return ShutdownServiceImageContainer(context.Background(), name, identity) }},
		{name: "named", start: func(name string) *DockerEnvironment {
			env, err := NewDockerHeadlessEnvironment(t.Context(), resources.NewDockerImage("alpine:latest"), name)
			require.NoError(t, err)
			env.WithCommand(gracefulWorkload("")...)
			return env
		}, cleanup: func(name string) error { return ShutdownNamedContainer(context.Background(), name) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := uniqueName(t)
			require.NoError(t, SetContainerRecoveryScope(theirs))
			running := tc.start(name)
			t.Cleanup(func() { _ = running.Shutdown(context.Background()) })
			require.NoError(t, running.Init(t.Context()))
			id, err := running.ContainerID()
			require.NoError(t, err)

			require.NoError(t, SetContainerRecoveryScope(mine))
			require.NoError(t, tc.cleanup(name))
			require.True(t, mustInspect(t, backend, id).State.Running, "cleanup from another checkout stopped this checkout's container")

			// A caller that resolved no scope cannot say what is its own.
			t.Setenv(recoveryscope.EnvironmentVariable, "")
			require.ErrorContains(t, tc.cleanup(name), "resolved none")
			require.True(t, mustInspect(t, backend, id).State.Running)

			require.NoError(t, SetContainerRecoveryScope(theirs))
			require.NoError(t, tc.cleanup(name))
			_, err = inspectContainer(t.Context(), backend.client, id)
			require.Error(t, err, "the owning checkout's cleanup must remove its container")
		})
	}
}

// A deployment runs the service image on a read-only root with a writable /tmp
// and no capabilities. Run locally on Docker's defaults, a service that writes
// beside its binary or needs a default capability works on the developer's
// machine and fails once delivered; the local container takes the same posture.
func TestAServiceImageRunsUnderTheDeployedPosture(t *testing.T) {
	backend := newBackend(t)
	t.Setenv(recoveryscope.EnvironmentVariable, "")
	scope, err := NewContainerRecoveryScope(t.TempDir(), t.TempDir(), "posture")
	require.NoError(t, err)
	require.NoError(t, SetContainerRecoveryScope(scope))

	env := serviceImageFixture(t, uniqueName(t), &resources.ServiceIdentity{Module: "shop", Name: "api"})
	t.Cleanup(func() { _ = env.Shutdown(context.Background()) })
	require.NoError(t, env.Init(t.Context()))
	id, err := env.ContainerID()
	require.NoError(t, err)

	host := mustInspect(t, backend, id).HostConfig
	require.True(t, host.ReadonlyRootfs)
	require.Equal(t, []string{"ALL"}, []string(host.CapDrop))
	require.Contains(t, host.SecurityOpt, "no-new-privileges")

	run := func(command ...string) error {
		proc, err := env.NewProcess(command[0], command[1:]...)
		require.NoError(t, err)
		return proc.Run(t.Context())
	}
	require.Error(t, run("touch", "/written-beside-the-binary"), "the root filesystem must be read-only")
	require.NoError(t, run("touch", "/tmp/scratch"), "/tmp must stay writable, as the deployment's emptyDir is")

	// A toolchain container is not a service: it keeps a writable root.
	toolchain, err := NewDockerHeadlessEnvironment(t.Context(), resources.NewDockerImage("alpine:latest"), uniqueName(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = toolchain.client.Close() })
	require.False(t, toolchain.createHostConfig(t.Context()).ReadonlyRootfs)
}
