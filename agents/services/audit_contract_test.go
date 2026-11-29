package services

import (
	"strings"
	"testing"

	serviceaudit "github.com/codefly-dev/core/agents/services/audit"
	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/stretchr/testify/require"
)

func TestAuditResponseEnforcesFailOnVulnWithoutDroppingEvidence(t *testing.T) {
	wrapper := &BuilderWrapper{}
	finding := &builderv1.AuditFinding{Severity: builderv1.AuditFinding_HIGH, Id: "CVE-TEST"}
	response, err := wrapper.AuditResponse(&builderv1.AuditRequest{FailOnVuln: true}, []*builderv1.AuditFinding{finding}, nil, "scanner", "TEST")
	require.NoError(t, err)
	require.Equal(t, builderv1.AuditStatus_ERROR, response.GetState().GetState())
	require.Contains(t, response.GetState().GetMessage(), "HIGH")
	require.Equal(t, []*builderv1.AuditFinding{finding}, response.GetFindings())
}

func TestAuditResponseReportsFindingsWhenPolicyDisabled(t *testing.T) {
	wrapper := &BuilderWrapper{}
	response, err := wrapper.AuditResponse(nil, []*builderv1.AuditFinding{{Severity: builderv1.AuditFinding_CRITICAL}}, nil, "scanner", "TEST")
	require.NoError(t, err)
	require.Equal(t, builderv1.AuditStatus_FINDINGS, response.GetState().GetState())
}

func TestAuditResultNamesRequirementsThatWereNotAudited(t *testing.T) {
	wrapper := &BuilderWrapper{}
	excluded := serviceaudit.NotAudited{
		Requirement: "authority-client @ git+https://github.com/codefly-dev/authority@0123456789abcdef0123456789abcdef01234567",
		Reason:      serviceaudit.PinnedGitNotAuditedReason,
	}

	clean, err := wrapper.AuditResult(&builderv1.AuditRequest{}, &serviceaudit.Result{
		Tool: "uv-export+pip-audit", Language: "PYTHON", NotAudited: []serviceaudit.NotAudited{excluded},
	})
	if err != nil {
		t.Fatal(err)
	}
	if clean.GetState().GetState() != builderv1.AuditStatus_CLEAN || clean.GetTool() != "uv-export+pip-audit" || clean.GetLanguage() != "PYTHON" {
		t.Fatalf("response = %+v", clean)
	}
	message := clean.GetState().GetMessage()
	if !strings.Contains(message, "not audited") || !strings.Contains(message, excluded.Requirement) || !strings.Contains(message, excluded.Reason) {
		t.Fatalf("clean response does not name the excluded requirement: %q", message)
	}

	finding := &builderv1.AuditFinding{Severity: builderv1.AuditFinding_HIGH}
	failed, err := wrapper.AuditResult(&builderv1.AuditRequest{FailOnVuln: true}, &serviceaudit.Result{
		Findings: []*builderv1.AuditFinding{finding}, NotAudited: []serviceaudit.NotAudited{excluded},
	})
	if err != nil {
		t.Fatal(err)
	}
	message = failed.GetState().GetMessage()
	if failed.GetState().GetState() != builderv1.AuditStatus_ERROR || failed.GetState().GetFailure() == nil ||
		!strings.Contains(message, "audit found HIGH or CRITICAL vulnerabilities") || !strings.Contains(message, excluded.Requirement) {
		t.Fatalf("failing response lost the policy failure or the exclusion: %+v", failed.GetState())
	}

	complete, err := wrapper.AuditResult(&builderv1.AuditRequest{}, &serviceaudit.Result{Tool: "trivy"})
	if err != nil {
		t.Fatal(err)
	}
	if complete.GetState().GetMessage() != "" {
		t.Fatalf("fully audited result carries a message: %q", complete.GetState().GetMessage())
	}
}
