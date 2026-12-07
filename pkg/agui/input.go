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
	"github.com/google/jsonschema-go/jsonschema"

	"github.com/docker/docker-agent/pkg/toolapproval"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/structuredoutput"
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

// toolMessage is a tool result the client sent in the last turn: the answer
// to a frontend tool call, or history.
type toolMessage struct {
	// toolCallID is the wire ID of the call.
	toolCallID string
	content    string
	isError    bool
}

// runInput is a validated RunAgentInput.
type runInput struct {
	threadID string
	runID    string
	// newMessages are the user messages that end the client history.
	newMessages []userMessage
	// toolResults are the tool messages of the last turn: after the user
	// messages that started it.
	toolResults []toolMessage
	// tools are the frontend tools of the run.
	tools  []tools.Tool
	resume []resumeEntry
	// callIDs are the tool call IDs of the client history: a new call must
	// not reuse one, also one the thread never stored (a retracted call).
	callIDs []string
}

// decodeRunInput reads and validates a RunAgentInput; state is rejected.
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
	frontendTools, err := decodeTools(raw)
	if err != nil {
		return nil, err
	}
	if !isEmptyValue(in.State) {
		return nil, errors.New("state: shared state is not supported")
	}
	resume, err := decodeResume(in.Resume)
	if err != nil {
		return nil, err
	}

	// The session is the source of truth: only the trailing user messages,
	// and the tool messages of the last turn, are read.
	var tail, results []int
	var callIDs []string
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
		for _, tc := range m.ToolCalls {
			callIDs = append(callIDs, tc.ID)
		}
		if m.ToolCallID != "" {
			callIDs = append(callIDs, m.ToolCallID)
		}
		switch m.Role {
		case types.RoleUser:
			tail = append(tail, i)
		case types.RoleTool:
			// The client adds its answers after the calls it ran.
			results = append(results, i)
		case types.RoleAssistant:
			if len(tail) > 0 {
				// User messages started a new turn.
				results = results[:0]
			}
			tail = tail[:0]
		default:
			tail = tail[:0]
		}
	}
	// A resume answers an interrupt: the history ends on the paused tool call.
	if len(tail) == 0 && len(results) == 0 && len(resume) == 0 {
		return nil, errors.New("messages: the history must end with a user message or tool results")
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

	toolResults, err := decodeToolMessages(in.Messages, results)
	if err != nil {
		return nil, err
	}

	return &runInput{
		threadID: in.ThreadID, runID: in.RunID,
		newMessages: messages, toolResults: toolResults, tools: frontendTools, resume: resume,
		callIDs: callIDs,
	}, nil
}

// decodeToolMessages validates the tool messages at indexes. Clients place a
// result after the message of its call, not necessarily at the end.
func decodeToolMessages(msgs []types.Message, indexes []int) ([]toolMessage, error) {
	out := make([]toolMessage, 0, len(indexes))
	seen := make(map[string]bool, len(indexes))
	for _, i := range indexes {
		m := msgs[i]
		if err := validateID(fmt.Sprintf("messages[%d].toolCallId", i), m.ToolCallID); err != nil {
			return nil, err
		}
		if seen[m.ToolCallID] {
			return nil, fmt.Errorf("messages[%d]: duplicate result for tool call %q", i, m.ToolCallID)
		}
		seen[m.ToolCallID] = true
		text, err := contentText(m.Content)
		if err != nil {
			return nil, fmt.Errorf("messages[%d]: %w", i, err)
		}
		result := toolMessage{toolCallID: m.ToolCallID, content: text, isError: m.Error != ""}
		if result.isError {
			result.content = strings.TrimSpace(text + "\n\n" + "Error: " + m.Error)
		}
		if strings.TrimSpace(result.content) == "" {
			result.content = emptyToolResult
		}
		out = append(out, result)
	}
	return out, nil
}

const (
	maxFrontendTools       = 128
	maxToolDescriptionSize = 8 << 10
	maxToolsSize           = 256 << 10
)

// A name every provider accepts.
var toolNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// frontendTool is a tool of RunAgentInput.tools. Metadata is ignored.
type frontendTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// decodeTools validates the frontend tools of a RunAgentInput. Whether a name
// collides with a tool of the agent is checked against the team.
func decodeTools(raw json.RawMessage) ([]tools.Tool, error) {
	var body struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("tools: %w", err)
	}
	if len(body.Tools) > maxFrontendTools {
		return nil, fmt.Errorf("tools: at most %d tools are accepted", maxFrontendTools)
	}
	size := 0
	out := make([]tools.Tool, 0, len(body.Tools))
	seen := make(map[string]bool, len(body.Tools))
	for i, entry := range body.Tools {
		size += len(entry)
		if size > maxToolsSize {
			return nil, fmt.Errorf("tools: the tools are larger than %d bytes", maxToolsSize)
		}
		if trimmed := strings.TrimSpace(string(entry)); !strings.HasPrefix(trimmed, "{") {
			return nil, fmt.Errorf("tools[%d]: must be an object", i)
		}
		var ft frontendTool
		if err := json.Unmarshal(entry, &ft); err != nil {
			return nil, fmt.Errorf("tools[%d]: %w", i, err)
		}
		if !toolNamePattern.MatchString(ft.Name) {
			return nil, fmt.Errorf("tools[%d]: name must be 1 to 64 letters, digits, '_' or '-'", i)
		}
		if ft.Name == structuredoutput.ToolName {
			return nil, fmt.Errorf("tools[%d]: name %q is reserved", i, ft.Name)
		}
		if seen[ft.Name] {
			return nil, fmt.Errorf("tools[%d]: duplicate name %q", i, ft.Name)
		}
		seen[ft.Name] = true
		if len(ft.Description) > maxToolDescriptionSize {
			return nil, fmt.Errorf("tools[%d]: description is longer than %d bytes", i, maxToolDescriptionSize)
		}
		params, err := toolParameters(ft.Parameters)
		if err != nil {
			return nil, fmt.Errorf("tools[%d].parameters: %w", i, err)
		}
		out = append(out, tools.Tool{Name: ft.Name, Description: ft.Description, Parameters: params})
	}
	return out, nil
}

// toolParameters reads a JSON schema for an object. Absent or empty means no
// parameters: AG-UI gives both the same meaning. The schema is compiled here
// rather than refused by the provider after the thread changed; remote $refs
// do not compile (no loader).
func toolParameters(raw json.RawMessage) (any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil || schema == nil {
		return nil, errors.New("must be a JSON schema object")
	}
	if len(schema) == 0 {
		return nil, nil
	}
	if schema["type"] != "object" {
		return nil, errors.New(`type must be "object"`)
	}
	var compiled jsonschema.Schema
	if err := json.Unmarshal(raw, &compiled); err != nil {
		return nil, fmt.Errorf("invalid JSON schema: %w", err)
	}
	if _, err := compiled.Resolve(nil); err != nil {
		return nil, fmt.Errorf("invalid JSON schema: %w", err)
	}
	return schema, nil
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

// userText extracts the text of a user message, which must not be empty.
func userText(content any) (string, error) {
	text, err := contentText(content)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "" {
		return "", errors.New("user message content is empty")
	}
	return text, nil
}

// contentText extracts the text of a message. Content is either a string or
// a list of parts; only text parts are supported.
func contentText(content any) (string, error) {
	switch value := content.(type) {
	case string:
		return value, nil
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
		return strings.Join(parts, "\n"), nil
	case nil:
		return "", nil
	}
	return "", errors.New("content must be a string or a list of text parts")
}
