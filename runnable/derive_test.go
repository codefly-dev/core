package runnable_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	runnablev1 "github.com/codefly-dev/core/generated/go/codefly/runnable/v1"
	"github.com/codefly-dev/core/runnable"
)

// hopPolicyFile is authority.hop.v1's policy.proto as a module's contract
// ships it: core links no Go type for it and reads it from the descriptors.
func hopPolicyFile(t *testing.T) protoreflect.FileDescriptor {
	t.Helper()
	label := descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name:       proto.String("authority/hop/v1/policy.proto"),
		Package:    proto.String("authority.hop.v1"),
		Syntax:     proto.String("proto3"),
		Dependency: []string{"google/protobuf/descriptor.proto"},
		MessageType: []*descriptorpb.DescriptorProto{
			message("Policy", repeated(named("requires", 1, tMessage, ".authority.hop.v1.Requirement")), scalar("any_checked_caller", 2, tBool), repeated(named("carries", 3, tMessage, ".authority.hop.v1.Requirement"))),
			{Name: proto.String("Requirement"), Field: []*descriptorpb.FieldDescriptorProto{
				scalar("resource_kind", 1, tString), {Name: proto.String("actions"), Number: proto.Int32(2), Label: label, Type: tString.Enum(), JsonName: proto.String("actions")}}},
		},
		Extension: []*descriptorpb.FieldDescriptorProto{{
			Name: proto.String("policy"), Number: proto.Int32(51100), Type: tMessage.Enum(),
			TypeName: proto.String(".authority.hop.v1.Policy"), Extendee: proto.String(".google.protobuf.MethodOptions"),
			JsonName: proto.String("policy"),
		}},
	}, protoregistry.GlobalFiles)
	require.NoError(t, err)
	return file
}

// requirement is one (resource_kind, actions) entry of a hop policy.
type requirement struct {
	kind    string
	actions []string
}

// hopMethod is an rpc carrying only authority.hop.v1.policy, encoded as the
// unknown bytes a reader without the Go type sees.
func hopMethod(t *testing.T, policyFile protoreflect.FileDescriptor, name string, anyChecked bool, requires ...requirement) *descriptorpb.MethodDescriptorProto {
	t.Helper()
	return hopMethodWithCarries(t, policyFile, name, anyChecked, requires, nil)
}

func hopMethodWithCarries(t *testing.T, policyFile protoreflect.FileDescriptor, name string, anyChecked bool, requires, carries []requirement) *descriptorpb.MethodDescriptorProto {
	t.Helper()
	policyType := dynamicpb.NewMessageType(policyFile.Messages().ByName("Policy"))
	policy := policyType.New()
	for field, requires := range map[protoreflect.Name][]requirement{"requires": requires, "carries": carries} {
		requiresField := policy.Descriptor().Fields().ByName(field)
		list := policy.Mutable(requiresField).List()
		for _, r := range requires {
			entry := list.NewElement().Message()
			entry.Set(entry.Descriptor().Fields().ByName("resource_kind"), protoreflect.ValueOfString(r.kind))
			actions := entry.Mutable(entry.Descriptor().Fields().ByName("actions")).List()
			for _, action := range r.actions {
				actions.Append(protoreflect.ValueOfString(action))
			}
			list.Append(protoreflect.ValueOfMessage(entry))
		}
	}
	if anyChecked {
		policy.Set(policy.Descriptor().Fields().ByName("any_checked_caller"), protoreflect.ValueOfBool(true))
	}
	options := &descriptorpb.MethodOptions{}
	proto.SetExtension(options, dynamicpb.NewExtensionType(policyFile.Extensions().ByName("policy")), policy.Interface())
	raw, err := proto.Marshal(options)
	require.NoError(t, err)
	unknown := &descriptorpb.MethodOptions{}
	require.NoError(t, proto.Unmarshal(raw, unknown))
	method := operationMethod(name, ".documents.ingest.v1.ApplyTextRequest", ".documents.ingest.v1.ApplyTextResponse", nil)
	method.Options = unknown
	return method
}

func hopFiles(t *testing.T, methods ...*descriptorpb.MethodDescriptorProto) *protoregistry.Files {
	t.Helper()
	return hopFilesFor(t, ingestion(nil, methods...))
}

