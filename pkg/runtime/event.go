package runtime

import (
	"cmp"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/runtime/inspection"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

type Event interface {
	GetAgentName() string
}

// SessionScoped is implemented by events that belong to a specific session.
// Consumers use it to tell a session's own events from sub-session events
// forwarded into its stream.
type SessionScoped interface {
	GetSessionID() string
}

// AgentContext carries optional agent attribution and timestamp for an event.
type AgentContext struct {
	OperationID uint64    `json:"-"`
	AgentName   string    `json:"agent_name,omitempty"`
	Timestamp   time.Time `json:"timestamp"`
}

// GetAgentName returns the agent name for events embedding AgentContext.
func (a AgentContext) GetAgentName() string { return a.AgentName }

// Operation identifies the local foreground run; it is not sent over the wire.
func (a AgentContext) Operation() uint64 { return a.OperationID }

// newAgentContext creates a new AgentContext with the current timestamp.
func newAgentContext(agentName string) AgentContext {
	return AgentContext{AgentName: agentName, Timestamp: time.Now()}
}

// UserMessageEvent is sent when a user message is received
type UserMessageEvent struct {
	AgentContext

	MessageID       string             `json:"message_id,omitempty"`
	QueuedMessageID string             `json:"-"`
	Type            string             `json:"type"`
	Message         string             `json:"message"`
	MultiContent    []chat.MessagePart `json:"multi_content,omitempty"`
	SessionID       string             `json:"session_id"`
	SessionPosition int                `json:"session_position"` // Index in session.Messages, -1 if unknown
}

func UserMessage(message, sessionID string, multiContent []chat.MessagePart, sessionPos ...int) Event {
	pos := -1
	if len(sessionPos) > 0 {
		pos = sessionPos[0]
	}
	return &UserMessageEvent{
		Type:            "user_message",
		Message:         message,
		MultiContent:    multiContent,
		SessionID:       sessionID,
		SessionPosition: pos,
		AgentContext:    newAgentContext(""),
	}
}

func userMessageEvent(msg chat.Message, sessionID string, position int) Event {
	event := UserMessage(msg.Content, sessionID, msg.MultiContent, position).(*UserMessageEvent)
	event.MessageID = msg.MessageID
	return event
}

func (e *UserMessageEvent) GetSessionID() string { return e.SessionID }

// sessionMessage returns the message the event announces, as the session
// store keeps it.
func (e *UserMessageEvent) sessionMessage() *session.Message {
	msg := session.UserMessage(e.Message, e.MultiContent...)
	msg.Message.MessageID = e.MessageID
	return msg
}

// PartialToolCallEvent is sent when a tool call is first received (partial/complete)
type PartialToolCallEvent struct {
	AgentContext

	Type           string         `json:"type"`
	ToolCall       tools.ToolCall `json:"tool_call"`
	ToolDefinition *tools.Tool    `json:"tool_definition,omitempty"`
}

func PartialToolCall(toolCall tools.ToolCall, toolDefinition tools.Tool, agentName string) Event {
	var toolDef *tools.Tool
	if toolDefinition.Name != "" {
		def := toolDefinition
		toolDef = &def
	}
	return &PartialToolCallEvent{
		Type:           "partial_tool_call",
		ToolCall:       toolCall,
		ToolDefinition: toolDef,
		AgentContext:   newAgentContext(agentName),
	}
}

// ToolCallsRetractedEvent is sent when tool calls announced by
// PartialToolCallEvent will never run: a refusal, a truncation, a server
// fallback or a failed stream superseded them.
type ToolCallsRetractedEvent struct {
	AgentContext

	Type        string   `json:"type"`
	ToolCallIDs []string `json:"tool_call_ids"`
}

func ToolCallsRetracted(toolCallIDs []string, agentName string) Event {
	return &ToolCallsRetractedEvent{
		Type:         "tool_calls_retracted",
		ToolCallIDs:  toolCallIDs,
		AgentContext: newAgentContext(agentName),
	}
}

// ToolCallEvent is sent when a tool call is received
type ToolCallEvent struct {
	AgentContext

	Type           string         `json:"type"`
	ToolCall       tools.ToolCall `json:"tool_call"`
	ToolDefinition tools.Tool     `json:"tool_definition"`
}

func ToolCall(toolCall tools.ToolCall, toolDefinition tools.Tool, agentName string) Event {
	return &ToolCallEvent{
		Type:           "tool_call",
		ToolCall:       toolCall,
		ToolDefinition: toolDefinition,
		AgentContext:   newAgentContext(agentName),
	}
}

type ToolCallConfirmationEvent struct {
	AgentContext

	Type           string         `json:"type"`
	ToolCall       tools.ToolCall `json:"tool_call"`
	ToolDefinition tools.Tool     `json:"tool_definition"`
	// Metadata carries arbitrary key/value annotations attached to the
	// confirmation prompt. Toolsets contribute static metadata via
	// [tools.Tool.Metadata]; a permission_request hook can enrich it per
	// call. nil when neither source supplied any.
	Metadata map[string]string `json:"metadata,omitempty"`
}

func ToolCallConfirmation(toolCall tools.ToolCall, toolDefinition tools.Tool, agentName string, metadata map[string]string) Event {
	return &ToolCallConfirmationEvent{
		Type:           "tool_call_confirmation",
		ToolCall:       toolCall,
		ToolDefinition: toolDefinition,
		Metadata:       metadata,
		AgentContext:   newAgentContext(agentName),
	}
}

type ToolCallOutputEvent struct {
	AgentContext

	Type           string     `json:"type"`
	ToolCallID     string     `json:"tool_call_id"`
	ToolDefinition tools.Tool `json:"tool_definition"`
	Output         string     `json:"output"`
}

func ToolCallOutput(toolCallID string, toolDefinition tools.Tool, output, agentName string) Event {
	return &ToolCallOutputEvent{
		Type:           "tool_call_output",
		Output:         output,
		ToolCallID:     toolCallID,
		ToolDefinition: toolDefinition,
		AgentContext:   newAgentContext(agentName),
	}
}

type ToolCallResponseEvent struct {
	AgentContext

	Type           string                `json:"type"`
	ToolCallID     string                `json:"tool_call_id"`
	ToolDefinition tools.Tool            `json:"tool_definition"`
	Response       string                `json:"response"`
	Result         *tools.ToolCallResult `json:"result,omitempty"`
}

func ToolCallResponse(toolCallID string, toolDefinition tools.Tool, result *tools.ToolCallResult, response, agentName string) Event {
	return &ToolCallResponseEvent{
		Type:           "tool_call_response",
		Response:       response,
		Result:         result,
		ToolCallID:     toolCallID,
		ToolDefinition: toolDefinition,
		AgentContext:   newAgentContext(agentName),
	}
}

// BackgroundAgentStatusEvent tracks a detached agent without changing the foreground stream.
type BackgroundAgentStatusEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Running   bool   `json:"running"`
}

