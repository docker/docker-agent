package toolexec

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/hooks/builtins"
	"github.com/docker/docker-agent/pkg/permissions"
	"github.com/docker/docker-agent/pkg/safety"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/telemetry"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
	"github.com/docker/docker-agent/pkg/tools"
	todo "github.com/docker/docker-agent/pkg/tools/builtin/todo/types"
)

// Verdicts and sources surfaced via [HookDispatcher.NotifyApprovalDecision].
// The strings are part of the on_tool_approval_decision hook contract and
// must stay stable.
const (
	ApprovalDecisionAllow    = "allow"
	ApprovalDecisionDeny     = "deny"
	ApprovalDecisionCanceled = "canceled"

	// ApprovalSourceYolo marks an auto-approve produced by the
	// Autonomous safety mode (historically the --yolo flag; the
	// string is kept for hook-contract stability).
	ApprovalSourceYolo                       = "yolo"
	ApprovalSourceSessionPermissionsAllow    = "session_permissions_allow"
	ApprovalSourceSessionPermissionsDeny     = "session_permissions_deny"
	ApprovalSourceTeamPermissionsAllow       = "team_permissions_allow"
	ApprovalSourceTeamPermissionsDeny        = "team_permissions_deny"
	ApprovalSourcePreToolUseHookAllow        = "pre_tool_use_hook_allow"
	ApprovalSourcePreToolUseHookDeny         = "pre_tool_use_hook_deny"
	ApprovalSourceToolInputTransformDeny     = "tool_input_transform_deny"
	ApprovalSourceToolGuardDeny              = "tool_guard_deny"
	ApprovalSourcePermissionRequestHookDeny  = "permission_request_hook_deny"
	ApprovalSourcePermissionRequestHookAllow = "permission_request_hook_allow"
	// ApprovalSourceReadOnlyHint marks the legacy default's
	// auto-approve of read-only-annotated tools (sessions that never
	// chose an explicit safety mode).
	ApprovalSourceReadOnlyHint = "readonly_hint"
	// ApprovalSourceModeBalanced / ModeRestricted / ModeStrict /
	// ModeLegacy identify verdicts produced by the (mode × label)
	// table. Autonomous allows keep the stable "yolo" source above.
	ApprovalSourceModeBalanced           = "mode_balanced"
	ApprovalSourceModeRestricted         = "mode_restricted"
	ApprovalSourceModeStrict             = "mode_strict"
	ApprovalSourceModeLegacy             = "mode_legacy"
	ApprovalSourceUserApproved           = "user_approved"
	ApprovalSourceUserApprovedBalanced   = "user_approved_balanced"
	ApprovalSourceUserApprovedAutonomous = "user_approved_autonomous"
	ApprovalSourceUserApprovedTool       = "user_approved_tool"
	ApprovalSourceUserRejected           = "user_rejected"
	ApprovalSourceContextCanceled        = "context_canceled"
	// ApprovalSourceNonInteractiveDeny is recorded when a tool call
	// reaches [call.askUser] in a non-interactive session (eval, MCP
	// serve, A2A adapter, …). With no human at the keyboard and no
	// Resume listener, the deterministic safe answer is Deny; without
	// this guard the dispatcher would block on the Resume channel
	// forever.
	ApprovalSourceNonInteractiveDeny = "non_interactive_deny"
)

// CallOutcome captures the verdicts of a single tool invocation as
// observed by the dispatcher.
//
// Canceled and StopRun are mutually exclusive in practice but signal
// different things to the caller: cancellation cancels sibling calls in
// the current batch while letting the run loop continue with tool error
// responses; StopRun also terminates the agent's run loop with a
// user-visible reason produced by a post_tool_use hook deny verdict.
type CallOutcome struct {
	Canceled    bool   `json:"canceled,omitempty"`
	StopRun     bool   `json:"stop_run,omitempty"`
	StopMessage string `json:"stop_message,omitempty"`
}

// Emitter receives the events the [Dispatcher] emits while processing a
// batch of tool calls. Runtimes typically implement this by sending typed
// events to their event sink.
//
// Implementations must be safe for concurrent use: the dispatcher runs
// independent tool calls from the same batch in parallel.
//
// The dispatcher emits the events below. Runtime-managed handlers
// (registered via [Dispatcher.Handlers]) emit any additional runtime-specific
// events directly via the event sink they captured at registration time.
type Emitter interface {
	EmitToolCall(toolCall tools.ToolCall, tool tools.Tool, agentName string)
	EmitToolCallOutput(toolCallID string, tool tools.Tool, output, agentName string)
	EmitToolCallResponse(toolCallID string, tool tools.Tool, result *tools.ToolCallResult, output, agentName string)
	EmitToolCallConfirmation(toolCall tools.ToolCall, tool tools.Tool, agentName string, metadata map[string]string)
	EmitHookBlocked(toolCall tools.ToolCall, tool tools.Tool, message, agentName string)
	// AddMessage appends msg to sess, stores it and announces it.
	AddMessage(ctx context.Context, sess *session.Session, msg *session.Message, agentName string)
}

// HookDispatcher abstracts pre/post tool-use hook dispatch and the
// "user is being prompted" notification.
type HookDispatcher interface {
	// Dispatch fires a tool-related hook (typically [hooks.EventPreToolUse]
	// or [hooks.EventPostToolUse]). Returning nil is the "carry on with the
	// original call" signal — used uniformly when no hook is configured,
	// or the agent is missing. Pre-approval dispatch failures must return a
	// blocking result, not nil.
	Dispatch(ctx context.Context, a *agent.Agent, event hooks.EventType, in *hooks.Input) *hooks.Result

	// NotifyUserInput is invoked just before the dispatcher blocks waiting
	// for the user (tool confirmation). Implementations typically fire
	// [hooks.EventOnUserInput] attributed to the supplied agent.
	NotifyUserInput(ctx context.Context, a *agent.Agent, sessionID, label string)

	// NotifyApprovalDecision is invoked once per tool call after the
	// approval pipeline (auto-allow, deny, user confirmation, ...) has
	// resolved a verdict. Implementations typically fire
	// [hooks.EventOnToolApprovalDecision] with decision, source, and
	// the classifier's safety label set to the supplied strings (see
	// ApprovalDecision* / ApprovalSource* constants and
	// [safety.Class]).
	NotifyApprovalDecision(ctx context.Context, sess *session.Session, a *agent.Agent, tc tools.ToolCall, decision, source, safetyLabel string)
}

// ToolHandler is the signature for runtime-managed tool handlers
// (e.g. transfer_task, handoff, change_model). The dispatcher wraps every
// handler in tracing/telemetry/event-emission, so handlers MUST NOT emit
// ToolCall/ToolCallResponse themselves. Handlers that need to emit other
// event types should be wired by the caller to capture the relevant
// event sink via closure when registering the handler.
type ToolHandler func(ctx context.Context, sess *session.Session, tc tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error)

// ResumeRequest carries the user's response to a tool-confirmation prompt.
// The runtime aliases this type publicly via runtime.ResumeRequest so the
// dispatcher and the runtime share one definition.
type ResumeRequest struct {
	Type     ResumeType
	Reason   string // Optional; primarily used with [ResumeTypeReject]
	ToolName string // Optional; used with [ResumeTypeApproveTool]
}

// ResumeType identifies the kind of confirmation a user responded with.
type ResumeType string

const (
	ResumeTypeApprove ResumeType = "approve"
	// ResumeTypeApproveBalanced approves the pending call and flips
	// the session to [session.SafetyPolicyBalanced].
	ResumeTypeApproveBalanced ResumeType = "approve-balanced"
	// ResumeTypeApproveAutonomous approves the pending call and flips
	// the session to [session.SafetyPolicyAutonomous].
	ResumeTypeApproveAutonomous ResumeType = "approve-autonomous"
	ResumeTypeApproveTool       ResumeType = "approve-tool"
	ResumeTypeReject            ResumeType = "reject"
)

// Legacy resume verbs accepted from older callers and normalized by
// [NormalizeResumeType]. Never emitted by new code.
const (
	// Deprecated: use [ResumeTypeApproveAutonomous].
	ResumeTypeApproveSession ResumeType = "approve-session"
	// Deprecated: use [ResumeTypeApproveBalanced].
	ResumeTypeApproveSafe ResumeType = "approve-safe"
	// Deprecated: use [ResumeTypeApproveBalanced].
	ResumeTypeApproveSafer ResumeType = "approve-safer"
)

// NormalizeResumeType maps legacy resume verbs onto the current set:
// approve-session → approve-autonomous, approve-safe / approve-safer →
// approve-balanced (the cautious mapping — old "safer" also waved
// unknown calls through, balanced asks about them). Current values
// pass through unchanged.
func NormalizeResumeType(t ResumeType) ResumeType {
	switch t {
	case ResumeTypeApproveSession:
		return ResumeTypeApproveAutonomous
	case ResumeTypeApproveSafe, ResumeTypeApproveSafer:
		return ResumeTypeApproveBalanced
	default:
		return t
	}
}

