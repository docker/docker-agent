// Package hooks provides lifecycle hooks for agent tool execution.
// Hooks allow users to run shell commands or in-process Go functions at
// various points during the agent's execution lifecycle, providing
// deterministic control over agent behavior.
package hooks

import (
	"encoding/json"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/modelinfo"
	"github.com/docker/docker-agent/pkg/tools"
)

// EventType identifies a hook event.
type EventType string

const (
	// EventSkillContentGuard checks raw skill text before expansion or delivery.
	EventSkillContentGuard EventType = "skill_content_guard"
	// EventPromptFileGuard checks prompt-file instructions before storage or use.
	EventPromptFileGuard EventType = "prompt_file_guard"
	// EventPreToolUse fires before a tool call. Can allow/deny/modify it.
	EventPreToolUse EventType = "pre_tool_use"
	// EventPostToolUse fires after a tool completes — both success and
	// failure. The result is delivered in [Input.ToolResponse]; failed
	// calls carry an is_error flag and any error text. Returning
	// decision="block" (or continue=false / exit code 2) stops the run
	// loop after the current tool batch — useful for circuit-breaker
	// patterns like a tool-call loop detector.
	EventPostToolUse EventType = "post_tool_use"
	// EventPermissionRequest fires just before the runtime would prompt
	// the user to confirm a tool call (i.e. when neither --yolo nor a
	// permissions rule short-circuited the decision and the tool is not
	// read-only). The hook can short-circuit the prompt by returning
	// [HookSpecificOutput.PermissionDecision] = "allow" (sets
	// [Result.PermissionAllowed] true — the runtime invokes the tool
	// without asking) or "deny" (sets [Result.Allowed] false — the
	// runtime rejects the tool with the hook's reason). Returning
	// nothing falls through to the interactive confirmation.
	//
	// Unlike pre_tool_use — where allow is the implicit default and only
	// deny carries new information — here allow is the explicit
	// auto-approve verdict; that asymmetry is why permission_request
	// has its own [Result.PermissionAllowed] flag separate from
	// [Result.Allowed].
	EventPermissionRequest EventType = "permission_request"
	// EventSessionStart fires when a session begins or resumes.
	EventSessionStart EventType = "session_start"
	// EventUserPromptSubmit fires once per user prompt, after the user
	// has submitted their message and before the first model call of
	// the turn. Returning decision="block" (or continue=false / exit
	// code 2) stops the run loop before the model is invoked.
	// AdditionalContext is spliced into the conversation as a transient
	// system message for that turn only.
	EventUserPromptSubmit EventType = "user_prompt_submit"
	// EventUserSteeringMessagesSubmit fires once each time the runtime
	// drains the steering queue and appends the queued user messages to
	// the session — messages the user submitted while the agent was
	// already busy (mid-turn, after the model stopped, or while idle
	// before the first model call). The drained messages are delivered
	// in [Input.SteeringMessages]. Returning decision="block" (or
	// continue=false / exit code 2) stops the run loop. AdditionalContext
	// is spliced into the conversation as a transient system message for
	// the steered turn only — the same transient treatment as
	// user_prompt_submit, never persisted to the session.
	EventUserSteeringMessagesSubmit EventType = "user_steering_messages_submit"
	// EventUserFollowupSubmit fires once each time the runtime dequeues a
	// follow-up message at the end of a turn and starts a fresh turn for
	// it. Follow-ups are user messages queued for end-of-turn processing
	// (the FollowUp API / queue), distinct from mid-turn steering: the
	// model sees them as fresh input, not an interruption. The follow-up
	// text is delivered in [Input.Prompt]. Returning decision="block" (or
	// continue=false / exit code 2) stops the run loop. AdditionalContext
	// is spliced into the conversation as a transient system message for
	// the follow-up turn only — the same transient treatment as
	// user_prompt_submit, never persisted to the session.
	EventUserFollowupSubmit EventType = "user_followup_submit"
	// EventTurnStart fires at the start of every agent turn (each model
	// call). AdditionalContext is injected transiently and never persisted.
	EventTurnStart EventType = "turn_start"
	// EventTurnEnd fires once per agent turn (each model call) when the
	// turn finishes — symmetric to [EventTurnStart]. It runs no matter
	// why the turn ended: a normal stop, an error, a hook-driven
	// shutdown, the loop detector, or context cancellation. The reason
	// is reported in [Input.Reason] using one of the turnEndReason*
	// constants in the runtime package ("normal", "continue",
	// "steered", "error", "canceled", "hook_blocked",
	// "loop_detected"). Observational; output is ignored.
	EventTurnEnd EventType = "turn_end"
	// EventBeforeLLMCall fires immediately before each model call.
	// Returning decision="block" (or continue=false / exit code 2)
	// stops the run loop before the model is invoked — useful for hard
	// budget guards. Use turn_start to contribute system messages;
	// this event's AdditionalContext is not consumed.
	EventBeforeLLMCall EventType = "before_llm_call"
	// EventAfterLLMCall fires immediately after a successful model call,
	// before the response is recorded. Failed calls fire EventOnError.
	// The Input carries the response text in [Input.StopResponse]
	// (matching the stop event), the model that produced it in
	// [Input.ModelID], and per-turn billing data in [Input.Usage] and
	// [Input.Cost] so sidecar cost ledgers can record per-call spend
	// from the payload alone, without subscribing to the runtime event
	// channel.
	EventAfterLLMCall EventType = "after_llm_call"
	// EventSessionEnd fires when a session terminates.
	EventSessionEnd EventType = "session_end"
	// EventPreCompact fires just before the runtime compacts the session
	// transcript. The trigger is reported in [Input.Source]: "manual",
	// "auto", "overflow", or "tool_overflow". Returning decision="block"
	// (or continue=false / exit code 2) cancels the compaction.
	// AdditionalContext is appended to the compaction prompt and lets
	// the hook steer the summary without modifying the agent's instruction.
	EventPreCompact EventType = "pre_compact"
	// EventSubagentStop fires when a sub-agent (transferred task,
	// background agent, skill sub-session) finishes. The sub-agent's
	// name is in [Input.AgentName] and its final assistant message in
	// [Input.StopResponse].
	EventSubagentStop EventType = "subagent_stop"
	// EventOnUserInput fires when the agent needs input from the user.
	EventOnUserInput EventType = "on_user_input"
	// EventStop fires when the model finishes its response.
	EventStop EventType = "stop"
	// EventNotification fires when the agent emits a notification.
	EventNotification EventType = "notification"
	// EventOnError fires when the runtime hits an error during a turn.
	EventOnError EventType = "on_error"
	// EventOnMaxIterations fires when the runtime reaches its max_iterations limit.
	EventOnMaxIterations EventType = "on_max_iterations"
	// EventOnAgentSwitch fires whenever the runtime moves the active
	// agent to a new one — either delegating a task (transfer_task),
	// handing off the conversation (handoff), routing a configured
	// forced handoff (force_handoff), or returning to the caller after
	// a transferred task completes. Observational; useful for audit,
	// transcript, and metrics pipelines that track which agent ran
	// which tools without subscribing to the runtime event channel.
	EventOnAgentSwitch EventType = "on_agent_switch"
	// EventOnSessionResume fires when the user explicitly approves the
	// runtime to continue past its configured max_iterations limit.
	// Observational; useful for alerting on extended-runtime sessions
	// or for pipelines that bill / quota-track per resume.
	EventOnSessionResume EventType = "on_session_resume"
	// EventOnToolApprovalDecision fires after the runtime's tool
	// approval chain (yolo / permissions / readonly / ask) has resolved
	// a verdict for a tool call, before the call is executed (for
	// allow) or its error response is recorded (for deny / canceled).
	// Observational; gives audit pipelines a single, structured "who
	// approved what" record without re-implementing the chain.
	EventOnToolApprovalDecision EventType = "on_tool_approval_decision"
	// EventBeforeCompaction fires immediately before a session compaction
	// runs. The hook can:
	//   - veto the compaction by returning Decision == "block" (the runtime
	//     skips compaction entirely);
	//   - replace the LLM-generated summary by returning a non-empty
	//     [HookSpecificOutput.Summary] (the runtime applies that summary
	//     verbatim and skips the model call).
	// The Input carries [Input.InputTokens], [Input.OutputTokens],
	// [Input.ContextLimit] and [Input.CompactionReason] ("threshold",
	// "overflow", or "manual") so handlers can decide based on real
	// session pressure.
	//
	// [Input.ContextLimit] may be 0 when the model definition is
	// unavailable (e.g. an unknown model ID); hooks should treat 0 as
	// "unknown" rather than as a real limit.
	//
	// Hook authors should be cautious about denying when
	// CompactionReason == "overflow": the runtime is recovering from a
	// context-overflow error. A denial here means the next LLM call will
	// hit the same overflow; the runtime allows at most one
	// retry-with-compaction (see maxOverflowCompactions in loop.go), so a
	// second denial fails the turn and surfaces the overflow as an Error
	// event.
	EventBeforeCompaction EventType = "before_compaction"
	// EventAfterCompaction fires after a session compaction completes
	// successfully (a summary was applied to the session). The Input
	// carries the produced [Input.Summary] together with the
	// *pre-compaction* [Input.InputTokens] / [Input.OutputTokens] (what
	// was summarized) so observability handlers can naturally express
	// "compacted from X to Y". The post-compaction counts are reflected
	// in the next runtime token-usage event. AfterCompaction is purely
	// observational; output is ignored.
	EventAfterCompaction EventType = "after_compaction"
	// EventToolResponseTransform fires between a tool's exec and the
	// runtime's emission/record of the response. Hooks may rewrite the
	// tool's textual output by setting
	// [HookSpecificOutput.UpdatedToolResponse]; the runtime applies the
	// rewrite before the response is emitted, recorded, fed to the
	// post_tool_use hook, or sent to the LLM on the next turn. This is
	// the symmetric counterpart of pre_tool_use's UpdatedInput, applied
	// to tool RESULTS instead of tool ARGUMENTS — useful for output
	// scrubbing (the redact_secrets builtin uses it for that), or for
	// truncating excessively long results before they hit the next
	// model call.
	//
	// Tool-scoped: matchers select which tools the hook runs against,
	// like pre_tool_use / post_tool_use.
	EventToolResponseTransform EventType = "tool_response_transform"
	// EventToolInputTransform fires before every tool call, ahead of the
	// deterministic approval pipeline (--yolo, permission patterns,
	// safety mode) and of tool_guard. Hooks run sequentially, each
	// seeing the preceding rewrite, and may patch tool arguments via
	// [HookSpecificOutput.UpdatedInput] exactly like pre_tool_use. Its
	// only job is rewriting: verdicts belong on tool_guard. Failures
	// follow the hook's on_error policy (default warn) — the runtime
	// honours an explicit block. The redact_secrets builtin's
	// argument-scrubbing leg is auto-injected here.
	//
	// Tool-scoped: matchers select which tools the hook runs against.
	EventToolInputTransform EventType = "tool_input_transform"
	// EventToolGuard fires after tool_input_transform and before the
	// deterministic approval pipeline, so its verdict cannot be bypassed
	// by --yolo or permission allow-rules. Hooks run concurrently and
	// their [HookSpecificOutput.PermissionDecision] verdicts aggregate to
	// the most restrictive (Deny > Ask > Allow) in [Result.Decision].
	// Deny is terminal; Ask forces the user prompt even when the session
	// already allowed the tool; Allow is advisory (the pipeline still
	// runs). [HookSpecificOutput.Metadata] is merged into
	// [Result.Metadata] for the confirmation prompt. UpdatedInput is
	// ignored — use tool_input_transform to rewrite arguments. Hook
	// execution failures fail closed like pre_tool_use.
	//
	// Tool-scoped: matchers select which tools the hook runs against.
	EventToolGuard EventType = "tool_guard"
	// EventBeforeAgentRun fires once per agent activation, before the
	// runtime selects the agent's model or replays its response cache. A
	// route transition replaces the activation: the skipped agent never
	// calls its model and its after_agent_complete hook never runs. The
	// destination starts its own activation. Ordinary model/tool iterations
	// do not re-fire it. The task context is delivered in
	// [Input.InvocationID], [Input.StepID], [Input.TaskInput],
	// [Input.PreviousOutput] and [Input.Conversation].
	//
	// Control event: output is always validated strictly and failures
	// block the run. Blocking output terminates it and beats any
	// transition; "continue": true is not a request for another turn.
	EventBeforeAgentRun EventType = "before_agent_run"
	// EventAfterAgentComplete fires once after an agent finishes
	// successfully (natural completion, accepted structured output, or a
	// replayed cached answer) and before the runtime decides whether the
	// invocation is over. The completion is delivered in [Input.Output]. A
	// route transition continues the same conversation with another agent.
	// It does not fire on errors, cancellation, budget stops,
	// max-iteration pauses, or empty completions.
	//
	// Control event with the same output rules as [EventBeforeAgentRun].
	EventAfterAgentComplete EventType = "after_agent_complete"
	// EventWorktreeCreate fires once, just after the CLI creates a git
	// worktree for a `--worktree` run and before the session starts. The
	// new working directory is reported in [Input.Cwd] (hooks run there)
	// and the worktree path, branch, and source repository root are also
	// carried explicitly in [Input.WorktreePath], [Input.WorktreeBranch],
	// and [Input.WorktreeSourceDir]. Use it to prepare the fresh checkout
	// — copy untracked files like .env from the source dir, install
	// dependencies, warm caches — before the agent begins.
	//
	// Unlike most events it is dispatched from the CLI rather than the
	// run loop, because the worktree (and the working directory every
	// downstream component captures) must be settled before the runtime
	// and session exist. Plain stdout is surfaced as additional context;
	// a hook may abort the run by returning decision="block" (or
	// continue=false / exit code 2), e.g. when setup fails.
	EventWorktreeCreate EventType = "worktree_create"
)