func hopFilesFor(t *testing.T, spec fileSpec) *protoregistry.Files {
	t.Helper()
	policyFile := hopPolicyFile(t)
	spec.imports = append(spec.imports, "authority/hop/v1/policy.proto")
	resolver := &protoregistry.Files{}
	require.NoError(t, resolver.RegisterFile(policyFile))
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		_ = resolver.RegisterFile(fd)
		return true
	})
	file, err := protodesc.NewFile(spec.proto(), resolver)
	require.NoError(t, err)
	files := &protoregistry.Files{}
	require.NoError(t, files.RegisterFile(policyFile))
	require.NoError(t, files.RegisterFile(file))
	return files
}

// A read derives candidate metadata and recomputes without a receipt.
func TestAMethodDeclaringOnlyItsAuthorityPolicyIsAReadTool(t *testing.T) {
	files := hopFiles(t, hopMethod(t, hopPolicyFile(t), "ApplyText", false, requirement{"documents", []string{"read"}}))
	pkg, spec, err := runnable.PackageFromMethod(files, ingestLocation(), ingestOwner(), applyText)
	require.NoError(t, err)
	require.Equal(t, basev1.RunnableExecution_RECOVERY_RECOMPUTE, pkg.GetExecution().GetRecovery())
	require.Equal(t, basev1.RunnableExecution_RECOVERY_RECOMPUTE, spec.Recovery)
	require.Empty(t, spec.LookupScopes)
	require.Empty(t, spec.LookupMethod)
	require.Equal(t, "documents", spec.Audience, "the audience defaults to the owner's module")
	require.True(t, proto.Equal(&basev1.WorkScopeV1{ResourceKind: "documents", Actions: []string{"read"}}, spec.InvokeScopes[0]))
	require.Equal(t, runnablev1.ToolExposure_EFFECT_READ_ONLY, spec.Tool.GetEffect())
	require.Equal(t, "ApplyText", spec.Tool.GetName())

	// The policy delivers: a prepared binding carries it and presents it as a
	// read-only tool, with no receipt lookup to wire.
	tool, err := runnable.ToolFromPrepared(preparedFor(t, spec))
	require.NoError(t, err)
	require.Equal(t, runnablev1.ToolExposure_EFFECT_READ_ONLY, tool.GetEffect())
}

// Anything that is not a read is a mutation resolved by its receipt, read
// through the SDK's generic lookup under the very scopes that made the effect,
// and attempted once. Nothing is added to what the hop requires: a kind with no
// read permission still mints.
func TestAMethodWhosePolicyWritesIsAMutationToolResolvedByItsReceipt(t *testing.T) {
	files := hopFiles(t, hopMethod(t, hopPolicyFile(t), "ApplyText", false,
		requirement{"documents", []string{"write"}}, requirement{"documents.collection", []string{"read"}}))
	pkg, spec, err := runnable.PackageFromMethod(files, ingestLocation(), ingestOwner(), applyText)
	require.NoError(t, err)
	require.Equal(t, basev1.RunnableExecution_RECOVERY_RECEIPT, pkg.GetExecution().GetRecovery())
	require.Equal(t, runnablev1.ToolExposure_EFFECT_MUTATION, spec.Tool.GetEffect())
	require.Empty(t, spec.LookupMethod, "the SDK's generic receipt lookup answers")
	require.EqualValues(t, 1, spec.MaxAttempts)
	require.Empty(t, spec.RetryableCodes)
	require.Equal(t, basev1.RunnableExecution_RECOVERY_RECEIPT, spec.Recovery, "stated, so the receipt is read under invoke")
	require.Equal(t, []string{"write"}, spec.InvokeScopes[0].GetActions(), "no read is added to a written kind")
	require.Equal(t, []string{"read"}, spec.InvokeScopes[1].GetActions())
	require.Empty(t, spec.LookupScopes)
	tool, err := runnable.ToolFromPrepared(preparedFor(t, spec))
	require.NoError(t, err)
	require.Equal(t, runnablev1.ToolExposure_EFFECT_MUTATION, tool.GetEffect())
}

