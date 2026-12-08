// Package translate converts between the docker-agent runtime and AHP chat
// content: a turn's runtime events into chat actions, agents' questions
// into input requests, and users' answers back.
package translate

import (
	"cmp"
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
	tools      map[string]toolPhase
	// output streamed by running calls, by call ID.
	output map[string]*strings.Builder
	// clientCalls are run by clients, which complete them.
	clientCalls map[string]bool
	// activity is what the chat shows it is doing, empty when nothing.
	activity string
	err      *runtime.ErrorEvent
}

// NewTurn translates a run of turnID. A resuming run continues a failed
// turn, whose parts exist.
func NewTurn(turnID string, startedAt time.Time, now func() time.Time, resuming bool) *Turn {
	return &Turn{
		turnID: turnID, startedAt: startedAt, now: now, resuming: resuming,
		partPrefix: uuid.NewV4().String()[:8],
		tools:      make(map[string]toolPhase), output: make(map[string]*strings.Builder),
		clientCalls: make(map[string]bool),
	}
}

// resumableErrors are failures a later run of the same history can get past.
var resumableErrors = []string{"", runtime.ErrorCodeModelError, runtime.ErrorCodeRateLimited, runtime.ErrorCodeContextExceeded, runtime.ErrorCodeToolFailed}

