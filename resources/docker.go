package resources

import (
	"fmt"
	"strings"

	"github.com/distribution/reference"
)

// ImageRegistry is the registry every image codefly publishes lives in:
// companions, agent runtime images, the agent OCI store. ghcr is canonical;
// packages are public and pulled anonymously, pushes come from release workflows with GITHUB_TOKEN.
const ImageRegistry = "ghcr.io/codefly-dev"

type DockerImage struct {
	Repository string
	Name       string
	Tag        string
	// Digest pins an immutable manifest (for example sha256:...). When set it
	// takes precedence over Tag in FullName; Tag can still retain the human
	// release label associated with the digest.
	Digest string
}

// String lets templates use the concise {{ .Image }} form while preserving
// the exact tag-or-digest semantics of FullName.
func (image *DockerImage) String() string {
	if image == nil {
		return ""
	}
	return image.FullName()
}

func (image *DockerImage) FullName() string {
	base := image.Name
	if image.Digest != "" {
		base = fmt.Sprintf("%s@%s", image.Name, image.Digest)
	} else if image.Tag != "" {
		base = fmt.Sprintf("%s:%s", image.Name, image.Tag)
	}
	if image.Repository == "" {
		return base
	}
	return fmt.Sprintf("%s/%s", image.Repository, base)
}

// PublishedImage returns the DockerImage for a codefly-published image name
// and tag, addressed through ImageRegistry.
func PublishedImage(name, tag string) DockerImage {
	return DockerImage{Repository: ImageRegistry, Name: name, Tag: tag}
}

func NewDockerImage(s string) *DockerImage {
	tokens := strings.Split(s, ":")
	if len(tokens) == 1 {
		return &DockerImage{
			Name: tokens[0],
			Tag:  "latest",
		}
	}
	if len(tokens) == 2 {
		return &DockerImage{
			Name: tokens[0],
			Tag:  tokens[1],
		}
	}
	return nil
}

// ParsePinnedImage parses a "name:tag" image reference for a plugin's
// runtimeImage override. Unlike NewDockerImage, it REJECTS untagged
// references ("foo") and explicit ":latest" tags — our mode-consistency
// policy requires every runtime image pin to be a specific version
// so builds are reproducible. Callers typically feed this a value
// from a plugin's Settings.DockerImage field.
//
// Accepts:  "ghcr.io/codefly-dev/python:0.0.1", "my.registry/foo:1.2.3"
// Rejects:  "foo" (no tag), "foo:latest" (floating), "foo:1:2" (malformed)
func ParsePinnedImage(s string) (*DockerImage, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("image override is empty")
	}
	tokens := strings.Split(s, ":")
	if len(tokens) != 2 {
		return nil, fmt.Errorf("image override must be name:tag (got %q)", s)
	}
	name, tag := tokens[0], tokens[1]
	if name == "" || tag == "" {
		return nil, fmt.Errorf("image override has empty name or tag (got %q)", s)
	}
	if tag == "latest" {
		return nil, fmt.Errorf("image override cannot use :latest — pin a specific version (got %q)", s)
	}
	return &DockerImage{Name: name, Tag: tag}, nil
}

// ParseRuntimeImage parses the image a local run starts a service from, as the
// runtime-init-image/v1 handoff defines it (docs/agent-contract.md): a name
// with an explicit tag or a sha256 digest. It refuses what could name a
// different image tomorrow, or nothing in particular today: a malformed
// reference, a name with neither tag nor digest (implicit latest), an explicit
// latest even beside a digest, and a digest that is not sha256.
func ParseRuntimeImage(s string) (*DockerImage, error) {
	if s == "" {
		return nil, fmt.Errorf("no runtime image was named")
	}
	parsed, err := reference.ParseNormalizedNamed(s)
	if err != nil {
		return nil, fmt.Errorf("invalid runtime image %q: %w", s, err)
	}
	image := &DockerImage{Name: reference.FamiliarName(parsed)}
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
func SelectRuntimeImage(manifest, supplied string) (image *DockerImage, fromManifest bool, err error) {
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