func BackgroundAgentStatus(sessionID, agentName string, running bool) Event {
	return &BackgroundAgentStatusEvent{
		Type:         "background_agent_status",
		SessionID:    sessionID,
		Running:      running,
		AgentContext: newAgentContext(agentName),
	}
}

func (e *BackgroundAgentStatusEvent) GetSessionID() string { return e.SessionID }

type StreamStartedEvent struct {
	AgentContext

	StreamID string `json:"stream_id,omitempty"`

	Type      string `json:"type"`
	SessionID string `json:"session_id,omitempty"`
}

func StreamStarted(sessionID, agentName string) Event {
	return &StreamStartedEvent{
		Type:         "stream_started",
		SessionID:    sessionID,
		AgentContext: newAgentContext(agentName),
	}
}

func (e *StreamStartedEvent) GetSessionID() string { return e.SessionID }

type AgentChoiceEvent struct {
	AgentContext

	StreamID string `json:"stream_id,omitempty"`

	Type      string `json:"type"`
	Content   string `json:"content"`
	SessionID string `json:"session_id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
}

func (e *AgentChoiceEvent) GetSessionID() string { return e.SessionID }

func AgentChoice(agentName, sessionID, content string, messageID ...string) Event {
	var id string
	if len(messageID) > 0 {
		id = messageID[0]
	}
	return &AgentChoiceEvent{
		MessageID:    id,
		Type:         "agent_choice",
		Content:      content,
		SessionID:    sessionID,
		AgentContext: newAgentContext(agentName),
	}
}

type AgentChoiceReasoningEvent struct {
	AgentContext

	StreamID string `json:"stream_id,omitempty"`

	Type      string `json:"type"`
	Content   string `json:"content"`
	SessionID string `json:"session_id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
}

func (e *AgentChoiceReasoningEvent) GetSessionID() string { return e.SessionID }

func AgentChoiceReasoning(agentName, sessionID, content string, messageID ...string) Event {
	var id string
	if len(messageID) > 0 {
		id = messageID[0]
	}
	return &AgentChoiceReasoningEvent{
		MessageID:    id,
		Type:         "agent_choice_reasoning",
		Content:      content,
		SessionID:    sessionID,
		AgentContext: newAgentContext(agentName),
	}
}

// AgentChoiceReasoningResetEvent discards reasoning already streamed for one message.
// Text and tool calls are unaffected; later reasoning starts from an empty buffer.
type AgentChoiceReasoningResetEvent struct {
	AgentContext

	StreamID string `json:"stream_id,omitempty"`

	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	MessageID string `json:"message_id"`
}

func (e *AgentChoiceReasoningResetEvent) GetSessionID() string { return e.SessionID }

func AgentChoiceReasoningReset(agentName, sessionID, messageID string) Event {
	return &AgentChoiceReasoningResetEvent{
		AgentContext: newAgentContext(agentName),
		Type:         "agent_choice_reasoning_reset",
		SessionID:    sessionID,
		MessageID:    messageID,
	}
}

// ErrorCode constants classify errors so external consumers (boards,
// dashboards) can react programmatically without parsing free-form messages.
//
// The three overflow codes ([ErrorCodeContextExceeded],
// [ErrorCodeRequestTooLarge], [ErrorCodeMediaTooLarge]) mirror
// [modelerrors.OverflowKind] and let clients render distinct, actionable
// messages for each shape (token-count overflow, wire-level body cap,
// media-size rejection) instead of one generic "context window exceeded".
const (
	ErrorCodeModelError             = "model_error"
	ErrorCodeRateLimited            = "rate_limited"
	ErrorCodeContextExceeded        = "context_exceeded"  // OverflowKindTokens
	ErrorCodeRequestTooLarge        = "request_too_large" // OverflowKindWire
	ErrorCodeMediaTooLarge          = "media_too_large"   // OverflowKindMedia
	ErrorCodeToolFailed             = "tool_failed"
	ErrorCodeHookBlocked            = "hook_blocked"
	ErrorCodeLoopDetected           = "loop_detected"
	ErrorCodeStructuredOutputFailed = "structured_output_failed"
	ErrorCodeRoutingFailed          = "routing_failed"
)

type ErrorEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id,omitempty"`
	Error     string `json:"error"`
	Code      string `json:"code,omitempty"`
}

// GetSessionID makes ErrorEvent satisfy [SessionScoped] so the existing
// isRootEvent check in the platform runner correctly distinguishes root-session
// errors from child-session errors forwarded by runForwarding.
func (e *ErrorEvent) GetSessionID() string { return e.SessionID }

func Error(msg string) Event {
	return ErrorWithCodeForSession("", "", msg)
}

func ErrorWithCode(code, msg string) Event {
	return ErrorWithCodeForSession("", code, msg)
}

// ErrorForSession creates an error event tagged with the session ID that
// produced it. Use this inside the runtime run loop where sess.ID is
// available so that isRootEvent can distinguish root-session errors from
// child-session errors forwarded by runForwarding.
func ErrorForSession(sessionID, msg string) Event {
	return ErrorWithCodeForSession(sessionID, "", msg)
}

// ErrorWithCodeForSession creates an error event with a code and session ID.
// See ErrorForSession for the session-tagging rationale.
func ErrorWithCodeForSession(sessionID, code, msg string) Event {
	return &ErrorEvent{
		Type:      "error",
		SessionID: sessionID,
		Error:     msg,
		Code:      code,
	}
}

type ShellOutputEvent struct {
	AgentContext

	Type      string `json:"type"`
	CommandID string `json:"command_id,omitempty"`
	Command   string `json:"command,omitempty"`
	Output    string `json:"output,omitempty"`
	Error     string `json:"error,omitempty"`
	Done      bool   `json:"done,omitempty"`
}

func ShellOutput(output string) Event {
	return &ShellOutputEvent{
		Type:         "shell",
		Output:       output,
		Done:         true,
		AgentContext: newAgentContext(""),
	}
}

func ShellCommandStarted(id, command string) Event {
	return &ShellOutputEvent{
		Type:         "shell",
		CommandID:    id,
		Command:      command,
		AgentContext: newAgentContext(""),
	}
}

func ShellCommandOutput(id, output string) Event {
	return &ShellOutputEvent{
		Type:         "shell",
		CommandID:    id,
		Output:       output,
		AgentContext: newAgentContext(""),
	}
}