// EventPreToolUsePreYolo is the runtime-internal sentinel used to
// dispatch the preempt-yolo lane of pre_tool_use. Entries declared
// in YAML with `preempt_yolo: true` are bucketed here at
// compileEvents time and dispatched BEFORE the deterministic
// approval pipeline (--yolo, permission patterns) so a deny/ask
// verdict cannot be bypassed by auto-approval rules. Default
// pre_tool_use entries continue to fire under EventPreToolUse after
// Decide(), as before.
//
// Hooks see [Input.HookEventName] = EventPreToolUse on this lane
// (the executor normalises it before invoking handlers), so builtins
// and external scripts don't need to know about the internal split.
// Aggregation handles this sentinel specifically only for Metadata
// collection — Decision/Allowed/UpdatedInput semantics are shared
// with EventPreToolUse.
//
// Do NOT use this in YAML; HooksConfig has no matching field. It is
// declared as a var (not a const) so the HookConfigSync linter — which
// requires every EventXxx const to have a corresponding HooksConfig
// field — does not flag it. The dispatcher in pkg/runtime/toolexec
// references this name when consulting the preempt lane.
var EventPreToolUsePreYolo EventType = "pre_tool_use_pre_yolo"

// PromptFile carries rendered file instructions, including change/removal narration.
// Path is empty for historical merged updates and older persisted instructions.
type PromptFile struct {
	Path    string `json:"path,omitempty"`
	Content string `json:"content"`
}