// Dispatcher executes batches of tool calls. Construct one per batch (as
// the runtime does) or reuse one across batches, and call
// [Dispatcher.Process] for each LLM response.
// The dispatcher is goroutine-safe only insofar as its dependencies are.
type Dispatcher struct {
	// Tracer records per-call spans. May be nil (no-op tracing).
	Tracer trace.Tracer

	// Hooks dispatches pre/post tool-use hooks. May be nil for runtimes
	// without hook support; in that case every call runs unchanged.
	Hooks HookDispatcher

	// Resume receives user-confirmation responses. Must be set; the
	// dispatcher blocks on it whenever a tool requires confirmation.
	Resume <-chan ResumeRequest

	// PrepareConfirmation runs under the confirmation mutex before emitting a
	// prompt, so the host can discard earlier decisions. May be nil.
	PrepareConfirmation func()

	// AgentFor returns the active agent for a session. Required.
	AgentFor func(*session.Session) *agent.Agent

	// Permissions returns the ordered list of permission checkers for a
	// session (typically session-level first, then team-level). May be
	// nil; treated the same as returning an empty slice.
	Permissions func(*session.Session) []NamedChecker

	// Handlers maps tools.Tool.RuntimeHandler identifiers to host-owned
	// handlers. Tool names never select entries from this map.
	Handlers map[string]ToolHandler

	// Recall enqueues a tool-produced steering message. Tool handlers reach it
	// through their [tools.Runtime] handle and may call it after the handler
	// has returned. When nil, [tools.Runtime.Recall] reports
	// [tools.ErrRecallNotSupported].
	Recall func(ctx context.Context, sess *session.Session, a *agent.Agent, message string) error

	// AppendThought binds internal scratchpad mutation to this batch's caller.
	AppendThought func(ctx context.Context, owner any, thought string) ([]string, error)

	// TodoLists binds the todo lists of this batch's conversation to its
	// caller. May be nil: todo toolsets then keep their own lists.
	TodoLists todo.ConversationLists

	// Journal keeps track of how far each call gets, so a batch that was
	// cut off can be processed again without running a tool twice. May be
	// nil: every call then runs.
	Journal Journal

	// Approval adds the runtime user's rules to the approval of calls.
	// The zero value adds none.
	Approval Approval

	confirmationMu         *sync.Mutex
	fallbackConfirmationMu sync.Mutex
	// todoOrder keeps todo results in the order their lists changed.
	todoOrder sync.Mutex
}

// CallProgress is how far a tool call had got when its batch was last processed.
type CallProgress int

const (
	// CallNotStarted: the call's tool has not run.
	CallNotStarted CallProgress = iota
	// CallStarted: the call's tool was started and left no result. It may or
	// may not have run to its end.
	CallStarted
	// CallRecorded: the call's result is in the session, and the
	// post_tool_use hook that follows it may not have run.
	CallRecorded
	// CallFinished: the dispatcher was done with the call.
	CallFinished
)

// CallRecord is what a [Journal] keeps of a call.
type CallRecord struct {
	Progress CallProgress `json:"progress"`
	// Call is the call as its tool was given it, kept until the dispatcher
	// is done with the call. It is not quite what the session holds: hooks
	// rewrite a call's arguments.
	Call *tools.ToolCall `json:"call,omitempty"`
	// Result is the result the call's post_tool_use hook is to be given,
	// kept while Progress is CallRecorded. The session holds it capped.
	Result *tools.ToolCallResult `json:"result,omitempty"`
	// Outcome is what the call meant for the run, once Progress is
	// CallFinished.
	Outcome CallOutcome `json:"outcome"`
}

// Journal keeps track of how far the calls of a batch get. A [Dispatcher]
// given one tells it about each call as it goes, and asks it about every call
// before processing it:
//
//   - a call that finished is left alone, and means for the run what it
//     meant then;
//   - a call whose result is in the session gets its post_tool_use hook;
//   - a call that started and left no result runs again only when its tool
//     is idempotent, does not hand work to another agent, and is given the
//     arguments it was given the first time; it gets [InterruptedResult]
//     otherwise;
//   - any other call is processed as usual.
//
// A call's result reaches the session inside the step that notes it, so the
// journal and the session never disagree about which calls have theirs.
//
// Implementations must be safe for concurrent use: the calls of a batch run
// in parallel.
type Journal interface {
	// Call returns what the journal keeps of the call.
	Call(callID string) CallRecord
	// CallStarted notes that the call's tool is about to run, given call.
	// On an error the tool does not run and the run stops.
	CallStarted(ctx context.Context, callID string, call tools.ToolCall) error
	// CallRecorded calls record, which puts the call's result in the
	// session, and notes that it is there with its hook still to come, as
	// one step. It keeps result for that hook. On an error the run stops.
	CallRecorded(ctx context.Context, callID string, result *tools.ToolCallResult, record func()) error
	// CallFinished notes that the dispatcher is done with the call, and
	// what the call means for the run. record, when not nil, puts the
	// call's result in the session; it is called in the same step. On an
	// error the run stops.
	CallFinished(ctx context.Context, callID string, outcome CallOutcome, record func()) error
}

// InterruptedResult is the result of a call whose tool was cut off before it
// returned one, and is not safe to run again.
const InterruptedResult = "The tool call was interrupted before it returned a result; it may or may not have run."

// sameInvocation reports whether two calls give a tool the same thing to do.
// The arguments are compared as written. A call that went through the same
// hooks twice comes out written the same way, and no reading of two
// different texts as one value is safe here: numbers, for one, lose digits.
func sameInvocation(a, b tools.ToolCall) bool {
	return a.Function.Name == b.Function.Name && a.Function.Arguments == b.Function.Arguments
}

// replaySafe reports whether running the tool a second time with the same
// arguments is harmless, which is what its idempotent annotation says. The
// read-only annotation does not: it is about a tool's effect on the
// workspace, and tools that carry it ask the user a question or add to a
// scratchpad. A tool that hands work to another agent is never safe to run
// again: what the other agent did is not on record.
func replaySafe(tool tools.Tool) bool {
	return tool.Annotations.IdempotentHint && !tool.Delegation
}

var (
	errBatchCanceledByUser = errors.New("tool batch canceled by user")
	errBatchStoppedByHook  = errors.New("tool batch stopped by post_tool_use hook")
)

// batchDoneError is the cancellation cause of a batch whose calls have all returned.
type batchDoneError struct {
	parent context.Context //nolint:containedctx // lets work started by a call follow the run instead
}

func (*batchDoneError) Error() string { return "tool batch done" }

// Is keeps the cause a cancellation for callers that return context.Cause.
func (*batchDoneError) Is(target error) bool { return target == context.Canceled }

// AfterBatch returns the context a batch ran under when ctx ended only because
// that batch is done, and nil when ctx is live or was really canceled.
func AfterBatch(ctx context.Context) context.Context {
	if done, ok := errors.AsType[*batchDoneError](context.Cause(ctx)); ok {
		return done.parent
	}
	return nil
}

// Process runs every tool call in calls, emitting events through em. Calls in
// the same model batch are independent and execute in parallel; interactive
// confirmations are still serialized because resume decisions are not keyed by
// tool-call ID.
//
// Returns (stopRun, message) when a post_tool_use hook signalled a
// terminating verdict during this batch; the run loop then fans out the
// standard Error / notification / on_error stanzas before exiting.
// (false, "") in every other path — including user cancellation, which
// halts the *batch* but keeps the loop alive so the tool error responses can
// be sent back to the model on the next turn.
func (d *Dispatcher) Process(ctx context.Context, sess *session.Session, calls []tools.ToolCall, agentTools []tools.Tool, em Emitter) (stopRun bool, stopMessage string) {
	a := d.AgentFor(sess)
	slog.DebugContext(ctx, "Processing tool calls", "agent", a.Name(), "call_count", len(calls))

	toolByName := make(map[string]tools.Tool, len(agentTools))
	for _, t := range agentTools {
		toolByName[t.Name] = t
	}

	batchCtx, cancelBatch := context.WithCancelCause(ctx)
	defer cancelBatch(&batchDoneError{parent: ctx})

	var stopOnce sync.Once
	run := func(tc tools.ToolCall) CallOutcome {
		c := d.newCall(sess, em, a, tc, toolByName)
		outcome := c.run(batchCtx)
		c.releaseTodoOrder()
		switch {
		case outcome.Canceled:
			stopOnce.Do(func() { cancelBatch(errBatchCanceledByUser) })
		case outcome.StopRun:
			stopOnce.Do(func() { cancelBatch(errBatchStoppedByHook) })
		}
		return outcome
	}
	// Client calls first: the client gets them, or their refusal, before an
	// approval of the batch pauses the run.
	client, server := splitClientCalls(calls, toolByName)
	outcomes := concurrent.MapSlice(client, run)
	outcomes = append(outcomes, concurrent.MapSlice(server, run)...)

	for _, outcome := range outcomes {
		if outcome.StopRun {
			return true, outcome.StopMessage
		}
	}
	return false, ""
}

// deferredToClient reports whether a call to t is left for the client to
// answer in a later run. A client tool with a handler waits for its result.
func deferredToClient(t tools.Tool) bool { return t.ClientExecuted && t.Handler == nil }

func splitClientCalls(calls []tools.ToolCall, toolByName map[string]tools.Tool) (client, server []tools.ToolCall) {
	for _, tc := range calls {
		if deferredToClient(toolByName[tc.Function.Name]) {
			client = append(client, tc)
		} else {
			server = append(server, tc)
		}
	}
	return client, server
}

// newCall assembles a [call] for a single tool invocation, looking up the
// referenced tool in the agent's toolset. When the tool isn't found, the
// call is marked unavailable and tool.Name is set to the requested name
// so error events still carry a meaningful label.
func (d *Dispatcher) newCall(sess *session.Session, em Emitter, a *agent.Agent, tc tools.ToolCall, toolByName map[string]tools.Tool) *call {
	tool, available := toolByName[tc.Function.Name]
	if !available {
		tool = tools.Tool{Name: tc.Function.Name}
	}
	return &call{
		d:         d,
		sess:      sess,
		em:        em,
		a:         a,
		tc:        tc,
		tool:      tool,
		available: available,
	}
}