func ShellCommandFinished(id, command, output string, err error) Event {
	event := &ShellOutputEvent{
		Type:         "shell",
		CommandID:    id,
		Command:      command,
		Output:       output,
		Done:         true,
		AgentContext: newAgentContext(""),
	}
	if err != nil {
		event.Error = err.Error()
	}
	return event
}

type budgetWarningFeed uint8

const (
	budgetWarningAny budgetWarningFeed = iota
	budgetWarningPOST
	budgetWarningDirect
	budgetWarningDetached
	budgetWarningDetachedLocal
	budgetWarningRecallLocal
)

type WarningEvent struct {
	AgentContext

	Type      string `json:"type"`
	Message   string `json:"message"`
	SessionID string `json:"session_id,omitempty"`

	// BudgetWarningID identifies a budget warning mirrored onto independent managed and local/GET feeds.
	BudgetWarningID string `json:"budget_warning_id,omitempty"`

	feed               budgetWarningFeed          // Exclusive feed for a mirrored warning.
	budgetOwnerID      string                     // Logical root; SessionID can describe a foreground child.
	budgetWarning      bool                       // Internal marker for forwarding budget warnings through child streams.
	budgetClaim        *budgetWarningClaim        // shared by independent copies until all are accepted
	appDelivery        bool                       // App-owned foreground warning, selected while holding budgetSet.warningMu.
	localReservation   *localBudgetWarningReceipt // owning pending warning only, protected by budgetSet.warningMu
	localBudgetReceipt *localBudgetWarningReceipt
	appBudgetReceipt   *appBudgetWarningReceipt
	appRoles           *atomic.Uint32 // required roles (low byte), acknowledged roles (next byte)
}

func (e *WarningEvent) markBudgetClaimDelivered() {
	if e.budgetClaim != nil {
		e.budgetClaim.pending.Add(-1)
	}
}

// AppBudgetWarningRoles records the required delivery roles on the logical
// warning, retaining acknowledged roles across a released local receipt.
func (e *WarningEvent) AppBudgetWarningRoles(required uint32) (uint32, uint32) {
	if e.appRoles == nil {
		return required, 0
	}
	state := e.appRoles.Or(required) | required
	return state & 0xff, state >> 8
}

func (e *WarningEvent) AckAppBudgetWarningRole(role uint32) {
	if e.appRoles != nil {
		e.appRoles.Or(role << 8)
	}
}

// ReserveLocalBudgetWarning keeps the runtime's detached local copy pending
// until the App acknowledges delivery. A queue admission is not a delivery.
func (e *WarningEvent) ReserveLocalBudgetWarning() bool {
	return e.localBudgetReceipt == nil || e.localBudgetReceipt.reserve()
}

// FinishLocalBudgetWarning settles a reservation. A retired view releases it
// so the owning session can receive the notification on its next run or view.
func (e *WarningEvent) FinishLocalBudgetWarning(delivered bool) {
	if e.localBudgetReceipt != nil {
		e.localBudgetReceipt.finish(delivered)
	}
}

type appBudgetWarningReceipt struct {
	accept func() bool
	reject func()
}

// WithAppBudgetWarningReceipt carries a leaf acknowledgement through an
// asynchronous view's existing routing envelope. The runtime event is copied.
func (e *WarningEvent) WithAppBudgetWarningReceipt(accept func() bool, reject func()) *WarningEvent {
	clone := *e
	clone.appBudgetReceipt = &appBudgetWarningReceipt{accept: accept, reject: reject}
	return &clone
}

// AcknowledgeAppBudgetWarning returns false for a retired delivery. Ordinary
// warnings and warnings delivered directly through a runtime are unchanged.
func (e *WarningEvent) AcknowledgeAppBudgetWarning() bool {
	return e.appBudgetReceipt == nil || e.appBudgetReceipt.accept()
}

// WithoutAppBudgetWarningReceipts detaches ephemeral delivery callbacks
// before a warning is retained in an event log.
func (e *WarningEvent) WithoutAppBudgetWarningReceipts() *WarningEvent {
	if e.localBudgetReceipt == nil && e.appBudgetReceipt == nil && e.appRoles == nil && e.budgetClaim == nil {
		return e
	}
	clone := *e
	clone.localBudgetReceipt = nil
	clone.appBudgetReceipt = nil
	clone.appRoles = nil
	clone.budgetClaim = nil
	return &clone
}

// RejectAppBudgetWarning releases a delivery a consumer cannot accept.
func (e *WarningEvent) RejectAppBudgetWarning() {
	if e.appBudgetReceipt != nil {
		e.appBudgetReceipt.reject()
	}
}

// IsBudgetWarningLocalCopy reports the independent local/GET half of a
// mirrored notification. The managed copy has its own delivery.
func (e *WarningEvent) IsBudgetWarningLocalCopy() bool {
	return e.feed == budgetWarningDetachedLocal || e.feed == budgetWarningRecallLocal
}

// IsBudgetWarningDirectCopy reports a managed warning originating from an
// in-process run. It can be delivered natively or offered to a later POST.
func (e *WarningEvent) IsBudgetWarningDirectCopy() bool {
	return e.feed == budgetWarningDirect
}

// The App can receive detached and App-owned foreground warnings through
// its receipt callback. Read the App route marker under budgetSet.warningMu.
func (e *WarningEvent) localCallbackEligible() bool {
	return e.appDelivery || e.feed == budgetWarningDetached || e.feed == budgetWarningDetachedLocal
}

// BudgetWarningOwner identifies the logical root that owns the warning.
// A foreground child can have a different event SessionID from its root.
func (e *WarningEvent) BudgetWarningOwner() string {
	if e.budgetOwnerID != "" {
		return e.budgetOwnerID
	}
	return e.SessionID
}

// IsBudgetWarning reports whether the runtime produced this warning for a
// budget threshold, rather than an unrelated warning.
func (e *WarningEvent) IsBudgetWarning() bool {
	return e.budgetWarning
}

func Warning(message, agentName string) Event {
	return WarningForSession("", message, agentName)
}

// WarningForSession is a [Warning] tagged with the session it concerns, so a
// sub-session's warning is not presented as the root session's own notice.
func WarningForSession(sessionID, message, agentName string) Event {
	return &WarningEvent{
		Type:         "warning",
		Message:      message,
		SessionID:    sessionID,
		AgentContext: newAgentContext(agentName),
	}
}

// GetSessionID makes WarningEvent satisfy [SessionScoped]. Untagged warnings
// report "" and are treated as root-scoped.
func (e *WarningEvent) GetSessionID() string { return e.SessionID }

