// Package translate converts between the docker-agent runtime and AHP chat
// content: a turn's runtime events into chat actions, agents' questions
// into input requests, and users' answers back.
package translate

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tools"
)

// Confirmation option IDs offered for a tool call.
const (
	OptionApprove       = "approve"
	OptionApproveAlways = "approve-always"
	OptionDeny          = "deny"
)

// clientToolCategory marks the tools of an active client: the category
// names the client that runs them.
const clientToolCategory = "ahp-client:"

// ClientToolCategory is the category of the tools a client runs.
func ClientToolCategory(clientID string) string { return clientToolCategory + clientID }

// clientToolOwner returns the client that runs a tool, if a client does.
func clientToolOwner(def tools.Tool) (string, bool) {
	return strings.CutPrefix(def.Category, clientToolCategory)
}

type partKind int

const (
	partMarkdown partKind = iota
	partReasoning
)

// openPart is the text part that streamed content is appended to.
type openPart struct {
	id      string
	kind    partKind
	source  string
	started time.Time
}

type toolPhase int

const (
	toolStreaming toolPhase = iota
	toolAwaitingConfirmation
	toolRunning
	toolDone
)

// Turn turns the runtime events of one turn into chat actions.
type Turn struct {
	turnID    string
	startedAt time.Time
	now       func() time.Time

	// resuming marks a run that continues a failed turn, whose parts exist.
	resuming bool
	// partPrefix keeps part IDs unique across the runs of a turn.
	partPrefix string
	parts      int
	open       *openPart
	// calls are the current invocations by agent and runtime call ID.
	// Runtime IDs repeat within a turn (each model response may number its
	// calls from zero), so every invocation gets an AHP ID of its own.
	calls    map[callKey]*toolCall
	numCalls int
	// used sums the turn's model responses.
	used ahptypes.UsageInfo
	// activity is what the chat shows it is doing, empty when nothing.
	activity string
	// root is the session of the turn's agent.
	root string
	// err is the last error of the turn's agent, unless it answered after:
	// some errors, such as a failed compaction, do not end the turn.
	err *runtime.ErrorEvent
}

func (t *Turn) isRoot(sessionID string) bool {
	return sessionID == "" || t.root == "" || sessionID == t.root
}

// NewTurn translates a run of turnID. A resuming run continues a failed
// turn, whose parts exist.
func NewTurn(turnID string, startedAt time.Time, now func() time.Time, resuming bool) *Turn {
	return &Turn{
		turnID: turnID, startedAt: startedAt, now: now, resuming: resuming,
		partPrefix: uuid.NewV4().String()[:8],
		calls:      make(map[callKey]*toolCall),
	}
}

// callKey names an invocation as the runtime does: agents number their
// calls independently.
type callKey struct{ agent, id string }

// toolCall is one invocation of a tool.
type toolCall struct {
	id    string
	def   tools.Tool
	phase toolPhase
	// output is what it printed, its tail past maxToolOutput.
	output string
}

// CallID is the AHP ID of an agent's current invocation with a runtime
// call ID.
func (t *Turn) CallID(agent, runtimeID string) (string, bool) {
	c := t.calls[callKey{agent, runtimeID}]
	if c == nil {
		return "", false
	}
	return c.id, true
}

// call is an agent's current invocation with a runtime call ID, if it runs.
func (t *Turn) call(agent, runtimeID string) *toolCall {
	if c := t.calls[callKey{agent, runtimeID}]; c != nil && c.phase != toolDone {
		return c
	}
	return nil
}

// CarryUsage starts the turn's usage from what its earlier runs used.
func (t *Turn) CarryUsage(usage ahptypes.UsageInfo) { t.used = usage }

// resumableErrors are failures a later run of the same history can get past.
var resumableErrors = []string{"", runtime.ErrorCodeModelError, runtime.ErrorCodeRateLimited, runtime.ErrorCodeContextExceeded, runtime.ErrorCodeToolFailed}

