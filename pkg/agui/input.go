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

	"github.com/docker/docker-agent/pkg/jsonpatch"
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

// userMessage is a user message of the request.
type userMessage struct {
	id string
	// index is the position of the message in the input.
	index int
	parts []contentPart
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
	// index is the position of the message in the input.
	index   int
	parts   []contentPart
	isError bool
	// errorText is the error the client reported.
	errorText string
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
	// state is the shared state the run starts from: {} when absent or null.
	state any
	// stateUnset is an absent or null state: the client may hold null.
	stateUnset bool
	// stateSize is the size of state, encoded.
	stateSize int
	// context are the entries of RunAgentInput.context, shown to the model.
	context []contextEntry
	// warnings name the input the server serves without using it, never its
	// content.
	warnings inputWarnings
}

// inputWarnings are the first warnings an input earned and the count of the
// others: the client chooses how many messages are dropped.
type inputWarnings struct {
	list    []string
	omitted int
}

func (w *inputWarnings) addf(format string, args ...any) {
	if len(w.list) >= maxWarnings {
		w.omitted++
		return
	}
	w.list = append(w.list, fmt.Sprintf(format, args...))
}

// wireMessage is a message of the input, with its index there: a dropped
// message has none.
type wireMessage struct {
	types.Message

	index int
}