// ModelFallbackEvent is emitted when the runtime switches to a fallback model
// after the previous model in the chain fails. This can happen due to:
// - Retryable errors (5xx, timeouts) after exhausting retries
// - Non-retryable errors (429, 4xx) which skip retries and move immediately to fallback
type ModelFallbackEvent struct {
	AgentContext

	Type          string `json:"type"`
	FailedModel   string `json:"failed_model"`
	FallbackModel string `json:"fallback_model"`
	Reason        string `json:"reason"`
	Attempt       int    `json:"attempt"`      // Current attempt number (1-indexed)
	MaxAttempts   int    `json:"max_attempts"` // Total attempts allowed for this model
}

// ModelFallback creates a new ModelFallbackEvent.
func ModelFallback(agentName, failedModel, fallbackModel, reason string, attempt, maxAttempts int) Event {
	return &ModelFallbackEvent{
		Type:          "model_fallback",
		FailedModel:   failedModel,
		FallbackModel: fallbackModel,
		Reason:        reason,
		Attempt:       attempt,
		MaxAttempts:   maxAttempts,
		AgentContext:  AgentContext{AgentName: agentName},
	}
}

type TokenUsageEvent struct {
	AgentContext

	Type                  string `json:"type"`
	SessionID             string `json:"session_id"`
	Usage                 *Usage `json:"usage"`
	AssistantMessageEmpty bool   `json:"assistant_message_empty,omitempty"`
}

type Usage struct {
	InputTokens   int64         `json:"input_tokens"`
	OutputTokens  int64         `json:"output_tokens"`
	ContextLength int64         `json:"context_length"`
	ContextLimit  int64         `json:"context_limit"`
	Cost          float64       `json:"cost"`
	LastMessage   *MessageUsage `json:"last_message,omitempty"`
	// Unpriced marks a reported cost that omits unpriced turns or compaction.
	Unpriced bool `json:"unpriced,omitempty"`
	// SnapshotOnly refreshes totals without reporting another chat response.
	SnapshotOnly bool `json:"snapshot_only,omitempty"`
	// CompactionThreshold is the fraction of the context window at which
	// auto-compaction triggers for the agent that produced this snapshot,
	// so UIs can color context gauges against it. 0 means unknown;
	// consumers should fall back to [compaction.DefaultThreshold].
	CompactionThreshold float64 `json:"compaction_threshold,omitempty"`
}

// MessageUsage contains per-message usage data to include in TokenUsageEvent.
// It embeds chat.Usage and adds Cost, Model, and FinishReason fields.
type MessageUsage struct {
	chat.Usage

	Cost                 float64
	Model                string
	FinishReason         chat.FinishReason `json:"finish_reason,omitempty"`
	FinishReasonInferred bool              `json:"finish_reason_inferred,omitempty"`
	// Attempts lists each model that ran when a server fallback spread the
	// response across models, Model being its provider-qualified ID. The
	// embedded Usage then describes only the last one.
	Attempts []chat.UsageAttempt `json:"attempts,omitempty"`
}

// NewTokenUsageEvent creates a TokenUsageEvent with the given usage data.
func NewTokenUsageEvent(sessionID, agentName string, usage *Usage) Event {
	return &TokenUsageEvent{
		Type:         "token_usage",
		SessionID:    sessionID,
		Usage:        usage,
		AgentContext: newAgentContext(agentName),
	}
}

// GetSessionID makes TokenUsageEvent satisfy [SessionScoped] so consumers
// can tell sub-session token-usage events apart.
func (e *TokenUsageEvent) GetSessionID() string { return e.SessionID }

// SessionUsage builds a Usage from the session's current token counts, the
// model's context limit, and the session's cost. The reported cost is the
// session's own cost plus the cost of sub-sessions embedded at load time
// (restored or branched history), which never emit events of their own.
// Sub-sessions attached during a live run are excluded: they report their
// own cost through separate per-session events, and folding them in here
// would double count in UIs that aggregate per-session entries. The
// optional compactionThreshold is the agent's configured auto-compaction
// trigger fraction (0 or omitted when unknown), passed along verbatim for
// UI gauges.
func SessionUsage(sess *session.Session, contextLimit int64, compactionThreshold ...float64) *Usage {
	// Usage() snapshots both counters under sess.mu so a concurrent
	// SetUsage/ApplyCompaction cannot tear the pair.
	input, output := sess.Usage()
	u := &Usage{
		InputTokens:   input,
		OutputTokens:  output,
		ContextLength: input + output,
		ContextLimit:  contextLimit,
		Cost:          min(math.MaxFloat64, sess.OwnCost()+sess.EmbeddedSubSessionCost()),
		Unpriced:      sess.HasUnpricedUsage(),
	}
	if len(compactionThreshold) > 0 {
		u.CompactionThreshold = compactionThreshold[0]
	}
	return u
}

type SessionTitleEvent struct {
	AgentContext

	Type      string              `json:"type"`
	SessionID string              `json:"session_id"`
	Title     string              `json:"title"`
	Version   int64               `json:"version,omitempty"`
	Source    session.TitleSource `json:"source,omitempty"`
}

func SessionTitle(sessionID, title string) Event {
	return &SessionTitleEvent{
		Type:      "session_title",
		SessionID: sessionID,
		Title:     title,
	}
}

func SessionTitleVersioned(sessionID, title string, version int64, source session.TitleSource) Event {
	return &SessionTitleEvent{
		Type:      "session_title",
		SessionID: sessionID,
		Title:     title,
		Version:   version,
		Source:    source,
	}
}

func (e *SessionTitleEvent) GetSessionID() string { return e.SessionID }

// PlanChangedEvent fires after an agent successfully mutates a shared plan
// (write, status change, or delete) through the plan toolset. It carries
// identity and version only — no content — so a UI refreshes through its own
// plan service instead of trusting an event payload. It is deliberately not
// session-scoped: shared plans are global across sessions.
type PlanChangedEvent struct {
	AgentContext

	Type   string `json:"type"`
	Scope  string `json:"scope"`
	Name   string `json:"name"`
	Action string `json:"action"`
	// Version is the plan version after a write, or the guard version of a
	// guarded delete (0 when unguarded).
	Version int `json:"version,omitempty"`
}

func PlanChanged(scope, name, action string, version int, agentName string) Event {
	return &PlanChangedEvent{
		Type:         "plan_changed",
		Scope:        scope,
		Name:         name,
		Action:       action,
		Version:      version,
		AgentContext: newAgentContext(agentName),
	}
}