// call bundles the per-tool-call state used by the dispatcher's helpers.
// Carrying it as a single value cuts the helpers' parameter lists from
// 7-8 arguments down to a method receiver, and groups the mutable state
// (pre-hook may rewrite tc.Function.Arguments) in one place.
//
// ctx is intentionally NOT a field: storing context.Context in a struct
// is a documented Go anti-pattern (it hides cancellation flow). Methods
// that need ctx accept it explicitly as the first argument.
type call struct {
	d    *Dispatcher
	sess *session.Session
	em   Emitter
	a    *agent.Agent

	tc        tools.ToolCall // mutable: pre_tool_use hooks may rewrite arguments
	tool      tools.Tool     // tool.Name is always set; other fields zero when !available
	available bool           // false when the tool wasn't in the agent's toolset
	outOfBand bool           // true for nested actions not recorded in the model conversation
	started   bool           // whether an out-of-band ToolCall event was emitted
	prompted  bool           // whether an out-of-band confirmation was emitted
	hideInput bool           // whether events, approval hooks and response transforms see the call without its arguments
	lastError string         // latest synthesized error response

	// pre_tool_use preempt-yolo lane result cache. The first
	// consultPreToolUsePreYolo call dispatches EventPreToolUsePreYolo
	// and stores the verdict; subsequent calls return the cached
	// result. askUser and confirmationMetadata read preYoloResult
	// directly; recheckRewrittenInput resets the cache on purpose.
	preYoloComputed bool
	preYoloResult   *hooks.Result

	guardComputed bool
	guardResult   *hooks.Result
	// A new ask after a legacy rewrite cannot be bypassed by earlier grants.
	rewrittenInputAsk bool

	// Safety-label cache: the classifier result is stable for the
	// call, and permissionDecision + confirmationMetadata +
	// notifyApproval all consume it.
	labelComputed bool
	label         safety.Label

	// hookFollows says a post_tool_use hook follows the call's result.
	hookFollows bool
	// ranAs is the call as its tool was given it, when the call is run
	// again after it was cut off mid-run.
	ranAs *tools.ToolCall
	// record puts in the session a result the journal has yet to hear of.
	record func()
	// journalErr is why the journal could not keep track of the call.
	journalErr error

	// todoOrderMu guards the call's hold on Dispatcher.todoOrder: a tool's
	// background work may still use the call's runtime once it is recorded.
	todoOrderMu   sync.Mutex
	todoOrderHeld bool
	todoOrderDone bool
}

// safetyLabel labels the call for the (mode × label) table: command
// tools via the pattern classifier, everything else via MCP
// annotation hints. Cached after the first call.
func (c *call) safetyLabel() safety.Label {
	if c.labelComputed {
		return c.label
	}
	c.labelComputed = true
	destructive := c.tool.Annotations.DestructiveHint != nil && *c.tool.Annotations.DestructiveHint
	c.label = safety.LabelToolCall(
		c.tc.Function.Name,
		ParseToolInput(c.tc.Function.Arguments),
		c.tool.Annotations.ReadOnlyHint,
		destructive,
	)
	return c.label
}

// run processes a single tool call and returns its outcome. All span
// and approval bookkeeping lives here so the call lifecycle is visible
// at a glance.
func (c *call) run(ctx context.Context) CallOutcome {
	journal := c.d.Journal
	if journal == nil {
		return c.process(ctx)
	}
	var outcome CallOutcome
	kept := journal.Call(c.tc.ID)
	switch kept.Progress {
	case CallFinished:
		return kept.Outcome
	case CallRecorded:
		// What follows the result of a call whose batch was cut off once
		// that result was in the session: its post_tool_use hook, for the
		// call as it was run.
		if kept.Call != nil {
			c.tc = *kept.Call
		}
		outcome.StopRun, outcome.StopMessage = c.postHook(ctx, kept.Result)
	case CallStarted:
		if c.available && replaySafe(c.tool) {
			c.ranAs = kept.Call
			outcome = c.process(ctx)
		} else {
			c.errorResponse(ctx, InterruptedResult)
		}
	case CallNotStarted:
		outcome = c.process(ctx)
	}
	c.note(journal.CallFinished(ctx, c.tc.ID, outcome, c.record))
	c.record = nil
	if c.journalErr != nil && ctx.Err() == nil {
		// The call's progress is not on record, so the run cannot vouch for
		// it later. A cancelled run is stopping already.
		return CallOutcome{StopRun: true, StopMessage: fmt.Sprintf("The progress of tool call %q could not be recorded: %v", c.tc.Function.Name, c.journalErr)}
	}
	return outcome
}

// note remembers the first time the journal could not keep track of the call.
func (c *call) note(err error) {
	if c.journalErr == nil {
		c.journalErr = err
	}
}

// process takes the call through approval and runs its tool.
func (c *call) process(ctx context.Context) CallOutcome {
	// This span covers approval and hooks around the call. It carries no
	// gen_ai.operation.name: the execute_tool span is the one invoke opens
	// when the tool runs, so a call is counted once. Legacy attribute
	// names are added only when the OTel stability flag is at its default —
	// `OTEL_SEMCONV_STABILITY_OPT_IN=gen_ai_latest_experimental` drops the
	// legacy keys. Tool type is "function" because every tool presented
	// here is an LLM-callable function (transfer_task / handoff are
	// runtime-managed but still appear as functions to the model).
	attrs := []attribute.KeyValue{
		attribute.String(genai.AttrToolName, c.tc.Function.Name),
		attribute.String(genai.AttrToolType, "function"),
		attribute.String(genai.AttrToolCallID, c.tc.ID),
		attribute.String(genai.AttrAgentNameRuntime, c.a.Name()),
		attribute.String(genai.AttrConversationID, c.sess.ID),
	}
	attrs = append(attrs, genai.LegacyToolAttributes(
		c.tc.Function.Name, string(c.tc.Type), c.a.Name(), c.sess.ID, c.tc.ID,
	)...)
	ctx, span := c.d.startSpan(ctx, "runtime.tool.call", trace.WithAttributes(attrs...))
	defer span.End()

	slog.DebugContext(ctx, "Processing tool call", "agent", c.a.Name(), "tool", c.tc.Function.Name, "session_id", c.sess.ID)

	if ctx.Err() != nil {
		span.SetStatus(codes.Ok, c.cancellationMessage(ctx))
		return c.canceled(ctx)
	}

	// After a handoff the model may hallucinate tools it saw earlier in
	// the conversation. Reject unknown tools with an error response so it
	// can self-correct.
	if !c.available {
		slog.WarnContext(ctx, "Tool call for unavailable tool", "agent", c.a.Name(), "tool", c.tc.Function.Name, "session_id", c.sess.ID)
		c.errorResponse(ctx, fmt.Sprintf("Tool '%s' is not available. You can only use the tools provided to you.", c.tc.Function.Name))
		span.SetStatus(codes.Error, "tool not available")
		return CallOutcome{}
	}

	// Pick the executor declared by the resolved tool definition. Names are
	// model-facing identifiers and never grant access to host-owned handlers.
	var runTool func() CallOutcome
	switch {
	case deferredToClient(c.tool):
		runTool = c.deferToClient
	case c.tool.RuntimeHandler != "":
		handler, ok := c.d.Handlers[c.tool.RuntimeHandler]
		if !ok {
			msg := fmt.Sprintf("Runtime handler %q is unavailable.", c.tool.RuntimeHandler)
			c.errorResponse(ctx, msg)
			span.SetStatus(codes.Error, msg)
			return CallOutcome{}
		}
		runTool = func() CallOutcome {
			return c.runHandler(ctx, handler)
		}
	case c.tool.Handler == nil:
		msg := fmt.Sprintf("Tool %q has no handler.", c.tool.Name)
		c.errorResponse(ctx, msg)
		span.SetStatus(codes.Error, msg)
		return CallOutcome{}
	default:
		runTool = func() CallOutcome {
			_, outcome := c.runToolset(ctx)
			return outcome
		}
	}

	outcome := c.approveAndRun(ctx, c.onlyAsBefore(ctx, runTool))
	if outcome.Canceled {
		span.SetStatus(codes.Ok, "tool call canceled by user")
	} else {
		span.SetStatus(codes.Ok, "tool call processed")
	}
	return outcome
}

// onlyAsBefore guards the tool of a call that is run again after it was cut
// off mid-run. The call goes through its hooks again, which may rewrite it
// another way than they did: its tool runs only if it is given what it was
// given the first time. Otherwise the call is reported as interrupted, as
// one that is not safe to run again is.
func (c *call) onlyAsBefore(ctx context.Context, runTool func() CallOutcome) func() CallOutcome {
	if c.ranAs == nil {
		return runTool
	}
	return func() CallOutcome {
		if !sameInvocation(*c.ranAs, c.tc) {
			c.errorResponse(ctx, InterruptedResult)
			return CallOutcome{}
		}
		return runTool()
	}
}

