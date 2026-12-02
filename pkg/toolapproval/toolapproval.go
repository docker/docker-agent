// Package toolapproval is the decision vocabulary shared by the servers that
// let a remote client approve or reject a tool call (A2A, AG-UI).
package toolapproval

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/docker/docker-agent/pkg/runtime"
)

const (
	Approve          = "approve"
	ApproveInContext = "approve-in-context"
	Reject           = "reject"
)

// AllowedDecisions are the decisions accepted for a call, in schema order.
// approve-in-context needs a grant: a command call that cannot be scoped to
// its command has none.
func AllowedDecisions(grant string) []string {
	if grant == "" {
		return []string{Approve, Reject}
	}
	return []string{Approve, ApproveInContext, Reject}
}

// ResponseSchema is the JSON Schema of a decision, readable by a UI and by a
// model. scope names where an approve-in-context grant applies, e.g.
// "context (contextId)". Slices are []any: some metadata encoders need it.
func ResponseSchema(grant, scope string) map[string]any {
	decisions := AllowedDecisions(grant)
	enum := make([]any, len(decisions))
	for i, d := range decisions {
		enum[i] = d
	}
	description := "approve: run this call only; reject: skip it"
	if grant != "" {
		description = fmt.Sprintf("approve: run this call only; approve-in-context: run it and allow later calls "+
			"matching %q in this %s; reject: skip it", grant, scope)
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"decision": map[string]any{
				"type":        "string",
				"enum":        enum,
				"description": description,
			},
			"reason": map[string]any{
				"type":        "string",
				"description": "Optional explanation passed to the model on reject",
			},
		},
		"required": []any{"decision"},
	}
}

// ResumeRequest maps a decision the caller validated against
// AllowedDecisions(grant) to a runtime ResumeRequest. Anything else rejects.
func ResumeRequest(decision, reason, grant string) runtime.ResumeRequest {
	switch decision {
	case Approve:
		return runtime.ResumeApprove()
	case ApproveInContext:
		if grant == "" {
			// ResumeApproveTool("") would grant the whole tool.
			return runtime.ResumeReject(reason)
		}
		return runtime.ResumeApproveTool(grant)
	default:
		return runtime.ResumeReject(reason)
	}
}

// DecodeArgs decodes call arguments as a JSON object. ok is false when
// non-empty arguments are not one.
func DecodeArgs(raw string) (args map[string]any, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, true
	}
	if err := json.Unmarshal([]byte(raw), &args); err != nil || args == nil {
		return nil, false
	}
	return args, true
}
