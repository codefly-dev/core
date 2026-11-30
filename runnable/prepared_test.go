package runnable_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	runnablev1 "github.com/codefly-dev/core/generated/go/codefly/runnable/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/runnable"
)

const (
	connectSpelling = "/acme.items.v1.Items/Apply"
	restSpelling    = "POST /v1/items"
)

func preparedPolicy() *runnablev1.Operation {
	return &runnablev1.Operation{
		AttemptTimeout: durationpb.New(10 * time.Second),
		TotalTimeout:   durationpb.New(time.Minute),
		MaxAttempts:    3,
		Backoff:        durationpb.New(time.Second),
		RetryableCodes: []string{"UNAVAILABLE"},
		Audience:       "acme.items",
		InvokeScopes:   []*basev1.WorkScopeV1{{ResourceKind: "acme.item", Actions: []string{"read", "write"}}},
		LookupScopes:   []*basev1.WorkScopeV1{{ResourceKind: "acme.item", Actions: []string{"read"}}},
		Completion:     basev1.RunnableExecution_COMPLETION_CALL,
	}
}

func preparedContract() *basev1.RunnableContract {
	return &basev1.RunnableContract{
		Protocol: resources.RunnableServiceProtocolV1,
		Input:    &basev1.RunnableSchema{Fields: []*basev1.RunnableField{{Name: "item", Type: basev1.RunnableField_STRING}}},
		Output:   &basev1.RunnableSchema{Fields: []*basev1.RunnableField{{Name: "applied", Type: basev1.RunnableField_BOOLEAN}}},
	}
}

func connectBinding() *runnablev1.PreparedBinding {
	return &runnablev1.PreparedBinding{
		Operation: &runnablev1.PreparedOperation{Module: "owner", Service: "items", Endpoint: "grpc", Spelling: connectSpelling},
		Call: &runnablev1.PreparedCall{
			Address: "http://items-connect.owner:8081",
			Route:   &runnablev1.PreparedCall_Connect{Connect: &runnablev1.ConnectProcedure{Procedure: connectSpelling}},
		},
		Contract: preparedContract(),
		Policy:   preparedPolicy(),
	}
}

func restBinding() *runnablev1.PreparedBinding {
	binding := connectBinding()
	binding.Operation.Endpoint = "rest"
	binding.Operation.Spelling = restSpelling
	binding.Call.Route = &runnablev1.PreparedCall_Rest{Rest: &runnablev1.HTTPRoute{Verb: "POST", Path: "/v1/items"}}
	// A REST operation names the outcomes it retries by HTTP status.
	binding.Policy.RetryableCodes = []string{"503"}
	return binding
}

func encoded(t *testing.T, binding *runnablev1.PreparedBinding) []byte {
	t.Helper()
	value, err := runnable.EncodePrepared(binding)
	require.NoError(t, err)
	return value
}

func TestAPreparedBindingRoundTripsAndCarriesNoDescriptors(t *testing.T) {
	value := encoded(t, connectBinding())

	decoded, err := runnable.DecodePrepared(value)
	require.NoError(t, err)
	require.Equal(t, runnable.PreparedSchema, decoded.GetSchema())
	require.Equal(t, connectSpelling, decoded.GetCall().GetConnect().GetProcedure())
	require.Equal(t, "http://items-connect.owner:8081", decoded.GetCall().GetAddress())
	require.True(t, proto.Equal(preparedContract(), decoded.GetContract()))
	require.True(t, proto.Equal(preparedPolicy(), decoded.GetPolicy()))

	digest, err := runnable.ContractDigest(preparedContract())
	require.NoError(t, err)
	require.Equal(t, digest, decoded.GetContractDigest())

	// The size claim the design rests on: what a caller installs is the
	// operation, the call, the bounded contract and the policy.
	require.Less(t, len(value), 1024, string(value))
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(value, &fields))
	require.NotContains(t, fields, "descriptors")
	require.NotContains(t, fields, "descriptor_set")
	require.NotContains(t, fields, "package")
	require.NotContains(t, fields, "binding")
}

func TestARESTOperationIsPreparedOnItsOwnRoute(t *testing.T) {
	decoded, err := runnable.DecodePrepared(encoded(t, restBinding()))
	require.NoError(t, err)
	require.Equal(t, restSpelling, decoded.GetOperation().GetSpelling())
	require.Equal(t, "POST", decoded.GetCall().GetRest().GetVerb())
	require.Equal(t, "/v1/items", decoded.GetCall().GetRest().GetPath())
	require.Equal(t, restSpelling, runnable.Route(decoded.GetCall().GetRest().GetVerb(), decoded.GetCall().GetRest().GetPath()))
}

