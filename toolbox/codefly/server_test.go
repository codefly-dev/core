package codefly

import (
	"context"
	"strings"
	"testing"

	toolboxv1 "github.com/codefly-dev/core/generated/go/codefly/services/toolbox/v1"
)

func TestIdentityAndTools(t *testing.T) {
	s := New("/tmp/x", "test")
	id, err := s.Identity(context.Background(), &toolboxv1.IdentityRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if id.Name != "codefly" || len(id.CanonicalFor) != 1 || id.CanonicalFor[0] != "codefly" {
		t.Errorf("identity wrong: %+v", id)
	}
	tools := s.Tools()
	if len(tools) != 2 {
		t.Fatalf("want 2 tools, got %d", len(tools))
	}
	for _, tool := range tools {
		if tool.Name == "" || tool.Handler == nil || tool.InputSchema == nil || len(tool.Examples) == 0 {
			t.Errorf("tool %q malformed", tool.Name)
		}
	}
}

func TestListOutsideWorkspaceErrors(t *testing.T) {
	// A dir with no codefly workspace at or above it should error cleanly, not panic.
	// The fallback search starts at the working directory, so that is moved
	// out of any workspace this checkout may sit in.
	dir := t.TempDir()
	t.Chdir(dir)
	s := New(dir, "test")
	resp := s.list(context.Background(), &toolboxv1.CallToolRequest{})
	if !strings.Contains(resp.Error, "workspace:") {
		t.Fatalf("listing outside a workspace must report the missing workspace, got error %q", resp.Error)
	}
}