type SessionSummaryEvent struct {
	AgentContext

	Type           string      `json:"type"`
	SessionID      string      `json:"session_id"`
	CompactionID   string      `json:"compaction_id,omitempty"`
	Summary        string      `json:"summary"`
	FirstKeptEntry int         `json:"first_kept_entry,omitempty"`
	Cost           float64     `json:"cost,omitempty"`
	Model          string      `json:"model,omitempty"`
	Usage          *chat.Usage `json:"usage,omitempty"`
}

// SessionSummary builds the event announcing an applied compaction summary.
// cost is the dollar cost of producing the summary; 0 when nothing was
// billed (hook-supplied summaries, status-only remote notifications).
// model and usage attribute that cost to the model that generated the
// summary; empty/nil when no LLM call ran.
func SessionSummary(sessionID, summary, agentName string, firstKeptEntry int, cost float64, model string, usage *chat.Usage) Event {
	return SessionSummaryWithID(sessionID, "", summary, agentName, firstKeptEntry, cost, model, usage)
}

// SessionSummaryWithID builds the event announcing a committed compaction
// summary carrying its persisted opaque compactionID.
func SessionSummaryWithID(sessionID, compactionID, summary, agentName string, firstKeptEntry int, cost float64, model string, usage *chat.Usage) Event {
	return &SessionSummaryEvent{
		Type:           "session_summary",
		SessionID:      sessionID,
		CompactionID:   compactionID,
		Summary:        summary,
		FirstKeptEntry: firstKeptEntry,
		Cost:           cost,
		Model:          model,
		Usage:          usage,
		AgentContext:   newAgentContext(agentName),
	}
}

func (e *SessionSummaryEvent) GetSessionID() string { return e.SessionID }

// Outcome values carried by a "completed" [SessionCompactionEvent].
const (
	CompactionOutcomeApplied = "applied"
	CompactionOutcomeSkipped = "skipped"
	CompactionOutcomeFailed  = "failed"
)

type SessionCompactionEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
	// Outcome qualifies a "completed" status: "applied" (a summary
	// replaced part of the history), "skipped" (no-op: nothing to
	// compact or the model produced no summary), or "failed" (an error
	// was emitted). Empty on "started" events and events from older
	// servers; consumers should treat empty as "applied" for backward
	// compatibility.
	Outcome string `json:"outcome,omitempty"`
}

func SessionCompaction(sessionID, status, agentName string) Event {
	return &SessionCompactionEvent{
		Type:         "session_compaction",
		SessionID:    sessionID,
		Status:       status,
		AgentContext: newAgentContext(agentName),
	}
}

// SessionCompactionCompleted is the terminal counterpart of a "started"
// [SessionCompaction] event, carrying the outcome ("applied", "skipped"
// or "failed") so consumers can render an honest completion signal.
// A "completed" event may arrive without a preceding "started" when a
// pre-compaction hook vetoes the operation; consumers replaying the
// event stream should tolerate the unpaired terminal event.
func SessionCompactionCompleted(sessionID, outcome, agentName string) Event {
	return &SessionCompactionEvent{
		Type:         "session_compaction",
		SessionID:    sessionID,
		Status:       "completed",
		Outcome:      outcome,
		AgentContext: newAgentContext(agentName),
	}
}

func (e *SessionCompactionEvent) GetSessionID() string { return e.SessionID }

// StreamStopReasonMaxIterations identifies a stream stopped at its iteration limit.
const StreamStopReasonMaxIterations = "max_iterations"

// StreamStoppedEvent reports that a RunStream loop has stopped. Reason is a
// turnEndReason* value (e.g. normal, error, canceled) or
// StreamStopReasonMaxIterations, so consumers can
// tell successful completion apart from crashes and user-initiated stops.
//
// Delivery is bounded-blocking: finalizeEventChannel waits (up to a deadline)
// for the consumer to accept it, so any consumer still draining the channel
// reliably receives it, and it is dropped only once the consumer has
// abandoned the channel entirely (#4136). Still, treat the channel close, not
// receipt of this event, as the guaranteed terminal signal — it remains the
// only delivery that can never be dropped. Do not assume session-end hooks
// have finished when this event arrives: it is emitted before they run.
type StreamStoppedEvent struct {
	AgentContext

	StreamID string `json:"stream_id,omitempty"`

	Type      string `json:"type"`
	SessionID string `json:"session_id,omitempty"`
	Reason    string `json:"reason,omitempty"`
	// FinishReason is the terminal model result, independent of content or usage.
	FinishReason         chat.FinishReason `json:"finish_reason,omitempty"`
	FinishReasonInferred bool              `json:"finish_reason_inferred,omitempty"`
}

func StreamStopped(sessionID, agentName, reason string) Event {
	return &StreamStoppedEvent{
		Type:         "stream_stopped",
		SessionID:    sessionID,
		AgentContext: newAgentContext(agentName),
		Reason:       reason,
	}
}

func (e *StreamStoppedEvent) GetSessionID() string { return e.SessionID }

// SessionRecoveredEvent is an authoritative idle boundary after snapshot recovery.
// Reset stream depth and transient interactions without running stop-triggered actions.
type SessionRecoveredEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id"`
}

func SessionRecovered(sessionID string) Event {
	return &SessionRecoveredEvent{
		Type:         "session_recovered",
		SessionID:    sessionID,
		AgentContext: newAgentContext(""),
	}
}

func (e *SessionRecoveredEvent) GetSessionID() string { return e.SessionID }

// PausedEvent reports that the run loop has reached an iteration
// boundary and is now blocked because /pause was toggled on. It is emitted
// once the in-flight LLM request and its tool calls have finished — i.e. the
// transition from "pausing" (still finishing a roundtrip) to "paused"
// (idle until resumed). The TUI uses it to flip its indicator from
// "Pausing…" to "Paused".
type PausedEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id,omitempty"`
}

func Paused(sessionID, agentName string) Event {
	return &PausedEvent{
		Type:         "runtime_paused",
		SessionID:    sessionID,
		AgentContext: newAgentContext(agentName),
	}
}

func (e *PausedEvent) GetSessionID() string { return e.SessionID }