// approveAndRun runs runTool if the configured approval pipeline allows
// it, otherwise records an error or asks the user.
//
// Order: input transforms → mandatory guards → legacy preempt hooks →
// permission rules / safety mode → legacy approval hooks → user confirmation.
// Approval hooks only run when the safety mode asks, not on auto-approved calls.
func (c *call) approveAndRun(ctx context.Context, runTool func() CallOutcome) CallOutcome {
	if outcome, handled := c.transformToolInput(ctx); handled {
		return outcome
	}
	if outcome, handled := c.runToolGuards(ctx, runTool); handled {
		return outcome
	}

	// Stage 1: custom rules + (mode × label) table, then the runtime
	// user's approval.
	decision, canceled := c.decision(ctx)
	if canceled {
		return c.canceled(ctx)
	}

	switch decision.Outcome {
	case OutcomeAllow:
		// A delegation wrapper is safe by itself, but its child can write.
		// Balanced used to route it through the default pre_tool_use lane
		// because the wrapper had no read-only hint. Keep that veto, and an
		// explicit ask, without restoring the automatic prompt.
		if c.tool.Delegation && decision.Reason == ReasonMode && c.sess.GetSafetyPolicy() == session.SafetyPolicyBalanced {
			if outcome, handled := c.consultPreToolUseHook(ctx, runTool); handled {
				return outcome
			}
		}
		c.logAllow(decision)
		c.notifyApproval(ctx, ApprovalDecisionAllow, allowSourceForDecision(decision))
		return runTool()
	case OutcomeDeny:
		slog.DebugContext(ctx, "Tool denied", "tool", c.tc.Function.Name, "source", decision.Source, "session_id", c.sess.ID)
		c.notifyApproval(ctx, ApprovalDecisionDeny, denySourceForDecision(decision))
		c.errorResponse(ctx, denyErrorMessage(decision, c.tc.Function.Name))
		return CallOutcome{}
	case OutcomeAsk:
		if decision.Reason == ReasonChecker {
			// Explicit ask pattern from a checker: skip the hook and
			// prompt the user directly. The user is the source of
			// truth for these calls.
			slog.DebugContext(ctx, "Tool requires confirmation (ask pattern)", "tool", c.tc.Function.Name, "source", decision.Source, "session_id", c.sess.ID)
			return c.askUser(ctx, runTool)
		}
	}

	// Stage 2: the mode said Ask — consult the pre_tool_use hook chain.
	if outcome, handled := c.consultPreToolUseHook(ctx, runTool); handled {
		return outcome
	}

	// Stage 3: legacy default only — read-only tools never prompted
	// before safety modes existed, and sessions that never chose a
	// mode keep that contract. Explicit Strict deliberately does not
	// take this path: the user asked to be prompted for everything, and
	// neither does an Ask from the runtime user's approval.
	if decision.Reason == ReasonMode && legacyReadOnlyAutoApprove(c.sess.GetSafetyPolicy(), c.safetyLabel()) {
		c.notifyApproval(ctx, ApprovalDecisionAllow, ApprovalSourceReadOnlyHint)
		return runTool()
	}
	return c.askUser(ctx, runTool)
}

// decision is what the permission rules and the safety mode decide for
// the call, as the runtime user's approval amends it. It reports whether
// the context was canceled meanwhile: the verdict must not apply then.
func (c *call) decision(ctx context.Context) (PermissionDecision, bool) {
	d := c.d.Approval.decide(ctx, c.approvalRequest(c.permissionDecision()))
	return d, ctx.Err() != nil
}

func (c *call) approvalRequest(d PermissionDecision) ApprovalRequest {
	return ApprovalRequest{Session: c.sess, Tool: c.tool, Call: c.tc, Decision: d}
}

func (c *call) permissionDecision() PermissionDecision {
	var checkers []NamedChecker
	if c.d.Permissions != nil {
		checkers = c.d.Permissions(c.sess)
	}
	return Decide(
		c.sess.GetSafetyPolicy(),
		c.safetyLabel(),
		checkers,
		c.tc.Function.Name,
		c.permissionArgs(),
	)
}

// permissionArgs is the parsed tool input as permission rules see it.
// For command tools the command the handler will actually run is
// mirrored under the canonical "cmd" key, so a `shell:cmd=rm*` rule
// cannot be sidestepped by sending the "command" alias instead.
func (c *call) permissionArgs() map[string]any {
	args := ParseToolInput(c.tc.Function.Arguments)
	if !safety.IsCommandTool(c.tc.Function.Name) {
		return args
	}
	cmd, ok := safety.CommandArg(args)
	if !ok {
		return args
	}
	normalized := maps.Clone(args)
	normalized["cmd"] = cmd
	return normalized
}

// decisionAfterConfirmationWait reports whether a decision settled the
// call while it waited for the confirmation lock, sparing the prompt.
func (c *call) decisionAfterConfirmationWait(ctx context.Context) (PermissionDecision, bool) {
	if !c.mandatoryAsk() && c.preYoloResult != nil && c.preYoloResult.Decision == hooks.DecisionAsk {
		// Even under a preempt-yolo Ask, a session-scoped allow grant that
		// landed while we were blocked on the resume channel (e.g. a
		// concurrent "always allow this tool" decision) is an informed
		// opt-in and takes effect. Mirrors runToolGuards' preempt-Ask exception: the
		// safety mode and the team/config layer stay subordinate.
		if c.sessionPermissionsAllow() {
			return PermissionDecision{Outcome: OutcomeAllow, Reason: ReasonChecker, Source: sessionPermissionsSource}, true
		}
		return PermissionDecision{}, false
	}
	// A mode escalation, grant or denial may have landed while this call
	// was queued behind another confirmation; a mandatory ask still
	// needs the user unless denied. The legacy read-only fast path is
	// deliberately NOT rechecked here: it is static, so a call that
	// reached askUser despite it was explicitly asked about (a hook or
	// ask rule), and that prompt must be honored.
	decision, canceled := c.decision(ctx)
	switch {
	case canceled:
		return decision, false
	case decision.Outcome == OutcomeDeny:
		return decision, true
	case decision.Outcome == OutcomeAllow:
		return decision, !c.mandatoryAsk()
	}
	return decision, false
}

// sessionPermissionsAllow reports whether the session-scoped permission
// layer explicitly allows this call. That layer (sess.Permissions) is
// populated by the interactive "T = always allow this tool" grant and the
// session-permissions API/template — informed, session-scoped opt-ins —
// as opposed to the team/config layer (global settings + agent YAML) and
// the blanket --yolo, both of which the preempt-yolo lane must keep
// guarding.
//
// It is consulted when the preempt-yolo pre_tool_use lane wants to Ask so
// that a grant the user made in response to that safety prompt actually
// takes effect. Deny/Ask patterns in the same layer are honored via
// [permissions.Checker.CheckWithArgs] ordering (Deny > Allow > Ask), so a
// session-level Deny or explicit Ask never yields an allow here.
//
// For the command tools (shell, run_background_job) a matching allow
// pattern is necessary but not sufficient: the generic matcher's
// trailing-* patterns are plain prefix matches, so the "T = always allow
// mkdir*" grant would also cover "mkdir x && rm -rf ~". Silencing a
// safety verdict demands the stricter word-boundary, no-metacharacter
// reading — see commandGrantCoversCall.
func (c *call) sessionPermissionsAllow() bool {
	perms := c.sess.ClonePermissions()
	if perms == nil {
		return false
	}
	args := c.permissionArgs()
	checker := permissions.NewCheckerFromRules(perms.Allow, perms.Ask, perms.Deny)
	if checker.CheckWithArgs(c.tc.Function.Name, args) != permissions.Allow {
		return false
	}
	if safety.IsCommandTool(c.tc.Function.Name) {
		return commandGrantCoversCall(c.tc.Function.Name, perms.Allow, args)
	}
	return true
}

func (c *call) cancellationMessage(ctx context.Context) string {
	switch {
	case errors.Is(context.Cause(ctx), errBatchCanceledByUser):
		return "The tool call was canceled because another tool call in the same batch was canceled by the user."
	case errors.Is(context.Cause(ctx), errBatchStoppedByHook):
		return "The tool call was skipped because a post_tool_use hook signalled run termination."
	default:
		return "The tool call was canceled by the user."
	}
}

func (c *call) cancellationOutcome(ctx context.Context) CallOutcome {
	if errors.Is(context.Cause(ctx), errBatchStoppedByHook) {
		return CallOutcome{}
	}
	return CallOutcome{Canceled: true}
}

// consultPreToolUsePreYolo dispatches the preempt-yolo lane of the
// pre_tool_use hook chain for this call and caches the verdict. The
// preempt lane runs BEFORE the deterministic approval pipeline
// ([Decide], --yolo, permission patterns, the default pre_tool_use
// lane) so a deny/ask verdict here cannot be bypassed by
// auto-approval rules (except an informed session-scoped grant overriding
// an Ask — see [call.sessionPermissionsAllow]). Returns nil when no preempt-yolo entry is
// registered, the hooks dispatcher itself is nil, or the chain
// returned no opinion.
//
// Called from consultMandatoryHooks (via runToolGuards, and again after a
// rewrite via recheckRewrittenInput, which resets the cache). askUser and
// confirmationMetadata read the cached preYoloResult directly: its Decision
// skips permission_request when the lane returned Ask, and its Metadata
// enriches the confirmation event.
func (c *call) consultPreToolUsePreYolo(ctx context.Context) *hooks.Result {
	if c.preYoloComputed {
		return c.preYoloResult
	}
	c.preYoloComputed = true
	if c.d.Hooks == nil {
		return nil
	}
	c.preYoloResult = c.d.Hooks.Dispatch(ctx, c.a, hooks.EventPreToolUsePreYolo, NewHooksInput(c.sess, c.tc))
	return c.preYoloResult
}

