package agui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"

	"github.com/docker/docker-agent/pkg/toolapproval"
)

const maxIDLength = 256

// The threadId is logged and echoed in events: a plain token only.
var threadIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

var knownRoles = []types.Role{
	types.RoleDeveloper, types.RoleSystem, types.RoleAssistant, types.RoleUser,
	types.RoleTool, types.RoleActivity, types.RoleReasoning,
}

// userMessage is a user message of the request, reduced to its text.
type userMessage struct {
	id   string
	text string
}

// resumeEntry is a validated answer to an interrupt: cancelled, a tool
// approval decision, or an elicitation answer.
type resumeEntry struct {
	interruptID string
	cancelled   bool
	decision    string
	reason      string
	// grant is nil when the payload has none.
	grant *string
	// elicitation is set by a payload with an action.
	elicitation *elicitationAnswer
}

// runInput is a validated RunAgentInput.
type runInput struct {
	threadID string
	runID    string
	// newMessages are the user messages that end the client history.
	newMessages []userMessage
	resume      []resumeEntry
}

// decodeRunInput reads and validates a RunAgentInput; tools and state are rejected.
func decodeRunInput(body io.Reader) (*runInput, error) {
	dec := json.NewDecoder(body)
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("invalid JSON body: %w", err)
	}
	// Only EOF ends the body: More misses a stray closing bracket and read errors.
	const trailing = "invalid JSON body: unexpected data after the RunAgentInput object"
	switch err := dec.Decode(new(json.RawMessage)); {
	case errors.Is(err, io.EOF):
	case err == nil:
		return nil, errors.New(trailing)
	default:
		return nil, fmt.Errorf(trailing+": %w", err)
	}
	if trimmed := strings.TrimSpace(string(raw)); !strings.HasPrefix(trimmed, "{") {
		return nil, errors.New("request body must be a RunAgentInput object")
	}

	var in types.RunAgentInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("invalid RunAgentInput: %w", err)
	}

	if err := validateID("threadId", in.ThreadID); err != nil {
		return nil, err
	}
	if !threadIDPattern.MatchString(in.ThreadID) {
		return nil, errors.New("threadId must start with a letter or digit and contain only letters, digits, '.', '_' and '-'")
	}
	if err := validateID("runId", in.RunID); err != nil {
		return nil, err
	}
	if len(in.Tools) > 0 {
		return nil, errors.New("tools: frontend tools are not supported")
	}
	if !isEmptyValue(in.State) {
		return nil, errors.New("state: shared state is not supported")
	}
	resume, err := decodeResume(in.Resume)
	if err != nil {
		return nil, err
	}

	// The session is the source of truth: only the trailing user messages are read.
	var tail []int
	for i, m := range in.Messages {
		if m.ID == "" {
			return nil, fmt.Errorf("messages[%d]: id is required", i)
		}
		if len(m.ID) > maxIDLength {
			return nil, fmt.Errorf("messages[%d]: id is longer than %d bytes", i, maxIDLength)
		}
		if !slices.Contains(knownRoles, m.Role) {
			return nil, fmt.Errorf("messages[%d]: unknown role %q", i, m.Role)
		}
		if m.Role != types.RoleUser {
			tail = tail[:0]
			continue
		}
		tail = append(tail, i)
	}
	// A resume answers an interrupt: the history ends on the paused tool call.
	if len(tail) == 0 && len(resume) == 0 {
		return nil, errors.New("messages: the history must end with a user message")
	}

	messages := make([]userMessage, 0, len(tail))
	seen := make(map[string]bool, len(tail))
	for _, i := range tail {
		m := in.Messages[i]
		if seen[m.ID] {
			return nil, fmt.Errorf("messages[%d]: duplicate id %q", i, m.ID)
		}
		seen[m.ID] = true
		text, err := userText(m.Content)
		if err != nil {
			return nil, fmt.Errorf("messages[%d]: %w", i, err)
		}
		messages = append(messages, userMessage{id: m.ID, text: text})
	}

	return &runInput{threadID: in.ThreadID, runID: in.RunID, newMessages: messages, resume: resume}, nil
}

var resumeDecisions = []string{toolapproval.Approve, toolapproval.ApproveInContext, toolapproval.Reject}

