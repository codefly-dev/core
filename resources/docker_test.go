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

// A built image is handed over by content. Anything that could be repointed
// after the build (a tag), or that pins nothing, would let a run start an image
// it did not build, so only a bare sha256 digest reference is accepted.
func TestParseBuiltImageAcceptsOnlyADigestReference(t *testing.T) {
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	image, err := ParseBuiltImage("codefly-local/runtime@" + digest)
	if err != nil {
		t.Fatalf("ParseBuiltImage: %v", err)
	}
	if got, want := image.FullName(), "codefly-local/runtime@"+digest; got != want {
		t.Fatalf("FullName() = %q, want %q", got, want)
	}
	// The CLI hands over the normalized name; it is the same image.
	normalized, err := ParseBuiltImage("docker.io/codefly-local/runtime@" + digest)
	if err != nil {
		t.Fatalf("ParseBuiltImage(normalized): %v", err)
	}
	if got, want := normalized.FullName(), image.FullName(); got != want {
		t.Fatalf("normalized FullName() = %q, want %q", got, want)
	}

	for _, refused := range []string{
		"",
		"codefly-local/runtime",
		"codefly-local/runtime:1.2.3",
		"codefly-local/runtime:latest",
		"codefly-local/runtime:1.2.3@" + digest,
		"codefly-local/runtime@sha512:" + strings.Repeat("a", 128),
		"Not A Reference",
	} {
		if image, err := ParseBuiltImage(refused); err == nil {
			t.Fatalf("ParseBuiltImage(%q) = %v, want a refusal", refused, image)
		}
	}
}