// consultPreToolUseHook fires the pre_tool_use hook chain in the
// approval flow, before the user is asked.
//
// Returns (outcome, true) when the hook produced a definitive verdict
// (Deny / Allow / Ask) that the caller should honor; returns
// (zero, false) when no hook is configured or the chain returned no
// opinion, in which case the caller should fall through to the
// read-only hint / user prompt.
//
// UpdatedInput from a hook is applied to c.tc here so every downstream
// path (auto-run, user prompt, runToolset) sees the rewritten
// arguments. Mandatory guards and rules are rechecked after a rewrite.
func (c *call) consultPreToolUseHook(ctx context.Context, runTool func() CallOutcome) (CallOutcome, bool) {
	if c.d.Hooks == nil {
		return CallOutcome{}, false
	}

	result := c.d.Hooks.Dispatch(ctx, c.a, hooks.EventPreToolUse, NewHooksInput(c.sess, c.tc))
	if outcome, canceled := c.hookCanceled(ctx); canceled {
		return outcome, true
	}
	if result == nil {
		return CallOutcome{}, false
	}

	// Apply UpdatedInput first so subsequent paths see the rewritten args.
	changed, err := c.applyHookModifiedInput(result)
	if err != nil {
		slog.WarnContext(ctx, "Failed to marshal modified tool input from hook", "tool", c.tc.Function.Name, "error", err)
	}

	if !result.Allowed {
		c.blockToolHook(ctx, hooks.EventPreToolUse, ApprovalSourcePreToolUseHookDeny, cmp.Or(result.Message, result.DecisionReason))
		return CallOutcome{}, true
	}

	if changed {
		c.rewrittenInputAsk = result.Decision == hooks.DecisionAsk
		// Legacy hooks can rewrite after approval checks. Recheck the actual
		// arguments once, without rerunning transforms or approval helpers.
		if outcome, handled := c.recheckRewrittenInput(ctx, runTool); handled {
			return outcome, true
		}
	}

	switch result.Decision {
	case hooks.DecisionAllow:
		slog.DebugContext(ctx, "Tool auto-approved by pre_tool_use hook", "tool", c.tc.Function.Name, "reason", result.DecisionReason, "session_id", c.sess.ID)
		c.notifyApproval(ctx, ApprovalDecisionAllow, ApprovalSourcePreToolUseHookAllow)
		return runTool(), true
	case hooks.DecisionAsk:
		slog.DebugContext(ctx, "pre_tool_use hook escalated to user", "tool", c.tc.Function.Name, "reason", result.DecisionReason, "session_id", c.sess.ID)
		return c.askUser(ctx, runTool), true
	}
	return CallOutcome{}, false
}

// applyHookModifiedInput replaces arguments with the executor's complete patched input.
func (c *call) applyHookModifiedInput(result *hooks.Result) (bool, error) {
	if result.ModifiedInput == nil {
		return false, nil
	}
	updated, err := json.Marshal(result.ModifiedInput)
	if err != nil {
		return false, err
	}
	// Compare canonical JSON so formatting-only changes don't rerun guards.
	original, err := json.Marshal(ParseToolInput(c.tc.Function.Arguments))
	if err == nil && bytes.Equal(original, updated) {
		c.tc.Function.Arguments = string(updated)
		return false, nil
	}
	c.tc.Function.Arguments = string(updated)
	c.labelComputed = false
	return true, nil
}

// notifyApproval forwards the resolved approval decision to the
// HookDispatcher, when one is configured. Also stamps the decision +
// source on the active runtime.tool.call span so denied / canceled
// calls are visible in trace dashboards (without it, denied tool calls
// are indistinguishable from user-canceled ones at the span level).
func (c *call) notifyApproval(ctx context.Context, decision, source string) {
	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		span.SetAttributes(
			attribute.String("cagent.approval.decision", decision),
			attribute.String("cagent.approval.source", source),
		)
	}
	if c.d.Hooks == nil {
		return
	}
	c.d.Hooks.NotifyApprovalDecision(ctx, c.sess, c.a, c.reportedCall(), decision, source, string(c.safetyLabel().Class))
}

// reportedCall is the call as events, approval hooks and response transforms see it.
func (c *call) reportedCall() tools.ToolCall {
	tc := c.tc
	if c.hideInput {
		tc.Function.Arguments = "{}"
	}
	return tc
}

// quietHookDispatcher is implemented by dispatchers whose events can leave
// out what the hooks said.
type quietHookDispatcher interface {
	DispatchQuiet(ctx context.Context, a *agent.Agent, event hooks.EventType, in *hooks.Input) *hooks.Result
}

// dispatchHook dispatches event for the call. While its input is hidden, the
// events carry no hook text and the log no hook error, which may quote that
// input.
func (c *call) dispatchHook(ctx context.Context, event hooks.EventType, in *hooks.Input) *hooks.Result {
	in.ToolInputHidden = c.hideInput
	if quiet, ok := c.d.Hooks.(quietHookDispatcher); ok && c.hideInput {
		return quiet.DispatchQuiet(ctx, c.a, event, in)
	}
	return c.d.Hooks.Dispatch(ctx, c.a, event, in)
}

// logAllow emits the auto-approval debug log appropriate to the reason
// that produced the [OutcomeAllow] decision.
func (c *call) logAllow(d PermissionDecision) {
	switch d.Reason {
	case ReasonMode:
		slog.Debug("Tool auto-approved by safety mode", "tool", c.tc.Function.Name, "source", d.Source, "session_id", c.sess.ID)
	case ReasonChecker:
		slog.Debug("Tool auto-approved by permissions", "tool", c.tc.Function.Name, "source", d.Source, "session_id", c.sess.ID)
	case ReasonApprover:
		slog.Debug("Tool auto-approved by the runtime's approval", "tool", c.tc.Function.Name, "source", d.Source, "session_id", c.sess.ID)
	}
}

// allowSourceForDecision maps a [PermissionDecision] with [OutcomeAllow]
// onto the corresponding ApprovalSource* constant. Mode decisions
// already carry the constant in Source.
func allowSourceForDecision(d PermissionDecision) string {
	if d.Reason == ReasonMode || d.Reason == ReasonApprover {
		return d.Source
	}
	return allowSourceForChecker(d.Source)
}

// sessionPermissionsSource is the checker source label the runtime
// attaches to the session-scoped permission checker (see
// pkg/runtime.permissionCheckers). It distinguishes interactive /
// session-scoped grants from the team/config layer.
const sessionPermissionsSource = "session permissions"

// allowSourceForChecker maps a checker source label ("session permissions"
// or "permissions configuration") onto the corresponding ApprovalSource*
// allow constant.
func allowSourceForChecker(checkerSource string) string {
	if checkerSource == sessionPermissionsSource {
		return ApprovalSourceSessionPermissionsAllow
	}
	return ApprovalSourceTeamPermissionsAllow
}

// denySourceForChecker mirrors allowSourceForChecker for the deny path.
func denySourceForChecker(checkerSource string) string {
	if checkerSource == sessionPermissionsSource {
		return ApprovalSourceSessionPermissionsDeny
	}
	return ApprovalSourceTeamPermissionsDeny
}

// denySourceForDecision mirrors allowSourceForDecision for the deny
// path: mode decisions (only Restricted denies) already carry the
// ApprovalSource* constant in Source.
func denySourceForDecision(d PermissionDecision) string {
	if d.Reason == ReasonMode || d.Reason == ReasonApprover {
		return d.Source
	}
	return denySourceForChecker(d.Source)
}

// denyErrorMessage renders the tool-error text for an [OutcomeDeny]
// decision. Checker denials name the rule source; a mode denial (only
// the restricted mode denies) explains the fail-closed fallback so the
// model can adapt instead of blindly retrying.
func denyErrorMessage(d PermissionDecision, toolName string) string {
	if d.Reason == ReasonMode {
		return fmt.Sprintf("Tool '%s' is denied by the restricted safety mode: the call is not classified safe, and the mode's fallback denies instead of asking for confirmation.", toolName)
	}
	return fmt.Sprintf("Tool '%s' is denied by %s.", toolName, d.Source)
}

func (c *call) confirmationMutex() *sync.Mutex {
	if c.d.confirmationMu != nil {
		return c.d.confirmationMu
	}
	return &c.d.fallbackConfirmationMu
}

