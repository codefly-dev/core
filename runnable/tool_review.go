package runnable

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	runnablev1 "github.com/codefly-dev/core/generated/go/codefly/runnable/v1"
)

// ToolReviewGroup is projected by the composer for services that review offers.
// A record describes a binding but cannot be installed or used to call it.
const ToolReviewGroup = "runnable-review"

// ToolReview contains only the fields needed to list a tool under a role.
// Endpoint is the endpoint label used to prefer Connect over gRPC duplicates.
type ToolReview struct {
	Module       string                         `json:"module"`
	Method       string                         `json:"method"`
	Endpoint     string                         `json:"endpoint"`
	Name         string                         `json:"name"`
	Effect       runnablev1.ToolExposure_Effect `json:"effect"`
	InvokeScopes []*basev1.WorkScopeV1          `json:"invoke"`
	LookupScopes []*basev1.WorkScopeV1          `json:"lookup,omitempty"`
}

// ReviewPrepared returns nil for a verified operation with no published
// Connect tool. Keeping its key distinguishes composition from absence.
func ReviewPrepared(b *runnablev1.PreparedBinding) (*ToolReview, error) {
	tool, err := ToolFromPrepared(b)
	if errors.Is(err, ErrNotATool) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if b.GetCall().GetConnect() == nil {
		return nil, nil
	}
	op, p := b.GetOperation(), b.GetPolicy()
	return &ToolReview{
		Module: op.GetModule(), Method: op.GetSpelling(), Endpoint: op.GetEndpoint(),
		Name: tool.GetName(), Effect: tool.GetEffect(),
		InvokeScopes: clonedScopes(p.GetInvokeScopes()), LookupScopes: clonedScopes(p.GetLookupScopes()),
	}, nil
}

type reviewRecord struct {
	Version int         `json:"version"`
	Tool    *ToolReview `json:"tool"`
}

// EncodeToolReview projects a verified binding, omitting its call, contract,
// credentials, descriptions and execution policy.
func EncodeToolReview(b *runnablev1.PreparedBinding) ([]byte, error) {
	tool, err := ReviewPrepared(b)
	if err != nil {
		return nil, err
	}
	return json.Marshal(reviewRecord{Version: 1, Tool: tool})
}

// DecodeToolReview accepts only the composer's canonical representation.
// The trusted delivery channel establishes provenance, as for prepared bindings.
func DecodeToolReview(raw []byte) (*ToolReview, error) {
	var record reviewRecord
	if len(raw) > MaxPreparedBytes || json.Unmarshal(raw, &record) != nil || record.Version != 1 {
		return nil, fmt.Errorf("%w: invalid tool review record", ErrInvalid)
	}
	canonical, err := json.Marshal(record)
	if err != nil || !bytes.Equal(canonical, raw) {
		return nil, fmt.Errorf("%w: noncanonical tool review record", ErrInvalid)
	}
	t := record.Tool
	if t == nil {
		return nil, nil
	}
	if strings.TrimSpace(t.Module) == "" || strings.TrimSpace(t.Endpoint) == "" {
		return nil, fmt.Errorf("%w: incomplete tool review operation", ErrInvalid)
	}
	if err := validator.Validate(&runnablev1.ConnectProcedure{Procedure: t.Method}); err != nil {
		return nil, fmt.Errorf("%w: invalid tool review procedure", ErrInvalid)
	}
	if err := validateToolIdentity(t.Name, t.Effect); err != nil {
		return nil, err
	}
	spec := authoritySpec{subject: "tool review", origin: ToolReviewGroup, invokeScopes: t.InvokeScopes, lookupScopes: t.LookupScopes}
	if err := spec.validateOperationScopes(); err != nil {
		return nil, err
	}
	return t, nil
}