func TestAPreparedBindingsRouteMustBeTheOperationItNames(t *testing.T) {
	elsewhere := connectBinding()
	elsewhere.Call.Route = &runnablev1.PreparedCall_Connect{Connect: &runnablev1.ConnectProcedure{Procedure: "/acme.items.v1.Items/Cancel"}}
	_, err := runnable.EncodePrepared(elsewhere)
	require.ErrorIs(t, err, runnable.ErrInvalid)
	require.Contains(t, err.Error(), "/acme.items.v1.Items/Cancel")

	otherRoute := restBinding()
	otherRoute.Call.Route = &runnablev1.PreparedCall_Rest{Rest: &runnablev1.HTTPRoute{Verb: "PUT", Path: "/v1/items"}}
	_, err = runnable.EncodePrepared(otherRoute)
	require.ErrorIs(t, err, runnable.ErrInvalid)
	require.Contains(t, err.Error(), "PUT /v1/items")

	// A gRPC spelling read as a route, and a route read as a procedure: the
	// conflation the typed target replaces.
	asProcedure := restBinding()
	asProcedure.Call.Route = &runnablev1.PreparedCall_Connect{Connect: &runnablev1.ConnectProcedure{Procedure: restSpelling}}
	_, err = runnable.EncodePrepared(asProcedure)
	require.ErrorIs(t, err, runnable.ErrInvalid)

	noRoute := connectBinding()
	noRoute.Call.Route = nil
	_, err = runnable.EncodePrepared(noRoute)
	require.ErrorIs(t, err, runnable.ErrInvalid)

	// The gRPC endpoint's own address serves no JSON call.
	grpcAddress := connectBinding()
	grpcAddress.Call.Address = "items-grpc.owner:9090"
	_, err = runnable.EncodePrepared(grpcAddress)
	require.ErrorIs(t, err, runnable.ErrInvalid)
}

func TestARetryPolicyIsReadInItsTransportsVocabulary(t *testing.T) {
	httpOnConnect := connectBinding()
	httpOnConnect.Policy.RetryableCodes = []string{"503"}
	_, err := runnable.EncodePrepared(httpOnConnect)
	require.ErrorIs(t, err, runnable.ErrInvalid)
	require.Contains(t, err.Error(), "gRPC status code name")

	grpcOnRest := restBinding()
	grpcOnRest.Policy.RetryableCodes = []string{"UNAVAILABLE"}
	_, err = runnable.EncodePrepared(grpcOnRest)
	require.ErrorIs(t, err, runnable.ErrInvalid)
	require.Contains(t, err.Error(), "HTTP status")
}

func TestAPolicyOutsideTheInstallationBoundsIsRefused(t *testing.T) {
	tooManyAttempts := connectBinding()
	tooManyAttempts.Policy.MaxAttempts = runnable.MaxOperationAttempts + 1
	_, err := runnable.EncodePrepared(tooManyAttempts)
	require.ErrorIs(t, err, runnable.ErrInvalid)

	noAuthority := connectBinding()
	noAuthority.Policy.Audience = ""
	_, err = runnable.EncodePrepared(noAuthority)
	require.ErrorIs(t, err, runnable.ErrInvalid)

	wideningLookup := connectBinding()
	wideningLookup.Policy.LookupScopes = []*basev1.WorkScopeV1{{ResourceKind: "acme.item", Actions: []string{"write"}}}
	_, err = runnable.EncodePrepared(wideningLookup)
	require.ErrorIs(t, err, runnable.ErrInvalid)
}

// An operation's attempt budget is its own declaration: one longer than a
// minute — a reasoning model call — is carried exactly as declared by every
// reader a declaration reaches (a method option, an OpenAPI marker, a prepared
// binding delivered as configuration), up to the platform's hard bound and not
// one nanosecond past it. A bound one reader held differently would generate
// a binding another refuses to install.
func TestADeclaredAttemptIsHonouredUpToThePlatformBoundByEveryReader(t *testing.T) {
	for _, test := range []struct {
		attempt time.Duration
		valid   bool
	}{
		{270 * time.Second, true},
		{runnable.MaxAttemptTimeout, true},
		{runnable.MaxAttemptTimeout + time.Nanosecond, false},
	} {
		t.Run(test.attempt.String(), func(t *testing.T) {
			check := func(t *testing.T, got time.Duration, err error) {
				t.Helper()
				if !test.valid {
					require.ErrorIs(t, err, runnable.ErrInvalid)
					require.ErrorContains(t, err, "attempt_timeout")
					return
				}
				require.NoError(t, err)
				require.Equal(t, test.attempt, got)
			}

			t.Run("method option", func(t *testing.T) {
				declared := declaredOperation()
				declared.AttemptTimeout = durationpb.New(test.attempt)
				declared.TotalTimeout = durationpb.New(test.attempt)
				_, spec, err := runnable.PackageFromMethod(ingestionFiles(t, declared), ingestLocation(), ingestOwner(), applyText)
				if spec == nil {
					check(t, 0, err)
					return
				}
				check(t, spec.AttemptTimeout, err)
			})

			t.Run("openapi marker", func(t *testing.T) {
				spec, err := markerSpec(t, func(d map[string]any) {
					d["attempt_timeout"] = protoDuration(test.attempt)
					d["total_timeout"] = protoDuration(test.attempt)
				})
				if spec == nil {
					check(t, 0, err)
					return
				}
				check(t, spec.AttemptTimeout, err)
			})

			t.Run("delivered prepared binding", func(t *testing.T) {
				// Encoded at a valid budget and rewritten after, so the value is
				// one the decoder alone has to judge, as an installation does.
				var fields map[string]any
				require.NoError(t, json.Unmarshal(encoded(t, connectBinding()), &fields))
				policy := fields["policy"].(map[string]any)
				policy["attempt_timeout"] = protoDuration(test.attempt)
				policy["total_timeout"] = policy["attempt_timeout"]
				policy["max_attempts"] = 1
				value, err := json.Marshal(fields)
				require.NoError(t, err)
				decoded, err := runnable.DecodePrepared(value)
				if decoded == nil {
					check(t, 0, err)
					return
				}
				check(t, decoded.GetPolicy().GetAttemptTimeout().AsDuration(), err)
			})
		})
	}
}