// ElicitationRequestEvent is sent when an elicitation request is received from an MCP server
type ElicitationRequestEvent struct {
	AgentContext

	Type    string `json:"type"`
	Message string `json:"message"`
	Mode    string `json:"mode,omitempty"` // "form" or "url"
	Schema  any    `json:"schema,omitempty"`
	URL     string `json:"url,omitempty"`
	// ElicitationID is the internally-generated correlation ID used to route
	// a ResumeElicitation response back to this specific request (see
	// requestElicitation). It is always set and always unique, regardless of
	// whether the originating MCP server supplied its own wire ID: two
	// independent servers can coincidentally reuse the same wire ID, so that
	// value is never used for routing (#3584).
	ElicitationID string `json:"elicitation_id,omitempty"`
	// ServerElicitationID is the MCP wire-protocol elicitationId as supplied
	// by the originating server, if any (URL-mode elicitations only; form
	// elicitations leave it empty). It is informational only — useful for
	// correlating with server-side logs — and must never be used as a
	// routing key.
	ServerElicitationID string `json:"server_elicitation_id,omitempty"`
	// SessionID is the session (or sub-session) on whose behalf this
	// elicitation was raised. A detached background job's sub-session ID
	// differs from its parent/foreground session, which lets consumers (see
	// the TUI supervisor) tell apart a foreground stream's own elicitation
	// from a still-live background job's when the foreground stream stops
	// (#3584 review item 4).
	SessionID string         `json:"session_id,omitempty"`
	Meta      map[string]any `json:"meta,omitempty"`
}

func ElicitationRequest(message, mode string, schema any, url, elicitationID, serverElicitationID, sessionID string, meta map[string]any, agentName string) Event {
	return &ElicitationRequestEvent{
		Type:                "elicitation_request",
		Message:             message,
		Mode:                mode,
		Schema:              schema,
		URL:                 url,
		ElicitationID:       elicitationID,
		ServerElicitationID: serverElicitationID,
		SessionID:           sessionID,
		Meta:                meta,
		AgentContext:        newAgentContext(agentName),
	}
}

// GetSessionID makes ElicitationRequestEvent satisfy [SessionScoped].
func (e *ElicitationRequestEvent) GetSessionID() string { return e.SessionID }

// ElicitationClosedEvent retires a request after resolution or cancellation.
type ElicitationClosedEvent struct {
	AgentContext

	Type          string `json:"type"`
	ElicitationID string `json:"elicitation_id"`
	SessionID     string `json:"session_id,omitempty"`
}

func (e *ElicitationClosedEvent) GetSessionID() string { return e.SessionID }

type AuthorizationEvent struct {
	AgentContext

	Type         string                  `json:"type"`
	Confirmation tools.ElicitationAction `json:"confirmation"`
}

func Authorization(confirmation tools.ElicitationAction, agentName string) Event {
	return &AuthorizationEvent{
		Type:         "authorization_event",
		Confirmation: confirmation,
		AgentContext: newAgentContext(agentName),
	}
}

type MaxIterationsReachedEvent struct {
	AgentContext

	Type          string `json:"type"`
	MaxIterations int    `json:"max_iterations"`
}

func MaxIterationsReached(maxIterations int) Event {
	return &MaxIterationsReachedEvent{
		Type:          "max_iterations_reached",
		MaxIterations: maxIterations,
	}
}

// BudgetUsageEvent reports a run's spend against its configured budget.
// It is emitted after every priced turn so a UI can track consumption
// while the run is still going, rather than only learning about the
// budget at the moment it stops the agent.
//
// Fields are absent when the corresponding limit is unset, so a consumer
// can render only the ceilings the operator actually configured.
type BudgetUsageEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	// Budgets carries one reading per active budget, run-wide first then
	// named budgets alphabetically, so a consumer can render them in a
	// stable order.
	Budgets []BudgetStatus `json:"budgets,omitempty"`
}

// BudgetStatus is one budget's reading: its ceilings, what has been spent
// against them, and which agents did the spending.
type BudgetStatus struct {
	// Name is "run" for the top-level `budget:`, otherwise the key under
	// `budgets:`.
	Name      string  `json:"name"`
	Cost      float64 `json:"cost"`
	MaxCost   float64 `json:"max_cost,omitempty"`
	Tokens    int64   `json:"tokens"`
	MaxTokens int64   `json:"max_tokens,omitempty"`
	// ElapsedSeconds and MaxTimeSeconds are seconds rather than a
	// duration string so consumers can compute a ratio without parsing.
	ElapsedSeconds float64 `json:"elapsed_seconds"`
	MaxTimeSeconds float64 `json:"max_time_seconds,omitempty"`
	// Unpriced reports that at least one response could not be priced, so
	// Cost understates what was really spent.
	Unpriced bool `json:"unpriced,omitempty"`
	// PerAgent attributes this budget's totals to each agent that spent
	// from it, biggest spender first. Empty until a turn completes.
	PerAgent []AgentBudgetUsage `json:"per_agent,omitempty"`
}

// AgentBudgetUsage is one agent's attributed slice of a budget.
type AgentBudgetUsage struct {
	AgentName     string  `json:"agent_name"`
	Cost          float64 `json:"cost"`
	Tokens        int64   `json:"tokens"`
	ActiveSeconds float64 `json:"active_seconds"`
}

// GetSessionID implements SessionScoped so sub-session budget events can
// be attributed to the sub-session that produced them, even though they
// count against the root run's shared budget.
func (e *BudgetUsageEvent) GetSessionID() string { return e.SessionID }

func BudgetUsage(sessionID, agentName string, snaps []namedBudgetSnapshot) Event {
	budgets := make([]BudgetStatus, 0, len(snaps))
	for _, ns := range snaps {
		s := ns.Snapshot
		var perAgent []AgentBudgetUsage
		if len(s.PerAgent) > 0 {
			perAgent = make([]AgentBudgetUsage, len(s.PerAgent))
			for i, a := range s.PerAgent {
				perAgent[i] = AgentBudgetUsage{
					AgentName:     a.AgentName,
					Cost:          a.Cost,
					Tokens:        a.Tokens,
					ActiveSeconds: a.Active.Seconds(),
				}
			}
		}
		budgets = append(budgets, BudgetStatus{
			Name:           ns.Name,
			Cost:           s.Cost,
			MaxCost:        s.MaxCost,
			Tokens:         s.Tokens,
			MaxTokens:      s.MaxTokens,
			ElapsedSeconds: s.Elapsed.Seconds(),
			MaxTimeSeconds: s.MaxTime.Seconds(),
			Unpriced:       s.Unpriced,
			PerAgent:       perAgent,
		})
	}
	return &BudgetUsageEvent{
		Type:         "budget_usage",
		SessionID:    sessionID,
		AgentContext: newAgentContext(agentName),
		Budgets:      budgets,
	}
}