func TestMethodsADefaultDerivationLeavesAlone(t *testing.T) {
	policyFile := hopPolicyFile(t)
	excluded := hopMethod(t, policyFile, "ApplyText", false, requirement{"documents", []string{"read"}})
	proto.SetExtension(excluded.Options, runnablev1.E_Exclude, true)
	_, _, err := runnable.PackageFromMethod(hopFiles(t, excluded), ingestLocation(), ingestOwner(), applyText)
	require.ErrorIs(t, err, runnable.ErrNotAnOperation)

	both := hopMethod(t, policyFile, "ApplyText", false, requirement{"documents", []string{"read"}})
	proto.SetExtension(both.Options, runnablev1.E_Exclude, true)
	proto.SetExtension(both.Options, runnablev1.E_Operation, declaredOperation())
	_, _, err = runnable.PackageFromMethod(hopFiles(t, both), ingestLocation(), ingestOwner(), applyText)
	require.ErrorIs(t, err, runnable.ErrInvalid)

	_, _, err = runnable.PackageFromMethod(hopFiles(t, hopMethod(t, policyFile, "ApplyText", true)), ingestLocation(), ingestOwner(), applyText)
	require.ErrorIs(t, err, runnable.ErrNotDerivable, "a policy requiring nothing has no authority to mint from")

	streaming := hopMethod(t, policyFile, "ApplyText", false, requirement{"documents", []string{"read"}})
	streaming.ServerStreaming = proto.Bool(true)
	_, _, err = runnable.PackageFromMethod(hopFiles(t, streaming), ingestLocation(), ingestOwner(), applyText)
	require.ErrorIs(t, err, runnable.ErrNotDerivable)

	plain := operationMethod("ApplyText", ".documents.ingest.v1.ApplyTextRequest", ".documents.ingest.v1.ApplyTextResponse", nil)
	_, _, err = runnable.PackageFromMethod(hopFiles(t, plain), ingestLocation(), ingestOwner(), applyText)
	require.ErrorIs(t, err, runnable.ErrNotAnOperation)
}

// An explicit option still wins, and is presented as a tool from the method
// with its effect from the policy beside it.
func TestAnExplicitOperationIsPresentedFromItsMethod(t *testing.T) {
	_, spec, err := runnable.PackageFromMethod(ingestionFiles(t, declaredOperation()), ingestLocation(), ingestOwner(), applyText)
	require.NoError(t, err)
	require.Equal(t, "ApplyText", spec.Tool.GetName())
	require.Equal(t, runnablev1.ToolExposure_EFFECT_MUTATION, spec.Tool.GetEffect(), "no policy is never read-only")
	require.Equal(t, basev1.RunnableExecution_RECOVERY_UNKNOWN, spec.Recovery)
	require.Equal(t, basev1.RunnableExecution_RECOVERY_RECEIPT, spec.EffectiveRecovery())
}

func TestARecomputedOperationCarriesNoReceipt(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*runnablev1.Operation)
		refusal string
	}{
		// Each half of the lookup rule alone, so neither hides the other.
		"lookup scopes": {func(o *runnablev1.Operation) { o.LookupMethod = "" }, "declares a receipt lookup"},
		"lookup method": {func(o *runnablev1.Operation) { o.LookupScopes = nil }, "declares a receipt lookup"},
		"submit": {func(o *runnablev1.Operation) {
			o.LookupScopes, o.LookupMethod = nil, ""
			o.Completion = basev1.RunnableExecution_COMPLETION_SUBMIT
		}, ""},
		"mutation tool": {func(o *runnablev1.Operation) {
			o.LookupScopes, o.LookupMethod = nil, ""
			o.Tool = &runnablev1.ToolExposure{Name: "apply", Description: "Applies.", Effect: runnablev1.ToolExposure_EFFECT_MUTATION}
		}, "only a read is safe to re-run"},
	} {
		t.Run(name, func(t *testing.T) {
			declared := declaredOperation()
			declared.Recovery = basev1.RunnableExecution_RECOVERY_RECOMPUTE
			tc.change(declared)
			_, _, err := runnable.PackageFromMethod(ingestionFiles(t, declared), ingestLocation(), ingestOwner(), applyText)
			require.ErrorIs(t, err, runnable.ErrInvalid)
			require.ErrorContains(t, err, tc.refusal)
		})
	}
	declared := declaredOperation()
	declared.Recovery = basev1.RunnableExecution_RECOVERY_RECOMPUTE
	declared.LookupScopes, declared.LookupMethod = nil, ""
	pkg, spec, err := runnable.PackageFromMethod(ingestionFiles(t, declared), ingestLocation(), ingestOwner(), applyText)
	require.NoError(t, err)
	require.Equal(t, basev1.RunnableExecution_RECOVERY_RECOMPUTE, pkg.GetExecution().GetRecovery())
	require.Equal(t, runnablev1.ToolExposure_EFFECT_READ_ONLY, spec.Tool.GetEffect())
}