// Translate returns the chat actions of one event.
func (t *Turn) Translate(event runtime.Event) []ahptypes.StateAction {
	switch e := event.(type) {
	case *runtime.AgentChoiceEvent:
		return t.text(partMarkdown, e.SessionID+"/"+e.AgentName, e.Content)
	case *runtime.AgentChoiceReasoningEvent:
		return t.text(partReasoning, e.SessionID+"/"+e.AgentName, e.Content)
	case *runtime.PartialToolCallEvent:
		var def tools.Tool
		if e.ToolDefinition != nil {
			def = *e.ToolDefinition
		}
		actions := t.startTool(e.ToolCall, def)
		if args := e.ToolCall.Function.Arguments; args != "" && t.tools[e.ToolCall.ID] == toolStreaming {
			actions = append(actions, one(ahptypes.StateAction{Value: &ahptypes.ChatToolCallDeltaAction{
				Type: ahptypes.ActionTypeChatToolCallDelta, TurnId: t.turnID, ToolCallId: e.ToolCall.ID, Content: new(args),
			}})...)
		}
		return actions
	case *runtime.ToolCallOutputEvent:
		return t.toolOutput(e)
	case *runtime.ToolCallConfirmationEvent:
		actions := t.startTool(e.ToolCall, e.ToolDefinition)
		t.tools[e.ToolCall.ID] = toolAwaitingConfirmation
		actions = append(actions, t.setActivity("Waiting for approval of "+displayName(e.ToolDefinition))...)
		return append(actions, one(ahptypes.StateAction{Value: &ahptypes.ChatToolCallReadyAction{
			Type: ahptypes.ActionTypeChatToolCallReady, TurnId: t.turnID, ToolCallId: e.ToolCall.ID,
			InvocationMessage: invocationMessage(e.ToolDefinition),
			ToolInput:         toolInput(e.ToolCall),
			ConfirmationTitle: new(ahptypes.NewStringOrMarkdownPlain("Run " + displayName(e.ToolDefinition) + "?")),
			Options:           confirmationOptions(e.ToolDefinition),
		}})...)
	case *runtime.ToolCallEvent:
		actions := t.startTool(e.ToolCall, e.ToolDefinition)
		actions = append(actions, t.ready(e.ToolCall, e.ToolDefinition)...)
		return append(actions, t.setActivity("Running "+displayName(e.ToolDefinition))...)
	case *runtime.ToolCallResponseEvent:
		return t.completeTool(e)
	case *runtime.TokenUsageEvent:
		return t.usage(e)
	case *runtime.ErrorEvent:
		t.err = e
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

func (t *Turn) startTool(call tools.ToolCall, def tools.Tool) []ahptypes.StateAction {
	if _, known := t.tools[call.ID]; known || call.ID == "" {
		return nil
	}
	t.tools[call.ID] = toolStreaming
	start := &ahptypes.ChatToolCallStartAction{
		Type: ahptypes.ActionTypeChatToolCallStart, TurnId: t.turnID, ToolCallId: call.ID,
		ToolName: call.Function.Name, DisplayName: displayName(def),
	}
	if client, ok := clientToolOwner(def); ok {
		// The client runs it, and completes it.
		t.clientCalls[call.ID] = true
		start.Contributor = &ahptypes.ToolCallContributor{Value: &ahptypes.ToolCallClientContributor{Kind: ahptypes.ToolCallContributorKindClient, ClientId: client}}
	}
	actions := t.closePart()
	return append(actions, one(ahptypes.StateAction{Value: start})...)
}

// ready moves a streaming call to running. A call that awaited confirmation
// was moved by the client's approval.
func (t *Turn) ready(call tools.ToolCall, def tools.Tool) []ahptypes.StateAction {
	phase := t.tools[call.ID]
	t.tools[call.ID] = max(phase, toolRunning)
	if phase != toolStreaming {
		return nil
	}
	confirmed := ahptypes.ToolCallConfirmationReasonNotNeeded
	return one(ahptypes.StateAction{Value: &ahptypes.ChatToolCallReadyAction{
		Type: ahptypes.ActionTypeChatToolCallReady, TurnId: t.turnID, ToolCallId: call.ID,
		InvocationMessage: invocationMessage(def), ToolInput: toolInput(call), Confirmed: &confirmed,
	}})
}

func (t *Turn) completeTool(e *runtime.ToolCallResponseEvent) []ahptypes.StateAction {
	phase, known := t.tools[e.ToolCallID]
	if !known || phase == toolDone {
		return nil
	}
	if t.clientCalls[e.ToolCallID] && phase == toolRunning {
		t.tools[e.ToolCallID] = toolDone
		return t.setActivity("")
	}
	var actions []ahptypes.StateAction
	if phase == toolStreaming {
		// Reducers ignore completions of calls that never became ready.
		actions = t.ready(tools.ToolCall{ID: e.ToolCallID, Function: tools.FunctionCall{Name: e.ToolDefinition.Name}}, e.ToolDefinition)
	}
	t.tools[e.ToolCallID] = toolDone

	output, failed := e.Response, false
	if e.Result != nil {
		output, failed = e.Result.Output, e.Result.IsError
	}
	result := ahptypes.ToolCallResult{
		Success:          !failed,
		PastTenseMessage: ahptypes.NewStringOrMarkdownPlain(pastTense(e.ToolDefinition, failed)),
	}
	if output != "" {
		result.Content = []ahptypes.ToolResultContent{{Value: &ahptypes.ToolResultTextContent{
			Type: ahptypes.ToolResultContentTypeText, Text: output,
		}}}
	}
	actions = append(actions, one(ahptypes.StateAction{Value: &ahptypes.ChatToolCallCompleteAction{
		Type: ahptypes.ActionTypeChatToolCallComplete, TurnId: t.turnID, ToolCallId: e.ToolCallID, Result: result,
	}})...)
	return append(actions, t.setActivity("")...)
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
	if t.tools[e.ToolCallID] != toolRunning || e.Output == "" {
		return nil
	}
	out := t.output[e.ToolCallID]
	if out == nil {
		out = &strings.Builder{}
		t.output[e.ToolCallID] = out
	}
	out.WriteString(e.Output)
	return one(ahptypes.StateAction{Value: &ahptypes.ChatToolCallContentChangedAction{
		Type: ahptypes.ActionTypeChatToolCallContentChanged, TurnId: t.turnID, ToolCallId: e.ToolCallID,
		Content: []ahptypes.ToolResultContent{{Value: &ahptypes.ToolResultTextContent{Type: ahptypes.ToolResultContentTypeText, Text: out.String()}}},
	}})
}

func (t *Turn) usage(e *runtime.TokenUsageEvent) []ahptypes.StateAction {
	if e.Usage == nil || e.Usage.LastMessage == nil {
		return nil
	}
	last := e.Usage.LastMessage
	usage := ahptypes.UsageInfo{
		InputTokens:     new(last.InputTokens),
		OutputTokens:    new(last.OutputTokens),
		CacheReadTokens: new(last.CachedInputTokens),
	}
	if last.Model != "" {
		usage.Model = new(last.Model)
	}
	return one(ahptypes.StateAction{Value: &ahptypes.ChatUsageAction{Type: ahptypes.ActionTypeChatUsage, TurnId: t.turnID, Usage: usage}})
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
