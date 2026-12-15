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
