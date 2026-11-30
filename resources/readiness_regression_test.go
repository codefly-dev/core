package resources_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/standards"
)

// "The producer exposes nothing" and "I opted out of every endpoint" are
// different declarations; collapsing them silently gated on a lifecycle the
// consumer never asked for.
func TestOptingOutOfEveryEndpointIsNotSilentlyALifecycleCheck(t *testing.T) {
	_, endpoints := loadReadinessService(t, "generated", "saas")
	no := false

	optedOut := func(kind resources.DependencyKind) *resources.ServiceDependency {
		return &resources.ServiceDependency{
			Name: "accounts", Module: "saas", Kind: kind,
			Endpoints: []*resources.EndpointReference{{Name: standards.GRPC, Required: &no}},
		}
	}

	for _, gating := range []resources.DependencyKind{resources.DependencyKindLegacy, resources.DependencyKindRuntime} {
		_, err := resources.PlanServiceDependencyReadiness(optedOut(gating), endpoints)
		require.ErrorContains(t, err, "consumes 1 endpoint(s) but requires none for readiness")
		require.ErrorContains(t, err, `declare kind "external"`)
	}

	// A dependency that genuinely does not gate says so with its kind, and then
	// contributes no requirement at all.
	ignored, err := resources.PlanServiceDependencyReadiness(optedOut(resources.DependencyKindExternal), endpoints)
	require.NoError(t, err)
	require.Empty(t, ignored)
}

// An agent can return any Endpoint from Load. A contradiction used to be
// accepted at ingestion and only fail later, when the manifest was written back.
func TestWireEndpointsAreValidatedAtIngestion(t *testing.T) {
	grpcHealthOnHTTP := &basev1.Endpoint{
		Name: standards.HTTP, Service: "accounts", Module: "saas", Api: standards.HTTP,
		Health: &basev1.Health{Readiness: &basev1.Probe{
			Predicate: &basev1.Probe_GrpcHealth{GrpcHealth: &basev1.GrpcHealthProbe{}},
		}},
	}
	_, err := resources.FromProtoEndpoints(grpcHealthOnHTTP)
	require.ErrorContains(t, err, `endpoint "http" health: readiness: probe kind "grpc-health" requires a grpc endpoint, not http`)
	require.Error(t, resources.ValidateEndpointHealth(grpcHealthOnHTTP))

	// "Declared nothing" and "declared something empty" stay distinct: the first
	// is legacy transport, the second is an unusable probe.
	empty := &basev1.Endpoint{
		Name: standards.HTTP, Service: "accounts", Module: "saas", Api: standards.HTTP,
		Health: &basev1.Health{Readiness: &basev1.Probe{}},
	}
	require.ErrorContains(t, resources.ValidateEndpointHealth(empty), `readiness declares no predicate`)

	valid := &basev1.Endpoint{
		Name: standards.GRPC, Service: "accounts", Module: "saas", Api: standards.GRPC,
		Health: &basev1.Health{Readiness: &basev1.Probe{
			Predicate: &basev1.Probe_GrpcHealth{GrpcHealth: &basev1.GrpcHealthProbe{Service: "accounts.v1.Accounts"}},
		}},
	}
	converted, err := resources.FromProtoEndpoints(valid)
	require.NoError(t, err)
	require.Equal(t, resources.ProbeKindGRPCHealth, converted[0].Health.Readiness.Kind)
}

