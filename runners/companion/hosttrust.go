package companion

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/codefly-dev/core/resources"
)

// A companion container runs tools that download (buf fetching its
// dependencies, say). Behind a network that inspects TLS with its own
// certificate authority, the host trusts that authority and the image does
// not, so every download fails with "certificate signed by unknown
// authority". The container is given the host's trusted certificates instead:
// one PEM bundle, mounted read-only, named by SSL_CERT_FILE (read by Go,
// OpenSSL and the tools built on them).
//
// Giving it is best effort: a host whose certificates cannot be read starts
// its companions exactly as before, with the image's own.

// HostTrustTarget is where a companion container finds the host's trusted
// certificates.
const HostTrustTarget = "/etc/codefly/host-trust.pem"

// linuxBundles are the system bundles of the common distributions, the first
// present one being the host's.
var linuxBundles = []string{
	"/etc/ssl/certs/ca-certificates.crt",
	"/etc/pki/tls/certs/ca-bundle.crt",
	"/etc/ssl/ca-bundle.pem",
	"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
	"/etc/ssl/cert.pem",
}

// macRoots holds Apple's root store; macAdded the authorities an
// administrator, device management or the person added (a corporate one
// among them), which may also carry a "Never Trust" setting.
const macRoots = "/System/Library/Keychains/SystemRootCertificates.keychain"

func macAdded() []string {
	keychains := []string{"/Library/Keychains/System.keychain"}
	if home, err := os.UserHomeDir(); err == nil {
		keychains = append(keychains, filepath.Join(home, "Library", "Keychains", "login.keychain-db"))
	}
	return keychains
}

// hostTrust is the bundle's place and the reasons any part was left out.
type hostTrust struct {
	path     string
	warnings []string
}

// hostTrustSource reads the certificate authorities the host trusts: its
// system store, and SSL_CERT_FILE when it is set and readable. Only a bundle
// that holds the system store is offered: SSL_CERT_FILE alone (one corporate
// authority, say) would replace the container's public roots, not add to
// them. Leaving something out is a warning, never an error.
func hostTrustSource(ctx context.Context) (bundle []byte, warnings []string) {
	var system bytes.Buffer
	switch runtime.GOOS {
	case "darwin":
		if out, err := exec.CommandContext(ctx, "/usr/bin/security", "find-certificate", "-a", "-p", macRoots).Output(); err == nil {
			system.Write(out)
		} else {
			warnings = append(warnings, fmt.Sprintf("macOS root certificates unreadable: %v", err))
		}
		for _, keychain := range macAdded() {
			if _, err := os.Stat(keychain); err != nil {
				continue
			}
			out, err := exec.CommandContext(ctx, "/usr/bin/security", "find-certificate", "-a", "-p", keychain).Output()
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("%s unreadable: %v", keychain, err))
				continue
			}
			system.Write(trustedByMac(ctx, out))
		}
	default:
		for _, path := range linuxBundles {
			if data, err := os.ReadFile(path); err == nil {
				system.Write(data)
				break
			}
		}
	}
	if system.Len() == 0 {
		return nil, append(warnings, "no system certificate store found; companions keep their image's own")
	}
	out := cAs(system.Bytes())
	if chosen := os.Getenv("SSL_CERT_FILE"); chosen != "" {
		if data, err := os.ReadFile(chosen); err == nil {
			out = append(cAs(data), out...)
		} else {
			warnings = append(warnings, fmt.Sprintf("SSL_CERT_FILE %q unreadable, left out: %v", chosen, err))
		}
	}
	return out, warnings
}

// authority reports whether cert can sign others: it says so (basic
// constraints), or it is an old root that says nothing (no basic
// constraints, as version 1 certificates) and signs itself. A certificate
// that says it is no authority (a leaf a keychain also stores) is not one.
func authority(cert *x509.Certificate) bool {
	if cert.BasicConstraintsValid {
		return cert.IsCA
	}
	// The signature itself: CheckSignatureFrom refuses a signer that does not say it is an authority.
	return bytes.Equal(cert.RawSubject, cert.RawIssuer) && cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) == nil
}

