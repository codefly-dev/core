package resources_test

import (
	"context"
	"testing"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

const (
	ownKey   = "CODEFLY__ENDPOINT__PLATFORM_EXAMPLE__BACK_END__REST__REST"
	storeKey = "CODEFLY__ENDPOINT__PLATFORM_EXAMPLE__STORE__REST__REST"
)

func storeMapping(access *basev1.NetworkAccess) *basev1.NetworkMapping {
	instance := resources.NewHTTPNetworkInstance("store.invalid", 31001, false)
	instance.Access = access
	return &basev1.NetworkMapping{
		Endpoint:  &basev1.Endpoint{Module: "platform-example", Service: "store", Name: "rest", Api: "rest"},
		Instances: []*basev1.NetworkInstance{instance},
	}
}

func exported(t *testing.T, manager *resources.EnvironmentVariableManager) map[string]bool {
	t.Helper()
	variables, err := manager.All()
	require.NoError(t, err)
	keys := map[string]bool{}
	for _, variable := range variables {
		keys[variable.Key] = true
	}
	return keys
}

// Each invocation's dependencies replace the previous invocation's, and the
// service's own endpoints from Init stay: a dependency withdrawn from the
// next StartRequest, or delivered only for another network access, is no
// longer exported to the process it starts.
func TestDependencyEndpointsAreReplacedPerInvocation(t *testing.T) {
	ctx := context.Background()
	native := resources.NewNativeNetworkAccess()
	manager := resources.NewEnvironmentVariableManager()
	require.NoError(t, manager.AddEndpoints(ctx, []*basev1.NetworkMapping{selfMapping()}, native))

	require.NoError(t, manager.ResetDependencyEndpoints(ctx, []*basev1.NetworkMapping{storeMapping(native)}, native))
	keys := exported(t, manager)
	require.True(t, keys[ownKey])
	require.True(t, keys[storeKey])

	// Withdrawn.
	require.NoError(t, manager.ResetDependencyEndpoints(ctx, nil, native))
	keys = exported(t, manager)
	require.True(t, keys[ownKey], "the service's own endpoint went with its dependencies")
	require.False(t, keys[storeKey], "a withdrawn dependency is still exported")

	// Reachable only from another backend.
	require.NoError(t, manager.ResetDependencyEndpoints(ctx, []*basev1.NetworkMapping{storeMapping(native)}, native))
	require.NoError(t, manager.ResetDependencyEndpoints(ctx, []*basev1.NetworkMapping{storeMapping(resources.NewContainerNetworkAccess())}, native))
	require.False(t, exported(t, manager)[storeKey], "a dependency this access cannot reach is still exported")
}

// A set that fails validation leaves the previous one in place.
func TestAnInvalidDependencySetChangesNothing(t *testing.T) {
	ctx := context.Background()
	native := resources.NewNativeNetworkAccess()
	manager := resources.NewEnvironmentVariableManager()
	require.NoError(t, manager.ResetDependencyEndpoints(ctx, []*basev1.NetworkMapping{storeMapping(native)}, native))

	// A public endpoint that states no exposure is refused on every ingress.
	broken := storeMapping(native)
	broken.Endpoint.Visibility = resources.VisibilityPublic
	require.ErrorIs(t, manager.ResetDependencyEndpoints(ctx, []*basev1.NetworkMapping{storeMapping(native), broken}, native), resources.ErrInvalidEndpointDeclaration)
	require.True(t, exported(t, manager)[storeKey])
}
