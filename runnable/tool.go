package runnable

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	runnablev1 "github.com/codefly-dev/core/generated/go/codefly/runnable/v1"
	"google.golang.org/protobuf/proto"
)

// ErrNotATool identifies a valid execution binding its owner has not published for agents.
var ErrNotATool = errors.New("operation is not published as a tool")

// ValidateToolExposure checks an explicit exposure without inferring effects
// from scopes, names or transports. Nil is valid for a non-tool operation.
func ValidateToolExposure(tool *runnablev1.ToolExposure) error {
	if tool == nil {
		return nil
	}
	return validateToolMetadata(tool.GetName(), tool.GetDescription(), tool.GetEffect())
}

// validateToolMetadata is shared by direct exposure and declared projections.
func validateToolMetadata(name, description string, effect runnablev1.ToolExposure_Effect) error {
	if len(description) == 0 || len(description) > 4096 || !utf8.ValidString(description) || strings.TrimSpace(description) != description || strings.ContainsRune(description, '\x00') {
		return fmt.Errorf("%w: tool description must be nonempty bounded UTF-8 text", ErrInvalid)
	}
	return validateToolIdentity(name, effect)
}

func validateToolIdentity(name string, effect runnablev1.ToolExposure_Effect) error {
	if len(name) == 0 || len(name) > 64 {
		return fmt.Errorf("%w: tool name must contain 1..64 ASCII characters", ErrInvalid)
	}
	for i, c := range []byte(name) {
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if !letter && (i == 0 || !(c >= '0' && c <= '9' || c == '_' || c == '-')) {
			return fmt.Errorf("%w: invalid tool name", ErrInvalid)
		}
	}
	switch effect {
	case runnablev1.ToolExposure_EFFECT_READ_ONLY, runnablev1.ToolExposure_EFFECT_MUTATION:
	default:
		return fmt.Errorf("%w: tool effect must explicitly declare read-only or mutation", ErrInvalid)
	}
	return nil
}

// ToolFromPrepared verifies the entire prepared binding before projecting its
// exposure. Only an owner-published binding may be exposed. If unnamed it is
// presented from its operation (preparedTool), read-only exactly when it
// recomputes. The returned copy carries no route, credential or scope. Consumers
// obtain schemas from that same binding's Contract and freeze its identity at
// admission; they must still check installation and current caller authority.
// This projection does not authenticate the source of a delivered binding.
func ToolFromPrepared(binding *runnablev1.PreparedBinding) (*runnablev1.ToolExposure, error) {
	if err := VerifyPrepared(binding); err != nil {
		return nil, err
	}
	if !binding.GetToolPublished() {
		return nil, ErrNotATool
	}
	if binding.GetPolicy().GetTool() == nil {
		return preparedTool(binding), nil
	}
	return proto.CloneOf(binding.GetPolicy().GetTool()), nil
}
