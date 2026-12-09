package companion

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

// A network that inspects TLS signs with its own authority; the person's
// machine trusts it (here through SSL_CERT_FILE). The bundle a companion
// container gets carries it, written under Codefly's home where a Docker
// engine can mount it, and is not rewritten while nothing changed.
func TestHostTrustBundleCarriesWhatTheHostTrusts(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv(resources.CodeflyHomeEnv, home)
	extra, err := filepath.Abs(filepath.Join("testdata", "inspecting-proxy-ca.pem"))
	require.NoError(t, err)
	t.Setenv("SSL_CERT_FILE", extra)
	want, err := os.ReadFile(extra)
	require.NoError(t, err)

	bundle, err := HostTrustBundle(ctx)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, hostTrustFile), bundle)
	got, err := os.ReadFile(bundle)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(got), string(want)), "the chosen authority comes first in the bundle")
	info, err := os.Stat(bundle)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "the container's user reads it")

	old := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(bundle, old, old))
	again, err := HostTrustBundle(ctx)
	require.NoError(t, err)
	require.Equal(t, bundle, again)
	info, err = os.Stat(bundle)
	require.NoError(t, err)
	require.Equal(t, old.Unix(), info.ModTime().Unix(), "an unchanged bundle is not rewritten")
}

// The person named a bundle that is not there: say so, rather than giving the
// container less than they meant it to trust.
func TestHostTrustBundleRefusesAMissingChosenBundle(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	t.Setenv("SSL_CERT_FILE", filepath.Join(t.TempDir(), "missing.pem"))
	_, err := HostTrustBundle(context.Background())
	require.ErrorContains(t, err, "SSL_CERT_FILE")
}

// A companion's temporary folder is under Codefly's home, which Docker
// engines share, not the system temporary folder, which Colima does not.
func TestTempDirIsWhereADockerEngineCanMountIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv(resources.CodeflyHomeEnv, home)
	dir, err := TempDir("proto")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	require.Equal(t, filepath.Join(home, "tmp"), filepath.Dir(dir))
	require.True(t, strings.HasPrefix(filepath.Base(dir), "proto"))
	require.DirExists(t, dir)
}