// Input is the JSON-serializable payload passed to hooks via stdin.
type Input struct {
	PromptFile *PromptFile         `json:"prompt_file,omitempty"`
	Skill      *tools.SkillContent `json:"skill,omitempty"`

	SessionID     string    `json:"session_id"`
	Cwd           string    `json:"cwd"`
	HookEventName EventType `json:"hook_event_name"`

	// AgentName identifies the agent dispatching the event. Useful for
	// builtin hooks that need to look up per-agent state via a runtime
	// closure (e.g. response cache).
	AgentName string `json:"agent_name,omitempty"`

	// ModelID identifies the model the runtime is about to call (for
	// before_llm_call) or just called (for after_llm_call), in the
	// canonical "<provider>/<model>" form expected by
	// [modelsdev.Store.GetModel]. Populated from the loop's resolved
	// model so it reflects per-tool model overrides and alloy-mode
	// random selection — do NOT call Agent.Model() from a hook to
	// recompute it, since alloy mode would re-randomize and a per-tool
	// override would be invisible. Empty for events that aren't
	// model-call-scoped.
	ModelID string `json:"model_id,omitempty"`

	// ModelCapabilities is the resolved attachment-capability set for
	// [Input.ModelID], with any explicit `capabilities:` config override
	// already applied — the same resolution providers use for attachment
	// routing (see modelinfo.ResolveCapsFromModel). Like ModelID it is
	// populated by the loop, but only for in-process before_llm_call
	// message transforms; nil for every other event and for dispatch
	// paths with no capability information (e.g. coding-harness labels).
	// Capability-gated transforms must consume it instead of re-querying
	// models.dev, which would ignore config overrides. Excluded from the
	// JSON payload: cross-process hooks never see it.
	ModelCapabilities *modelinfo.ModelCapabilities `json:"-"`

	// Compaction marks the in-process before_llm_call message transforms
	// of a provider-native compaction: the provider's summary of these
	// messages is stored in the session, so a transform must not add there
	// what the session must not keep. Excluded from the JSON payload.
	Compaction bool `json:"-"`

	// Iteration is the 1-based run-loop iteration counter for the
	// model call this dispatch is gating. Populated for
	// [EventBeforeLLMCall] (1 for the first call of the RunStream, 2
	// for the second, ...); zero for events not tied to a loop
	// iteration. The max_iterations builtin compares it to a configured
	// budget without per-session state.
	Iteration int `json:"iteration,omitempty"`

	// InvocationID identifies one routed user request; StepID identifies
	// one agent activation inside it. Populated for [EventBeforeAgentRun]
	// and [EventAfterAgentComplete]; both are owned by the runtime.
	InvocationID string `json:"invocation_id,omitempty"`
	StepID       string `json:"step_id,omitempty"`
	// TaskInput is the original user request of the invocation, preserved
	// across every step. PreviousOutput is the last successfully completed
	// step's answer, and Output is the current completion (completion
	// events only). All three are untrusted task data, never policy.
	TaskInput      string `json:"input,omitempty"`
	PreviousOutput string `json:"previous_output,omitempty"`
	Output         string `json:"output,omitempty"`
	// Conversation is the visible prior user and final assistant messages,
	// oldest first, excluding system messages, tool transcripts and the
	// current request. It lets follow-up requests be assessed in context.
	Conversation []ConversationMessage `json:"conversation,omitempty"`

	// LastUserMessage is the text content of the latest user message in
	// the session at dispatch time. Populated for events that respond to
	// a user turn (stop, after_llm_call). Empty for events that aren't
	// turn-scoped (session_start, session_end, notification, ...).
	LastUserMessage string `json:"last_user_message,omitempty"`

	// Tool-related fields (PreToolUse, PostToolUse, PermissionRequest,
	// ToolInputTransform, ToolGuard, ToolResponseTransform). ToolCategory
	// identifies the dispatching tool's category for builtins that target
	// whole toolsets.
	ToolCategory string         `json:"tool_category,omitempty"`
	ToolName     string         `json:"tool_name,omitempty"`
	ToolUseID    string         `json:"tool_use_id,omitempty"`
	ToolInput    map[string]any `json:"tool_input,omitempty"`
	// ToolInputHidden marks a ToolInput its caller reports to nobody: a
	// failed hook's error, which may quote it, is replaced with a generic one
	// before it is logged, the hook span carries no hook text, a model hook's
	// chat span no content or error text, and its provider's error logs the
	// error's type alone. Not sent to hooks.
	ToolInputHidden bool `json:"-"`

	// SafetyPolicy mirrors the session's effective safety mode
	// (strict / balanced / restricted / autonomous, empty for the
	// legacy default;
	// see [github.com/docker/docker-agent/pkg/session.SafetyPolicy])
	// on tool-call events. Typed as string to avoid a session dep.
	SafetyPolicy string `json:"safety_policy,omitempty"`

	// PostToolUse / ToolResponseTransform: the tool's textual output.
	// On post_tool_use it carries the (already-rewritten) response a
	// tool_response_transform hook produced — hooks scrubbing secrets
	// upstream are visible to downstream observers without a second
	// pass.
	ToolResponse   any  `json:"tool_response,omitempty"`
	ToolError      bool `json:"tool_error,omitempty"`
	ToolResultMeta any  `json:"tool_result_meta,omitempty"`

	// ToolDocuments carries the tool result's inline document attachments
	// for [EventToolResponseTransform] and [EventPostToolUse]. MCP servers
	// return text resources as [tools.DocumentContent] with Text set; those
	// documents are emitted to event subscribers and persisted in the
	// session next to the textual output, so response transformers need to
	// see them to scrub their string fields too. Data is opaque base64 and
	// is never inspected.
	ToolDocuments []tools.DocumentContent `json:"tool_documents,omitempty"`

	// Messages is the conversation snapshot the runtime is about to send
	// to the model. Populated only for [EventBeforeLLMCall] dispatches
	// where rewriting is meaningful; nil for every other event so the
	// JSON wire payload doesn't carry the whole transcript on every
	// observational hook. Hooks that want to rewrite the messages return
	// the result in [HookSpecificOutput.UpdatedMessages]; the runtime
	// applies the rewrite before the actual provider call.
	Messages []chat.Message `json:"messages,omitempty"`

	// SessionStart specific: "startup".
	// PreCompact specific: "manual", "auto", "overflow", "tool_overflow".
	Source string `json:"source,omitempty"`
	// SessionEnd specific: "stream_ended".
	// TurnEnd specific: "normal", "continue", "steered", "error",
	// "canceled", "hook_blocked", "loop_detected".
	Reason string `json:"reason,omitempty"`
	// Stop / AfterLLMCall / SubagentStop: the model's final response content.
	StopResponse string `json:"stop_response,omitempty"`
	// UserPromptSubmit specific: the text the user just submitted.
	// UserFollowupSubmit also uses this field for the dequeued follow-up text.
	Prompt string `json:"prompt,omitempty"`
	// UserSteeringMessagesSubmit specific: the user messages the runtime
	// just drained from the steering queue, in submission order.
	SteeringMessages []string `json:"steering_messages,omitempty"`
	// SubagentStop populates [Input.AgentName] (above) with the name of
	// the sub-agent that just finished.
	// SubagentStop specific: ID of the parent session that spawned the sub-agent.
	ParentSessionID string `json:"parent_session_id,omitempty"`
	// Notification specific.
	NotificationLevel   string `json:"notification_level,omitempty"`
	NotificationMessage string `json:"notification_message,omitempty"`

	// OnAgentSwitch specific: the agent the runtime is moving away
	// from (FromAgent) and the one it's switching to (ToAgent), plus
	// the cause of the transition ("transfer_task", "handoff",
	// "force_handoff", "route", "transfer_task_return"). Empty FromAgent is
	// valid for the initial switch into the team's default agent.
	FromAgent       string `json:"from_agent,omitempty"`
	ToAgent         string `json:"to_agent,omitempty"`
	AgentSwitchKind string `json:"agent_switch_kind,omitempty"`

	// FromAgentModels is the snapshot of the previous agent's
	// configured model endpoints, captured at on_agent_switch dispatch
	// time. Populated only on [EventOnAgentSwitch]; nil for every other
	// event. Hooks that act on the previous agent's models (e.g. the
	// stock `unload` builtin asking a local inference engine to release
	// GPU memory) read this slice instead of poking at the runtime,
	// keeping the hook payload self-contained.
	FromAgentModels []ModelEndpoint `json:"from_agent_models,omitempty"`

	// OnSessionResume specific: the iteration cap that was reached
	// (PreviousMaxIterations) and the new cap after the user approved
	// continuation (NewMaxIterations). Carrying both lets audit
	// pipelines compute how much extra runtime was granted without
	// reconstructing it from the iteration counter.
	PreviousMaxIterations int `json:"previous_max_iterations,omitempty"`
	NewMaxIterations      int `json:"new_max_iterations,omitempty"`

	// OnToolApprovalDecision specific: the verdict resolved by the
	// approval chain ("allow", "deny", "canceled") and a stable
	// source label for what produced it (see the ApprovalSource*
	// constants in pkg/runtime for the full set — mode_*, yolo,
	// session_permissions_*, team_permissions_*, pre_tool_use_hook_*,
	// readonly_hint, user_*, context_canceled, non_interactive_deny).
	ApprovalDecision string `json:"approval_decision,omitempty"`
	ApprovalSource   string `json:"approval_source,omitempty"`
	// SafetyLabel is the runtime classifier's verdict for the call
	// (safe / destructive / unknown). Populated even when the call
	// auto-approved so audit sinks always see the classification.
	SafetyLabel string `json:"safety_label,omitempty"`

	// AfterLLMCall specific: per-turn token usage and the computed USD
	// cost of the model response the runtime just received. Both are
	// populated only for [EventAfterLLMCall] and are nil for every
	// other event. They are the hook-side counterpart of the runtime's
	// internal TokenUsageEvent and let sidecar cost ledgers record
	// per-call spend from the payload alone.
	//
	// Usage is a pointer so a handler can distinguish "the provider
	// reported no usage" (nil) from "usage was zero".
	//
	// Cost is a *float64 with three meaningful states, mirroring the
	// runtime's own pricing gate (usage present AND a model definition
	// with a pricing table):
	//   - nil   → unpriced: the model has no pricing data on file
	//             (unknown model ID, custom endpoint without cost
	//             config) or the provider reported no usage. With
	//             omitempty the "cost" key is absent on the wire.
	//   - 0     → a priced model whose computed cost is genuinely zero
	//             (a free call). Emitted as "cost": 0, NOT elided —
	//             omitempty on a pointer drops only nil, never a
	//             non-nil pointer to the zero value.
	//   - non-0 → the priced USD cost of this single response.
	// A handler therefore reads a present "cost" as authoritative and
	// an absent one as "unpriced", with no need to cross-check usage.
	// (This is deliberately a *float64, unlike [chat.Message.Cost],
	// which is a plain float64 with omitempty and so cannot distinguish
	// a free priced call from an unpriced one on the wire.)
	Usage *chat.Usage `json:"usage,omitempty"`
	Cost  *float64    `json:"cost,omitempty"`

	// Compaction fields (BeforeCompaction, AfterCompaction).
	InputTokens  int64 `json:"input_tokens,omitempty"`
	OutputTokens int64 `json:"output_tokens,omitempty"`
	// ContextLimit is the model's context-window size in tokens. It is
	// 0 when the model definition is unavailable (e.g. an unknown
	// model ID); hooks should treat 0 as "unknown" rather than as a
	// real limit.
	ContextLimit int64 `json:"context_limit,omitempty"`
	// CompactionReason is one of "threshold", "overflow", "manual".
	CompactionReason string `json:"compaction_reason,omitempty"`
	// Summary is the produced compaction summary text. It is populated
	// only on AfterCompaction (BeforeCompaction fires before any
	// summary exists); on AfterCompaction it carries the actual text
	// applied to the session so observability handlers can audit /
	// archive what was summarized.
	Summary string `json:"summary,omitempty"`

	// WorktreeCreate specific: the absolute path of the freshly created
	// git worktree and the branch checked out in it. [Input.Cwd] is set
	// to the same path so command hooks run inside the new worktree.
	// WorktreeSourceDir is the repository root the worktree was branched
	// from, so setup hooks can copy untracked files (.env, local config)
	// from the original checkout into the fresh one.
	WorktreePath      string `json:"worktree_path,omitempty"`
	WorktreeBranch    string `json:"worktree_branch,omitempty"`
	WorktreeSourceDir string `json:"worktree_source_dir,omitempty"`
}