// Translate returns the chat actions of one event.
func (t *Turn) Translate(event runtime.Event) []ahptypes.StateAction {
	switch e := event.(type) {
	case *runtime.AgentChoiceEvent:
		if e.Content != "" && t.isRoot(e.SessionID) {
			t.err = nil
		}
		return t.text(partMarkdown, e.SessionID+"/"+e.AgentName, e.Content)
	case *runtime.AgentChoiceReasoningEvent:
		return t.text(partReasoning, e.SessionID+"/"+e.AgentName, e.Content)
	case *runtime.PartialToolCallEvent:
		var def tools.Tool
		if e.ToolDefinition != nil {
			def = *e.ToolDefinition
		}
		actions := t.startTool(e.AgentName, e.ToolCall, def)
		if c := t.call(e.AgentName, e.ToolCall.ID); c != nil && c.phase == toolStreaming && e.ToolCall.Function.Arguments != "" {
			actions = append(actions, one(ahptypes.StateAction{Value: &ahptypes.ChatToolCallDeltaAction{
				Type: ahptypes.ActionTypeChatToolCallDelta, TurnId: t.turnID, ToolCallId: c.id, Content: new(e.ToolCall.Function.Arguments),
			}})...)
		}
		return actions
	case *runtime.ToolCallOutputEvent:
		return t.toolOutput(e)
	case *runtime.BudgetExceededEvent:
		// The agent stops here: say why, as the stop message it records does.
		text := e.Message
		if e.StopMessage != nil && e.StopMessage.Message.Content != "" {
			text = e.StopMessage.Message.Content
		}
		return t.text(partMarkdown, e.SessionID+"/budget", text)
	case *runtime.ToolCallsRetractedEvent:
		return t.retract(e.AgentName, e.ToolCallIDs)
	case *runtime.ToolCallConfirmationEvent:
		actions := t.startTool(e.AgentName, e.ToolCall, e.ToolDefinition)
		c := t.call(e.AgentName, e.ToolCall.ID)
		if c == nil {
			return actions
		}
		c.phase = toolAwaitingConfirmation
		actions = append(actions, t.setActivity("Waiting for approval of "+displayName(e.ToolDefinition))...)
		return append(actions, one(ahptypes.StateAction{Value: &ahptypes.ChatToolCallReadyAction{
			Type: ahptypes.ActionTypeChatToolCallReady, TurnId: t.turnID, ToolCallId: c.id,
			InvocationMessage: invocationMessage(e.ToolDefinition),
			ToolInput:         toolInput(e.ToolCall),
			ConfirmationTitle: new(ahptypes.NewStringOrMarkdownPlain("Run " + displayName(e.ToolDefinition) + "?")),
			Options:           confirmationOptions(e.ToolDefinition),
		}})...)
	case *runtime.ToolCallEvent:
		actions := t.startTool(e.AgentName, e.ToolCall, e.ToolDefinition)
		actions = append(actions, t.ready(e.AgentName, e.ToolCall, e.ToolDefinition)...)
		return append(actions, t.setActivity("Running "+displayName(e.ToolDefinition))...)
	case *runtime.ToolCallResponseEvent:
		return t.completeTool(e)
	case *runtime.TokenUsageEvent:
		return t.usage(e)
	case *runtime.StreamStartedEvent:
		// The first stream is the root session's; delegated agents' follow.
		if t.root == "" {
			t.root = e.SessionID
		}
	case *runtime.ErrorEvent:
		// A delegated agent's failure fails its tool call, not the turn.
		if t.isRoot(e.SessionID) {
			t.err = e
		}
	}
	return nil
}

// Finish ends the turn: cancelled, failed with the last error, or complete.
func (t *Turn) Finish(cancelled bool) []ahptypes.StateAction {
	actions := append(t.closePart(), t.setActivity("")...)
	duration := t.now().Sub(t.startedAt).Milliseconds()
	switch {
	case cancelled:
		return append(actions, one(ahptypes.StateAction{Value: &ahptypes.ChatTurnCancelledAction{
			Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: t.turnID, Duration: duration,
		}})...)
	case t.err != nil:
		return append(actions, one(ahptypes.StateAction{Value: &ahptypes.ChatErrorAction{
			Type: ahptypes.ActionTypeChatError, TurnId: t.turnID, Duration: duration,
			Part: ahptypes.ErrorResponsePart{
				Kind:      ahptypes.ResponsePartKindError,
				Error:     ahptypes.ErrorInfo{ErrorType: cmp.Or(t.err.Code, "error"), Message: t.err.Error},
				Resumable: new(slices.Contains(resumableErrors, t.err.Code)),
			},
		}})...)
	default:
		return append(actions, one(ahptypes.StateAction{Value: &ahptypes.ChatTurnCompleteAction{
			Type: ahptypes.ActionTypeChatTurnComplete, TurnId: t.turnID, Duration: duration,
		}})...)
	}
}