// BudgetExceededEvent is emitted once, when a run crosses a configured
// budget ceiling and is stopped. Limit names the YAML key that tripped
// ("max_cost", "max_tokens", "max_time") so an operator knows which one
// to raise.
type BudgetExceededEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	// Budget names which budget tripped: "run" for the top-level
	// `budget:`, otherwise the key under `budgets:`.
	Budget string `json:"budget"`
	Limit  string `json:"limit"`
	Used   string `json:"used"`
	Max    string `json:"max"`
	// ConfigPath is the YAML path of the limit that tripped, e.g.
	// "budgets.tight.max_cost", so an operator knows exactly what to edit.
	ConfigPath string `json:"config_path"`
	Message    string `json:"message"`
	// StopMessage is the assistant stop message the runtime appends to the
	// session right after this event. message_added events carry no JSON
	// payload, so this is how JSON consumers (the evaluation pipeline
	// reading `run --exec --json` output) see the message a budget stop
	// records. Its dedicated type carries only agent name, role, content,
	// and creation time; tool calls, reasoning, model, usage, and cost
	// cannot be represented at all.
	StopMessage *BudgetStopMessage `json:"stop_message,omitempty"`
}

// BudgetStopMessage is the wire form of the stop message embedded in a
// BudgetExceededEvent. It mirrors the JSON shape of [session.Message]
// ({"agent_name":...,"message":{...}}) restricted to the safe fields, so
// no caller can ever put reasoning, tool calls, model, usage, or cost on
// the wire.
type BudgetStopMessage struct {
	AgentName string                `json:"agent_name,omitempty"`
	Message   BudgetStopChatMessage `json:"message"`
}

// BudgetStopChatMessage is the inner chat message of a BudgetStopMessage,
// mirroring [chat.Message]'s JSON keys for the allowed fields only.
type BudgetStopChatMessage struct {
	Role      chat.MessageRole `json:"role"`
	Content   string           `json:"content"`
	CreatedAt string           `json:"created_at,omitempty"`
}

func (e *BudgetExceededEvent) GetSessionID() string { return e.SessionID }

// BudgetExceeded builds the budget_exceeded event. Only the safe fields of
// stopMessage (role, content, creation time) are copied onto the wire, so
// a caller cannot leak the other chat.Message fields. A nil stopMessage
// omits stop_message entirely.
func BudgetExceeded(sessionID, agentName string, br budgetBreach, stopMessage *chat.Message) Event {
	var stop *BudgetStopMessage
	if stopMessage != nil {
		stop = &BudgetStopMessage{
			AgentName: agentName,
			Message: BudgetStopChatMessage{
				Role:      stopMessage.Role,
				Content:   stopMessage.Content,
				CreatedAt: stopMessage.CreatedAt,
			},
		}
	}
	return &BudgetExceededEvent{
		Type:         "budget_exceeded",
		SessionID:    sessionID,
		AgentContext: newAgentContext(agentName),
		Budget:       br.Budget,
		Limit:        string(br.Limit),
		Used:         br.Used,
		Max:          br.Max,
		ConfigPath:   br.configPath(),
		Message:      br.Message(),
		StopMessage:  stop,
	}
}

// MCPInitStartedEvent is for MCP initialization lifecycle events
type MCPInitStartedEvent struct {
	AgentContext

	Type string `json:"type"`
}

func MCPInitStarted(agentName string) Event {
	return &MCPInitStartedEvent{
		Type:         "mcp_init_started",
		AgentContext: newAgentContext(agentName),
	}
}

type MCPInitFinishedEvent struct {
	AgentContext

	Type string `json:"type"`
}

func MCPInitFinished(agentName string) Event {
	return &MCPInitFinishedEvent{
		Type:         "mcp_init_finished",
		AgentContext: newAgentContext(agentName),
	}
}

// AgentInfoEvent is sent when agent information is available or changes
type AgentInfoEvent struct {
	AgentContext

	// Set for the agent running a model turn, not for roster or model refreshes.
	SessionID string `json:"session_id,omitempty"`

	Type           string `json:"type"`
	AgentName      string `json:"agent_name"`
	Model          string `json:"model"` // this is in provider/model format (e.g., "openai/gpt-4o")
	Description    string `json:"description"`
	WelcomeMessage string `json:"welcome_message,omitempty"`
	ContextLimit   int64  `json:"context_limit,omitempty"`
	// CompactionModel is the identity ("provider/model") of the agent's
	// dedicated compaction model, set only when it actually caps ContextLimit
	// below the primary model's own window.
	CompactionModel string `json:"compaction_model,omitempty"`
	// PrimaryContextLimit is the primary model's own context window, set
	// only alongside CompactionModel.
	PrimaryContextLimit int64 `json:"primary_context_limit,omitempty"`
	// Nil means unknown; model-only update events may omit this field.
	ExecutionCapabilities *inspection.ExecutionCapabilities `json:"execution_capabilities,omitempty"`
}

func (e *AgentInfoEvent) GetSessionID() string { return e.SessionID }

func AgentInfo(agentName, model, description, welcomeMessage string, contextLimit ...int64) Event {
	var limit int64
	if len(contextLimit) > 0 {
		limit = contextLimit[0]
	}
	return &AgentInfoEvent{
		Type:           "agent_info",
		AgentName:      agentName,
		Model:          model,
		Description:    description,
		WelcomeMessage: welcomeMessage,
		ContextLimit:   limit,
		AgentContext:   newAgentContext(agentName),
	}
}

// AgentDetails contains information about an agent for display in the sidebar
type AgentDetails struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Provider    string `json:"provider"`
	Model       string `json:"model"`
	// Thinking is a short label describing the model's current thinking-effort
	// configuration: an effort level (e.g. "high"), "adaptive", a decimal token
	// count for token-based budgets, or "off" when disabled. Empty when the
	// model has no selectable thinking configuration.
	Thinking              string                            `json:"thinking,omitempty"`
	Commands              types.Commands                    `json:"commands,omitempty"`
	ExecutionCapabilities *inspection.ExecutionCapabilities `json:"execution_capabilities,omitempty"`
}

// TeamInfoEvent is sent when team information is available
type TeamInfoEvent struct {
	AgentContext

	Type            string         `json:"type"`
	AvailableAgents []AgentDetails `json:"available_agents"`
	CurrentAgent    string         `json:"current_agent"`
}

func TeamInfo(availableAgents []AgentDetails, currentAgent string) Event {
	return &TeamInfoEvent{
		Type:            "team_info",
		AvailableAgents: availableAgents,
		CurrentAgent:    currentAgent,
		AgentContext:    newAgentContext(currentAgent),
	}
}

// AgentSwitchingEvent is sent when agent switching starts or stops
type AgentSwitchingEvent struct {
	AgentContext

	Type      string `json:"type"`
	Switching bool   `json:"switching"`
	FromAgent string `json:"from_agent,omitempty"`
	ToAgent   string `json:"to_agent,omitempty"`
}

func AgentSwitching(switching bool, fromAgent, toAgent string) Event {
	return &AgentSwitchingEvent{
		Type:         "agent_switching",
		Switching:    switching,
		FromAgent:    fromAgent,
		ToAgent:      toAgent,
		AgentContext: newAgentContext(cmp.Or(toAgent, fromAgent)),
	}
}