// ConversationMessage is one visible turn of prior conversation.
type ConversationMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// TransitionActionRoute selects another agent to run next.
const TransitionActionRoute = "route"

// Transition is a control hook's request to change the active agent. The
// runtime validates it against the agent's routing allowlist before applying it.
type Transition struct {
	Action string `json:"action"`
	Agent  string `json:"agent,omitempty"`
}

// ModelEndpoint identifies one of an agent's configured models plus
// the HTTP endpoint that hosts it, when one is known. It is the wire
// format used by [Input.FromAgentModels] so hooks can reach a
// model-serving endpoint without depending on runtime-only types.
type ModelEndpoint struct {
	// Provider is the provider type ("openai", "anthropic", "dmr", ...).
	Provider string `json:"provider,omitempty"`
	// Model is the resolved model identifier.
	Model string `json:"model,omitempty"`
	// BaseURL is the resolved HTTP base URL of the provider, when known
	// (set by providers that talk to a configurable HTTP endpoint, e.g.
	// Docker Model Runner). Empty for cloud providers that don't expose
	// a stable per-instance base URL on the runtime side.
	BaseURL string `json:"base_url,omitempty"`
	// UnloadAPI is the per-model unload path or absolute URL copied
	// verbatim from the model's `unload_api` provider option. Empty
	// when the user hasn't configured an override; the unload builtin
	// falls back to a provider-specific default in that case.
	UnloadAPI string `json:"unload_api,omitempty"`
}