// text appends streamed content to the open part of its kind and source,
// or opens a new part: a tool call or the other kind ends a part.
func (t *Turn) text(kind partKind, source, content string) []ahptypes.StateAction {
	if content == "" {
		return nil
	}
	if t.open != nil && t.open.kind == kind && t.open.source == source {
		if kind == partReasoning {
			return one(ahptypes.StateAction{Value: &ahptypes.ChatReasoningAction{
				Type: ahptypes.ActionTypeChatReasoning, TurnId: t.turnID, PartId: t.open.id, Content: content,
			}})
		}
		return one(ahptypes.StateAction{Value: &ahptypes.ChatDeltaAction{
			Type: ahptypes.ActionTypeChatDelta, TurnId: t.turnID, PartId: t.open.id, Content: content,
		}})
	}

	actions := t.closePart()
	t.parts++
	t.open = &openPart{id: t.partPrefix + "-" + strconv.Itoa(t.parts), kind: kind, source: source, started: t.now()}
	var part ahptypes.ResponsePart
	if kind == partReasoning {
		part.Value = &ahptypes.ReasoningResponsePart{
			Kind: ahptypes.ResponsePartKindReasoning, Id: t.open.id, Content: content,
			StartedAt: new(wire.Timestamp(t.open.started)),
		}
	} else {
		part.Value = &ahptypes.MarkdownResponsePart{Kind: ahptypes.ResponsePartKindMarkdown, Id: t.open.id, Content: content}
	}
	return append(actions, one(ahptypes.StateAction{Value: &ahptypes.ChatResponsePartAction{
		Type: ahptypes.ActionTypeChatResponsePart, TurnId: t.turnID, Part: part,
	}})...)
}

// closePart ends the open part, publishing a reasoning run's duration.
func (t *Turn) closePart() []ahptypes.StateAction {
	open := t.open
	t.open = nil
	if open == nil || open.kind != partReasoning {
		return nil
	}
	return one(ahptypes.StateAction{Value: &ahptypes.ChatReasoningAction{
		Type: ahptypes.ActionTypeChatReasoning, TurnId: t.turnID, PartId: open.id,
		Duration: new(t.now().Sub(open.started).Milliseconds()),
	}})
}

// startTool starts an invocation, unless one with the call's ID runs.
func (t *Turn) startTool(agent string, call tools.ToolCall, def tools.Tool) []ahptypes.StateAction {
	if t.call(agent, call.ID) != nil || call.ID == "" {
		return nil
	}
	t.numCalls++
	c := &toolCall{id: t.partPrefix + "-call-" + strconv.Itoa(t.numCalls), def: def, phase: toolStreaming}
	t.calls[callKey{agent, call.ID}] = c
	start := &ahptypes.ChatToolCallStartAction{
		Type: ahptypes.ActionTypeChatToolCallStart, TurnId: t.turnID, ToolCallId: c.id,
		ToolName: call.Function.Name, DisplayName: displayName(def),
	}
	if client, ok := clientToolOwner(def); ok {
		start.Contributor = &ahptypes.ToolCallContributor{Value: &ahptypes.ToolCallClientContributor{Kind: ahptypes.ToolCallContributorKindClient, ClientId: client}}
	}
	actions := t.closePart()
	return append(actions, one(ahptypes.StateAction{Value: start})...)
}

// ready moves a streaming call to running. A call that awaited confirmation
// was moved by the client's approval.
func (t *Turn) ready(agent string, call tools.ToolCall, def tools.Tool) []ahptypes.StateAction {
	c := t.call(agent, call.ID)
	if c == nil {
		return nil
	}
	phase := c.phase
	c.phase = max(phase, toolRunning)
	if phase != toolStreaming {
		return nil
	}
	confirmed := ahptypes.ToolCallConfirmationReasonNotNeeded
	return one(ahptypes.StateAction{Value: &ahptypes.ChatToolCallReadyAction{
		Type: ahptypes.ActionTypeChatToolCallReady, TurnId: t.turnID, ToolCallId: c.id,
		InvocationMessage: invocationMessage(def), ToolInput: toolInput(call), Confirmed: &confirmed,
	}})
}