// preparedFor delivers a derived spec the way a composition does.
func preparedFor(t *testing.T, spec *runnable.OperationSpec) *runnablev1.PreparedBinding {
	t.Helper()
	binding := bindingFor(spec)
	binding.ToolPublished = true
	binding.Schema = runnable.PreparedSchema
	encoded, err := runnable.EncodePrepared(binding)
	require.NoError(t, err)
	delivered, err := runnable.DecodePrepared(encoded)
	require.NoError(t, err)
	return delivered
}

// An empty lookup is identity-bound under the invoke scopes whatever recovery
// says or leaves unsaid: one rule, because the installed package carries only
// the recovery in effect. Declared lookup scopes keep every rule.
func TestAnEmptyLookupIsIdentityBoundWhateverRecoverySays(t *testing.T) {
	for _, recovery := range []basev1.RunnableExecution_Recovery{basev1.RunnableExecution_RECOVERY_UNKNOWN, basev1.RunnableExecution_RECOVERY_RECEIPT} {
		declared := declaredOperation()
		declared.LookupScopes, declared.LookupMethod = nil, ""
		declared.Recovery = recovery
		pkg, spec, err := runnable.PackageFromMethod(ingestionFiles(t, declared), ingestLocation(), ingestOwner(), applyText)
		require.NoError(t, err)
		require.Equal(t, basev1.RunnableExecution_RECOVERY_RECEIPT, pkg.GetExecution().GetRecovery())
		require.Empty(t, spec.LookupScopes)
		require.Empty(t, preparedFor(t, spec).GetPolicy().GetLookupScopes())
	}

	declared := declaredOperation()
	declared.LookupScopes = []*basev1.WorkScopeV1{{ResourceKind: "documents", Actions: []string{"ingest"}}}
	_, _, err := runnable.PackageFromMethod(ingestionFiles(t, declared), ingestLocation(), ingestOwner(), applyText)
	require.ErrorIs(t, err, runnable.ErrInvalid)
	require.ErrorContains(t, err, "not read-only")
}

// Both derived forms install on the runtime: a recomputed read and a receipt
// mutation, each with no lookup scopes (r86 B2).
func TestTheRuntimeInstallsBothDerivedForms(t *testing.T) {
	for _, recovery := range []basev1.RunnableExecution_Recovery{basev1.RunnableExecution_RECOVERY_RECOMPUTE, basev1.RunnableExecution_RECOVERY_RECEIPT} {
		t.Run(recovery.String(), func(t *testing.T) {
			declared := ownerHandlerPackage(t)
			declared.Execution.Recovery = recovery
			pkg, err := runnable.PreparePackage(declared)
			require.NoError(t, err)
			binding := sampleBinding(pkg, nil, basev1.RunnableFacility_SERVICE)
			binding.Implementation = &basev1.RunnableBinding_ServiceOperation{ServiceOperation: sampleServiceOperation()}
			binding.Authority.LookupScopes = nil
			installed, err := runnable.PrepareBinding(binding, pkg)
			require.NoError(t, err)
			require.NoError(t, runnable.VerifyBinding(installed, pkg))

			binding.Authority.InvokeScopes = nil
			_, err = runnable.PrepareBinding(binding, pkg)
			require.ErrorIs(t, err, runnable.ErrInvalid, "invoke authority stays required")
		})
	}
}

// workContext is a context owned by owner through the named actors; an actor
// spelled "principal/agent" carries an agent id.
func workContext(owner string, actors ...string) *basev1.WorkContextV1 {
	wc := &basev1.WorkContextV1{OwnerPrincipalId: owner}
	for _, actor := range actors {
		principal, agent, _ := strings.Cut(actor, "/")
		hop := &basev1.WorkActorV1{PrincipalId: principal, PrincipalKind: "agent"}
		if agent != "" {
			hop.AgentId = proto.String(agent)
		}
		wc.ActorChain = append(wc.ActorChain, hop)
	}
	return wc
}