// ToolsetInfoEvent is sent when toolset information is available
// When Loading is true, more tools may still be loading (e.g., MCP servers starting)
type ToolsetInfoEvent struct {
	AgentContext

	Type           string `json:"type"`
	AvailableTools int    `json:"available_tools"`
	Loading        bool   `json:"loading"`
}

func ToolsetInfo(availableTools int, loading bool, agentName string) Event {
	return &ToolsetInfoEvent{
		Type:           "toolset_info",
		AvailableTools: availableTools,
		Loading:        loading,
		AgentContext:   newAgentContext(agentName),
	}
}

// RAGIndexingStartedEvent is for RAG lifecycle events
type RAGIndexingStartedEvent struct {
	AgentContext

	Type         string `json:"type"`
	RAGName      string `json:"rag_name"`
	StrategyName string `json:"strategy_name"`
}

func RAGIndexingStarted(ragName, strategyName string) Event {
	return &RAGIndexingStartedEvent{
		Type:         "rag_indexing_started",
		RAGName:      ragName,
		StrategyName: strategyName,
		AgentContext: newAgentContext(""),
	}
}

type RAGIndexingProgressEvent struct {
	AgentContext

	Type         string `json:"type"`
	RAGName      string `json:"rag_name"`
	StrategyName string `json:"strategy_name"`
	Current      int    `json:"current"`
	Total        int    `json:"total"`
}

func RAGIndexingProgress(ragName, strategyName string, current, total int, agentName string) Event {
	return &RAGIndexingProgressEvent{
		Type:         "rag_indexing_progress",
		RAGName:      ragName,
		StrategyName: strategyName,
		Current:      current,
		Total:        total,
		AgentContext: newAgentContext(agentName),
	}
}

type RAGIndexingCompletedEvent struct {
	AgentContext

	Type         string `json:"type"`
	RAGName      string `json:"rag_name"`
	StrategyName string `json:"strategy_name"`
}

func RAGIndexingCompleted(ragName, strategyName string) Event {
	return &RAGIndexingCompletedEvent{
		Type:         "rag_indexing_completed",
		RAGName:      ragName,
		StrategyName: strategyName,
		AgentContext: newAgentContext(""),
	}
}

// HookStartedEvent is emitted when a configured hook event begins dispatching.
type HookStartedEvent struct {
	AgentContext

	Type      string          `json:"type"`
	SessionID string          `json:"session_id"`
	HookEvent hooks.EventType `json:"hook_event"`
}

func (e *HookStartedEvent) GetSessionID() string { return e.SessionID }

func HookStarted(event hooks.EventType, sessionID, agentName string) Event {
	return &HookStartedEvent{
		Type:         "hook_started",
		SessionID:    sessionID,
		HookEvent:    event,
		AgentContext: newAgentContext(agentName),
	}
}

// HookFinishedEvent is emitted when a configured hook event completes.
type HookFinishedEvent struct {
	AgentContext

	Type       string          `json:"type"`
	SessionID  string          `json:"session_id"`
	HookEvent  hooks.EventType `json:"hook_event"`
	DurationMs int64           `json:"duration_ms"`
	Allowed    bool            `json:"allowed"`
	Error      string          `json:"error,omitempty"`
	Message    string          `json:"message,omitempty"`
}

func (e *HookFinishedEvent) GetSessionID() string { return e.SessionID }

func HookFinished(event hooks.EventType, sessionID string, result *hooks.Result, dispatchErr error, duration time.Duration, agentName string) Event {
	e := &HookFinishedEvent{
		Type:         "hook_finished",
		SessionID:    sessionID,
		HookEvent:    event,
		DurationMs:   duration.Milliseconds(),
		Allowed:      true,
		AgentContext: newAgentContext(agentName),
	}
	if result != nil {
		e.Allowed = result.Allowed
		e.Message = result.Message
	}
	if dispatchErr != nil {
		e.Allowed = false
		e.Error = dispatchErr.Error()
	}
	return e
}

// HookBlockedEvent is sent when a pre-tool hook blocks a tool call
type HookBlockedEvent struct {
	AgentContext

	Type           string         `json:"type"`
	ToolCall       tools.ToolCall `json:"tool_call"`
	ToolDefinition tools.Tool     `json:"tool_definition"`
	Message        string         `json:"message"`
}

func HookBlocked(toolCall tools.ToolCall, toolDefinition tools.Tool, message, agentName string) Event {
	return &HookBlockedEvent{
		Type:           "hook_blocked",
		ToolCall:       toolCall,
		ToolDefinition: toolDefinition,
		Message:        message,
		AgentContext:   newAgentContext(agentName),
	}
}

// MessageAddedEvent is emitted when a message is added to the session.
type MessageAddedEvent struct {
	AgentContext

	StreamID string `json:"stream_id,omitempty"`

	Type      string           `json:"type"`
	SessionID string           `json:"session_id"`
	Message   *session.Message `json:"-"`
	// Completion metadata remains available when Message is omitted on the wire.
	AssistantMessageEmpty bool `json:"assistant_message_empty,omitempty"`
	HasToolCalls          bool `json:"has_tool_calls,omitempty"`
}

func (e *MessageAddedEvent) GetSessionID() string { return e.SessionID }

func MessageAdded(sessionID string, msg *session.Message, agentName string) Event {
	emptyAssistant := msg != nil && !msg.Implicit && msg.Message.Role == chat.MessageRoleAssistant && strings.TrimSpace(msg.Message.Content) == ""
	hasToolCalls := msg != nil && !msg.Implicit && msg.Message.Role == chat.MessageRoleAssistant && (len(msg.Message.ToolCalls) > 0 || msg.Message.FunctionCall != nil)
	return &MessageAddedEvent{
		Type:                  "message_added",
		SessionID:             sessionID,
		Message:               msg,
		AssistantMessageEmpty: emptyAssistant,
		HasToolCalls:          hasToolCalls,
		AgentContext:          newAgentContext(agentName),
	}
}

// SubSessionCompletedEvent is emitted when a sub-session completes and is added to parent.
type SubSessionCompletedEvent struct {
	AgentContext

	Type            string `json:"type"`
	ParentSessionID string `json:"parent_session_id"`
	SubSession      any    `json:"sub_session"` // *session.Session
}

func SubSessionCompleted(parentSessionID string, subSession any, agentName string) Event {
	return &SubSessionCompletedEvent{
		Type:            "sub_session_completed",
		ParentSessionID: parentSessionID,
		SubSession:      subSession,
		AgentContext:    newAgentContext(agentName),
	}
}
