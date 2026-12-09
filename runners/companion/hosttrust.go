package companion

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/codefly-dev/core/resources"
)

// A companion container runs tools that download (buf fetching its
// dependencies, say). Behind a network that inspects TLS with its own
// certificate authority, the host trusts that authority and the image does
// not, so every download fails with "certificate signed by unknown
// authority". The container is given the host's trusted certificates instead:
// one PEM bundle, mounted read-only, named by SSL_CERT_FILE (read by Go,
// OpenSSL and the tools built on them).

// HostTrustTarget is where a companion container finds the host's trusted
// certificates.
const HostTrustTarget = "/etc/codefly/host-trust.pem"

// hostTrustFile is the bundle's place under Codefly's home: a host folder
// every Docker engine on a developer machine can mount (Colima and Docker
// Desktop share the home folder; the system temporary folder is not always).
const hostTrustFile = "host-trust.pem"

// linuxBundles are the system bundles of the common distributions, the first
// present one being the host's.
var linuxBundles = []string{
	"/etc/ssl/certs/ca-certificates.crt",
	"/etc/pki/tls/certs/ca-bundle.crt",
	"/etc/ssl/ca-bundle.pem",
	"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
	"/etc/ssl/cert.pem",
}

// macKeychains hold the certificates macOS trusts for every user: the system
// roots and what an administrator or device management added (a corporate
// authority among them).
var macKeychains = []string{
	"/Library/Keychains/System.keychain",
	"/System/Library/Keychains/SystemRootCertificates.keychain",
}

// hostTrustSource reads the PEM certificates the host trusts. SSL_CERT_FILE,
// when set, is what the person chose and comes first; then the platform's own
// store. Nothing found is not an error: the container keeps its own.
func hostTrustSource(ctx context.Context) ([]byte, error) {
	var bundle bytes.Buffer
	if chosen := os.Getenv("SSL_CERT_FILE"); chosen != "" {
		data, err := os.ReadFile(chosen)
		if err != nil {
			return nil, fmt.Errorf("read SSL_CERT_FILE %q: %w", chosen, err)
		}
		bundle.Write(data)
		bundle.WriteByte('\n')
	}
	switch runtime.GOOS {
	case "darwin":
		args := append([]string{"find-certificate", "-a", "-p"}, macKeychains...)
		out, err := exec.CommandContext(ctx, "/usr/bin/security", args...).Output()
		if err != nil {
			return nil, fmt.Errorf("export the macOS trusted certificates: %w", err)
		}
		bundle.Write(out)
	default:
		for _, path := range linuxBundles {
			if data, err := os.ReadFile(path); err == nil {
				bundle.Write(data)
				break
			}
		}
	}
	return bundle.Bytes(), nil
}

// HostTrustBundle writes the host's trusted certificates to a file a
// companion container can mount, and returns its path; "" when the host has
// none to give. The file is rewritten only when its content changes.
func HostTrustBundle(ctx context.Context) (string, error) {
	data, err := hostTrustSource(ctx)
	if err != nil {
		return "", err
	}
	if !bytes.Contains(data, []byte("-----BEGIN CERTIFICATE-----")) {
		return "", nil
	}
	dir := resources.CodeflyHomeDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w", dir, err)
	}
	path := filepath.Join(dir, hostTrustFile)
	if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, data) {
		return path, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	tmp, err := os.CreateTemp(dir, hostTrustFile+".*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Chmod(0o644)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	return path, nil
}

// TempDir makes a temporary folder a companion container can mount: under
// Codefly's home rather than the system temporary folder, which on macOS
// (/var/folders) a Docker engine such as Colima does not share. The caller
// removes it, as with os.MkdirTemp.
func TempDir(pattern string) (string, error) {
	root := filepath.Join(resources.CodeflyHomeDir(), "tmp")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w", root, err)
	}
	return os.MkdirTemp(root, pattern)
}