// askUser sends a confirmation event and waits for the user's response
// on the resume channel or for ctx cancellation. Only called when no
// permission rule auto-approved the tool.
//
// permission_request hooks fire first unless a mandatory guard asked, and may short-circuit the prompt
// with an explicit allow or deny verdict; returning nothing falls
// through to the interactive confirmation. The permission_request
// chain is SKIPPED entirely when the preempt-yolo lane of pre_tool_use
// produced an Ask verdict — that's the whole point of the lane
// preempting --yolo, and letting a policy-level permission_request
// hook auto-allow the call would unwind that protection.
func (c *call) askUser(ctx context.Context, runTool func() CallOutcome) CallOutcome {
	// The runtime user's approval may answer instead. A mandatory ask
	// reaches here before the rules: they come with the request.
	answer, answered := c.d.Approval.answer(ctx, c.approvalRequest(c.permissionDecision()))
	if ctx.Err() != nil {
		return c.canceled(ctx)
	}
	if answered {
		if answer.Outcome == OutcomeAllow {
			c.notifyApproval(ctx, ApprovalDecisionAllow, allowSourceForDecision(answer))
			return runTool()
		}
		c.notifyApproval(ctx, ApprovalDecisionDeny, denySourceForDecision(answer))
		c.errorResponse(ctx, denyErrorMessage(answer, c.tc.Function.Name))
		return CallOutcome{}
	}
	var hookMeta map[string]string
	if !c.mandatoryAsk() && (c.preYoloResult == nil || c.preYoloResult.Decision != hooks.DecisionAsk) {
		outcome, handled, meta := c.runPermissionRequestHook(ctx, runTool)
		if handled {
			return outcome
		}
		hookMeta = meta
	}

	// Non-interactive sessions (eval, MCP serve, A2A adapter) have no
	// Resume listener. Blocking on the select below would hang forever.
	// The deterministic safe answer is Deny: nobody is at the keyboard
	// to approve, and an auto-Allow here would bypass whatever rule
	// routed the call to askUser in the first place (a checker
	// ForceAsk, a preempt-yolo Ask, or the default Ask).
	//
	// ToolApproval is the narrow exception: a NonInteractive session that
	// opted into out-of-band confirmation (the A2A INPUT_REQUIRED flow) does
	// have a Resume listener across request boundaries, so it falls through
	// to the confirmation path below. Sub-sessions never set ToolApproval, so
	// background agents and transfer_task keep denying.
	if c.sess.NonInteractive && !c.sess.ToolApproval {
		slog.DebugContext(ctx, "Tool denied: non-interactive session reached askUser", "tool", c.tc.Function.Name, "session_id", c.sess.ID)
		c.notifyApproval(ctx, ApprovalDecisionDeny, ApprovalSourceNonInteractiveDeny)
		c.errorResponse(ctx, fmt.Sprintf("Tool '%s' requires user confirmation but the session is non-interactive.", c.tc.Function.Name))
		return CallOutcome{}
	}

	// ResumeRequest has no tool-call ID, so only one confirmation can be
	// visible and waiting on the shared channel at a time.
	confirmationMu := c.confirmationMutex()
	confirmationMu.Lock()

	decision, settled := c.decisionAfterConfirmationWait(ctx)
	if ctx.Err() != nil {
		confirmationMu.Unlock()
		slog.DebugContext(ctx, "Context cancelled before confirmation", "tool", c.tc.Function.Name, "session_id", c.sess.ID)
		c.notifyApproval(ctx, ApprovalDecisionCanceled, ApprovalSourceContextCanceled)
		c.errorResponse(ctx, c.cancellationMessage(ctx))
		return c.cancellationOutcome(ctx)
	}

	if settled {
		confirmationMu.Unlock()
		if decision.Outcome == OutcomeDeny {
			c.notifyApproval(ctx, ApprovalDecisionDeny, denySourceForDecision(decision))
			c.errorResponse(ctx, denyErrorMessage(decision, c.tc.Function.Name))
			return CallOutcome{}
		}
		c.logAllow(decision)
		c.notifyApproval(ctx, ApprovalDecisionAllow, allowSourceForDecision(decision))
		return runTool()
	}

	slog.DebugContext(ctx, "Tools not approved, waiting for resume", "tool", c.tc.Function.Name, "session_id", c.sess.ID)
	c.prompted = true
	if c.d.PrepareConfirmation != nil {
		c.d.PrepareConfirmation()
	}
	c.em.EmitToolCallConfirmation(c.tc, c.tool, c.a.Name(), c.confirmationMetadata(hookMeta))

	if c.d.Hooks != nil {
		c.d.Hooks.NotifyUserInput(ctx, c.a, c.sess.ID, "tool confirmation")
	}

	select {
	case req := <-c.d.Resume:
		confirmationMu.Unlock()
		return c.handleResume(ctx, req, runTool)
	case <-ctx.Done():
		confirmationMu.Unlock()
		slog.DebugContext(ctx, "Context cancelled while waiting for resume", "tool", c.tc.Function.Name, "session_id", c.sess.ID)
		c.notifyApproval(ctx, ApprovalDecisionCanceled, ApprovalSourceContextCanceled)
		c.errorResponse(ctx, c.cancellationMessage(ctx))
		return c.cancellationOutcome(ctx)
	}
}

// runPermissionRequestHook dispatches the permission_request hook just
// before the runtime would prompt the user for confirmation. The hook
// can short-circuit the prompt by returning permission_decision
// ("allow" or "deny") in hook_specific_output. A bare deny (Decision=
// "block" without permission_decision) is also honoured. Returning
// nothing keeps the existing behaviour and asks the user.
//
// When the hook does not short-circuit (handled=false) it may still
// have contributed key/value metadata for the confirmation prompt; that
// is returned so [call.askUser] can merge it onto the tool's own
// metadata.
func (c *call) runPermissionRequestHook(ctx context.Context, runTool func() CallOutcome) (outcome CallOutcome, handled bool, metadata map[string]string) {
	if c.d.Hooks == nil {
		return CallOutcome{}, false, nil
	}

	toolName := c.tc.Function.Name
	result := c.d.Hooks.Dispatch(ctx, c.a, hooks.EventPermissionRequest, &hooks.Input{
		SessionID:    c.sess.ID,
		ToolName:     toolName,
		ToolUseID:    c.tc.ID,
		ToolInput:    ParseToolInput(c.tc.Function.Arguments),
		SafetyPolicy: string(c.sess.GetSafetyPolicy()),
	})
	if outcome, canceled := c.hookCanceled(ctx); canceled {
		return outcome, true, nil
	}
	if result == nil {
		return CallOutcome{}, false, nil
	}

	if !result.Allowed {
		c.blockToolHook(ctx, hooks.EventPermissionRequest, ApprovalSourcePermissionRequestHookDeny, result.Message)
		return CallOutcome{}, true, nil
	}

	if result.PermissionAllowed {
		slog.DebugContext(ctx, "Tool auto-approved by permission_request hook", "tool", toolName, "session_id", c.sess.ID, "reason", result.DecisionReason)
		c.notifyApproval(ctx, ApprovalDecisionAllow, ApprovalSourcePermissionRequestHookAllow)
		return runTool(), true, nil
	}

	return CallOutcome{}, false, result.Metadata
}

// confirmationMetadata merges the tool's static metadata (set by the
// toolset) with the per-call metadata contributed by permission_request,
// the runtime's own safety label, and the preempt-yolo lane of
// pre_tool_use and tool_guard. Merge order — and therefore key-clash precedence — is:
//
//	tool static < permission_request < safety label < pre_tool_use (preempt_yolo) < tool_guard
//
// The runtime's classification (safety_label, blast_radius, category,
// reason) outranks a policy-level permission_request hook so the
// prompt's security badges can't be silently rewritten; a user-authored
// preempt hook outranks the runtime because it carries a more specific,
// security-critical verdict for this call.
func (c *call) confirmationMetadata(permissionMeta map[string]string) map[string]string {
	var preemptMeta map[string]string
	if c.preYoloResult != nil {
		preemptMeta = c.preYoloResult.Metadata
	}
	labelMeta := c.safetyLabel().Metadata()
	merged := make(map[string]string, len(c.tool.Metadata)+len(permissionMeta)+len(labelMeta)+len(preemptMeta))
	maps.Copy(merged, c.tool.Metadata)
	maps.Copy(merged, permissionMeta)
	maps.Copy(merged, labelMeta)
	maps.Copy(merged, preemptMeta)
	if c.guardResult != nil {
		maps.Copy(merged, c.guardResult.Metadata)
	}
	return merged
}

// handleResume applies the user's confirmation decision: run the tool
// (with optional session/tool-wide approval persistence) or emit a
// rejection error response.
func (c *call) handleResume(ctx context.Context, req ResumeRequest, runTool func() CallOutcome) CallOutcome {
	approved, source := resumeVerdict(ctx, c.sess, req, c.tc.Function.Name)
	switch {
	case approved:
		c.notifyApproval(ctx, ApprovalDecisionAllow, source)
		return runTool()
	case source == ApprovalSourceUserRejected:
		c.notifyApproval(ctx, ApprovalDecisionDeny, source)
		msg := "The user rejected the tool call."
		if reason := strings.TrimSpace(req.Reason); reason != "" {
			msg += " Reason: " + reason
		}
		c.errorResponse(ctx, msg)
	}
	return CallOutcome{}
}

// resumeVerdict interprets a user's confirmation response, applying the
// session-scoped side effects the approving variants carry (safety-mode
// opt-in, "always allow this tool"). It returns whether the action may
// proceed and the ApprovalSource* constant that describes the decision.
//
// An unknown resume type reports "not approved" with an empty source, which
// callers treat as "no verdict": the pending action is dropped without a
// rejection message, matching the pre-refactor switch's default branch.
func resumeVerdict(ctx context.Context, sess *session.Session, req ResumeRequest, toolName string) (approved bool, source string) {
	switch NormalizeResumeType(req.Type) {
	case ResumeTypeApprove:
		slog.DebugContext(ctx, "Resume signal received, approving tool", "tool", toolName, "session_id", sess.ID)
		return true, ApprovalSourceUserApproved
	case ResumeTypeApproveBalanced:
		slog.DebugContext(ctx, "Resume signal received, opting into balanced", "tool", toolName, "session_id", sess.ID)
		sess.SetSafetyPolicy(session.SafetyPolicyBalanced)
		return true, ApprovalSourceUserApprovedBalanced
	case ResumeTypeApproveAutonomous:
		slog.DebugContext(ctx, "Resume signal received, opting into autonomous", "tool", toolName, "session_id", sess.ID)
		sess.SetSafetyPolicy(session.SafetyPolicyAutonomous)
		return true, ApprovalSourceUserApprovedAutonomous
	case ResumeTypeApproveTool:
		approvedTool := cmp.Or(req.ToolName, toolName)
		sess.AppendPermissionAllow(approvedTool)
		slog.DebugContext(ctx, "Resume signal received, approving tool permanently", "tool", approvedTool, "session_id", sess.ID)
		return true, ApprovalSourceUserApprovedTool
	case ResumeTypeReject:
		slog.DebugContext(ctx, "Resume signal received, rejecting tool", "tool", toolName, "session_id", sess.ID, "reason", req.Reason)
		return false, ApprovalSourceUserRejected
	}
	return false, ""
}

// RunOutOfBand uses the same approval and hook pipeline as a model call,
// without writing an unmatched tool response into the conversation.
func (d *Dispatcher) RunOutOfBand(ctx context.Context, sess *session.Session, tc tools.ToolCall, tool tools.Tool, em Emitter) (*tools.ToolCallResult, error) {
	c := &call{d: d, sess: sess, em: em, a: d.AgentFor(sess), tc: tc, tool: tool, available: true, outOfBand: true}
	var result *tools.ToolCallResult
	outcome := c.approveAndRun(ctx, func() CallOutcome {
		var ran CallOutcome
		result, ran = c.runToolset(ctx)
		return ran
	})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if outcome.StopRun {
		return nil, errors.New("tool call stopped by hook")
	}
	if result == nil {
		return nil, tools.ErrConfirmationDenied
	}
	return result, nil
}

