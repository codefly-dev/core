package workcontext

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"crypto/mldsa"
	"fmt"

	"filippo.io/edwards25519"
)

// TypV2 and AlgorithmMLDSA87 identify the FIPS 204 Work Context signature
// suite. The two fields are signed as part of the canonical protobuf payload.
const (
	TypV2            = "codefly.work-context/v2"
	AlgorithmMLDSA87 = "ML-DSA-87"
)

// VerificationKeys maps an issuer's unique key IDs to parsed verification keys.
// The trusted key type determines the allowed signature suite for each ID.
type VerificationKeys map[string]crypto.PublicKey

// ed25519Point admits a canonical encoding of a curve point with order greater
// than the cofactor. SetBytes also accepts noncanonical representations, so
// compare with the point's unique encoding before checking its order.
func ed25519Point(encoded []byte) bool {
	point, err := new(edwards25519.Point).SetBytes(encoded)
	if err != nil || !bytes.Equal(point.Bytes(), encoded) {
		return false
	}
	return new(edwards25519.Point).MultByCofactor(point).Equal(edwards25519.NewIdentityPoint()) == 0
}

func keyAlgorithm(key crypto.PublicKey) (string, error) {
	switch k := key.(type) {
	case ed25519.PublicKey:
		if len(k) != ed25519.PublicKeySize {
			return "", fmt.Errorf("Ed25519 public key is %d bytes, not %d", len(k), ed25519.PublicKeySize)
		}
		if !ed25519Point(k) {
			return "", fmt.Errorf("invalid Ed25519 public key: expected a canonical curve point outside the small-order subgroup")
		}
		return Algorithm, nil
	case *mldsa.PublicKey:
		if isMLDSA87(k) {
			return AlgorithmMLDSA87, nil
		}
	}
	return "", fmt.Errorf("unsupported Work Context verification key %T; expected Ed25519 or ML-DSA-87", key)
}

// MarshalVerificationKey returns the authenticated discovery record's algorithm
// label and raw public-key encoding. The caller owns the returned bytes.
func MarshalVerificationKey(key crypto.PublicKey) (string, []byte, error) {
	alg, err := keyAlgorithm(key)
	if err != nil {
		return "", nil, err
	}
	if k, ok := key.(ed25519.PublicKey); ok {
		return alg, bytes.Clone(k), nil
	}
	return alg, key.(*mldsa.PublicKey).Bytes(), nil
}

// ParseVerificationKey admits exactly the named suite's standard public-key
// encoding. A valid encoding still needs a trusted issuer and key ID.
func ParseVerificationKey(algorithm string, encoded []byte) (crypto.PublicKey, error) {
	switch algorithm {
	case Algorithm:
		k := ed25519.PublicKey(encoded)
		if _, err := keyAlgorithm(k); err != nil {
			return nil, err
		}
		return ed25519.PublicKey(bytes.Clone(k)), nil
	case AlgorithmMLDSA87:
		return mldsa.NewPublicKey(mldsa.MLDSA87(), encoded)
	default:
		return nil, fmt.Errorf("unsupported Work Context signature algorithm %q", algorithm)
	}
}

func signClaims(signer crypto.Signer, algorithm string, payload []byte) ([]byte, error) {
	var opts crypto.SignerOpts = crypto.Hash(0)
	size := ed25519.SignatureSize
	if algorithm == AlgorithmMLDSA87 {
		opts = &mldsa.Options{Context: TypV2}
		size = mldsa.MLDSA87().SignatureSize()
	}
	signature, err := signer.Sign(nil, payload, opts)
	if err != nil {
		return nil, fmt.Errorf("work context: sign: %w", err)
	}
	if len(signature) != size {
		return nil, fmt.Errorf("work context: the signer returned a %d-byte signature, want %d", len(signature), size)
	}
	return signature, nil
}

func verifyClaims(key crypto.PublicKey, algorithm string, payload, signature []byte) bool {
	switch k := key.(type) {
	case ed25519.PublicKey:
		// The standard verifier checks the signature equation and canonical S.
		// Apply the same point policy to the signature commitment as to the key.
		return algorithm == Algorithm && len(k) == ed25519.PublicKeySize && len(signature) == ed25519.SignatureSize &&
			ed25519Point(signature[:ed25519.PublicKeySize]) && ed25519.Verify(k, payload, signature)
	case *mldsa.PublicKey:
		return algorithm == AlgorithmMLDSA87 && isMLDSA87(k) && mldsa.Verify(k, payload, signature, &mldsa.Options{Context: TypV2}) == nil
	default:
		return false
	}
}

// A zero-value standard library public key was never parsed. Its Parameters
// method is defined only for initialized keys.
func isMLDSA87(key *mldsa.PublicKey) bool {
	return key != nil && *key != (mldsa.PublicKey{}) && key.Parameters() == mldsa.MLDSA87()
}