// decodeResume validates the shape of the resume entries. Whether they match
// the interrupt of the thread is checked against the parked run.
func decodeResume(entries []types.ResumeEntry) ([]resumeEntry, error) {
	out := make([]resumeEntry, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for i, e := range entries {
		if err := validateID(fmt.Sprintf("resume[%d].interruptId", i), e.InterruptID); err != nil {
			return nil, err
		}
		if seen[e.InterruptID] {
			return nil, fmt.Errorf("resume[%d]: duplicate interruptId %q", i, e.InterruptID)
		}
		seen[e.InterruptID] = true

		entry := resumeEntry{interruptID: e.InterruptID}
		switch e.Status {
		case types.ResumeStatusCancelled:
			if e.Payload != nil {
				return nil, fmt.Errorf("resume[%d]: a cancelled interrupt takes no payload", i)
			}
			entry.cancelled = true
		case types.ResumeStatusResolved:
			if err := decodePayload(e.Payload, &entry); err != nil {
				return nil, fmt.Errorf("resume[%d].payload: %w", i, err)
			}
		default:
			return nil, fmt.Errorf("resume[%d]: status must be %q or %q", i, types.ResumeStatusResolved, types.ResumeStatusCancelled)
		}
		out = append(out, entry)
	}
	return out, nil
}

// decodePayload reads a resolved payload: an elicitation answer has an
// action, a tool approval a decision. Which one the interrupt expects is
// checked against the parked run.
func decodePayload(payload any, entry *resumeEntry) error {
	fields, ok := payload.(map[string]any)
	if !ok {
		return errors.New("must be an object")
	}
	if _, ok := fields["action"]; ok {
		answer, err := decodeElicitationAnswer(fields)
		entry.elicitation = answer
		return err
	}
	return decodeDecision(fields, entry)
}

// decodeDecision reads a tool approval payload; unknown fields are rejected.
func decodeDecision(fields map[string]any, entry *resumeEntry) error {
	for key, value := range fields {
		text, isString := value.(string)
		switch key {
		case "decision", "reason", "grant":
			if !isString {
				return fmt.Errorf("%s must be a string", key)
			}
		default:
			return fmt.Errorf("unknown field %q", key)
		}
		switch key {
		case "decision":
			entry.decision = text
		case "reason":
			entry.reason = text
		case "grant":
			entry.grant = &text
		}
	}
	if !slices.Contains(resumeDecisions, entry.decision) {
		return fmt.Errorf("decision must be one of [%s]", strings.Join(resumeDecisions, ", "))
	}
	return nil
}

func validateID(field, value string) error {
	switch {
	case strings.TrimSpace(value) == "":
		return fmt.Errorf("%s is required", field)
	case len(value) > maxIDLength:
		return fmt.Errorf("%s is longer than %d bytes", field, maxIDLength)
	}
	return nil
}

// isEmptyValue reports whether a decoded JSON value carries no data.
func isEmptyValue(v any) bool {
	switch value := v.(type) {
	case nil:
		return true
	case map[string]any:
		return len(value) == 0
	case []any:
		return len(value) == 0
	case string:
		return value == ""
	}
	return false
}

// userText extracts the text of a user message. Content is either a string or
// a list of parts; only text parts are supported.
func userText(content any) (string, error) {
	var text string
	switch value := content.(type) {
	case string:
		text = value
	case []any:
		var parts []string
		for i, item := range value {
			part, ok := item.(map[string]any)
			if !ok {
				return "", fmt.Errorf("content[%d] is not an object", i)
			}
			if kind, _ := part["type"].(string); kind != types.InputContentTypeText {
				return "", fmt.Errorf("content[%d]: only text content is supported", i)
			}
			partText, ok := part["text"].(string)
			if !ok {
				return "", fmt.Errorf("content[%d]: text must be a string", i)
			}
			parts = append(parts, partText)
		}
		text = strings.Join(parts, "\n")
	case nil:
	default:
		return "", errors.New("content must be a string or a list of text parts")
	}
	if strings.TrimSpace(text) == "" {
		return "", errors.New("user message content is empty")
	}
	return text, nil
}