// ToJSON serializes the input.
func (i *Input) ToJSON() ([]byte, error) { return json.Marshal(i) }

// ErrorPolicy controls what happens when a non-fail-closed hook fails.
type ErrorPolicy string

const (
	ErrorPolicyWarn   ErrorPolicy = "warn"
	ErrorPolicyIgnore ErrorPolicy = "ignore"
	ErrorPolicyBlock  ErrorPolicy = "block"
)

type Decision string

const (
	DecisionAllow Decision = "allow"
	DecisionDeny  Decision = "deny"
	DecisionAsk   Decision = "ask"
)

// NewAdditionalContextOutput is a small helper for in-process [BuiltinFunc]
// implementations that just want to contribute additional context for a
// given event. Returning the result of this helper is equivalent to
// returning a fully-populated [Output] with [HookSpecificOutput] set.
func NewAdditionalContextOutput(event EventType, content string) *Output {
	if content == "" {
		return nil
	}
	return &Output{
		HookSpecificOutput: &HookSpecificOutput{
			HookEventName:     event,
			AdditionalContext: content,
		},
	}
}

// NewInstructionContextOutput returns context with a stable semantic identity,
// allowing the runtime to diff it independently from other hook output.
func NewInstructionContextOutput(event EventType, source InstructionContext) *Output {
	return &Output{HookSpecificOutput: &HookSpecificOutput{
		HookEventName:      event,
		InstructionContext: []InstructionContext{source},
	}}
}