// runToolset executes a tool from an agent's toolset (MCP, filesystem, ...),
// surrounding the call with the post-tool-use hook. The pre-tool-use
// hook fires earlier in [call.approveAndRun] (so an LLM-judge can
// short-circuit the user prompt); by the time we get here, any
// argument rewrite the hook requested has already been applied to
// c.tc. The post-tool-use hook may signal run termination via its
// returned [CallOutcome].
func (c *call) runToolset(ctx context.Context) (*tools.ToolCallResult, CallOutcome) {
	c.hookFollows = c.d.Hooks != nil
	res, nestedStop := c.invoke(ctx, func(ctx context.Context) (*tools.ToolCallResult, time.Duration, error) {
		res, err := c.tool.Handler(ctx, c.tc, callRuntime{c})
		return res, 0, err
	})
	if nestedStop != nil {
		return res, CallOutcome{StopRun: true, StopMessage: nestedStop.Message}
	}

	stop, msg := c.postHook(ctx, res)
	return res, CallOutcome{StopRun: stop, StopMessage: msg}
}

// runHandler executes a runtime-managed tool handler. post_tool_use does not
// fire for runtime-managed handlers — they're internal plumbing, not user-
// configurable tools. The approval-phase hooks and tool_response_transform
// still do.
func (c *call) runHandler(ctx context.Context, handler ToolHandler) CallOutcome {
	_, stop := c.invoke(ctx, func(ctx context.Context) (*tools.ToolCallResult, time.Duration, error) {
		start := time.Now()
		res, err := handler(ctx, c.sess, c.tc, callRuntime{c})
		return res, time.Since(start), err
	})
	if stop != nil {
		return CallOutcome{StopRun: true, StopMessage: stop.Message}
	}
	return CallOutcome{}
}

// callRuntime is the [tools.Runtime] handed to tool handlers. It carries only
// per-call state (no context); every method takes ctx from the caller, so
// handles held by background work stay valid after the tool call returns.
type callRuntime struct {
	c *call
}

func (r callRuntime) AgentName() string {
	if r.c == nil || r.c.a == nil {
		return ""
	}
	return r.c.a.Name()
}

func (r callRuntime) EmitOutput(ctx context.Context, output string) {
	output = r.c.applyToolResponseTransform(ctx, output, false)
	r.c.em.EmitToolCallOutput(r.c.tc.ID, r.c.tool, output, r.c.a.Name())
}

// RunTool reports a nested invocation without recording a model-facing response.
func (r callRuntime) RunTool(ctx context.Context, tc tools.ToolCall, tool tools.Tool) (*tools.ToolCallResult, error) {
	c := &call{
		d: r.c.d, sess: r.c.sess, em: r.c.em, a: r.c.a,
		tc: tc, tool: tool, available: true, outOfBand: true,
	}
	// The session store keeps what a todo call writes: transform its input as
	// the agent's, so redact_secrets scrubs a value the script computed. No
	// event has carried that input yet: a denial reports the call without it.
	if tool.Category == "todo" {
		c.hideInput = true
		if _, blocked := c.transformToolInput(ctx); blocked {
			return tools.ResultError(c.lastError), nil
		}
		c.hideInput = false
	}
	c.em.EmitToolCall(c.tc, tool, c.a.Name())
	result, err := tool.Handler(ctx, c.tc, callRuntime{c})
	response := tools.ToolCallResult{}
	if err != nil {
		response = *tools.ResultError(err.Error())
	} else if result != nil {
		response = *result
	}
	response.Output, response.Meta, response.Documents = c.transformToolResult(ctx, response.Output, response.IsError, response.Meta, response.Documents)
	c.em.EmitToolCallResponse(c.tc.ID, tool, &response, response.Output, c.a.Name())
	return result, err
}

func (r callRuntime) AppendThought(ctx context.Context, owner any, thought string) ([]string, error) {
	if r.c.d.AppendThought == nil {
		return nil, errors.New("think scratchpad unavailable in this runtime")
	}
	return r.c.d.AppendThought(ctx, owner, thought)
}

func (r callRuntime) UpdateTodoList(ctx context.Context, owner any, update func(todo.List) (todo.List, error)) (todo.List, error) {
	if r.c.d.TodoLists == nil {
		return todo.List{}, errors.New("todo lists unavailable in this runtime")
	}
	r.c.holdTodoOrder()
	return r.c.d.TodoLists.UpdateTodoList(ctx, owner, update)
}

func (r callRuntime) ReadTodoList(ctx context.Context, owner any) (todo.List, error) {
	if r.c.d.TodoLists == nil {
		return todo.List{}, errors.New("todo lists unavailable in this runtime")
	}
	r.c.holdTodoOrder()
	return r.c.d.TodoLists.ReadTodoList(ctx, owner)
}

// holdTodoOrder keeps the batch's other calls off the todo lists until this
// call's result is recorded. A nested call records none.
func (c *call) holdTodoOrder() {
	c.todoOrderMu.Lock()
	defer c.todoOrderMu.Unlock()
	if c.outOfBand || c.todoOrderHeld || c.todoOrderDone {
		return
	}
	c.d.todoOrder.Lock()
	c.todoOrderHeld = true
}

func (c *call) releaseTodoOrder() {
	c.todoOrderMu.Lock()
	defer c.todoOrderMu.Unlock()
	if c.todoOrderHeld {
		c.d.todoOrder.Unlock()
		c.todoOrderHeld = false
	}
	c.todoOrderDone = true
}

func (r callRuntime) Recall(ctx context.Context, message string) error {
	if r.c.d.Recall == nil {
		return tools.ErrRecallNotSupported
	}
	return r.c.d.Recall(ctx, r.c.sess, r.c.a, message)
}

// ConfirmAndRun gates an action the running tool has to perform on the user's
// machine behind the same approval pipeline as a real tool call. See [Gate].
func (r callRuntime) ConfirmAndRun(ctx context.Context, run tools.ConfirmedRun, exec func(context.Context, tools.ConfirmedRun) (string, error)) (string, error) {
	return r.gate().ConfirmAndRun(ctx, run, exec)
}

func (r callRuntime) CheckSkillContent(ctx context.Context, content tools.SkillContent) error {
	return CheckSkillContent(ctx, r.c.d.Hooks, r.c.a, r.c.sess.ID, content)
}

func (r callRuntime) gate() *Gate {
	return &Gate{
		Sess:                r.c.sess,
		Agent:               r.c.a,
		Emitter:             r.c.em,
		Resume:              r.c.d.Resume,
		PrepareConfirmation: r.c.d.PrepareConfirmation,
		Hooks:               r.c.d.Hooks,
		Permissions:         r.c.d.Permissions,
		Approval:            r.c.d.Approval,
		Mu:                  r.c.confirmationMutex(),
	}
}

func (r callRuntime) Supports(capability tools.Capability) bool {
	switch capability {
	case tools.CapabilityOutput:
		return true
	case tools.CapabilityRecall:
		return r.c.d.Recall != nil
	case tools.CapabilityTodoLists:
		return r.c.d.TodoLists != nil
	}
	return false
}

// invoke is the common pipeline shared by toolset tools and runtime-
// managed handlers: tracing, event emission, telemetry, error
// translation, and session message persistence. It is the only place a
// model-requested tool call runs; nested RunTool invocations and Gate
// actions run outside it.
func (c *call) invoke(ctx context.Context, exec func(ctx context.Context) (*tools.ToolCallResult, time.Duration, error)) (*tools.ToolCallResult, *StopRunError) {
	attrs := []attribute.KeyValue{
		attribute.String(genai.AttrOperationName, genai.OperationExecuteTool),
		attribute.String(genai.AttrToolName, c.tc.Function.Name),
		attribute.String(genai.AttrToolType, "function"),
		attribute.String(genai.AttrToolCallID, c.tc.ID),
		attribute.String(genai.AttrAgentName, c.a.Name()),
		attribute.String(genai.AttrAgentNameRuntime, c.a.Name()),
		attribute.String(genai.AttrConversationID, c.sess.ID),
	}
	attrs = append(attrs, genai.LegacyToolAttributes(
		c.tc.Function.Name, string(c.tc.Type), c.a.Name(), c.sess.ID, c.tc.ID,
	)...)
	ctx, span := c.d.startSpan(ctx, genai.OperationExecuteTool+" "+c.tc.Function.Name,
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attrs...),
	)
	defer span.End()

	// gen_ai.tool.call.arguments capture is gated on the same opt-in as
	// chat content (`OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT`)
	// because tool arguments commonly carry the same PII / secrets as the
	// chat history that produced them (file paths, API tokens, prompts).
	if genai.IsContentCaptureEnabled() && c.tc.Function.Arguments != "" {
		span.SetAttributes(attribute.String(genai.AttrToolCallArguments, c.tc.Function.Arguments))
	}

	c.em.EmitToolCall(c.tc, c.tool, c.a.Name())

	res, duration, err := c.journalStart(ctx, exec)
	telemetry.RecordToolCall(ctx, c.tc.Function.Name, c.sess.ID, c.a.Name(), duration, err)

	var stop *StopRunError
	if errors.As(err, &stop) {
		res = tools.ResultError(stop.Error())
		err = nil
		// The run stops on this result: no hook follows it.
		c.hookFollows = false
	}
	if err != nil {
		res = c.translateError(ctx, span, err)
	} else {
		span.SetStatus(codes.Ok, "tool handler completed")
		slog.DebugContext(ctx, "Tool call completed", "tool", c.tc.Function.Name, "output_length", len(res.Output))
	}

	// tool_response_transform fires here — BEFORE event emission, the
	// chat-message record, and the post_tool_use hook input — so any
	// rewrite (e.g. the redact_secrets builtin scrubbing tool output)
	// reaches every downstream consumer in one shot. The dispatch is
	// only paid when at least one hook is configured for the event, so
	// agents that haven't opted into output rewriting take the cheap
	// path through Dispatch's `exec.Has(event)` short-circuit.
	res.Output, res.Meta, res.Documents = c.transformToolResult(ctx, res.Output, res.IsError, res.Meta, res.Documents)

	// gen_ai.tool.call.result captures the post-transform output so the
	// span matches what the LLM actually saw on the next turn (any
	// redact_secrets / scrubber rewrite is reflected). Same content-capture
	// gating as arguments above.
	if genai.IsContentCaptureEnabled() && res != nil && res.Output != "" {
		span.SetAttributes(attribute.String(genai.AttrToolCallResult, res.Output))
	}

	c.em.EmitToolCallResponse(c.tc.ID, c.tool, res, res.Output, c.a.Name())
	if !c.outOfBand {
		c.recordToolResponse(ctx, res)
	}
	return res, stop
}