// decodeRunInput reads and validates a RunAgentInput.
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

	var warnings inputWarnings
	versionWarning, err := checkProtocolVersion(raw)
	if err != nil {
		return nil, err
	}
	if versionWarning != "" {
		warnings.addf("%s", versionWarning)
	}
	in, history, err := decodeEnvelope(raw, &warnings)
	if err != nil {
		return nil, err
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
	state, stateSize, stateUnset, err := decodeState(raw)
	if err != nil {
		return nil, err
	}
	resume, err := decodeResume(in.Resume)
	if err != nil {
		return nil, err
	}
	entries, err := decodeContext(raw)
	if err != nil {
		return nil, err
	}

	// The session is the source of truth: only the trailing user messages,
	// and the tool messages of the last turn, are read.
	var tail, results []int
	var callIDs []string
	// tail and results hold positions in history.
	for pos, m := range history {
		i := m.index
		if m.ID == "" {
			return nil, fmt.Errorf("messages[%d]: id is required", i)
		}
		if len(m.ID) > maxIDLength {
			return nil, fmt.Errorf("messages[%d]: id is longer than %d bytes", i, maxIDLength)
		}
		for _, tc := range m.ToolCalls {
			callIDs = append(callIDs, tc.ID)
		}
		if m.ToolCallID != "" {
			callIDs = append(callIDs, m.ToolCallID)
		}
		switch m.Role {
		case types.RoleUser:
			tail = append(tail, pos)
		case types.RoleTool:
			// The client adds its answers after the calls it ran.
			results = append(results, pos)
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
	for _, pos := range tail {
		m := history[pos]
		i := m.index
		if seen[m.ID] {
			return nil, fmt.Errorf("messages[%d]: duplicate id %q", i, m.ID)
		}
		seen[m.ID] = true
		parts, err := decodeContent(m.Content)
		if err != nil {
			return nil, fmt.Errorf("messages[%d]: %w", i, err)
		}
		if !hasContent(parts) {
			return nil, fmt.Errorf("messages[%d]: user message content is empty", i)
		}
		messages = append(messages, userMessage{id: m.ID, index: i, parts: parts})
	}

	toolResults, err := decodeToolMessages(history, results)
	if err != nil {
		return nil, err
	}

	return &runInput{
		threadID: in.ThreadID, runID: in.RunID,
		newMessages: messages, toolResults: toolResults, tools: frontendTools, resume: resume,
		callIDs: callIDs, state: state, stateSize: stateSize, stateUnset: stateUnset,
		context: entries, warnings: warnings,
	}, nil
}

// decodeEnvelope decodes a RunAgentInput, its messages apart: one of an
// unknown role is dropped, with a warning, as AG-UI has a reader drop a union
// member it does not recognise, whatever its fields hold. The others keep
// their index in the input.
func decodeEnvelope(raw json.RawMessage, warnings *inputWarnings) (types.RunAgentInput, []wireMessage, error) {
	var in types.RunAgentInput
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return in, nil, fmt.Errorf("invalid RunAgentInput: %w", err)
	}
	var items []json.RawMessage
	if msgs := fields["messages"]; len(msgs) > 0 && string(msgs) != "null" {
		if err := json.Unmarshal(msgs, &items); err != nil {
			return in, nil, errors.New("messages must be an array")
		}
	}
	// Read apart, with messages that name their fields.
	delete(fields, "messages")
	delete(fields, "context")
	// Not read here, and decoded into any, which not every JSON value fits.
	delete(fields, "state")
	delete(fields, "forwardedProps")
	rest, err := json.Marshal(fields)
	if err != nil {
		return in, nil, fmt.Errorf("invalid RunAgentInput: %w", err)
	}
	if err := json.Unmarshal(rest, &in); err != nil {
		return in, nil, fmt.Errorf("invalid RunAgentInput: %w", err)
	}

	var messages []wireMessage
	for i, item := range items {
		var head map[string]json.RawMessage
		if err := json.Unmarshal(item, &head); err != nil || head == nil {
			return in, nil, fmt.Errorf("messages[%d]: must be an object", i)
		}
		var role types.Role
		if err := json.Unmarshal(head["role"], &role); err != nil || string(head["role"]) == "null" {
			return in, nil, fmt.Errorf("messages[%d]: role must be a string", i)
		}
		if !slices.Contains(knownRoles, role) {
			// The role is the client's: bounded, quoted.
			warnings.addf("messages[%d]: message of unknown role %.64q dropped", i, role)
			continue
		}
		_, hasMetadata := head["metadata"]
		if content, ok := head["content"]; ok || hasMetadata {
			if ok {
				head["content"] = readContent(role, content)
			}
			// Not read: only its being an object is checked.
			var metadata map[string]json.RawMessage
			if json.Unmarshal(head["metadata"], &metadata) == nil && metadata != nil {
				head["metadata"] = json.RawMessage("{}")
			}
			encoded, err := json.Marshal(head)
			if err != nil {
				return in, nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			item = encoded
		}
		message := wireMessage{index: i}
		if err := json.Unmarshal(item, &message.Message); err != nil {
			return in, nil, fmt.Errorf("messages[%d]: %w", i, err)
		}
		messages = append(messages, message)
	}
	return in, messages, nil
}

// readContent keeps of a message's content the fields the server reads. The
// SDK decodes content into any, where a value an ignored field holds can fail
// (a number float64 cannot hold) and refuse the input: the content of a role
// the server does not read is dropped, a part of an unknown type keeps its
// type, a known part its text and source.
func readContent(role types.Role, content json.RawMessage) json.RawMessage {
	if role != types.RoleUser && role != types.RoleTool {
		return json.RawMessage("null")
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(content, &parts); err != nil || parts == nil {
		return content
	}
	for i, part := range parts {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(part, &fields); err != nil || fields == nil {
			continue
		}
		kept := map[string]json.RawMessage{}
		keep(kept, fields, "type")
		var kind string
		if json.Unmarshal(fields["type"], &kind) == nil && (kind == types.InputContentTypeText || slices.Contains(mediaKinds, kind)) {
			keep(kept, fields, "text")
			var source map[string]json.RawMessage
			if err := json.Unmarshal(fields["source"], &source); err == nil && source != nil {
				read := map[string]json.RawMessage{}
				keep(read, source, "type", "value", "mimeType")
				if encoded, err := json.Marshal(read); err == nil {
					fields["source"] = encoded
				}
			}
			keep(kept, fields, "source")
		}
		if encoded, err := json.Marshal(kept); err == nil {
			parts[i] = encoded
		}
	}
	encoded, err := json.Marshal(parts)
	if err != nil {
		return content
	}
	return encoded
}

func keep(dst, src map[string]json.RawMessage, keys ...string) {
	for _, key := range keys {
		if value, ok := src[key]; ok {
			dst[key] = value
		}
	}
}

// decodeState reads the state of a RunAgentInput as raw JSON, with its encoded
// size: key order and numbers stay as the client sent them. unset reports an
// absent or null state, which means {}.
func decodeState(raw json.RawMessage) (state any, size int, unset bool, err error) {
	var body struct {
		State json.RawMessage `json:"state"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, 0, false, fmt.Errorf("state: %w", err)
	}
	if len(body.State) > 0 {
		if state, err = jsonpatch.Decode(body.State); err != nil {
			return nil, 0, false, fmt.Errorf("state: %w", err)
		}
	}
	if state == nil {
		state, unset = jsonpatch.NewObject(), true
	}
	return state, len(jsonpatch.Encode(state)), unset, nil
}

// decodeToolMessages validates the tool messages at positions. Clients place a
// result after the message of its call, not necessarily at the end.
func decodeToolMessages(msgs []wireMessage, positions []int) ([]toolMessage, error) {
	out := make([]toolMessage, 0, len(positions))
	seen := make(map[string]bool, len(positions))
	for _, pos := range positions {
		m := msgs[pos]
		i := m.index
		if err := validateID(fmt.Sprintf("messages[%d].toolCallId", i), m.ToolCallID); err != nil {
			return nil, err
		}
		if seen[m.ToolCallID] {
			return nil, fmt.Errorf("messages[%d]: duplicate result for tool call %q", i, m.ToolCallID)
		}
		seen[m.ToolCallID] = true
		parts, err := decodeContent(m.Content)
		if err != nil {
			return nil, fmt.Errorf("messages[%d]: %w", i, err)
		}
		out = append(out, toolMessage{toolCallID: m.ToolCallID, index: i, parts: parts, isError: m.Error != "", errorText: m.Error})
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