// InstructionContext describes independently changing trusted context.
type InstructionContext struct {
	Path           string `json:"path,omitempty"`
	Key            string `json:"key"`
	Group          string `json:"group,omitempty"`
	Label          string `json:"label,omitempty"`
	Content        string `json:"content,omitempty"`
	ChangedContent string `json:"changed_content,omitempty"`
	RemovedContent string `json:"removed_content,omitempty"`
	Removed        bool   `json:"removed,omitempty"`
	Unavailable    bool   `json:"unavailable,omitempty"`
	CompleteGroup  bool   `json:"complete_group,omitempty"`
	SetMarker      bool   `json:"set_marker,omitempty"`
}

// Output is the JSON-decoded output of a hook.
type Output struct {
	// Continue indicates whether to continue execution (default: true).
	Continue *bool `json:"continue,omitempty"`
	// StopReason is shown when continue=false.
	StopReason string `json:"stop_reason,omitempty"`
	// SuppressOutput hides stdout from transcript.
	SuppressOutput bool `json:"suppress_output,omitempty"`
	// SystemMessage is a warning to show the user.
	SystemMessage string `json:"system_message,omitempty"`
	// Decision is for blocking operations ("block", ...).
	// In-process builtin hooks should use [DecisionBlockValue].
	Decision string `json:"decision,omitempty"`
	// Reason explains the decision.
	Reason string `json:"reason,omitempty"`
	// HookSpecificOutput contains event-specific fields.
	HookSpecificOutput *HookSpecificOutput `json:"hook_specific_output,omitempty"`
}

