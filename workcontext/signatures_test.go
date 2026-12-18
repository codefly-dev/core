package workcontext_test

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"crypto/mldsa"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/workcontext"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestMLDSACapabilityRotationAndDerivation(t *testing.T) {
	h := newHarness(t)
	previous, _ := h.ownerSession(audience)
	pq, err := mldsa.GenerateKey(mldsa.MLDSA87())
	require.NoError(t, err)
	const pqID = "key-pq"
	h.authority.Key, h.authority.Signer, h.authority.KeyID = nil, pq, pqID
	input := workcontext.StartInput{
		TenantID: tenant, OwnerPrincipalID: ownerID, OwnerPrincipalKind: "human", InstallationID: installation,
		Audience: audience, TaskID: taskID, TTL: time.Hour, AuthorityScopes: []*basev1.WorkScopeV1{scope("repo", []string{"read"}, nil)},
	}
	token, claims, err := h.authority.Start(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, workcontext.TypV2, claims.GetTyp())
	require.Equal(t, workcontext.AlgorithmMLDSA87, claims.GetAlgorithm())
	v := h.verifier(audience)
	_, err = v.Verify(t.Context(), token)
	require.ErrorIs(t, err, workcontext.ErrInvalid)
	v.VerificationKeys = workcontext.VerificationKeys{pqID: pq.Public()}
	_, err = v.Verify(t.Context(), previous)
	require.NoError(t, err)
	parent, err := v.Verify(t.Context(), token)
	require.NoError(t, err)
	_, err = h.authority.ReadBack(t.Context(), token, workcontext.ReadBackCheck{Audience: audience, Grants: h})
	require.NoError(t, err)
	childInput := workcontext.ChildInput{
		PrincipalID: agentID, PrincipalKind: "agent", AgentID: "test/agent:1.0.0", DelegationID: "delegation",
		GrantedScopes: input.AuthorityScopes, Audience: audience, TTL: time.Minute,
	}
	child, _, err := h.authority.Child(t.Context(), parent, childInput)
	require.NoError(t, err)
	c, err := v.Verify(t.Context(), child)
	require.NoError(t, err)
	require.Equal(t, ownerID, c.Context().GetOwnerPrincipalId())
	require.Equal(t, agentID, c.Actor().GetPrincipalId())
	v.VerificationKeys[pqID] = h.public
	require.ErrorIs(t, v.Recheck(t.Context(), parent), workcontext.ErrInvalid)
	delete(v.VerificationKeys, pqID)
	require.ErrorIs(t, v.Recheck(t.Context(), parent), workcontext.ErrInvalid)
	v.VerificationKeys[pqID] = pq.Public()
	v.Keys[pqID] = h.public
	require.ErrorIs(t, v.Recheck(t.Context(), parent), workcontext.ErrInvalid)
	v.Keys = nil // A migrated verifier holds only the PQ key.
	require.NoError(t, v.Recheck(t.Context(), parent))
	require.NoError(t, h.seals.PutEpoch(ownerID, parent.Context().GetSeal().GetPrincipalEpoch()+1))
	require.Error(t, v.Recheck(t.Context(), parent))
}

func TestSignatureSuiteCannotBeSubstituted(t *testing.T) {
	h := newHarness(t)
	_, existing := h.ownerSession(audience)
	pq, err := mldsa.GenerateKey(mldsa.MLDSA87())
	require.NoError(t, err)
	v := h.verifier(audience)
	v.VerificationKeys = workcontext.VerificationKeys{"pq": pq.Public()}
	for _, tc := range []struct {
		name, typ, algorithm, id string
		key                      crypto.Signer
		opts                     crypto.SignerOpts
	}{
		{"unknown version", "codefly.work-context/v3", workcontext.AlgorithmMLDSA87, "pq", pq, &mldsa.Options{Context: workcontext.TypV2}},
		{"unknown algorithm", workcontext.TypV2, "other", "pq", pq, &mldsa.Options{Context: workcontext.TypV2}},
		{"wrong version", workcontext.Typ, workcontext.AlgorithmMLDSA87, "pq", pq, &mldsa.Options{Context: workcontext.TypV2}},
		{"PQ key claims classical suite", workcontext.Typ, workcontext.Algorithm, "pq", pq, &mldsa.Options{Context: workcontext.TypV2}},
		{"classical key claims PQ suite", workcontext.TypV2, workcontext.AlgorithmMLDSA87, keyID, h.authority.Key, crypto.Hash(0)},
		{"missing protocol context", workcontext.TypV2, workcontext.AlgorithmMLDSA87, "pq", pq, &mldsa.Options{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wc := existing.Context()
			wc.Typ, wc.Algorithm, wc.KeyId = tc.typ, tc.algorithm, tc.id
			payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(wc)
			require.NoError(t, err)
			sig, err := tc.key.Sign(nil, payload, tc.opts)
			require.NoError(t, err)
			token := base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(sig)
			_, err = v.Verify(t.Context(), token)
			require.ErrorIs(t, err, workcontext.ErrInvalid)
		})
	}
}