// A receipt belongs to the caller that made the effect: owner and acting
// principal both, then the authority it is read under (r86 B1).
func TestAReceiptIsReadOnlyByTheCallerThatMadeIt(t *testing.T) {
	write := []*basev1.WorkScopeV1{{ResourceKind: "annotations.annotations", Actions: []string{"write"}}}
	read := []*basev1.WorkScopeV1{{ResourceKind: "annotations.annotations", Actions: []string{"read"}}}
	identityBound := &runnablev1.Operation{InvokeScopes: write, Recovery: basev1.RunnableExecution_RECOVERY_RECEIPT}

	recorded, err := runnable.ReceiptIdentityOf(workContext("ana", "assistant/answer-agent", "runtime-worker"))
	require.NoError(t, err)
	require.Equal(t, "ana", recorded.GetOwnerPrincipalId())
	require.Len(t, recorded.GetActors(), 2)
	require.Equal(t, "answer-agent", recorded.GetActors()[0].GetAgentId())
	caller := func(actors ...string) *basev1.WorkContextV1 { return workContext("ana", actors...) }
	chain := []string{"assistant/answer-agent", "runtime-worker"}

	require.NoError(t, runnable.AdmitReceiptLookup(identityBound, recorded, caller(chain...), write))
	for name, refused := range map[string]func() error{
		"another person in the tenant": func() error {
			return runnable.AdmitReceiptLookup(identityBound, recorded, workContext("bob", chain...), write)
		},
		"another agent at an intermediate hop": func() error {
			return runnable.AdmitReceiptLookup(identityBound, recorded, caller("other-agent", "runtime-worker"), write)
		},
		"another agent sharing the principal": func() error {
			return runnable.AdmitReceiptLookup(identityBound, recorded, caller("assistant/other-agent", "runtime-worker"), write)
		},
		"the same person acting directly": func() error {
			return runnable.AdmitReceiptLookup(identityBound, recorded, caller(), write)
		},
		"the caller no longer holding the invoke scopes": func() error {
			return runnable.AdmitReceiptLookup(identityBound, recorded, caller(chain...), read)
		},
		"a receipt recording no identity": func() error {
			return runnable.AdmitReceiptLookup(identityBound, nil, caller(chain...), write)
		},
		"a recomputed read, which keeps no receipt": func() error {
			return runnable.AdmitReceiptLookup(&runnablev1.Operation{InvokeScopes: read, Recovery: basev1.RunnableExecution_RECOVERY_RECOMPUTE}, recorded, caller(chain...), read)
		},
		"declared lookup scopes the caller does not hold": func() error {
			declared := &runnablev1.Operation{InvokeScopes: write, LookupScopes: read}
			return runnable.AdmitReceiptLookup(declared, recorded, caller(chain...), write)
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, refused(), runnable.ErrReceiptNotAdmitted)
		})
	}
}

// A receipt lookup is recovery's, never an operation of its own.
func TestAReceiptLookupIsNeverDerived(t *testing.T) {
	policyFile := hopPolicyFile(t)
	lookup := hopMethod(t, policyFile, "LookupApplyText", false, requirement{"documents", []string{"read"}})
	apply := hopMethod(t, policyFile, "ApplyText", false, requirement{"documents", []string{"write"}})
	files := hopFiles(t, apply, lookup)
	_, _, err := runnable.PackageFromMethod(files, ingestLocation(), ingestOwner(), "/documents.ingest.v1.IngestionService/LookupApplyText")
	require.ErrorIs(t, err, runnable.ErrNotAnOperation)
	require.ErrorContains(t, err, "receipt lookup")
	// The fixture's LookupText is ApplyText's declared lookup_method.
	declared := hopMethod(t, policyFile, "LookupText", false, requirement{"documents", []string{"read"}})
	marked := operationMethod("ApplyText", ".documents.ingest.v1.ApplyTextRequest", ".documents.ingest.v1.ApplyTextResponse", declaredOperation())
	spec := ingestion(nil, marked)
	spec.services[0].Method = []*descriptorpb.MethodDescriptorProto{marked, declared}
	_, _, err = runnable.PackageFromMethod(hopFilesFor(t, spec), ingestLocation(), ingestOwner(), "/documents.ingest.v1.IngestionService/LookupText")
	require.ErrorIs(t, err, runnable.ErrNotAnOperation)
}