// cAs is the certificate authorities among PEM certificates, each once.
func cAs(data []byte) []byte {
	var out bytes.Buffer
	seen := map[[32]byte]bool{}
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return out.Bytes()
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !authority(cert) {
			continue
		}
		sum := sha256.Sum256(block.Bytes)
		if seen[sum] {
			continue
		}
		seen[sum] = true
		_ = pem.Encode(&out, block)
	}
}

// trustedByMac keeps the certificates macOS trusts now: one marked "Never
// Trust" (or otherwise no longer trusted) is left out. Each is checked with
// `security verify-cert` under the basic policy: the SSL policy expects a
// server's certificate and refuses every authority, trusted or not. These
// keychains hold few authorities.
func trustedByMac(ctx context.Context, data []byte) []byte {
	var out bytes.Buffer
	dir, err := os.MkdirTemp("", "codefly-trust-*")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(dir)
	for i := 0; ; i++ {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return out.Bytes()
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !authority(cert) {
			continue
		}
		file := filepath.Join(dir, fmt.Sprintf("%d.pem", i))
		if os.WriteFile(file, pem.EncodeToMemory(block), 0o600) != nil {
			continue
		}
		if exec.CommandContext(ctx, "/usr/bin/security", "verify-cert", "-q", "-c", file, "-p", "basic").Run() == nil {
			_ = pem.Encode(&out, block)
		}
	}
}

var (
	trustOnce sync.Once
	trust     hostTrust
)

// HostTrustBundle writes the host's trusted certificate authorities to a file
// a companion container can mount, once per process, and returns its path,
// "" when the host has none to give, and why anything was left out. The file
// is named by its content, so one a running container has mounted never
// changes under it.
func HostTrustBundle(ctx context.Context) (string, []string) {
	trustOnce.Do(func() { trust = writeHostTrust(ctx) })
	return trust.path, trust.warnings
}

func writeHostTrust(ctx context.Context) hostTrust {
	data, warnings := hostTrustSource(ctx)
	if len(data) == 0 {
		return hostTrust{warnings: warnings}
	}
	dir := filepath.Join(resources.CodeflyHomeDir(), "trust")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return hostTrust{warnings: append(warnings, fmt.Sprintf("create %s: %v", dir, err))}
	}
	sum := sha256.Sum256(data)
	path := filepath.Join(dir, "host-trust-"+hex.EncodeToString(sum[:8])+".pem")
	if _, err := os.Stat(path); err == nil {
		return hostTrust{path: path, warnings: warnings}
	}
	tmp, err := os.CreateTemp(dir, "host-trust-*.tmp")
	if err != nil {
		return hostTrust{warnings: append(warnings, fmt.Sprintf("write %s: %v", path, err))}
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Chmod(0o644)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		return hostTrust{warnings: append(warnings, fmt.Sprintf("write %s: %v", path, err))}
	}
	return hostTrust{path: path, warnings: warnings}
}

// tempRoot is where TempDir makes its folders.
func tempRoot() string { return filepath.Join(resources.CodeflyHomeDir(), "tmp") }

// staleTemp is how old a folder under tempRoot is before TempDir removes it:
// one a run left behind (interrupted before it cleaned up).
const staleTemp = 24 * time.Hour

// TempDir makes a temporary folder a companion container can mount: under
// Codefly's home rather than the system temporary folder, which on macOS
// (/var/folders) a Docker engine such as Colima does not share. The caller
// removes it, as with os.MkdirTemp; folders older than a day that a run left
// behind are removed here, as the system would its own.
func TempDir(pattern string) (string, error) {
	root := tempRoot()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w", root, err)
	}
	if entries, err := os.ReadDir(root); err == nil {
		for _, entry := range entries {
			if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > staleTemp && !strings.HasPrefix(entry.Name(), ".") {
				_ = os.RemoveAll(filepath.Join(root, entry.Name()))
			}
		}
	}
	return os.MkdirTemp(root, pattern)
}