func TestVerificationKeyDiscovery(t *testing.T) {
	ed, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pq, err := mldsa.GenerateKey(mldsa.MLDSA87())
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		public crypto.PublicKey
	}{{workcontext.Algorithm, ed}, {workcontext.AlgorithmMLDSA87, pq.Public()}} {
		t.Run(tc.name, func(t *testing.T) {
			alg, wire, err := workcontext.MarshalVerificationKey(tc.public)
			require.NoError(t, err)
			require.Equal(t, tc.name, alg)
			parsed, err := workcontext.ParseVerificationKey(alg, wire)
			require.NoError(t, err)
			require.True(t, tc.public.(interface{ Equal(crypto.PublicKey) bool }).Equal(parsed))
			wire[0] ^= 1
			require.True(t, tc.public.(interface{ Equal(crypto.PublicKey) bool }).Equal(parsed))
			_, err = workcontext.ParseVerificationKey(alg, wire[:len(wire)-1])
			require.Error(t, err)
			_, err = workcontext.ParseVerificationKey(strings.ToLower(alg), wire)
			require.Error(t, err)
		})
	}
	other, err := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, err)
	for _, invalid := range []crypto.PublicKey{nil, other.Public(), (*mldsa.PublicKey)(nil), new(mldsa.PublicKey), ed25519.PublicKey{1}} {
		_, _, err := workcontext.MarshalVerificationKey(invalid)
		require.Error(t, err)
	}
}

func TestUninitializedSoftwareSignerRefusesMint(t *testing.T) {
	for _, signer := range []crypto.Signer{ed25519.PrivateKey{}, (*mldsa.PrivateKey)(nil), new(mldsa.PrivateKey)} {
		h := newHarness(t)
		h.authority.Key, h.authority.Signer = nil, signer
		token, _, err := h.authority.Start(t.Context(), workcontext.StartInput{
			TenantID: tenant, OwnerPrincipalID: ownerID, OwnerPrincipalKind: "human", InstallationID: installation, Audience: audience, TaskID: taskID, TTL: time.Minute,
		})
		require.Error(t, err)
		require.Empty(t, token)
	}
}

func TestDiscoveryAndRuntimeRejectInvalidEd25519Points(t *testing.T) {
	h := newHarness(t)
	token, _ := h.ownerSession(audience)
	for name, key := range map[string]ed25519.PublicKey{
		"uninitialized":    make(ed25519.PublicKey, ed25519.PublicKeySize),
		"invalid encoding": bytes.Repeat([]byte{0xff}, ed25519.PublicKeySize),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := workcontext.ParseVerificationKey(workcontext.Algorithm, key)
			require.Error(t, err)
			_, _, err = workcontext.MarshalVerificationKey(key)
			require.Error(t, err)
			v := h.verifier(audience)
			v.Keys[keyID] = key
			_, err = v.Verify(t.Context(), token)
			require.ErrorContains(t, err, "verification key")
			v.Keys = nil
			v.VerificationKeys = workcontext.VerificationKeys{keyID: key}
			_, err = v.Verify(t.Context(), token)
			require.ErrorContains(t, err, "verification key")

			i := h.inspector()
			i.Keys, i.VerificationKeys = nil, v.VerificationKeys
			_, inspectErr := i.Inspect(token, audience)
			require.EqualError(t, inspectErr, err.Error())
			a := h.authenticator(audience)
			a.Keys, a.VerificationKeys = nil, v.VerificationKeys
			_, authenticateErr := a.Authenticate(t.Context(), token)
			require.EqualError(t, authenticateErr, err.Error())
		})
	}
}
