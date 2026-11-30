package agents

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	toolboxv1 "github.com/codefly-dev/core/generated/go/codefly/services/toolbox/v1"
	"github.com/codefly-dev/core/policy"
)

func TestToolboxRegistration_LocalCompatibilityIsExplicitlyUnguarded(t *testing.T) {
	t.Setenv(policy.EnvPermissionsSocket, "")
	t.Setenv("CODEFLY_SCOPED_AUTHZ_SECRET", "")
	reg := toolboxRegistration(&toolboxv1.UnimplementedToolboxServer{})
	if reg.PDP != nil {
		t.Fatal("local compatibility registration unexpectedly installed a PDP")
	}
}

func TestToolboxRegistration_ProductionEnvInstallsCallbackGuard(t *testing.T) {
	// Nothing listens on this socket, so the guard that registration
	// installs has to ask it and deny when it cannot.
	t.Setenv(policy.EnvPermissionsSocket, filepath.Join(t.TempDir(), "permissions.sock"))
	t.Setenv("CODEFLY_SCOPED_AUTHZ_SECRET", "")
	t.Setenv("CODEFLY_TOOLBOX_AUDIENCE", "codefly.dev/fixture:0.0.1")
	reg := toolboxRegistration(&toolboxv1.UnimplementedToolboxServer{})
	if reg.PDP == nil {
		t.Fatal("permissions callback must install a PDP")
	}
	decision := reg.PDP.Evaluate(context.Background(), &policy.PDPRequest{Toolbox: "fixture", Tool: "fixture.write"})
	if decision.Allow {
		t.Fatal("the installed guard allowed a call with no permissions server behind the socket")
	}
	if !strings.Contains(decision.Reason, "callback PDP unreachable") {
		t.Fatalf("the denial must come from the callback guard, got %q", decision.Reason)
	}
	if reg.PDPToolboxName != "codefly.dev/fixture:0.0.1" {
		t.Fatalf("unexpected audience %q", reg.PDPToolboxName)
	}
}

func TestToolboxRegistration_ScopedAuthWithoutCallbackStillFailsClosed(t *testing.T) {
	t.Setenv(policy.EnvPermissionsSocket, "")
	t.Setenv("CODEFLY_SCOPED_AUTHZ_SECRET", "01234567890123456789012345678901")
	t.Setenv("CODEFLY_TOOLBOX_AUDIENCE", "")
	t.Setenv("CODEFLY_TOOLBOX_NAME", "fixture")
	reg := toolboxRegistration(&toolboxv1.UnimplementedToolboxServer{})
	if reg.PDP == nil {
		t.Fatal("scoped authorization must install a defense-path PDP")
	}
	decision := reg.PDP.Evaluate(context.Background(), &policy.PDPRequest{Toolbox: "fixture", Tool: "fixture.write"})
	if decision.Allow {
		t.Fatal("with no permissions callback the installed guard must deny every call")
	}
	if !strings.Contains(decision.Reason, policy.EnvPermissionsSocket) {
		t.Fatalf("the denial must say no callback is configured, got %q", decision.Reason)
	}
	if reg.PDPToolboxName != "fixture" {
		t.Fatalf("expected name fallback audience, got %q", reg.PDPToolboxName)
	}
}
