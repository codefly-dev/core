package runnable_test

import (
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	runnablev1 "github.com/codefly-dev/core/generated/go/codefly/runnable/v1"
	"github.com/codefly-dev/core/runnable"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"testing"
)

func TestOneAttemptCallRequiresVerifiedExactPolicy(t *testing.T) {
	binding := connectBinding()
	binding.Policy.Recovery = basev1.RunnableExecution_RECOVERY_RECEIPT
	binding.Policy.MaxAttempts = 1
	binding.Policy.RetryableCodes = nil
	binding.Policy.LookupScopes = nil
	admitted, err := runnable.DecodePrepared(encoded(t, binding))
	require.NoError(t, err)
	require.NoError(t, runnable.ValidateOneAttemptCall(admitted))
	require.Error(t, runnable.ValidateOneAttemptCall(nil))
	const earlier, oneAttempt = "", "one-attempt call requires"
	for name, tc := range map[string]struct {
		change  func(*runnablev1.PreparedBinding)
		refusal string
	}{
		// Refused while the prepared value itself is verified.
		"missing digest":      {func(b *runnablev1.PreparedBinding) { b.ContractDigest = "" }, earlier},
		"changed contract":    {func(b *runnablev1.PreparedBinding) { b.Contract.Output.Fields[0].Name = "changed" }, earlier},
		"wrong route":         {func(b *runnablev1.PreparedBinding) { b.Call.GetConnect().Procedure = "/other.Service/Method" }, earlier},
		"no audience":         {func(b *runnablev1.PreparedBinding) { b.Policy.Audience = "" }, earlier},
		"no invoke authority": {func(b *runnablev1.PreparedBinding) { b.Policy.InvokeScopes = nil }, earlier},
		// A submitted or unstated completion is refused while the value is
		// verified: neither is a prepared policy without more authority.
		// The rest are refused by the one-attempt rule and nothing before it.
		"unspecified recovery": {func(b *runnablev1.PreparedBinding) { b.Policy.Recovery = basev1.RunnableExecution_RECOVERY_UNKNOWN }, oneAttempt},
		"recompute":            {func(b *runnablev1.PreparedBinding) { b.Policy.Recovery = basev1.RunnableExecution_RECOVERY_RECOMPUTE }, oneAttempt},
		"submit":               {func(b *runnablev1.PreparedBinding) { b.Policy.Completion = basev1.RunnableExecution_COMPLETION_SUBMIT }, earlier},
		"no completion":        {func(b *runnablev1.PreparedBinding) { b.Policy.Completion = basev1.RunnableExecution_COMPLETION_UNKNOWN }, earlier},
		"two attempts":         {func(b *runnablev1.PreparedBinding) { b.Policy.MaxAttempts = 2 }, oneAttempt},
		"retry code":           {func(b *runnablev1.PreparedBinding) { b.Policy.RetryableCodes = []string{"UNAVAILABLE"} }, oneAttempt},
		"lookup route":         {func(b *runnablev1.PreparedBinding) { b.Policy.LookupMethod = "/acme.items.v1.Items/LookupApply" }, oneAttempt},
		// A read-only scope the invoke scopes cover is a valid lookup authority
		// everywhere else, so only this rule refuses it.
		"lookup authority": {func(b *runnablev1.PreparedBinding) {
			b.Policy.LookupScopes = []*basev1.WorkScopeV1{{ResourceKind: "acme.item", Actions: []string{runnable.ReadOnlyScopeAction}}}
		}, oneAttempt},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := proto.CloneOf(admitted)
			tc.change(candidate)
			err := runnable.ValidateOneAttemptCall(candidate)
			require.ErrorIs(t, err, runnable.ErrInvalid)
			if tc.refusal == earlier {
				require.NotContains(t, err.Error(), oneAttempt)
				return
			}
			require.ErrorContains(t, err, tc.refusal)
		})
	}
}