func TestDerivedNamesAreBoundedDeterministically(t *testing.T) {
	long := strings.Repeat("GetDocumentTransformationReceipt", 3)
	bounded := runnable.BoundedName(long, 64, "_")
	require.Len(t, bounded, 64)
	require.Equal(t, bounded, runnable.BoundedName(long, 64, "_"))
	require.NotEqual(t, bounded, runnable.BoundedName(long+"s", 64, "_"))
	require.Equal(t, "Short", runnable.BoundedName("Short", 64, "_"))
}

// A guarded invocation replays a committed response only to the identity it
// was recorded for; any other caller is refused as a conflict carrying no
// content (r100 M-B).
func TestAReceiptIsReplayedOnlyToTheCallerThatMadeIt(t *testing.T) {
	recorded, err := runnable.ReceiptIdentityOf(workContext("ana", "assistant/answer-agent"))
	require.NoError(t, err)
	require.NoError(t, runnable.AdmitReceiptReplay(recorded, workContext("ana", "assistant/answer-agent")))
	for _, other := range []*basev1.WorkContextV1{
		workContext("bob", "assistant/answer-agent"),
		workContext("ana", "assistant/other-agent"),
		workContext("ana"),
		{},
	} {
		err := runnable.AdmitReceiptReplay(recorded, other)
		require.ErrorIs(t, err, runnable.ErrReceiptConflict)
		require.NotContains(t, err.Error(), "ana", "a conflict says nothing of whose receipt it is")
	}
	require.ErrorIs(t, runnable.AdmitReceiptReplay(nil, workContext("ana")), runnable.ErrReceiptConflict)
}

// A submitted operation's answer is learnable only through its receipt, so it
// keeps lookup scopes required until a runtime mints a lookup under invoke
// (r100 m-C), at declaration and at install.
func TestASubmittedOperationKeepsItsLookupScopes(t *testing.T) {
	declared := declaredOperation()
	declared.Completion = basev1.RunnableExecution_COMPLETION_SUBMIT
	declared.LookupScopes = nil
	_, _, err := runnable.PackageFromMethod(ingestionFiles(t, declared), ingestLocation(), ingestOwner(), applyText)
	require.ErrorIs(t, err, runnable.ErrInvalid)
	require.ErrorContains(t, err, "lookup_scopes")

	pkgDeclared := ownerHandlerPackage(t)
	pkgDeclared.Execution.Recovery = basev1.RunnableExecution_RECOVERY_RECEIPT
	pkgDeclared.Execution.Completion = basev1.RunnableExecution_COMPLETION_SUBMIT
	pkg, err := runnable.PreparePackage(pkgDeclared)
	require.NoError(t, err)
	binding := sampleBinding(pkg, nil, basev1.RunnableFacility_SERVICE)
	binding.Implementation = &basev1.RunnableBinding_ServiceOperation{ServiceOperation: sampleServiceOperation()}
	binding.Authority.LookupScopes = nil
	_, err = runnable.PrepareBinding(binding, pkg)
	require.ErrorIs(t, err, runnable.ErrInvalid)
}

func TestOptionalWritesPreventReadInferenceWithoutExpandingGrants(t *testing.T) {
	for _, action := range []string{"write", "read"} {
		method := hopMethodWithCarries(t, hopPolicyFile(t), "ApplyText", false, []requirement{{"documents", []string{"read"}}}, []requirement{{"content", []string{action}}})
		_, spec, err := runnable.PackageFromMethod(hopFiles(t, method), ingestLocation(), ingestOwner(), applyText)
		require.NoError(t, err)
		require.Len(t, spec.InvokeScopes, 1)
		require.Equal(t, "documents", spec.InvokeScopes[0].ResourceKind)
		if action == "write" {
			require.Equal(t, runnablev1.ToolExposure_EFFECT_MUTATION, spec.Tool.Effect)
			require.Equal(t, basev1.RunnableExecution_RECOVERY_RECEIPT, spec.Recovery)
			require.EqualValues(t, 1, spec.MaxAttempts)
		} else {
			require.Equal(t, runnablev1.ToolExposure_EFFECT_READ_ONLY, spec.Tool.Effect)
		}
	}
}

