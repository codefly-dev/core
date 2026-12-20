package resources_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/shared"
	"github.com/codefly-dev/core/standards"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"

	"github.com/stretchr/testify/require"
)

func TestREST(t *testing.T) {
	ctx := context.Background()
	rest, err := resources.LoadRestAPI(ctx, shared.Pointer("testdata/endpoints/basic/openapi/api.json"))
	require.NoError(t, err)
	require.Equal(t, 2, len(rest.Groups)) // 2 Paths
	var routes []*basev1.RestRoute
	for _, group := range rest.Groups {
		routes = append(routes, group.Routes...)
	}
	require.Equal(t, 3, len(routes)) // 3 Routes (1 path with 2 Methods)
}

func TestGRPC(t *testing.T) {
	ctx := context.Background()
	grpc, err := resources.LoadGrpcAPI(ctx, shared.Pointer("testdata/endpoints/basic/proto/api.proto"))
	require.NoError(t, err)
	require.Equal(t, "management.organization", grpc.Package)
	require.Equal(t, 4, len(grpc.Rpcs)) // 4 RPCs
	for _, rpc := range grpc.Rpcs {
		require.Equal(t, "OrganizationService", rpc.ServiceName)
	}
}

// NewAPI must carry every axis of the endpoint's declaration, not reach alone.
// It used to copy Visibility and drop Exposure and Location, so an agent that
// materialized a PUBLIC endpoint here got one with no exposure — a declaration
// this package's own ValidateEndpointDeclaration refuses. The refusal then
// named the module's manifest, which did declare it, so the loss was invisible
// at the place it happened. Light() always carried all three; this did not.
func TestNewAPICarriesEveryAxisOfTheDeclaration(t *testing.T) {
	for _, declared := range []*resources.Endpoint{
		{Module: "m", Service: "s", Name: "rest", API: standards.REST,
			Visibility: resources.VisibilityPublic, Exposure: resources.ExposurePublic},
		{Module: "m", Service: "s", Name: "rest", API: standards.REST,
			Visibility: resources.VisibilityPublic, Exposure: resources.ExposureNone},
		{Module: "m", Service: "s", Name: "rest", API: standards.REST,
			Visibility: resources.VisibilityPublic, Exposure: resources.ExposureNone,
			Location: resources.LocationExternal},
		{Module: "m", Service: "s", Name: "grpc", API: standards.GRPC,
			Visibility: resources.VisibilityInternal},
	} {
		produced, err := resources.NewAPI(context.Background(), declared, nil)
		require.NoError(t, err)
		require.Equal(t, declared.Visibility, produced.GetVisibility(), "visibility")
		require.Equal(t, declared.Exposure, produced.GetExposure(), "exposure")
		require.Equal(t, declared.Location, produced.GetLocation(), "location")
		// The point of carrying them: what comes out is loadable. A public
		// endpoint that lost its exposure here is refused by this very package.
		require.NoError(t, resources.ValidateEndpointDeclaration(resources.EndpointDeclarationOf(produced)),
			"an endpoint produced by NewAPI must be one this package accepts")
	}
}

func TestNewAPIPreservesHealthWithContract(t *testing.T) {
	_, endpoints := loadReadinessService(t, "generated", "saas")
	grpc := endpointNamed(t, endpoints, standards.GRPC)
	declared := resources.EndpointFromProto(grpc)
	contract := resources.ToGrpcAPI(&basev1.GrpcAPI{Package: "accounts.v1"})
	for _, kind := range []resources.ProbeKind{resources.ProbeKindGRPCHealth, resources.ProbeKindTransport} {
		t.Run(string(kind), func(t *testing.T) {
			declared.Health.Readiness = &resources.Probe{Kind: kind}
			got, err := resources.NewAPI(t.Context(), declared, contract)
			require.NoError(t, err)
			require.Same(t, contract, got.ApiDetails)
			require.Equal(t, declared.Health, resources.HealthFromProto(got.Health))
			require.True(t, resources.PlanEndpointProbes(got).ReadinessDeclared)
		})
	}
}

func TestNewAPIValidatesHealthAgainstEmittedAPI(t *testing.T) {
	_, endpoints := loadReadinessService(t, "generated", "saas")
	declared := resources.EndpointFromProto(endpointNamed(t, endpoints, standards.GRPC))
	got, err := resources.NewAPI(t.Context(), declared, resources.ToHTTPAPI(&basev1.HttpAPI{}))
	require.ErrorContains(t, err, "endpoint \"grpc\" health: readiness:")
	require.Nil(t, got)
}

func TestLoadRestAPIRequiresExplicitPaths(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.json")
	for _, doc := range []string{`{"swagger":"2.0"}`, `{"swagger":"2.0","paths":null}`} {
		require.NoError(t, os.WriteFile(path, []byte(doc), 0600))
		_, err := resources.LoadRestAPI(t.Context(), &path)
		require.Error(t, err)
	}
}

func TestOpenAPIRejectsAmbiguousPathsBeforeExtraction(t *testing.T) {
	const empty = `"paths":{}`
	const populated = `"paths":{"/example":{"get":{}}}`
	for _, key := range []string{"paths", "Paths"} {
		second := strings.Replace(populated, "paths", key, 1)
		for _, fields := range []string{empty + "," + second, second + "," + empty, populated + "," + strings.Replace(empty, "paths", key, 1), strings.Replace(empty, "paths", key, 1) + "," + populated} {
			_, err := resources.ParseOpenAPI([]byte(`{"swagger":"2.0","info":{"title":"API","version":"1"},` + fields + `}`))
			require.Error(t, err, fields)
		}
	}
}

func TestParseOpenAPIPreservesYAML(t *testing.T) {
	const doc = "swagger: '2.0'\ninfo: {title: API, version: '1'}\npaths:\n  /example:\n    get: {}\n"
	parsed, err := resources.ParseOpenAPI([]byte(doc))
	require.NoError(t, err)
	require.NotNil(t, parsed.Paths.Paths["/example"].Get)
	for _, key := range []string{"paths", "Paths"} {
		_, err := resources.ParseOpenAPI([]byte(doc + key + ": {}\n"))
		require.Error(t, err)
	}
}
