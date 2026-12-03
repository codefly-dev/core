package workcontext_test

import (
	"crypto/mldsa"
	"strings"
	"testing"
	"time"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/workcontext"
	"github.com/stretchr/testify/require"
)

// Compare the same full verification path with the same logical claims. The
// bytes/token metric measures the value that will travel in request metadata.
func BenchmarkVerifyWorkContextSignature(b *testing.B) {
	for _, algorithm := range []string{"Ed25519", "ML-DSA-87"} {
		b.Run(algorithm, func(b *testing.B) {
			h := newHarness(b)
			verifier := h.verifier(audience)
			if algorithm == "ML-DSA-87" {
				signer, err := mldsa.GenerateKey(mldsa.MLDSA87())
				require.NoError(b, err)
				h.authority.Key = nil
				h.authority.Signer = signer
				verifier.Keys = nil
				verifier.VerificationKeys = workcontext.VerificationKeys{keyID: signer.Public()}
			}
			token, _, err := h.authority.Start(b.Context(), workcontext.StartInput{
				InstallationID: installation, TenantID: tenant, OwnerPrincipalID: ownerID,
				OwnerPrincipalKind: "human", TaskID: taskID, Audience: audience,
				AuthorityScopes: []*basev1.WorkScopeV1{scope("repo", []string{"read", "write"}, nil)},
				ReplayPolicy:    workcontext.ReplayIdempotent, TTL: time.Minute,
			})
			require.NoError(b, err)
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				if _, err := verifier.Verify(ctx, token); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(token)), "bytes/token")
		})
	}
}

// A set of claims that fits the legacy token can exceed the wire limit solely
// because of the larger signature. The issuer must refuse before handing the
// caller a token that every verifier would discard.
func TestPostQuantumMintAccountsForSignatureInTokenBudget(t *testing.T) {
	h := newHarness(t)
	input := workcontext.StartInput{
		InstallationID: installation, TenantID: tenant, OwnerPrincipalID: ownerID,
		OwnerPrincipalKind: "human", TaskID: taskID, Audience: audience, TTL: time.Minute,
		AuthorityScopes: []*basev1.WorkScopeV1{scope("repo", []string{"read"}, []string{strings.Repeat("r", workcontext.MaxTokenSize*2/3)})},
	}
	legacy, _, err := h.authority.Start(t.Context(), input)
	require.NoError(t, err)
	require.Less(t, len(legacy), workcontext.MaxTokenSize)
	signer, err := mldsa.GenerateKey(mldsa.MLDSA87())
	require.NoError(t, err)
	h.authority.Key = nil
	h.authority.Signer = signer
	token, _, err := h.authority.Start(t.Context(), input)
	require.ErrorIs(t, err, workcontext.ErrInvalid)
	require.Empty(t, token)
}
