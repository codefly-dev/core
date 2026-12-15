package dockerrun

import (
	"fmt"
	"strings"

	"github.com/codefly-dev/core/resources"
	"github.com/distribution/reference"
)

// These live here and not beside resources.DockerImage: parsing a reference
// links the distribution library, and the resources package is linked by every
// SDK consumer, which must stay free of container-runtime code.

// ParseRuntimeImage parses the image a local run starts a service from, as the
// runtime-init-image/v1 handoff defines it (docs/agent-contract.md): a name
// with an explicit tag or a sha256 digest. It refuses what could name a
// different image tomorrow, or nothing in particular today: a malformed
// reference, a name with neither tag nor digest (implicit latest), an explicit
// latest even beside a digest, and a digest that is not sha256.
func ParseRuntimeImage(s string) (*resources.DockerImage, error) {
	if s == "" {
		return nil, fmt.Errorf("no runtime image was named")
	}
	parsed, err := reference.ParseNormalizedNamed(s)
	if err != nil {
		return nil, fmt.Errorf("invalid runtime image %q: %w", s, err)
	}
	image := &resources.DockerImage{Name: reference.FamiliarName(parsed)}
	if tagged, ok := parsed.(reference.Tagged); ok {
		if tagged.Tag() == "latest" {
			return nil, fmt.Errorf("runtime image must not use latest, even with a digest (got %q)", s)
		}
		image.Tag = tagged.Tag()
	}
	if canonical, ok := parsed.(reference.Canonical); ok {
		if canonical.Digest().Algorithm().String() != "sha256" {
			return nil, fmt.Errorf("runtime image digest must be sha256 (got %q)", s)
		}
		image.Digest = canonical.Digest().String()
	}
	if image.Tag == "" && image.Digest == "" {
		return nil, fmt.Errorf("runtime image must name a tag or a sha256 digest (got %q)", s)
	}
	return image, nil
}

// SelectRuntimeImage applies the handoff's precedence between the image a
// service's manifest names and the one the run supplied at Init. A nonempty
// manifest image wins and must validate: a valid supplied image never hides an
// invalid manifest. The supplied image is used only when the manifest names
// none. fromManifest tells the two apart, because only the supplied one is
// promised to be in the local engine already. Neither named is (nil, false, nil).
func SelectRuntimeImage(manifest, supplied string) (image *resources.DockerImage, fromManifest bool, err error) {
	if manifest = strings.TrimSpace(manifest); manifest != "" {
		image, err = ParseRuntimeImage(manifest)
		if err != nil {
			return nil, true, fmt.Errorf("the manifest's runtime-image: %w", err)
		}
		return image, true, nil
	}
	if supplied == "" {
		return nil, false, nil
	}
	image, err = ParseRuntimeImage(supplied)
	if err != nil {
		return nil, false, fmt.Errorf("the runtime image this run supplied: %w", err)
	}
	return image, false, nil
}