func TestExplicitReadMustAgreeWithAuthority(t *testing.T) {
	read := []requirement{{"documents", []string{"read"}}}
	write := []requirement{{"documents", []string{"write"}}}
	for _, tc := range []struct {
		name                           string
		requires, carries              []requirement
		anyChecked, recompute, invalid bool
	}{
		{name: "explicit read requires write", requires: write, invalid: true},
		{name: "recompute requires write", requires: write, recompute: true, invalid: true},
		{name: "recompute carries write", requires: read, carries: write, recompute: true, invalid: true},
		{name: "explicit read requires read", requires: read},
		{name: "any checked caller has no conflicting action", anyChecked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := hopMethodWithCarries(t, hopPolicyFile(t), "ApplyText", tc.anyChecked, tc.requires, tc.carries)
			declared := declaredOperation()
			declared.LookupMethod, declared.LookupScopes = "", nil
			declared.InvokeScopes[0].Actions = []string{"read"}
			if tc.recompute {
				declared.Recovery = basev1.RunnableExecution_RECOVERY_RECOMPUTE
			} else {
				declared.Tool = exposedTool()
				declared.Tool.Effect = runnablev1.ToolExposure_EFFECT_READ_ONLY
			}
			proto.SetExtension(method.Options, runnablev1.E_Operation, declared)
			_, spec, err := runnable.PackageFromMethod(hopFiles(t, method), ingestLocation(), ingestOwner(), applyText)
			if tc.invalid {
				require.ErrorIs(t, err, runnable.ErrInvalid)
				require.ErrorContains(t, err, "non-read permissions")
				return
			}
			require.NoError(t, err)
			require.Equal(t, runnablev1.ToolExposure_EFFECT_READ_ONLY, spec.Tool.Effect)
		})
	}
}