func (t *Turn) completeTool(e *runtime.ToolCallResponseEvent) []ahptypes.StateAction {
	c := t.call(e.AgentName, e.ToolCallID)
	if c == nil {
		return nil
	}
	result := toolResult(e)
	if c.phase == toolStreaming && !result.Success {
		// Refused before it ran, by a rule or hook: show it denied. Moving it
		// to running would tell its client to run it.
		c.phase = toolDone
		return append(t.cancel(c, ahptypes.ToolCallCancellationReasonDenied, cmp.Or(e.Response, pastTense(e.ToolDefinition, true))), t.setActivity("")...)
	}
	var actions []ahptypes.StateAction
	if c.phase == toolStreaming {
		// Reducers ignore completions of calls that never became ready.
		actions = t.ready(e.AgentName, tools.ToolCall{ID: e.ToolCallID, Function: tools.FunctionCall{Name: e.ToolDefinition.Name}}, e.ToolDefinition)
	}
	c.phase = toolDone

	// A client's call is complete already, with its own result, unless the
	// host failed it: reducers leave completed calls as they are.
	actions = append(actions, one(ahptypes.StateAction{Value: &ahptypes.ChatToolCallCompleteAction{
		Type: ahptypes.ActionTypeChatToolCallComplete, TurnId: t.turnID, ToolCallId: c.id, Result: result,
	}})...)
	return append(actions, t.setActivity("")...)
}

// cancel ends a call that has not run, through pending confirmation: the
// only way out of streaming that reducers take without running it.
func (t *Turn) cancel(c *toolCall, reason ahptypes.ToolCallCancellationReason, message string) []ahptypes.StateAction {
	text := ahptypes.NewStringOrMarkdownPlain(message)
	return []ahptypes.StateAction{
		{Value: &ahptypes.ChatToolCallReadyAction{
			Type: ahptypes.ActionTypeChatToolCallReady, TurnId: t.turnID, ToolCallId: c.id,
			InvocationMessage: invocationMessage(c.def),
			Options:           confirmationOptions(c.def),
		}},
		{Value: &ahptypes.ChatToolCallConfirmedAction{
			Type: ahptypes.ActionTypeChatToolCallConfirmed, TurnId: t.turnID, ToolCallId: c.id,
			Reason: &reason, ReasonMessage: &text,
		}},
	}
}

// retract ends the streamed calls a retry or fallback discarded, so calls
// of the next attempt start afresh.
func (t *Turn) retract(agent string, ids []string) []ahptypes.StateAction {
	var actions []ahptypes.StateAction
	for _, id := range ids {
		if c := t.call(agent, id); c != nil && c.phase == toolStreaming {
			c.phase = toolDone
			actions = append(actions, t.cancel(c, ahptypes.ToolCallCancellationReasonSkipped, "Discarded by a retry")...)
		}
	}
	return actions
}

// setActivity changes what the chat shows it is doing.
func (t *Turn) setActivity(activity string) []ahptypes.StateAction {
	if activity == t.activity {
		return nil
	}
	t.activity = activity
	action := &ahptypes.ChatActivityChangedAction{Type: ahptypes.ActionTypeChatActivityChanged}
	if activity != "" {
		action.Activity = &activity
	}
	return one(ahptypes.StateAction{Value: action})
}

// toolOutput publishes what a running call printed so far.
func (t *Turn) toolOutput(e *runtime.ToolCallOutputEvent) []ahptypes.StateAction {
	c := t.call(e.AgentName, e.ToolCallID)
	if c == nil || c.phase != toolRunning || e.Output == "" {
		return nil
	}
	// Each change carries the whole output: keep its tail, so a chatty
	// tool does not grow every action and the replay log with it.
	c.output += e.Output
	if over := len(c.output) - maxToolOutput; over > 0 {
		c.output = strings.ToValidUTF8(c.output[over:], "")
	}
	return one(ahptypes.StateAction{Value: &ahptypes.ChatToolCallContentChangedAction{
		Type: ahptypes.ActionTypeChatToolCallContentChanged, TurnId: t.turnID, ToolCallId: c.id,
		Content: []ahptypes.ToolResultContent{textContent(c.output)},
	}})
}

// maxToolOutput bounds the streamed output of a running call shown at once.
const maxToolOutput = 64 << 10