// ShouldContinue reports whether execution should continue.
func (o *Output) ShouldContinue() bool { return o.Continue == nil || *o.Continue }

// DecisionBlockValue is the canonical value of [Output.Decision] used
// by hooks to signal a deny/terminate verdict on the current event.
const DecisionBlockValue = "block"

// IsBlocked reports whether the decision is "block".
func (o *Output) IsBlocked() bool { return o.Decision == DecisionBlockValue }

// HookSpecificOutput holds event-specific output fields.
type HookSpecificOutput struct {
	HookEventName EventType `json:"hook_event_name,omitempty"`

	// PreToolUse fields.
	PermissionDecision       Decision `json:"permission_decision,omitempty"`
	PermissionDecisionReason string   `json:"permission_decision_reason,omitempty"`

	// UpdatedInput is a top-level patch; omitted keys are preserved.
	UpdatedInput map[string]any `json:"updated_input,omitempty"`

	// Context-contributing events (see EventContract).
	AdditionalContext  string               `json:"additional_context,omitempty"`
	InstructionContext []InstructionContext `json:"instruction_context,omitempty"`

	// BeforeCompaction: when non-empty, the runtime applies this string as
	// the compaction summary verbatim and skips the LLM-based
	// summarization. Ignored on every other event.
	Summary string `json:"summary,omitempty"`

	// UpdatedMessages, when non-empty on a [EventBeforeLLMCall]
	// response, replaces the chat history the runtime is about to send
	// to the model. Use it for in-process content rewrites that have to
	// happen on every model call — e.g. the redact_secrets builtin
	// scrubbing outbound chat content. Hooks for other events should
	// leave it nil; aggregate() only honours it for before_llm_call.
	//
	// Hooks run in config order; each sees the preceding rewrite.
	// The last non-empty rewrite is returned to the runtime.
	UpdatedMessages []chat.Message `json:"updated_messages,omitempty"`

	// UpdatedToolResponse, when non-nil on a
	// [EventToolResponseTransform] response, replaces the tool's
	// textual output before the runtime emits it, records it in the
	// session, hands it to post_tool_use, or sends it to the next LLM
	// call. Pointer-typed so an explicit empty string ("clear the
	// output") is distinguishable from "don't touch it" (nil).
	//
	// Hooks run in config order; each sees the preceding rewrite.
	// The last non-nil rewrite, including an empty string, is returned.
	UpdatedToolResponse *string `json:"updated_tool_response,omitempty"`

	// UpdatedToolResultMeta replaces display metadata before emission and persistence.
	// JSON null clears metadata; nil leaves it unchanged.
	UpdatedToolResultMeta json.RawMessage `json:"updated_tool_result_meta,omitempty"`

	// UpdatedToolDocuments replaces the tool result's inline document
	// attachments on an [EventToolResponseTransform] response, before the
	// runtime emits them, records them in the session, hands them to
	// post_tool_use, or sends them to the next LLM call. nil leaves them
	// unchanged; a non-nil slice (including an empty one, which drops every
	// attachment) replaces them.
	//
	// Hooks run in config order; each sees the preceding rewrite. The last
	// non-nil rewrite is returned.
	//
	// Tagged omitzero rather than omitempty: an empty but non-nil slice is
	// the explicit "remove every attachment" rewrite, so it must keep its
	// wire form (`[]`) when a Go hook marshals its output instead of being
	// dropped as an empty omitempty value and silently turning the rewrite
	// into a no-op. A literal `[]` on a command hook's stdout already
	// decodes to a non-nil empty slice.
	UpdatedToolDocuments []tools.DocumentContent `json:"updated_tool_documents,omitzero"`

	// Transition is a control hook's route request. Only
	// [EventBeforeAgentRun] and [EventAfterAgentComplete] accept it; any
	// other event rejects output that carries one.
	Transition *Transition `json:"transition,omitempty"`

	// Metadata is a set of key/value annotations a
	// [EventPermissionRequest] or [EventToolGuard] hook contributes to
	// the tool-call confirmation prompt. The runtime merges it onto the
	// tool's own metadata before emitting the confirmation event, so clients (TUI,
	// HTTP) can render extra per-call context. Keys from multiple hooks
	// are merged; on a key clash the last hook in config order wins (see
	// aggregate()). Ignored on every other event.
	Metadata map[string]string `json:"metadata,omitempty"`
}