func TestExecutionGatesOnExplicitStatelessCalls(t *testing.T) {
	exec := requirement{"tasks", []string{"execute"}}
	run := requirement{"jobs", []string{"run"}}
	for _, tc := range []struct {
		name              string
		requires, carries []requirement
		change            func(*runnablev1.Operation)
		valid             bool
	}{
		{name: "execution and run", requires: []requirement{exec, run}, valid: true},
		{name: "reordered gates", requires: []requirement{exec, run}, change: func(o *runnablev1.Operation) {
			o.InvokeScopes[0], o.InvokeScopes[1] = o.InvokeScopes[1], o.InvokeScopes[0]
		}},
		{name: "submitted", requires: []requirement{exec}, change: func(o *runnablev1.Operation) { o.Completion = basev1.RunnableExecution_COMPLETION_SUBMIT }},
		{name: "run alone", requires: []requirement{run}, valid: true},
		{name: "missing effect", requires: []requirement{exec}, change: func(o *runnablev1.Operation) { o.Tool.Effect = 0 }},
		{name: "different resource", requires: []requirement{exec}, change: func(o *runnablev1.Operation) { o.InvokeScopes[0].ResourceKind = "others" }},
		{name: "additional resource id", requires: []requirement{exec}, change: func(o *runnablev1.Operation) { o.InvokeScopes[0].ResourceIds = []string{"one"} }},
		{name: "inferred effect", requires: []requirement{exec}, change: func(o *runnablev1.Operation) { o.Tool = nil }},
		{name: "receipt", requires: []requirement{exec}, change: func(o *runnablev1.Operation) { o.Recovery = basev1.RunnableExecution_RECOVERY_RECEIPT }},
		{name: "optional write", requires: []requirement{exec}, carries: []requirement{{"records", []string{"write"}}}},
		{name: "optional execution", requires: []requirement{exec}, carries: []requirement{run}, valid: true},
		{name: "optional execution promoted", requires: []requirement{exec}, carries: []requirement{run}, change: func(o *runnablev1.Operation) { o.InvokeScopes = append(o.InvokeScopes, scope("jobs", nil, "run")) }},
		{name: "mixed actions", requires: []requirement{{"jobs", []string{"run", "write"}}}},
		{name: "other action", requires: []requirement{{"jobs", []string{"start"}}}},
		{name: "extra scope", requires: []requirement{exec}, change: func(o *runnablev1.Operation) { o.InvokeScopes = append(o.InvokeScopes, scope("records", nil, "write")) }},
		{name: "missing gate", requires: []requirement{exec, run}, change: func(o *runnablev1.Operation) { o.InvokeScopes = o.InvokeScopes[:1] }},
		{name: "different action", requires: []requirement{exec}, change: func(o *runnablev1.Operation) { o.InvokeScopes[0].Actions = []string{"run"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := hopMethodWithCarries(t, hopPolicyFile(t), "ApplyText", false, tc.requires, tc.carries)
			o := declaredOperation()
			o.LookupMethod, o.LookupScopes, o.InvokeScopes = "", nil, nil
			for _, r := range tc.requires {
				o.InvokeScopes = append(o.InvokeScopes, scope(r.kind, nil, r.actions...))
			}
			o.Recovery = basev1.RunnableExecution_RECOVERY_RECOMPUTE
			o.Tool = exposedTool()
			o.Tool.Effect = runnablev1.ToolExposure_EFFECT_READ_ONLY
			if tc.change != nil {
				tc.change(o)
			}
			proto.SetExtension(method.Options, runnablev1.E_Operation, o)
			_, spec, err := runnable.PackageFromMethod(hopFiles(t, method), ingestLocation(), ingestOwner(), applyText)
			if !tc.valid {
				require.ErrorIs(t, err, runnable.ErrInvalid)
				return
			}
			require.NoError(t, err)
			require.Equal(t, runnablev1.ToolExposure_EFFECT_READ_ONLY, spec.Tool.Effect)
			require.Len(t, spec.InvokeScopes, len(o.InvokeScopes))
			for i, want := range o.InvokeScopes {
				require.True(t, proto.Equal(want, spec.InvokeScopes[i]))
			}
		})
	}
	for _, optional := range [][]requirement{nil, {{"records", []string{"write"}}}} {
		method := hopMethodWithCarries(t, hopPolicyFile(t), "ApplyText", false, []requirement{exec, run}, optional)
		_, spec, err := runnable.PackageFromMethod(hopFiles(t, method), ingestLocation(), ingestOwner(), applyText)
		require.NoError(t, err)
		require.Equal(t, runnablev1.ToolExposure_EFFECT_MUTATION, spec.Tool.Effect)
		require.Equal(t, basev1.RunnableExecution_RECOVERY_RECEIPT, spec.Recovery)
	}
}

func TestExecutionGatesDoNotExposeAReceiptLookup(t *testing.T) {
	for _, name := range []string{"LookupText", "LookupApplyText"} {
		t.Run(name, func(t *testing.T) {
			lookup := hopMethod(t, hopPolicyFile(t), name, false, requirement{"jobs", []string{"run"}})
			read := declaredOperation()
			read.LookupMethod, read.LookupScopes = "", nil
			read.InvokeScopes = []*basev1.WorkScopeV1{scope("jobs", nil, "run")}
			read.Recovery = basev1.RunnableExecution_RECOVERY_RECOMPUTE
			read.Tool = exposedTool()
			read.Tool.Effect = runnablev1.ToolExposure_EFFECT_READ_ONLY
			proto.SetExtension(lookup.Options, runnablev1.E_Operation, read)

			write := declaredOperation()
			if name == "LookupApplyText" {
				write.LookupMethod = "" // The sibling name alone marks this lookup.
			}
			apply := operationMethod("ApplyText", lookup.GetInputType(), lookup.GetOutputType(), write)
			spec := ingestion(nil, apply)
			spec.services[0].Method = []*descriptorpb.MethodDescriptorProto{apply, lookup}
			_, _, err := runnable.PackageFromMethod(hopFilesFor(t, spec), ingestLocation(), ingestOwner(), "/documents.ingest.v1.IngestionService/"+name)
			require.ErrorIs(t, err, runnable.ErrInvalid)
			require.ErrorContains(t, err, "receipt lookup")
		})
	}
}

func TestDeclaredWriteKeepsReceiptRecovery(t *testing.T) {
	method := hopMethodWithCarries(t, hopPolicyFile(t), "ApplyText", false, []requirement{{"documents", []string{"write"}}}, nil)
	o := declaredOperation()
	o.LookupMethod = ""
	o.InvokeScopes[0].Actions = []string{"write", "read"}
	o.Tool = exposedTool()
	o.Tool.Effect = runnablev1.ToolExposure_EFFECT_MUTATION
	o.Recovery = basev1.RunnableExecution_RECOVERY_RECEIPT
	proto.SetExtension(method.Options, runnablev1.E_Operation, o)
	_, spec, err := runnable.PackageFromMethod(hopFiles(t, method), ingestLocation(), ingestOwner(), applyText)
	require.NoError(t, err)
	require.Equal(t, o.Tool.Effect, spec.Tool.Effect)
	require.Equal(t, o.Recovery, spec.Recovery)
	require.True(t, proto.Equal(o.LookupScopes[0], spec.LookupScopes[0]))
}