// toolResult is the result of a completed call: its text, attachments and
// structured content.
func toolResult(e *runtime.ToolCallResponseEvent) ahptypes.ToolCallResult {
	r := e.Result
	if r == nil {
		r = &tools.ToolCallResult{Output: e.Response}
	}
	result := ahptypes.ToolCallResult{
		Success:          !r.IsError,
		PastTenseMessage: ahptypes.NewStringOrMarkdownPlain(pastTense(e.ToolDefinition, r.IsError)),
	}
	if r.Output != "" {
		result.Content = append(result.Content, textContent(r.Output))
	}
	for _, m := range slices.Concat(r.Images, r.Audios) {
		result.Content = append(result.Content, embedded(m.MimeType, m.Data))
	}
	for _, d := range r.Documents {
		switch {
		case d.Data != "":
			result.Content = append(result.Content, embedded(d.MimeType, d.Data))
		case d.Text != "":
			result.Content = append(result.Content, embedded(d.MimeType, base64.StdEncoding.EncodeToString([]byte(d.Text))))
		case d.URI != "":
			result.Content = append(result.Content, ahptypes.ToolResultContent{Value: &ahptypes.ToolResultResourceContent{
				Type: ahptypes.ToolResultContentTypeResource, Uri: d.URI, ContentType: &d.MimeType,
			}})
		}
	}
	if r.StructuredContent != nil {
		if raw, err := json.Marshal(r.StructuredContent); err == nil {
			_ = json.Unmarshal(raw, &result.StructuredContent)
		}
	}
	return result
}

func textContent(text string) ahptypes.ToolResultContent {
	return ahptypes.ToolResultContent{Value: &ahptypes.ToolResultTextContent{Type: ahptypes.ToolResultContentTypeText, Text: text}}
}

func embedded(contentType, data string) ahptypes.ToolResultContent {
	return ahptypes.ToolResultContent{Value: &ahptypes.ToolResultEmbeddedResourceContent{
		Type: ahptypes.ToolResultContentTypeEmbeddedResource, ContentType: contentType, Data: data,
	}}
}

// usage adds a model response's tokens to the turn's: the protocol's usage
// is the whole turn's. Snapshots report no new response.
func (t *Turn) usage(e *runtime.TokenUsageEvent) []ahptypes.StateAction {
	if e.Usage == nil || e.Usage.LastMessage == nil || e.Usage.SnapshotOnly {
		return nil
	}
	last := e.Usage.LastMessage
	t.used.InputTokens = new(deref(t.used.InputTokens) + last.InputTokens)
	t.used.OutputTokens = new(deref(t.used.OutputTokens) + last.OutputTokens)
	t.used.CacheReadTokens = new(deref(t.used.CacheReadTokens) + last.CachedInputTokens)
	if last.Model != "" {
		t.used.Model = new(last.Model)
	}
	return one(ahptypes.StateAction{Value: &ahptypes.ChatUsageAction{Type: ahptypes.ActionTypeChatUsage, TurnId: t.turnID, Usage: t.used}})
}

func deref(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}

func one(action ahptypes.StateAction) []ahptypes.StateAction {
	return []ahptypes.StateAction{action}
}

func displayName(def tools.Tool) string {
	return cmp.Or(def.DisplayName(), def.Name)
}

func invocationMessage(def tools.Tool) ahptypes.StringOrMarkdown {
	return ahptypes.NewStringOrMarkdownPlain(displayName(def))
}

func pastTense(def tools.Tool, failed bool) string {
	if failed {
		return displayName(def) + " failed"
	}
	return displayName(def)
}

func toolInput(call tools.ToolCall) *ahptypes.ToolInput {
	if call.Function.Arguments == "" {
		return nil
	}
	return &ahptypes.ToolInput{Inline: new(call.Function.Arguments)}
}

func confirmationOptions(def tools.Tool) []ahptypes.ConfirmationOption {
	return []ahptypes.ConfirmationOption{
		{Id: OptionApprove, Label: "Allow", Kind: ahptypes.ConfirmationOptionKindApprove},
		{Id: OptionApproveAlways, Label: "Always allow " + displayName(def), Kind: ahptypes.ConfirmationOptionKindApprove},
		{Id: OptionDeny, Label: "Deny", Kind: ahptypes.ConfirmationOptionKindDeny},
	}
}

// Resume is the runtime's answer to a user's tool call confirmation.
func Resume(a *ahptypes.ChatToolCallConfirmedAction, toolName string) runtime.ResumeRequest {
	switch {
	case !a.Approved:
		var reason string
		if a.ReasonMessage != nil {
			reason = a.ReasonMessage.AsText()
		}
		return runtime.ResumeReject(reason)
	case a.SelectedOptionId != nil && *a.SelectedOptionId == OptionApproveAlways:
		return runtime.ResumeApproveTool(toolName)
	default:
		return runtime.ResumeApprove()
	}
}