// applyToolResponseTransform fires [hooks.EventToolResponseTransform]
// for the supplied tool response payload and returns either the
// hook-supplied rewrite or payload unchanged.
//
// isError is forwarded as [hooks.Input.ToolError] so handlers can tell
// a real result apart from a synthesised dispatcher error response
// (validation failure, user rejection, post_tool_use block) without
// having to look at the tool name.
//
// The dispatch happens before any state-mutating step — emission,
// record, post_tool_use — so a single rewrite covers the UI feed,
// the persisted session file, the input the post_tool_use hook sees,
// and the messages going to the next LLM call.
func (c *call) applyToolResponseTransform(ctx context.Context, payload string, isError bool) string {
	output, _, _ := c.transformToolResult(ctx, payload, isError, nil, nil)
	return output
}

// transformToolResult fires [hooks.EventToolResponseTransform] and returns
// the hook-supplied rewrites for the textual output, the display metadata,
// and the inline document attachments. Documents ride through the transform
// because emission and recordToolResponse both read them off the result:
// skipping them leaks attachment text (MCP inline-text resources) verbatim
// into the event stream and the persisted session.
func (c *call) transformToolResult(ctx context.Context, payload string, isError bool, meta any, documents []tools.DocumentContent) (output string, transformedMeta any, transformedDocuments []tools.DocumentContent) {
	defer func() {
		output = builtins.BoundToolResult(c.tool.Category, c.tool.Name, output, "The full result was not saved by the output limiter; narrow the tool query to retrieve the part you need.")
	}()
	if meta != nil {
		if _, err := json.Marshal(meta); err != nil {
			// Invalid display data must not prevent hooks from scrubbing the textual output.
			meta = nil
		}
	}
	if c.d.Hooks == nil {
		return payload, meta, documents
	}
	in := NewPostToolHooksInput(c.sess, c.reportedCall(), &tools.ToolCallResult{Output: payload, IsError: isError, Meta: meta})
	in.ToolCategory = c.tool.Category
	in.ToolDocuments = documents
	result := c.dispatchHook(ctx, hooks.EventToolResponseTransform, in)
	// A canceled hook can discard its rewrite; never fall back to the untransformed payload.
	if ctx.Err() != nil {
		return c.cancellationMessage(ctx), nil, nil
	}
	if result == nil {
		return payload, meta, documents
	}
	if result.UpdatedToolResultMeta != nil {
		meta = result.UpdatedToolResultMeta
	}
	if result.UpdatedToolResponse != nil {
		payload = *result.UpdatedToolResponse
	}
	if result.UpdatedToolDocuments != nil {
		documents = result.UpdatedToolDocuments
	}
	return payload, meta, documents
}

// translateError converts a tool-handler error into a [tools.ToolCallResult]
// suitable for the conversation, while annotating the span. Context-cancel
// errors are reported as user cancellation (Ok status); everything else is
// recorded as an error.
func (c *call) translateError(ctx context.Context, span trace.Span, err error) *tools.ToolCallResult {
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		msg := c.cancellationMessage(ctx)
		slog.DebugContext(ctx, "Tool handler canceled by context", "tool", c.tc.Function.Name, "agent", c.a.Name(), "session_id", c.sess.ID)
		span.SetStatus(codes.Ok, msg)
		return tools.ResultError(msg)
	}
	if errors.Is(err, tools.ErrCallTimeout) {
		// The call site (mcp.Toolset.callTool) already logged the WARN and
		// span event for the timeout itself; avoid a duplicate RecordError.
		span.SetStatus(codes.Error, "tool call timed out")
		return tools.ResultError(err.Error())
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, "tool handler error")
	slog.ErrorContext(ctx, "Error calling tool", "tool", c.tc.Function.Name, "error", err)
	return tools.ResultError(fmt.Sprintf("Error calling tool: %v", err))
}

// recordToolResponse builds the chat message for a successful (or
// error-translated) tool result and adds it to the session.
func (c *call) recordToolResponse(ctx context.Context, res *tools.ToolCallResult) {
	// Tool response content must not be empty for API compatibility.
	content := res.Output
	if strings.TrimSpace(content) == "" {
		content = "(no output)"
	}

	msg := chat.Message{
		Role:           chat.MessageRoleTool,
		Content:        content,
		ToolCallID:     c.tc.ID,
		IsError:        res.IsError,
		ToolResultMeta: res.Meta,
		CreatedAt:      time.Now().Format(time.RFC3339),
	}

	if len(res.Images) > 0 || len(res.Documents) > 0 {
		msg.MultiContent = chat.BuildToolResultMultiContent(content, res.Images, res.Documents)
	}

	c.addMessage(ctx, &msg, res)
}

// postHook fires the post-tool-use hook. SystemMessage emission is the
// [HookDispatcher]'s responsibility. A terminating verdict
// (decision="block" / continue=false / exit 2) is propagated via the
// (stop, message) return. The tool result is forwarded to the hook so
// post_tool_use handlers can inspect ToolResponse / ToolError.
func (c *call) postHook(ctx context.Context, res *tools.ToolCallResult) (stop bool, message string) {
	if c.d.Hooks == nil {
		return false, ""
	}
	result := c.d.Hooks.Dispatch(ctx, c.a, hooks.EventPostToolUse, NewPostToolHooksInput(c.sess, c.tc, res))
	if result == nil || result.Allowed {
		return false, ""
	}
	return true, result.Message
}

// deferToClient hands the call to the client application, which answers it
// in a later run: no result is recorded.
func (c *call) deferToClient() CallOutcome {
	c.em.EmitToolCall(c.tc, c.tool, c.a.Name())
	return CallOutcome{}
}

func (c *call) startOutOfBand() {
	if c.started {
		return
	}
	c.started = true
	c.em.EmitToolCall(c.tc, c.tool, c.a.Name())
}

// errorResponse appends an error tool-response to the session and emits
// the corresponding events. Used by validation, rejection, hook-block,
// and cancellation paths.
//
// The synthesised message is run through tool_response_transform like
// every other tool response so a configured rewriter (e.g. redact_secrets
// scrubbing user-supplied rejection reasons or hook-supplied block
// messages that quote tool input) sees the same payload the runtime
// would otherwise emit and persist.
func (c *call) errorResponse(ctx context.Context, errorMsg string) {
	errorMsg = c.applyToolResponseTransform(ctx, errorMsg, true)
	c.lastError = errorMsg
	if c.outOfBand {
		if !c.prompted {
			return
		}
		c.startOutOfBand()
	}
	c.em.EmitToolCallResponse(c.tc.ID, c.tool, tools.ResultError(errorMsg), errorMsg, c.a.Name())
	if c.outOfBand {
		return
	}
	c.addMessage(ctx, &chat.Message{
		Role:       chat.MessageRoleTool,
		Content:    errorMsg,
		ToolCallID: c.tc.ID,
		IsError:    true,
		CreatedAt:  time.Now().Format(time.RFC3339),
	}, nil)
}

// addMessage records msg in the session and emits MessageAdded.
// addMessage puts the call's result in the session. res is what the tool
// returned, for the hook that follows; it is nil for a result the dispatcher
// made up itself.
func (c *call) addMessage(ctx context.Context, msg *chat.Message, res *tools.ToolCallResult) {
	agentMsg := session.NewAgentMessage(c.a.Name(), msg)
	record := func() {
		c.em.AddMessage(ctx, c.sess, agentMsg, c.a.Name())
		c.releaseTodoOrder()
	}
	switch {
	case c.d.Journal == nil:
		record()
	case c.hookFollows && res != nil:
		// The hook is given the output, not the media that came with it.
		forHook := &tools.ToolCallResult{Output: res.Output, IsError: res.IsError, Meta: res.Meta}
		c.note(c.d.Journal.CallRecorded(ctx, c.tc.ID, forHook, record))
	default:
		// Nothing follows this result but the call's outcome: both are
		// noted in one step, once the outcome is known.
		earlier := c.record
		c.record = func() {
			if earlier != nil {
				earlier()
			}
			record()
		}
	}
}

// journalStart runs the call's tool once the journal knows it is about to.
// A tool the journal could not take note of does not run.
func (c *call) journalStart(ctx context.Context, exec func(ctx context.Context) (*tools.ToolCallResult, time.Duration, error)) (*tools.ToolCallResult, time.Duration, error) {
	if c.d.Journal == nil {
		return exec(ctx)
	}
	// A run that was cancelled since the call was approved notes nothing
	// more. Its tool must not run unnoted: it would run a second time when
	// the run is taken up.
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if err := c.d.Journal.CallStarted(ctx, c.tc.ID, c.tc); err != nil {
		c.note(err)
		return nil, 0, fmt.Errorf("the tool was not run: %w", err)
	}
	return exec(ctx)
}

// startSpan wraps Tracer.Start; a nil tracer is a no-op so callers don't
// need a guard.
func (d *Dispatcher) startSpan(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if d.Tracer == nil {
		return ctx, trace.SpanFromContext(ctx)
	}
	return d.Tracer.Start(ctx, name, opts...)
}
