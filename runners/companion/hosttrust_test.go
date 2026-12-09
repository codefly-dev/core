package companion

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

// certificate makes a self-signed PEM certificate: an authority (as an
// inspecting proxy's), a leaf (CA:FALSE), or a version 1 style root that says
// nothing about it.
func certificate(t *testing.T, name string, constraints string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	switch constraints {
	case "ca":
		template.BasicConstraintsValid, template.IsCA, template.KeyUsage = true, true, x509.KeyUsageCertSign
	case "leaf":
		template.BasicConstraintsValid = true
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func written(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "chosen.pem")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

// A network that inspects TLS signs with its own authority; the person's
// machine trusts it (here through SSL_CERT_FILE). The bundle a companion
// container gets carries it first, then the host's system store, under
// Codefly's home where a Docker engine can mount it, named by its content.
func TestHostTrustCarriesTheChosenAuthorityAndTheSystemStore(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv(resources.CodeflyHomeEnv, home)
	want := certificate(t, "Codefly test inspecting proxy", "ca")
	t.Setenv("SSL_CERT_FILE", written(t, want))

	got := writeHostTrust(ctx)
	require.Empty(t, got.warnings)
	require.Equal(t, filepath.Join(home, "trust"), filepath.Dir(got.path))
	require.True(t, strings.HasPrefix(filepath.Base(got.path), "host-trust-"))
	data, err := os.ReadFile(got.path)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(data, bytes.TrimSpace(want)), "the chosen authority comes first")
	require.Greater(t, bytes.Count(data, []byte("BEGIN CERTIFICATE")), 1, "and the system store follows")
	info, err := os.Stat(got.path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "the container's user reads it")

	// The same content is the same file: one a container mounted never changes.
	again := writeHostTrust(ctx)
	require.Equal(t, got.path, again.path)
	entries, err := os.ReadDir(filepath.Dir(got.path))
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

// SSL_CERT_FILE left behind (its file removed by an upgrade, say) is no
// reason to stop: it is left out, with a warning, and the system store is
// still given.
func TestHostTrustLeavesOutAnUnreadableChosenBundle(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	t.Setenv("SSL_CERT_FILE", filepath.Join(t.TempDir(), "missing.pem"))
	got := writeHostTrust(context.Background())
	require.NotEmpty(t, got.path, "the system store is still given")
	require.Len(t, got.warnings, 1)
	require.Contains(t, got.warnings[0], "SSL_CERT_FILE")
}

// A home Codefly cannot write to gives no bundle and says why: the companion
// starts with its image's own certificates, as before.
func TestHostTrustNeverFailsACompanion(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "a-file")
	require.NoError(t, os.WriteFile(blocked, nil, 0o600))
	t.Setenv(resources.CodeflyHomeEnv, blocked)
	t.Setenv("SSL_CERT_FILE", "")
	got := writeHostTrust(context.Background())
	require.Empty(t, got.path)
	require.NotEmpty(t, got.warnings)
}

// Only authorities are trusted, each once: a leaf certificate a keychain also
// stores is left out.
func TestOnlyAuthoritiesAreGiven(t *testing.T) {
	ca := certificate(t, "an authority", "ca")
	old := certificate(t, "an old root that says nothing", "")
	leaf := certificate(t, "a leaf", "leaf")
	got := cAs(bytes.Join([][]byte{ca, leaf, old, ca}, nil))
	require.Equal(t, string(ca)+string(old), string(got), "authorities, each once, in order; the leaf left out")
}

// A companion's temporary folder is under Codefly's home, which Docker
// engines share, not the system temporary folder, which Colima does not; and
// a folder a run left behind more than a day ago goes.
func TestTempDirIsWhereADockerEngineCanMountIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv(resources.CodeflyHomeEnv, home)
	root := filepath.Join(home, "tmp")
	stale, fresh := filepath.Join(root, "proto-left-behind"), filepath.Join(root, "proto-in-use")
	require.NoError(t, os.MkdirAll(stale, 0o755))
	require.NoError(t, os.MkdirAll(fresh, 0o755))
	old := time.Now().Add(-2 * staleTemp)
	require.NoError(t, os.Chtimes(stale, old, old))

	dir, err := TempDir("proto")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	require.Equal(t, root, filepath.Dir(dir))
	require.True(t, strings.HasPrefix(filepath.Base(dir), "proto"))
	require.NoDirExists(t, stale)
	require.DirExists(t, fresh)
}