// Result is the aggregated outcome of dispatching one event.
type Result struct {
	// FailedHooks identifies loaders whose output was lost to execution or protocol failures.
	FailedHooks []Hook

	// Allowed indicates if the operation should proceed.
	Allowed bool
	// PermissionAllowed is set when a [EventPermissionRequest] hook
	// returned permission_decision="allow". The runtime treats this as
	// an explicit auto-approve and skips the interactive confirmation.
	PermissionAllowed bool
	// Message is feedback to include in the response.
	Message string
	// ModifiedInput is the complete tool input after applying PreToolUse
	// or ToolInputTransform patches. Nil means no hook supplied a patch.
	ModifiedInput map[string]any
	// AdditionalContext is context added by the hooks.
	AdditionalContext  string
	InstructionContext []InstructionContext
	// SystemMessage is a warning to show the user.
	SystemMessage string
	// ExitCode is the worst exit code seen (0 = success, 2 = blocking error, -1 = exec failure).
	ExitCode int
	// Stderr captures stderr from a failing hook.
	Stderr string
	// Summary is set by EventBeforeCompaction hooks to override the
	// LLM-generated compaction summary. When multiple hooks return a
	// non-empty summary, the first one wins.
	Summary string

	// UpdatedMessages is the rewritten chat history produced by an
	// [EventBeforeLLMCall] hook. The runtime sends this slice to the
	// model in place of the original messages. nil means "no rewrite";
	// the runtime falls back to the original messages.
	UpdatedMessages []chat.Message

	// UpdatedToolResponse is the rewritten tool output produced by an
	// [EventToolResponseTransform] hook. The runtime swaps it into the
	// tool's response before emission, recording, post_tool_use, and
	// the next LLM call. Pointer-typed so callers can distinguish
	// "explicitly cleared" (empty string) from "no rewrite" (nil).
	UpdatedToolResponse   *string
	UpdatedToolResultMeta json.RawMessage
	// UpdatedToolDocuments is the rewritten attachment list produced by an
	// [EventToolResponseTransform] hook. nil means "no rewrite"; a non-nil
	// slice (possibly empty) replaces the tool result's documents before
	// emission and persistence.
	UpdatedToolDocuments []tools.DocumentContent

	// Metadata aggregates the key/value annotations contributed by
	// [EventPermissionRequest], [EventToolGuard] and control-event hooks. The runtime
	// merges it onto the tool's own metadata when emitting the tool-call
	// confirmation event. nil when no hook supplied any.
	Metadata map[string]string

	// Transition is the route a control hook requested. It is nil when the
	// event is not a control event, when no hook asked for a route, and
	// whenever the event is blocked (blocking beats routing).
	Transition *Transition

	// Decision is the most-restrictive PreToolUse or ToolGuard verdict
	// reported by any matching hook in the chain ("" when no hook
	// produced one). Most-restrictive ordering: Deny > Ask > Allow > "".
	//
	// The runtime's tool-approval flow consults this BEFORE asking the
	// user, so an LLM-judge hook that returns Allow can auto-approve a
	// call that would otherwise prompt, and Ask can force a prompt for
	// a call that would otherwise auto-run.
	//
	// Always empty for events other than pre_tool_use and tool_guard.
	Decision Decision
	// DecisionReason is the human-readable rationale paired with
	// Decision (the reason from the most-restrictive hook). Empty when
	// Decision is empty.
	DecisionReason string
}