// The transport security an evaluator needs is recorded only in the endpoint's
// API details, so the plan has to carry it or a TLS endpoint is dialled plain.
func TestPlanCarriesEndpointTransportSecurity(t *testing.T) {
	secured := &basev1.Endpoint{
		Name: standards.GRPC, Service: "accounts", Module: "saas", Api: standards.GRPC,
		ApiDetails: &basev1.API{Value: &basev1.API_Grpc{Grpc: &basev1.GrpcAPI{Secured: true}}},
	}
	plain := &basev1.Endpoint{
		Name: standards.HTTP, Service: "accounts", Module: "saas", Api: standards.HTTP,
		ApiDetails: &basev1.API{Value: &basev1.API_Http{Http: &basev1.HttpAPI{}}},
	}
	require.True(t, resources.EndpointSecured(secured))
	require.False(t, resources.EndpointSecured(plain))

	dependency := &resources.ServiceDependency{Name: "accounts", Module: "saas"}
	requirements, err := resources.PlanReadiness([]*resources.ServiceDependency{dependency}, []*basev1.Endpoint{secured, plain})
	require.NoError(t, err)
	require.Len(t, requirements, 2)

	bySecurity := map[string]bool{}
	for _, requirement := range requirements {
		bySecurity[requirement.Endpoint] = requirement.Secured
	}
	require.True(t, bySecurity[standards.GRPC])
	require.False(t, bySecurity[standards.HTTP])
}

// The unsupported-kind error used to recommend "completion", which the next
// validation step then rejected for any endpoint.
func TestUnsupportedKindErrorOffersOnlyKindsAnEndpointAccepts(t *testing.T) {
	_, err := (&resources.Probe{Kind: "ping"}).Proto(standards.HTTP)
	require.ErrorContains(t, err, "expected one of transport, grpc-health, http, agent")
	require.NotContains(t, err.Error(), resources.ProbeKindCompletion)

	_, err = (&resources.Probe{}).Proto(standards.HTTP)
	require.NotContains(t, err.Error(), resources.ProbeKindCompletion)
}

// AcceptedHTTPStatuses handed callers the package's own default slice.
func TestDefaultHTTPStatusesCannotBeMutatedByCallers(t *testing.T) {
	probe := &basev1.HttpProbe{Path: "/healthz"}
	resources.AcceptedHTTPStatuses(probe)[0].Max = 599

	require.False(t, resources.HTTPStatusAccepted(probe, 503), "a caller must not be able to widen the default for every probe")
	require.True(t, resources.HTTPStatusAccepted(probe, 200))
}

// The hash answers "did these endpoints change" inside one process: equal
// endpoints hash equally however they were built, and a changed API detail
// changes the hash. It is not a value to store: see endpointHash.
func TestEndpointHashFollowsTheAPIDetails(t *testing.T) {
	ctx := context.Background()
	endpoint := func(secure bool) *basev1.Endpoint {
		return &basev1.Endpoint{Name: "web", Api: standards.HTTP, ApiDetails: &basev1.API{
			Value: &basev1.API_Http{Http: &basev1.HttpAPI{Secured: secure}},
		}}
	}
	first, err := resources.EndpointHash(ctx, endpoint(false))
	require.NoError(t, err)
	again, err := resources.EndpointHash(ctx, endpoint(false))
	require.NoError(t, err)
	require.Equal(t, first, again)

	changed, err := resources.EndpointHash(ctx, endpoint(true))
	require.NoError(t, err)
	require.NotEqual(t, first, changed, "a changed API detail is a changed endpoint")

	bare, err := resources.EndpointHash(ctx, &basev1.Endpoint{Name: "web", Api: standards.HTTP})
	require.NoError(t, err)
	require.NotEqual(t, changed, bare)
}

// Hashing the same endpoints twice in one process gives one answer, with or
// without a health declaration.
func TestEndpointHashIsStableForEndpointsWithoutHealth(t *testing.T) {
	ctx := context.Background()
	_, endpoints := loadReadinessService(t, "customized", "saas")

	first, err := resources.EndpointHash(ctx, endpoints...)
	require.NoError(t, err)
	second, err := resources.EndpointHash(ctx, endpoints...)
	require.NoError(t, err)
	require.Equal(t, first, second)

	withHealth := resources.Light(endpoints[0])
	withHealth.Health = &basev1.Health{Readiness: &basev1.Probe{
		Predicate: &basev1.Probe_GrpcHealth{GrpcHealth: &basev1.GrpcHealthProbe{}},
	}}
	changed, err := resources.EndpointHash(ctx, withHealth)
	require.NoError(t, err)
	stable, err := resources.EndpointHash(ctx, withHealth)
	require.NoError(t, err)
	require.Equal(t, changed, stable, "the health contribution must be deterministic")
}