// protoDuration spells a duration as protobuf JSON does: seconds, with the
// nanoseconds a Go Duration's own spelling would round away.
func protoDuration(d time.Duration) string {
	return fmt.Sprintf("%d.%09ds", d/time.Second, d%time.Second)
}

func TestADeliveredValueIsHeldToItsContractDigest(t *testing.T) {
	stated := connectBinding()
	stated.ContractDigest = "sha256:" + strings.Repeat("0", 64)
	_, err := runnable.EncodePrepared(stated)
	require.ErrorIs(t, err, runnable.ErrInvalid)
	require.Contains(t, err.Error(), "derives")

	otherSchemaStated := connectBinding()
	otherSchemaStated.Schema = "codefly.runnable-prepared/later"
	_, err = runnable.EncodePrepared(otherSchemaStated)
	require.ErrorIs(t, err, runnable.ErrInvalid)
	require.Contains(t, err.Error(), `"codefly.runnable-prepared/later", which is unknown`)
	require.Contains(t, err.Error(), "state the schema as "+runnable.PreparedSchema)

	// An owner that republishes a changed contract derives another digest, and
	// the value delivered for the contract it used to publish is refused
	// rather than called with a payload shaped for it.
	drifted := connectBinding()
	drifted.ContractDigest = ""
	value := encoded(t, drifted)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(value, &fields))
	fields["contract"] = json.RawMessage(`{"protocol":"codefly.runnable.service/v1","input":{"fields":[{"name":"item","type":"STRING"},{"name":"revision","type":"INTEGER"}]},"output":{"fields":[{"name":"applied","type":"BOOLEAN"}]}}`)
	tampered, err := json.Marshal(fields)
	require.NoError(t, err)
	_, err = runnable.DecodePrepared(tampered)
	require.ErrorIs(t, err, runnable.ErrInvalid)
	require.Contains(t, err.Error(), "contract digest")
}

func TestAPreparedValueIsReadStrictly(t *testing.T) {
	value := encoded(t, connectBinding())

	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(value, &fields))

	unknown := map[string]json.RawMessage{}
	for key, raw := range fields {
		unknown[key] = raw
	}
	unknown["descriptors"] = json.RawMessage(`"AAAA"`)
	withUnknown, err := json.Marshal(unknown)
	require.NoError(t, err)
	_, err = runnable.DecodePrepared(withUnknown)
	require.ErrorIs(t, err, runnable.ErrInvalid)

	otherSchema := map[string]json.RawMessage{}
	for key, raw := range fields {
		otherSchema[key] = raw
	}
	otherSchema["schema"] = json.RawMessage(`"codefly.runnable-prepared/later"`)
	withOtherSchema, err := json.Marshal(otherSchema)
	require.NoError(t, err)
	_, err = runnable.DecodePrepared(withOtherSchema)
	require.ErrorIs(t, err, runnable.ErrInvalid)
	require.Contains(t, err.Error(), `"codefly.runnable-prepared/later", which is unknown`)
	require.Contains(t, err.Error(), "state the schema as "+runnable.PreparedSchema)

	_, err = runnable.DecodePrepared(nil)
	require.ErrorIs(t, err, runnable.ErrInvalid)
	require.ErrorContains(t, err, "outside (0,")
	// A document that is valid in every other way, padded past the bound: only
	// the size can refuse it.
	padded := append(append([]byte{}, value...), []byte(strings.Repeat(" ", runnable.MaxPreparedBytes+1-len(value)))...)
	_, err = runnable.DecodePrepared(padded[:runnable.MaxPreparedBytes])
	require.NoError(t, err, "at the bound the padded document is still read")
	_, err = runnable.DecodePrepared(padded)
	require.ErrorIs(t, err, runnable.ErrInvalid)
	require.ErrorContains(t, err, "outside (0,")
	_, err = runnable.DecodePrepared([]byte("not a document"))
	require.ErrorIs(t, err, runnable.ErrInvalid)
}

