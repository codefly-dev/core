package resources

import (
	"strings"
	"testing"
)

func TestDockerImageFullNamePrefersDigest(t *testing.T) {
	image := &DockerImage{
		Repository: "registry.example.com/team",
		Name:       "runtime",
		Tag:        "1.2.3",
		Digest:     "sha256:abcdef",
	}
	if got, want := image.FullName(), "registry.example.com/team/runtime@sha256:abcdef"; got != want {
		t.Fatalf("FullName() = %q, want %q", got, want)
	}
}

func TestDockerImageFullNameFallsBackToTag(t *testing.T) {
	image := &DockerImage{Name: "runtime", Tag: "1.2.3"}
	if got, want := image.FullName(), "runtime:1.2.3"; got != want {
		t.Fatalf("FullName() = %q, want %q", got, want)
	}
}

func TestPublishedImageAddressesTheCanonicalRegistry(t *testing.T) {
	image := PublishedImage("proto", "0.0.13")

	if got, want := image.Repository, ImageRegistry; got != want {
		t.Fatalf("Repository = %q, want %q", got, want)
	}
	if got, want := image.FullName(), "ghcr.io/codefly-dev/proto:0.0.13"; got != want {
		t.Fatalf("FullName() = %q, want %q", got, want)
	}
	if got, want := image.String(), image.FullName(); got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
}

func TestPublishedImageDigestWinsOverTag(t *testing.T) {
	image := PublishedImage("proto", "0.0.13")
	image.Digest = "sha256:abcdef"

	if got, want := image.FullName(), "ghcr.io/codefly-dev/proto@sha256:abcdef"; got != want {
		t.Fatalf("FullName() = %q, want %q", got, want)
	}
}

// The handoff's refusals, as docs/agent-contract.md lists them: what could name
// another image tomorrow (latest, implicit or explicit, even beside a digest)
// or cannot be checked (a digest that is not sha256) never reaches a start.
func TestParseRuntimeImageAppliesTheHandoffRefusals(t *testing.T) {
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	for reference, want := range map[string]string{
		"codefly-local/runtime@" + digest:           "codefly-local/runtime@" + digest,
		"docker.io/codefly-local/runtime@" + digest: "codefly-local/runtime@" + digest,
		"registry.example.com/team/api:1.2.3":       "registry.example.com/team/api:1.2.3",
		"api:1.2.3@" + digest:                       "api@" + digest,
	} {
		image, err := ParseRuntimeImage(reference)
		if err != nil {
			t.Fatalf("ParseRuntimeImage(%q): %v", reference, err)
		}
		if got := image.FullName(); got != want {
			t.Fatalf("ParseRuntimeImage(%q).FullName() = %q, want %q", reference, got, want)
		}
	}

	for _, refused := range []string{
		"",
		"codefly-local/runtime",
		"codefly-local/runtime:latest",
		"codefly-local/runtime:latest@" + digest,
		"codefly-local/runtime@sha512:" + strings.Repeat("a", 128),
		"Not A Reference",
	} {
		if image, err := ParseRuntimeImage(refused); err == nil {
			t.Fatalf("ParseRuntimeImage(%q) = %v, want a refusal", refused, image)
		}
	}
}

// The manifest's image wins over the one the run supplied, and an invalid
// manifest is refused even when the run supplied a valid image: otherwise a
// service pinned to `:latest` would quietly start something else.
func TestSelectRuntimeImageGivesTheManifestPrecedence(t *testing.T) {
	const supplied = "codefly-local/runtime@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	image, fromManifest, err := SelectRuntimeImage("", supplied)
	if err != nil || fromManifest || image.FullName() != supplied {
		t.Fatalf("supplied alone = %v, %v, %v", image, fromManifest, err)
	}
	image, fromManifest, err = SelectRuntimeImage(" team/api:1.2.3 ", supplied)
	if err != nil || !fromManifest || image.FullName() != "team/api:1.2.3" {
		t.Fatalf("manifest beside supplied = %v, %v, %v", image, fromManifest, err)
	}
	if image, _, err = SelectRuntimeImage("team/api:latest", supplied); err == nil {
		t.Fatalf("an invalid manifest was hidden by a valid supplied image: %v", image)
	}
	if image, _, err = SelectRuntimeImage("", "team/api"); err == nil {
		t.Fatalf("an unpinned supplied image was accepted: %v", image)
	}
	if image, fromManifest, err = SelectRuntimeImage("", ""); image != nil || fromManifest || err != nil {
		t.Fatalf("neither named = %v, %v, %v", image, fromManifest, err)
	}
}
