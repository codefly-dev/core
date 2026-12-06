package main

import (
	"testing"

	toolboxv1 "github.com/codefly-dev/core/generated/go/codefly/services/toolbox/v1"
)

func TestFetchRequiresTheScenarioDestination(t *testing.T) {
	response, err := doFetch(t.Context(), &toolboxv1.CallToolRequest{})
	if err != nil || response.GetError() != "net.fetch requires a URL" {
		t.Fatalf("fetch without destination returned %v, %v", response, err)
	}
}