// A worker installing the derived operations of its workspace receives every
// prepared binding as workspace configuration. The form that carried an
// owner's descriptor closure per operation put a 150 KB string into the
// environment for each, which Linux refuses at exec; these are small enough
// that none of them is delivered by file at all.
func TestAWorkerReceivingTwentyFourOperationsStaysUnderLinuxLimits(t *testing.T) {
	info := &basev1.ConfigurationInformation{Name: "runnable-bindings"}
	for i := 0; i < 24; i++ {
		binding := connectBinding()
		binding.Operation.Spelling = fmt.Sprintf("/acme.items.v1.Items/Apply%02d", i)
		binding.Call.Route = &runnablev1.PreparedCall_Connect{Connect: &runnablev1.ConnectProcedure{Procedure: binding.Operation.GetSpelling()}}
		info.ConfigurationValues = append(info.ConfigurationValues, &basev1.ConfigurationValue{
			Key:   fmt.Sprintf("ACME__OPERATION_%02d", i),
			Value: string(encoded(t, binding)),
		})
	}
	configuration := &basev1.Configuration{Origin: resources.ConfigurationWorkspace, Infos: []*basev1.ConfigurationInformation{info}}

	envs, err := resources.ConfigurationAsEnvironmentVariables(configuration, "local", false)
	require.NoError(t, err)
	require.Len(t, envs, 24)
	total := 0
	for _, env := range envs {
		require.False(t, env.File, env.Key)
	}
	require.NoError(t, resources.CheckProcessEnvironment(envs))
	for _, entry := range resources.EnvironmentVariableAsStrings(envs) {
		require.Less(t, len(entry)+1, resources.MaxEnvironmentStringBytes, strings.SplitN(entry, "=", 2)[0])
		total += len(entry) + 1
	}
	require.Less(t, total, resources.MaxEnvironmentStringBytes)
	t.Logf("24 operations: %d environment bytes, no file carrier", total)
}

// There is one prepared-binding schema, and it names the current form. The
// number the form was called while it had predecessors is a schema this reader
// does not know, refused by name like any other.
func TestAPreparedValueStatingAnotherSchemaIsRefusedByName(t *testing.T) {
	value := encoded(t, connectBinding())
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(value, &fields))
	for _, stated := range []string{
		"codefly.runnable-prepared/later",
		"codefly.runnable-prepared/v3", // version-guard:allow the label the current form used to state, refused by name
		"",
	} {
		fields["schema"], _ = json.Marshal(stated)
		relabelled, err := json.Marshal(fields)
		require.NoError(t, err)
		_, err = runnable.DecodePrepared(relabelled)
		require.ErrorIs(t, err, runnable.ErrInvalid, stated)
		require.Contains(t, err.Error(), "which is unknown", stated)
		require.Contains(t, err.Error(), "state the schema as "+runnable.PreparedSchema, stated)
	}
}

// The earlier forms delivered the owner's canonical package and binding, with
// its descriptors embedded or referenced by digest. One of them stating the
// current schema is refused for what it carries, never read as a call.
func TestAnEarlierPreparedFormStatingTheCurrentSchemaIsRefusedByContent(t *testing.T) {
	for name, earlier := range map[string]string{
		"descriptor set by digest": `{"schema":"` + runnable.PreparedSchema + `","package":{},"binding":{},"operation":{},"descriptor_set":{"digest":"sha256:` + strings.Repeat("0", 64) + `","contract":"sha256:` + strings.Repeat("1", 64) + `"}}`,
		"embedded descriptors":     `{"schema":"` + runnable.PreparedSchema + `","package":{},"binding":{},"operation":{},"descriptors":"AAAA"}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := runnable.DecodePrepared([]byte(earlier))
			require.ErrorIs(t, err, runnable.ErrInvalid)
			require.Contains(t, err.Error(), "the earlier form")
			require.Contains(t, err.Error(), "whatever schema it states")
			require.NotContains(t, err.Error(), "which is unknown")
		})
	}

	// A current value that also carries an earlier field is the earlier form.
	value := encoded(t, connectBinding())
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(value, &fields))
	fields["binding"] = json.RawMessage(`{}`)
	mixed, err := json.Marshal(fields)
	require.NoError(t, err)
	_, err = runnable.DecodePrepared(mixed)
	require.ErrorIs(t, err, runnable.ErrInvalid)
	require.Contains(t, err.Error(), "the earlier form")
}
