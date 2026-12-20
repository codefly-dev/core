package resources

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Masterminds/semver/v3"
	"gopkg.in/yaml.v3"
)

// The general loader also accepts YAML. Check its keys before the loader
// converts the mapping to JSON. Published contract bytes must already be JSON.
func checkOpenAPIPaths(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] == '{' || trimmed[0] == '[' {
		_, err := OpenAPIPathsEmpty(trimmed)
		return err
	}
	var fields map[string]yaml.Node
	if err := yaml.Unmarshal(trimmed, &fields); err != nil {
		return err
	}
	for name := range fields {
		if name != "paths" && strings.EqualFold(name, "paths") {
			return fmt.Errorf("noncanonical OpenAPI field %q conflicts with paths", name)
		}
	}
	if fields["paths"].Kind != yaml.MappingNode {
		return fmt.Errorf("OpenAPI paths must be an object")
	}
	return nil
}

// OpenAPIPathsEmpty verifies that exactly one paths object is present before
// any decoder can collapse duplicate keys or match field names case-insensitively.
// An empty inventory also needs an explicit, versioned source document.
func OpenAPIPathsEmpty(data []byte) (bool, error) {
	if !json.Valid(data) {
		return false, fmt.Errorf("invalid OpenAPI JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return false, fmt.Errorf("OpenAPI document must be an object")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return false, err
		}
		name := key.(string) // json.Valid and the opening delimiter guarantee an object key.
		if name != "paths" && strings.EqualFold(name, "paths") {
			return false, fmt.Errorf("noncanonical OpenAPI field %q conflicts with paths", name)
		}
		if _, seen := fields[name]; seen {
			return false, fmt.Errorf("duplicate OpenAPI field %q", name)
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return false, err
		}
		fields[name] = value
	}
	var paths map[string]json.RawMessage
	if err := json.Unmarshal(fields["paths"], &paths); err != nil || paths == nil {
		return false, fmt.Errorf("OpenAPI paths must be an object")
	}

	if len(paths) > 0 {
		return false, nil
	}
	return true, validateEmptyOpenAPIInfo(fields)
}

func validateEmptyOpenAPIInfo(fields map[string]json.RawMessage) error {
	var info struct {
		Title   string `json:"title"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(fields["info"], &info); err != nil || strings.TrimSpace(info.Title) == "" || strings.TrimSpace(info.Version) == "" {
		return fmt.Errorf("empty routes require OpenAPI info.title and info.version")
	}
	swagger, hasSwagger := fields["swagger"]
	openapi, hasOpenAPI := fields["openapi"]
	if hasSwagger == hasOpenAPI {
		return fmt.Errorf("expected exactly one swagger or openapi version")
	}
	var version string
	if hasSwagger {
		if err := json.Unmarshal(swagger, &version); err != nil || version != "2.0" {
			return fmt.Errorf("expected Swagger 2.0")
		}
		return nil
	}
	if err := json.Unmarshal(openapi, &version); err != nil {
		return err
	}
	parsed, err := semver.StrictNewVersion(version)
	if err != nil || parsed.Major() != 3 || parsed.Minor() > 1 || parsed.Prerelease() != "" || parsed.Metadata() != "" {
		return fmt.Errorf("expected OpenAPI 3.0.x or 3.1.x")
	}
	return nil
}
