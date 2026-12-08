package chats

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/protocol"
	"github.com/docker/docker-agent/pkg/session"
)

// safetyKey is the session setting for the tool safety policy.
const safetyKey = "safety"

// safetyChoices are the policies, strictest first, with what they do in
// a session whose calls clients approve.
var safetyChoices = []struct {
	policy      session.SafetyPolicy
	label, help string
}{
	{session.SafetyPolicyStrict, "Strict", "Every tool call waits for approval."},
	{session.SafetyPolicyBalanced, "Balanced", "Safe calls run; others wait for approval."},
	{session.SafetyPolicyRestricted, "Restricted", "Safe calls run; others are denied."},
	{session.SafetyPolicyAutonomous, "Autonomous", "Every call runs without approval."},
}

// allowedSafety lists the policies no looser than the server's.
func allowedSafety(ceiling session.SafetyPolicy) []session.SafetyPolicy {
	var out []session.SafetyPolicy
	for _, c := range safetyChoices {
		if session.MinSafetyPolicy(c.policy, ceiling) == c.policy {
			out = append(out, c.policy)
		}
	}
	return out
}

// sessionConfigSchema describes a session's settings under the server's policy.
func sessionConfigSchema(ceiling session.SafetyPolicy) ahptypes.SessionConfigSchema {
	safety := ahptypes.SessionConfigPropertySchema{
		Type: "string", Title: "Tool safety",
		Description:    new("How tool calls are approved. The server allows " + string(ceiling) + " at most."),
		Default:        rawJSON(string(ceiling)),
		SessionMutable: new(true),
	}
	allowed := allowedSafety(ceiling)
	for _, c := range safetyChoices {
		for _, p := range allowed {
			if p == c.policy {
				safety.Enum = append(safety.Enum, *rawJSON(string(p)))
				safety.EnumLabels = append(safety.EnumLabels, c.label)
				safety.EnumDescriptions = append(safety.EnumDescriptions, c.help)
			}
		}
	}
	return ahptypes.SessionConfigSchema{Type: "object", Properties: map[string]ahptypes.SessionConfigPropertySchema{safetyKey: safety}}
}

// resolveSessionValues checks settings against the schema and fills in the
// defaults of those left out.
func resolveSessionValues(ceiling session.SafetyPolicy, given map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	values := map[string]json.RawMessage{safetyKey: *rawJSON(string(ceiling))}
	for key, raw := range given {
		if key != safetyKey {
			return nil, fmt.Errorf("unknown setting %q", key)
		}
		var policy session.SafetyPolicy
		if err := json.Unmarshal(raw, &policy); err != nil || !allows(ceiling, policy) {
			return nil, fmt.Errorf("safety must be one of %s", joinPolicies(allowedSafety(ceiling)))
		}
		values[key] = raw
	}
	return values, nil
}

// sessionSafety reads the safety setting of resolved values.
func sessionSafety(values map[string]json.RawMessage, fallback session.SafetyPolicy) session.SafetyPolicy {
	var policy session.SafetyPolicy
	if json.Unmarshal(values[safetyKey], &policy) == nil && policy != "" {
		return policy
	}
	return fallback
}

func allows(ceiling, policy session.SafetyPolicy) bool {
	return slices.Contains(allowedSafety(ceiling), policy)
}

func joinPolicies(policies []session.SafetyPolicy) string {
	names := make([]string, len(policies))
	for i, p := range policies {
		names[i] = string(p)
	}
	return strings.Join(names, ", ")
}

// sessionConfigCompletions lists the values of a setting matching a query.
func (cs *Chats) sessionConfigCompletions(p ahptypes.SessionConfigCompletionsParams) (ahptypes.SessionConfigCompletionsResult, error) {
	provider := cs.backend.DefaultProvider()
	if p.Provider != nil {
		provider = *p.Provider
	}
	if !cs.hasProvider(provider) {
		return ahptypes.SessionConfigCompletionsResult{}, protocol.Errorf(ahptypes.ErrorCodeProviderNotFound, "no agent provider %q", provider)
	}
	if p.Property != safetyKey {
		return ahptypes.SessionConfigCompletionsResult{}, protocol.InvalidParams("unknown setting %q", p.Property)
	}
	result := ahptypes.SessionConfigCompletionsResult{Items: []ahptypes.SessionConfigValueItem{}}
	query := strings.ToLower(labelOr(p.Query, ""))
	for _, c := range safetyChoices {
		if !allows(cs.backend.Safety(provider), c.policy) || !strings.Contains(strings.ToLower(c.label), query) {
			continue
		}
		result.Items = append(result.Items, ahptypes.SessionConfigValueItem{Value: string(c.policy), Label: c.label, Description: new(c.help)})
	}
	return result, nil
}

func rawJSON(s string) *json.RawMessage {
	raw, _ := json.Marshal(s)
	return new(json.RawMessage(raw))
}
