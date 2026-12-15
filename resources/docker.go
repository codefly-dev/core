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

// ParseBuiltImage parses the reference of an image the CLI built and loaded for
// a local run (InitRequest.runtime_image, runtime-init-image/v1). That handoff
// names an image by content, so the reference must carry a sha256 digest and no
// tag: a tag can be moved to another image after the build, and the agent would
// then start something the run never built.
//
// Accepts:  "codefly-local/runtime@sha256:<64 hex>"
// Rejects:  "" (nothing was handed over), "foo:1.2.3" (a tag), "foo" (nothing pinned)
func ParseBuiltImage(s string) (*DockerImage, error) {
	if s == "" {
		return nil, fmt.Errorf("no built image was supplied")
	}
	parsed, err := reference.ParseNormalizedNamed(s)
	if err != nil {
		return nil, fmt.Errorf("invalid built image %q: %w", s, err)
	}
	if _, tagged := parsed.(reference.Tagged); tagged {
		return nil, fmt.Errorf("built image must be named by digest alone, not by a tag (got %q)", s)
	}
	canonical, ok := parsed.(reference.Canonical)
	if !ok {
		return nil, fmt.Errorf("built image must be named by digest (got %q)", s)
	}
	if canonical.Digest().Algorithm().String() != "sha256" {
		return nil, fmt.Errorf("built image digest must be sha256 (got %q)", s)
	}
	return &DockerImage{Name: reference.FamiliarName(parsed), Digest: canonical.Digest().String()}, nil
}
