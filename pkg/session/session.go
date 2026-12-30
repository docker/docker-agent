package session

import (
	"encoding/json"
	"log/slog"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/tools"
)

// defaultNewID returns a fresh random session ID.
func defaultNewID() string { return uuid.NewV4().String() }

const (
	acceptedPromptAttributePrefix = "runtime.model_admitted_prompt."

	// OriginAGUI identifies sessions whose model history filters rejected prompts.
	OriginAGUI = "ag-ui"
)

// Item represents a conversation entry or a recorded runtime operation.
type Item struct {
	// Message holds a regular conversation message
	Message *Message `json:"message,omitempty"`

	// SubSession holds a complete sub-session from task transfers
	SubSession *Session `json:"sub_session,omitempty"`

	// Error holds a recorded agent failure. Persisting failures lets the
	// error survive a session reload and travel with a shared JSON export
	// for diagnostics.
	Error *Error `json:"error,omitempty"`

	// Evaluation tracks evaluator usage separately from the conversation.
	Evaluation *Evaluation `json:"evaluation,omitempty"`

	AuxiliaryUsage *AuxiliaryUsage `json:"auxiliary_usage,omitempty"`

	// RoutingDecision records a hook-driven control decision without storing
	// the task text supplied to the selector.
	RoutingDecision *RoutingDecision `json:"routing_decision,omitempty"`

	// Termination holds a structured, non-error run stop marker (e.g. a
	// budget ceiling) recorded by the evaluation pipeline. Storing it as an
	// item keeps the stop's chronological position across reloads and
	// JSON exports. Absent for runs that ended normally or with an error.
	Termination *Termination `json:"termination,omitempty"`

	// RowID holds the SQLite session_items primary key when loaded from disk,
	// giving legacy summary rows without a persisted CompactionID a stable
	// storage identity that does not shift if sibling rows are removed.
	RowID int64 `json:"-"`

	// CompactionID uniquely identifies a committed compaction summary.
	CompactionID string `json:"compaction_id,omitempty"`

	// Summary is a summary of the session up until this point
	Summary string `json:"summary,omitempty"`

	// FirstKeptEntry is the index in the conversation (see [ConversationItems]) of the
	// first message that was kept verbatim during compaction. Messages from
	// this index onward (up to the summary item itself) are appended after
	// the summary when reconstructing the conversation. A value of -1 (or 0
	// with no summary) means no messages were kept.
	FirstKeptEntry int `json:"first_kept_entry,omitempty"`

	// Cost tracks the cost of operations associated with this item that
	// don't produce a regular message (e.g., compaction/summarization).
	Cost float64 `json:"cost,omitempty"`
	// Unpriced reports that some or all of this item's cost is unknown.
	Unpriced bool `json:"unpriced,omitempty"`

	// Model names the model behind Cost for items that don't carry a
	// regular message (e.g., compaction summaries), so cost-per-model
	// breakdowns can attribute the spend.
	Model string `json:"model,omitempty"`

	// Usage records the token usage behind Cost for items that don't
	// carry a regular message (e.g., compaction summaries).
	Usage *chat.Usage `json:"usage,omitempty"`

	// Compaction holds the provider-native compaction behind Summary, when
	// the summary was produced server-side rather than by the LLM strategy.
	// GetMessages attaches it to the synthetic summary message so the
	// producing provider can replay its block; Summary stays readable for
	// every other provider.
	Compaction *chat.CompactionResult `json:"compaction,omitempty"`

	// liveAttached marks a sub-session item appended by AddLiveSubSession
	// in this process, i.e. a sub-session that ran live and reported its
	// own cost through its own TokenUsageEvents. Deliberately unexported
	// and not persisted: after a reload the sub-session no longer emits
	// events, so it must count as embedded (see EmbeddedSubSessionCost).
	liveAttached bool
}

// IsMessage returns true if this item contains a message
func (si *Item) IsMessage() bool {
	return si.Message != nil
}

// ConversationItems is the history used to index summaries and instruction updates.
// It omits superseded attempts and empty retry records without modifying items.
func ConversationItems(items []Item) []Item {
	return conversationItems(items, false)
}

// ReplayItems keeps completed empty retries so turn counts do not depend on prose.
func ReplayItems(items []Item) []Item {
	return conversationItems(items, true)
}

func conversationItems(items []Item, keepCompletedEmpty bool) []Item {
	var retries StreamRetryHistory
	var skipped []int
	for i, item := range slices.Backward(items) {
		if item.IsMessage() && retries.skip(&item.Message.Message, keepCompletedEmpty) {
			skipped = append(skipped, i)
		}
	}
	if len(skipped) == 0 {
		return items
	}
	conversation := make([]Item, 0, len(items)-len(skipped))
	start := 0
	for _, i := range slices.Backward(skipped) {
		conversation = append(conversation, items[start:i]...)
		start = i + 1
	}
	return append(conversation, items[start:]...)
}

// IsSubSession returns true if this item contains a sub-session
func (si *Item) IsSubSession() bool {
	return si.SubSession != nil
}

// IsError returns true if this item contains a recorded error
func (si *Item) IsError() bool {
	return si.Error != nil
}

// IsTermination returns true if this item contains a termination marker
func (si *Item) IsTermination() bool {
	return si.Termination != nil
}

// Error records an agent failure that occurred during a run. It is stored as
// a session item so the error is visible when the session is reopened and is
// included in a shared JSON session export for diagnostics.
type Error struct {
	// Message is the human-readable error message.
	Message string `json:"message"`
	// Code classifies the error (see runtime.ErrorCode* constants). Empty
	// when the error was emitted without a code.
	Code string `json:"code,omitempty"`
	// AgentName is the agent that was running when the error occurred.
	AgentName string `json:"agent_name,omitempty"`
	// CreatedAt is the RFC3339 timestamp of the failure.
	CreatedAt string `json:"created_at,omitempty"`
}

// TerminationReasonBudgetExceeded is the only recognized Termination
// reason: the runtime's native budget_exceeded event.
const TerminationReasonBudgetExceeded = "budget_exceeded"

// Termination records a structured, non-error run stop observed during an
// evaluation, currently only the runtime's budget_exceeded event. It is an
// allow-listed copy of that event: all fields are plain strings, only
// Reason is required, and producers omit optional fields whose source
// value is missing or unusable. It deliberately never carries session,
// agent, prompt, or tool data.
type Termination struct {
	// Reason is the stop reason; the only recognized value is
	// [TerminationReasonBudgetExceeded].
	Reason string `json:"reason"`
	// Budget names the budget that tripped: "run" for the top-level
	// `budget:`, otherwise the key under `budgets:`.
	Budget string `json:"budget,omitempty"`
	// Limit is the limit kind that tripped ("max_cost", "max_tokens",
	// "max_time").
	Limit string `json:"limit,omitempty"`
	// Used and Max are the human-readable amounts reported by the runtime.
	Used string `json:"used,omitempty"`
	Max  string `json:"max,omitempty"`
	// ConfigPath is the YAML path of the limit that tripped, e.g.
	// "budgets.tight.max_cost".
	ConfigPath string `json:"config_path,omitempty"`
	// Message is the human-readable stop message reported by the runtime.
	Message string `json:"message,omitempty"`
}

// Session represents the agent's state including conversation history and variables
type Session struct {
	// mu protects Messages and metadata that is written cross-goroutine
	// (Title, Attributes, InputTokens, OutputTokens, Cost, ...) from concurrent
	// read/write access. Shared-session readers must use the locked accessors.
	mu sync.RWMutex `json:"-"`

	// clock and idgen are per-session sources of time and identity. They are
	// indirected (rather than calling time.Now/uuid.NewV4 directly) so that
	// tests can inject a deterministic clock and ID generator via test options without mutating any process-global state — which keeps
	// such tests safe to run with t.Parallel(). Sessions created outside New
	// (e.g. via JSON deserialization or struct literals) leave these nil; use
	// the now() and newID() accessors which fall back to real implementations.
	clock func() time.Time `json:"-"`
	idgen func() string    `json:"-"`

	// inheritedCost holds the committed total inherited across a same-ID
	// attachment handoff; inheritedCostOffset holds the portion of that total
	// not represented in this session's current item history, so
	// persistenceCostLocked preserves both the inherited total and any new
	// costs billed after handoff. Protected by mu.
	inheritedCost       float64 `json:"-"`
	inheritedCostOffset float64 `json:"-"`

	// ID is the unique identifier for the session
	ID string `json:"id"`

	// Origin identifies the protocol surface that created this session.
	Origin string `json:"origin,omitempty"`

	// InputID is an optional caller-supplied correlation ID read from the eval
	// input file's "input_id" field. It is carried through to the output as-is
	// and never used internally. The session's own "id" is always a fresh UUID.
	InputID string `json:"input_id,omitempty"`

	// Title is the title of the session, set by the runtime. Protected by
	// mu: shared-session callers must go through SetTitle/TitleSnapshot.
	Title string `json:"title"`

	// titleMeta tracks title provenance and automatic-generation state, protected by mu.
	titleMeta titleMetadata

	// Evals contains evaluation criteria for this session (used by eval framework)
	Evals *EvalCriteria `json:"evals,omitempty"`

	// EvalResult contains the evaluation scoring outcome (populated after eval run).
	EvalResult *EvalResult `json:"eval_result,omitempty"`

	// Messages holds the conversation history (messages and sub-sessions)
	Messages []Item `json:"messages"`

	// CreatedAt is the time the session was created
	CreatedAt time.Time `json:"created_at"`

	// ToolsApproved is the legacy --yolo signal. New code should
	// prefer SafetyPolicy; option setters keep the two in sync.
	ToolsApproved bool `json:"tools_approved"`

	// SafetyPolicy is the per-session safety preference. See the
	// [SafetyPolicy] type doc for the modes and empty-value semantics.
	SafetyPolicy SafetyPolicy `json:"safety_policy,omitempty"`

	// PriorSafetyPolicy remembers the mode that was active before a yolo
	// toggle escalated to Autonomous, so toggling off restores it instead
	// of discarding an explicit Balanced/Strict choice. Managed by
	// [Session.ToggleYolo]; empty outside a toggle escalation.
	PriorSafetyPolicy SafetyPolicy `json:"prior_safety_policy,omitempty"`

	// NonInteractive indicates the session is running in a non-interactive context
	// (e.g. MCP server, A2A adapter, evaluation framework) where there is no user
	// to provide input. This is distinct from ToolsApproved which can also be set
	// in interactive TUI sessions when a user approves all tools.
	NonInteractive bool `json:"non_interactive,omitempty"`

	// ToolApproval opts a NonInteractive session into out-of-band tool
	// confirmation: instead of denying a call that reaches askUser, the
	// runtime emits a ToolCallConfirmationEvent and parks on Resume, letting
	// an embedder approve or reject the call across a request boundary (the
	// A2A TASK_STATE_INPUT_REQUIRED flow). It is deliberately narrow — read
	// only in [toolexec] askUser — and is never inherited by sub-sessions
	// (background agents, transfer_task), which keep denying. Without this
	// flag a NonInteractive session denies, as before.
	ToolApproval bool `json:"tool_approval,omitempty"`

	// HideToolResults is a flag to indicate if tool results should be hidden
	HideToolResults bool `json:"hide_tool_results"`

	// WorkingDir is the base directory used for filesystem-aware tools
	WorkingDir string `json:"working_dir,omitempty"`

	// SendUserMessage is a flag to indicate if the user message should be sent
	SendUserMessage bool

	// MaxIterations is the maximum number of agentic loop iterations to prevent infinite loops
	// If 0, there is no limit
	MaxIterations int `json:"max_iterations"`

	// MaxConsecutiveToolCalls is the maximum number of consecutive identical tool call
	// batches before the agent is terminated. Prevents degenerate loops where the model
	// repeatedly issues the same call without making progress. Default: 5.
	MaxConsecutiveToolCalls int `json:"max_consecutive_tool_calls,omitempty"`

	// MaxOldToolCallTokens is the maximum number of tokens to keep from old tool call
	// arguments and results. Older tool calls beyond this budget will have their
	// content replaced with a placeholder. Tokens are approximated by
	// approximateTokens (len/4). Truncation is enabled only when this is positive;
	// 0 (unset) and -1 both disable truncation (unlimited tool content).
	MaxOldToolCallTokens int `json:"max_old_tool_call_tokens,omitempty"`

	// MaxToolResultTokens is the maximum number of tokens to keep from each
	// textual tool result at ingestion. Oversized results are middle-out
	// truncated by AddMessage: the head and tail are kept and the removed
	// middle is replaced with toolResultTruncationMarker. The budget covers
	// every textual payload of the result — Content and inline-text document
	// parts share it rather than each claiming a full cap. Tokens are
	// approximated by approximateTokens (len/4). The cap is enabled only when
	// this is positive; 0 (unset) and -1 both disable it (unbounded results).
	// GetMessages reapplies the same cap to the copies it returns as a
	// backstop for results that entered the history without passing through
	// AddMessage (e.g. persisted via the API/SQLite path and reloaded).
	MaxToolResultTokens int `json:"max_tool_result_tokens,omitempty"`

	// Starred indicates if this session has been starred by the user
	Starred bool `json:"starred"`

	// InputTokens, OutputTokens, and Cost are cumulative usage counters
	// protected by mu: shared-session callers must go through
	// SetTokensAndCost/SetUsage and TokensAndCost/Usage.
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	Cost         float64 `json:"cost"`

	// Permissions holds session-level permission overrides.
	// When set, these are evaluated before team-level permissions.
	Permissions *PermissionsConfig `json:"permissions,omitempty"`

	// Attributes stores generic, namespaced metadata supplied by embedders.
	// Shared-session callers must use AttributesSnapshot, SetAttribute, and
	// DeleteAttribute rather than mutating this map directly.
	Attributes map[string]string `json:"attributes,omitempty"`

	// AgentModelOverrides stores per-agent model overrides for this session.
	// Shared-session callers must use the model-state accessors below.
	AgentModelOverrides map[string]string `json:"agent_model_overrides,omitempty"`

	// CustomModelsUsed tracks custom models (provider/model format) used during this session.
	// Shared-session callers must use the model-state accessors below.
	CustomModelsUsed []string `json:"custom_models_used,omitempty"`

	// AttachedFiles records absolute paths of files the user attached to this
	// session via the editor's @-mentions, the in-message /attach directive, or
	// the CLI --attach flag. Sub-sessions created via task transfer inherit
	// this list so that delegated agents can reference the same files without
	// having to scan the workspace or guess from a bare filename. Paths are
	// deduplicated and order-preserved.
	AttachedFiles []string `json:"attached_files,omitempty"`

	// ExcludedTools lists tool names that should be filtered out of the agent's
	// tool list for this session. This is used by skill sub-sessions to prevent
	// recursive run_skill calls.
	ExcludedTools []string `json:"-"`

	// AllowedTools, when non-empty, restricts this session's agent tools to
	// those whose names match an entry (filepath.Match-style glob, falling
	// back to an exact match). Used by fork-mode skill sub-sessions that
	// declare an allowed-tools list. An empty list imposes no restriction.
	// ExtraToolSets are always kept regardless of this filter.
	AllowedTools []string `json:"-"`

	// ExtraToolSets holds additional toolsets injected into this session on
	// top of the agent's own toolsets. Used by fork-mode skill sub-sessions
	// that declare assistive toolsets. Their tools bypass the AllowedTools
	// filter (the skill explicitly asked for them).
	ExtraToolSets []tools.ToolSet `json:"-"`

	// ClientTools are tools the client application runs, offered to the
	// agents of this session only: sub-sessions do not inherit them. An agent
	// tool of the same name wins. Not persisted: set per run.
	ClientTools []tools.Tool `json:"-"`

	// ContinuesTurn marks a run that continues the last turn without new user
	// input (answers to client-executed calls, or the retry of a run that
	// stored them): it keeps that turn's routing activation. Not persisted.
	ContinuesTurn bool `json:"-"`

	// DisableStructuredOutput, when true, exempts this session from tool-mode
	// structured-output enforcement: the internal output tool is not offered
	// and plain-text finals are accepted. Used by fork-mode skill
	// sub-sessions, whose answer is free-form text for the calling agent, not
	// the agent's schema-constrained final output. Not persisted: like the
	// other transient sub-session state, a restored or branched session
	// starts with enforcement re-enabled.
	DisableStructuredOutput bool `json:"-"`

	// AgentName, when set, tells RunStream which agent to use for this session
	// instead of reading from the shared runtime currentAgent field. This is
	// required for background agent tasks where multiple sessions may run
	// concurrently on different agents.
	AgentName string `json:"-"`

	// dirtyGen, dirtyAttrs, dirtyFields, and dirtyFieldGens record caller-mutated
	// metadata written on this Session in memory with per-mutation generation
	// stamps so PreserveStoreMetadataFrom keeps caller turn state while
	// UpdateTurnMetadata/BeginRun only clear markers up to the persisted snapshot.
	dirtyGen       uint64
	dirtyAttrs     map[string]uint64
	dirtyFields    dirtyField
	dirtyFieldGens [dirtyFieldBitCount]uint64

	// routing tracks per-session handoff and hook-routing state.
	routing routingState

	// ParentID indicates this is a sub-session created by task transfer.
	// Sub-sessions are not persisted as standalone entries; they are embedded
	// within the parent session's Messages array.
	ParentID string `json:"-"`

	// root is the top-level session of a sub-session. It is set at
	// construction by WithRootOf and is not persisted.
	root *Session

	// DelegationLineage records the names of the agents that delegated,
	// transitively, to produce this sub-session (root caller first), not
	// including the agent running the session itself. The runtime uses it to
	// reject delegation cycles and excessive nesting across transfer_task and
	// run_background_agent. Not persisted: a restored session starts as a
	// fresh delegation root.
	DelegationLineage []string `json:"-"`

	// InstructionContext keeps the cache-stable snapshot and chronological
	// updates for dynamic system context.
	InstructionContext *InstructionContextState `json:"instruction_context,omitempty"`

	// MessageUsageHistory stores per-message usage data for remote mode.
	// In remote mode, messages are managed server-side, so we track usage separately.
	// This is not persisted (json:"-") as it's only needed for the current session display.
	MessageUsageHistory []MessageUsageRecord `json:"-"`

	// EvaluationUsageHistory includes remote child usage before its session is available locally.
	EvaluationUsageHistory []*Evaluation `json:"-"`
}

// MessageUsageRecord stores usage data for a single assistant message.
// Used in remote mode where messages aren't stored in the client-side session.
type MessageUsageRecord struct {
	SessionID string     `json:"session_id,omitempty"`
	AgentName string     `json:"agent_name"`
	Model     string     `json:"model"`
	Cost      float64    `json:"cost"`
	Usage     chat.Usage `json:"usage"`
}

// Message is a message from an agent
type Message struct {
	// ID is the database ID of the message (used for persistence tracking)
	ID        int64        `json:"-"`
	AgentName string       `json:"agent_name"`
	Message   chat.Message `json:"message"`
	// Implicit is an optional field to indicate if the message shouldn't be shown to the user. It's needed for special  situations
	// like when an agent transfers a task to another agent - new session is created with a default user message, but this shouldn't be shown to the user.
	// Such messages should be marked as true
	Implicit bool `json:"implicit,omitempty"`
}

// UnmarshalJSON accepts both the current "agent_name" key and the legacy
// "agentName" key emitted by exports prior to the rename. When "agent_name"
// is absent or empty, a non-empty legacy value wins; absent and empty are
// deliberately not distinguished since no producer emits both keys.
func (m *Message) UnmarshalJSON(data []byte) error {
	type message Message // alias to avoid infinite recursion
	aux := struct {
		*message

		LegacyAgentName string `json:"agentName"`
	}{message: (*message)(m)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if m.AgentName == "" {
		m.AgentName = aux.LegacyAgentName
	}
	return nil
}

func ImplicitUserMessage(content string) *Message {
	return ImplicitUserMessageAt(time.Now(), content)
}

// ImplicitUserMessageAt is like ImplicitUserMessage but stamps the message with
// an explicit creation time, letting callers (and tests) avoid the wall clock.
func ImplicitUserMessageAt(createdAt time.Time, content string) *Message {
	return newUserMessageAt(createdAt, content, true, nil)
}

func UserMessage(content string, multiContent ...chat.MessagePart) *Message {
	return UserMessageAt(time.Now(), content, multiContent...)
}

// UserMessageAt is like UserMessage but stamps the message with an explicit
// creation time, letting callers (and tests) avoid the wall clock.
func UserMessageAt(createdAt time.Time, content string, multiContent ...chat.MessagePart) *Message {
	return newUserMessageAt(createdAt, content, false, multiContent)
}

func newUserMessageAt(createdAt time.Time, content string, implicit bool, multiContent []chat.MessagePart) *Message {
	var id string
	if !implicit {
		id = uuid.NewV4().String()
	}
	return &Message{
		Implicit: implicit,
		Message: chat.Message{
			Role:         chat.MessageRoleUser,
			MessageID:    id,
			Content:      content,
			MultiContent: multiContent,
			CreatedAt:    createdAt.Format(time.RFC3339),
		},
	}
}

func NewAgentMessage(agentName string, message *chat.Message) *Message {
	return &Message{
		AgentName: agentName,
		Message:   *message,
	}
}

func SystemMessage(content string) *Message {
	return SystemMessageAt(time.Now(), content)
}

// SystemMessageAt is like SystemMessage but stamps the message with an explicit
// creation time, letting callers (and tests) avoid the wall clock.
func SystemMessageAt(createdAt time.Time, content string) *Message {
	return &Message{
		Message: chat.Message{
			Role:      chat.MessageRoleSystem,
			Content:   content,
			CreatedAt: createdAt.Format(time.RFC3339),
		},
	}
}

// Helper functions for creating SessionItems

// NewMessageItem creates a SessionItem containing a message
func NewMessageItem(msg *Message) Item {
	return Item{Message: msg}
}

// NewSubSessionItem creates a SessionItem containing a sub-session
func NewSubSessionItem(subSession *Session) Item {
	return Item{SubSession: subSession}
}

// NewErrorItem creates a SessionItem containing a recorded error
func NewErrorItem(e *Error) Item {
	return Item{Error: e}
}

// NewTerminationItem creates a SessionItem containing a termination marker
func NewTerminationItem(t *Termination) Item {
	return Item{Termination: t}
}

// cloneMessage returns a deep copy of a session Message.
// It copies the inner chat.Message's slice and pointer fields so that the
// returned value shares no mutable state with the original.
func cloneMessage(m *Message) *Message {
	cp := *m
	cp.Message = m.Message.Clone()
	return &cp
}

func (s *Session) snapshotItems() []Item {
	return s.MessagesSnapshotFrom(0)
}

// MessagesSnapshotFrom copies items starting at the given item index under
// s.mu. Sub-sessions remain live references with their own locking.
func (s *Session) MessagesSnapshotFrom(start int) []Item {
	s.mu.RLock()
	defer s.mu.RUnlock()
	source := s.Messages[start:]
	items := make([]Item, len(source))
	for i, item := range source {
		items[i] = item
		if item.Message != nil {
			items[i].Message = cloneMessage(item.Message)
		}
		if item.Usage != nil {
			usage := *item.Usage
			items[i].Usage = &usage
		}
		items[i].Compaction = item.Compaction.Clone()
		items[i].Evaluation = cloneEvaluation(item.Evaluation)
		items[i].AuxiliaryUsage = cloneAuxiliaryUsage(item.AuxiliaryUsage)
		items[i].RoutingDecision = cloneRoutingDecision(item.RoutingDecision)
	}
	return items
}

// Session helper methods

// AddMessage adds a message to the session and returns the index the new
// item occupies in s.Messages. Callers that need to stamp an event with the
// message's position (e.g. UserMessageEvent.SessionPosition) must use this
// return value rather than a separate len(sess.Messages)-1 read: the latter
// races with concurrent AddMessage/ApplyCompaction calls (e.g. from a live
// HTTP AddMessage while a stream is running) and can also observe a later,
// larger length than the one that matched this append.
func (s *Session) AddMessage(msg *Message) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addMessageLocked(msg)
}

// withPromptID gives a new explicit prompt a stable identity while preserving
// the row identity of messages loaded from older transcripts.
func (m *Message) withPromptID() *Message {
	if m == nil || m.Implicit || m.Message.Role != chat.MessageRoleUser || m.Message.MessageID != "" || m.ID != 0 {
		return m
	}
	cloned := *m
	cloned.Message.MessageID = uuid.NewV4().String()
	return &cloned
}

func promptIdentity(m *Message) string {
	if m == nil {
		return ""
	}
	if m.Message.MessageID != "" {
		return "message:" + m.Message.MessageID
	}
	if m.ID != 0 {
		return "row:" + strconv.FormatInt(m.ID, 10)
	}
	return ""
}

// MarkPromptAccepted records that the runtime admitted a user prompt to the model.
// The marker survives a provider failure, so later runs do not confuse an
// older hook_blocked error with the outcome of the accepted retry.
func (s *Session) MarkPromptAccepted(msg *Message) bool {
	id := promptIdentity(msg)
	if id == "" {
		return false
	}
	key := acceptedPromptAttributePrefix + id
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Attributes != nil && s.Attributes[key] == "true" {
		return false
	}
	if s.Attributes == nil {
		s.Attributes = make(map[string]string)
	}
	s.Attributes[key] = "true"
	s.markDirtyAttrLocked(key)
	return true
}

// PromptAccepted reports whether a user prompt was previously admitted to the
// model. Message IDs are preferred, with legacy row IDs kept as
// a fallback for old transcripts.
func (s *Session) PromptAccepted(msg *Message) bool {
	id := promptIdentity(msg)
	if id == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Attributes[acceptedPromptAttributePrefix+id] == "true"
}

func (s *Session) normalizePromptIDs() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.Messages {
		item := &s.Messages[i]
		item.Message = item.Message.withPromptID()
	}
}

func (s *Session) addMessageLocked(msg *Message) int {
	if msg != nil {
		msg = msg.withPromptID()
		chat.CapToolResultContent(&msg.Message, s.MaxToolResultTokens)
		// Transcripts never carry request-assembly marks (see
		// chat.Message.CacheControl and TurnScoped); one slipping in here
		// (e.g. echoed back by an API client) would resurface on every
		// future prompt assembly.
		msg.Message.CacheControl = false
		msg.Message.TurnScoped = false
		msg.Message.Unstored = false
	}
	s.Messages = append(s.Messages, NewMessageItem(msg))
	return len(s.Messages) - 1
}

// MarshalJSON takes a consistent snapshot while encoding mutable session
// state. In particular, SetAttribute may otherwise mutate a map while the JSON
// encoder is iterating it.
func (s *Session) MarshalJSON() ([]byte, error) {
	if s == nil {
		return []byte("null"), nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	type sessionJSON Session
	return json.Marshal((*sessionJSON)(s))
}

// SetUsage records cumulative input/output token counts under s.mu.
// The runtime stream goroutine and store snapshots race on these fields
// without it.
func (s *Session) SetUsage(input, output int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.InputTokens = input
	s.OutputTokens = output
}

// Usage returns a consistent snapshot of the cumulative input/output
// token counts.
func (s *Session) Usage() (input, output int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.InputTokens, s.OutputTokens
}

// TokensAndCost returns a consistent snapshot of the cumulative token
// counts together with the session-level cost, the read-side counterpart
// to SetTokensAndCost.
func (s *Session) TokensAndCost() (inputTokens, outputTokens int64, cost float64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.InputTokens, s.OutputTokens, s.Cost
}

// SetTokensAndCost atomically records the cumulative token counts
// together with the session-level cost under s.mu. Granular store
// updates (e.g. InMemorySessionStore.UpdateSessionTokens) and event
// importers write these fields cross-goroutine with readers such as
// the runtime's UpdateSession snapshot, which reads them under the same
// lock.
func (s *Session) SetTokensAndCost(inputTokens, outputTokens int64, cost float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.InputTokens = inputTokens
	s.OutputTokens = outputTokens
	s.Cost = cost
}

// InheritPersistedMetadata copies the metadata UpdateSession writes from src
// onto s. A same-ID replacement cloned before those writes committed must not
// persist its stale snapshot over them. Messages, identity and the limits of the
// current agent stay put.
func (s *Session) InheritPersistedMetadata(src *Session) {
	if s == nil || src == nil || s == src {
		return
	}

	src.mu.RLock()
	titleState := src.titleStateLocked()
	toolsApproved := src.ToolsApproved
	safety := src.SafetyPolicy
	prior := src.PriorSafetyPolicy
	hideToolResults := src.HideToolResults
	workingDir := src.WorkingDir
	sendUserMessage := src.SendUserMessage
	inputTokens := src.InputTokens
	outputTokens := src.OutputTokens
	cost := src.persistenceCostLocked()
	perms := src.Permissions.Clone()
	attrs := maps.Clone(src.Attributes)
	overrides := cloneStringMap(src.AgentModelOverrides)
	customModels := slices.Clone(src.CustomModelsUsed)
	evals := cloneEvalCriteria(src.Evals)
	attached := slices.Clone(src.AttachedFiles)
	instruction := src.InstructionContext.Clone()
	parentID := src.ParentID
	src.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.setTitleStateLocked(mergeTitleState(s.titleStateLocked(), titleState))
	s.ToolsApproved = toolsApproved
	s.SafetyPolicy = safety
	s.PriorSafetyPolicy = prior
	s.HideToolResults = hideToolResults
	s.WorkingDir = workingDir
	s.SendUserMessage = sendUserMessage
	// Starred is updated directly in the store (SetSessionStarred) rather than
	// on the live session, so preserve the replacement's loaded value.
	s.InputTokens = inputTokens
	s.OutputTokens = outputTokens
	s.Cost = cost
	s.inheritedCost = cost
	s.inheritedCostOffset = max(0, cost-s.totalCostLocked())
	s.Permissions = perms
	s.Attributes = attrs
	s.AgentModelOverrides = overrides
	s.CustomModelsUsed = customModels
	s.Evals = evals
	s.AttachedFiles = attached
	s.InstructionContext = instruction
	s.ParentID = parentID
}

// SyncCost records the session's total cost, sub-sessions included, in the
// session-level field under s.mu and returns it, so that rows written from
// this session carry the same cost the store was last told.
func (s *Session) SyncCost() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Cost = s.totalCostLocked() + s.inheritedCostOffset
	return s.Cost
}

// SetTitle updates the session title manually under s.mu, marking it as
// manual and bumping the title version so in-flight or future automatic
// title jobs cannot overwrite it.
func (s *Session) SetTitle(title string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Title = title
	s.titleMeta.source = TitleSourceManual
	s.titleMeta.version++
}

// TitleSnapshot returns the session title under s.mu, the read-side
// counterpart to SetTitle. Named TitleSnapshot because the Title field
// and a method cannot share the name.
func (s *Session) TitleSnapshot() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Title
}

// ApplyCompaction atomically resets the session's cumulative token counts,
// derives scalar cost from canonical item history including the new summary,
// and appends that summary under s.mu.
func (s *Session) ApplyCompaction(inputTokens, outputTokens int64, item Item) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyCompactionLocked(inputTokens, outputTokens, s.totalCostLocked()+item.Cost, item)
}

func (s *Session) applyCompaction(inputTokens, outputTokens int64, resultingCost float64, item Item) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyCompactionLocked(inputTokens, outputTokens, resultingCost, item)
}

func (s *Session) applyCompactionLocked(inputTokens, outputTokens int64, resultingCost float64, item Item) {
	s.InputTokens = inputTokens
	s.OutputTokens = outputTokens
	s.Cost = resultingCost
	s.Messages = append(s.Messages, item)
}

// AddSubSession adds a sub-session to the session as embedded history,
// e.g. when a store hydrates a parent with its children. Its cost counts
// as embedded (see EmbeddedSubSessionCost); use AddLiveSubSession for a
// sub-session that ran live in this process.
func (s *Session) AddSubSession(subSession *Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Messages = append(s.Messages, NewSubSessionItem(subSession))
}

// AddLiveSubSession adds a sub-session that ran live in this process: it
// has its own TokenUsageEvent entry, having reported its own cost through
// its own events, so EmbeddedSubSessionCost skips it to avoid double
// counting in per-session aggregations.
func (s *Session) AddLiveSubSession(subSession *Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item := NewSubSessionItem(subSession)
	item.liveAttached = true
	s.Messages = append(s.Messages, item)
}

// AddError appends a recorded error to the session so it survives reload and
// JSON export.
func (s *Session) AddError(e *Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Messages = append(s.Messages, NewErrorItem(e))
}

// AddTermination appends a structured termination marker to the session so
// the stop's chronological position survives reload and JSON export.
func (s *Session) AddTermination(t *Termination) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Messages = append(s.Messages, NewTerminationItem(t))
}

// Termination returns a copy of the first structured termination marker
// recorded in the session's items, or nil when the run was never stopped
// by one.
func (s *Session) Termination() *Termination {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.Messages {
		if s.Messages[i].Termination != nil {
			return new(*s.Messages[i].Termination)
		}
	}
	return nil
}

// Duration calculates the duration of the session from message timestamps.
func (s *Session) Duration() time.Duration {
	messages := s.GetAllMessages()
	if len(messages) < 2 {
		return 0
	}

	first, err := time.Parse(time.RFC3339, messages[0].Message.CreatedAt)
	if err != nil {
		return 0
	}

	last, err := time.Parse(time.RFC3339, messages[len(messages)-1].Message.CreatedAt)
	if err != nil {
		return 0
	}

	return last.Sub(first)
}

// AllowedDirectories returns the directories that should be considered safe for tools
func (s *Session) AllowedDirectories() []string {
	if s.WorkingDir == "" {
		return nil
	}
	return []string{s.WorkingDir}
}

// GetAllMessages extracts the stored messages, including sub-sessions and all stream attempts.
func (s *Session) GetAllMessages() []Message {
	return s.getAllMessages(false)
}

// GetAllConversationMessages includes sub-sessions and messages from before
// compaction, while omitting superseded attempts and empty retry records.
func (s *Session) GetAllConversationMessages() []Message {
	return s.getAllMessages(true)
}

func (s *Session) getAllMessages(filterRetries bool) []Message {
	items := s.snapshotItems()
	if filterRetries {
		items = ConversationItems(items)
	}

	var messages []Message
	for _, item := range items {
		if isNonSystemMessage(item) {
			messages = append(messages, *item.Message)
		} else if item.IsSubSession() {
			messages = append(messages, item.SubSession.getAllMessages(filterRetries)...)
		}
	}
	return messages
}

// GetAllErrors extracts all recorded errors from the session, including from
// sub-sessions, in item order. Recorded errors live alongside messages as
// session items but are not part of the conversation, so exports that build
// on GetAllMessages need this to surface failures for diagnostics.
func (s *Session) GetAllErrors() []Error {
	items := s.snapshotItems()

	var errs []Error
	for _, item := range items {
		if item.IsError() {
			errs = append(errs, *item.Error)
		} else if item.IsSubSession() {
			errs = append(errs, item.SubSession.GetAllErrors()...)
		}
	}
	return errs
}

func isNonSystemMessage(item Item) bool {
	return item.IsMessage() && item.Message.Message.Role != chat.MessageRoleSystem
}

// OwnMessages returns this session's non-system conversation messages for prompt
// accounting. GetAllMessages also includes sub-sessions and superseded attempts.
func (s *Session) OwnMessages() []Message {
	items := ConversationItems(s.snapshotItems())

	var messages []Message
	for _, item := range items {
		if isNonSystemMessage(item) {
			messages = append(messages, *item.Message)
		}
	}
	return messages
}

// OwnMessageCount returns len(OwnMessages()) without allocating a slice.
func (s *Session) OwnMessageCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	var retries StreamRetryHistory
	for _, item := range slices.Backward(s.Messages) {
		if isNonSystemMessage(item) && !retries.Skip(&item.Message.Message) {
			n++
		}
	}
	return n
}

func (s *Session) GetLastAssistantMessageContent() string {
	return s.getLastMessageContentByRole(chat.MessageRoleAssistant)
}

func (s *Session) GetLastUserMessageContent() string {
	return s.getLastMessageContentByRole(chat.MessageRoleUser)
}

// GetLastUserMessages returns up to n most recent user messages, ordered from oldest to newest.
// Returns nil if n <= 0.
func (s *Session) GetLastUserMessages(n int) []string {
	if n <= 0 {
		return nil
	}
	messages := s.GetAllMessages()
	var userMessages []string
	for i := range messages {
		if messages[i].Message.Role == chat.MessageRoleUser {
			content := strings.TrimSpace(messages[i].Message.Content)
			if content != "" {
				userMessages = append(userMessages, content)
			}
		}
	}
	if len(userMessages) <= n {
		return userMessages
	}
	return userMessages[len(userMessages)-n:]
}

func (s *Session) getLastMessageContentByRole(role chat.MessageRole) string {
	content, _ := s.lastMessageContentByRole(role)
	return content
}

// lastMessageContentByRole walks conversation messages newest-first under RLock,
// including messages in sub-sessions. The bool distinguishes a
// blank match (stops the search) from no match. Usage-only assistant records
// must not mask the output returned to a delegating agent.
func (s *Session) lastMessageContentByRole(role chat.MessageRole) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var retries StreamRetryHistory
	for _, item := range slices.Backward(s.Messages) {
		switch {
		case isNonSystemMessage(item):
			msg := &item.Message.Message
			if retries.Skip(msg) || chat.IsUsageOnlyMessage(msg) {
				continue
			}
			if msg.Role == role {
				return strings.TrimSpace(msg.Content), true
			}
		case item.IsSubSession():
			if content, ok := item.SubSession.lastMessageContentByRole(role); ok {
				return content, true
			}
		}
	}
	return "", false
}

// AddMessageUsageRecord appends a usage record for remote mode where messages aren't stored locally.
// This enables the /cost dialog to show per-message breakdown even when using a remote runtime.
func (s *Session) AddMessageUsageRecord(agentName, model string, cost float64, usage *chat.Usage) {
	s.AddMessageUsageRecordForSession(s.ID, agentName, model, cost, usage)
}

// AddMessageUsageRecordForSession retains provenance when child events reach a parent UI.
func (s *Session) AddMessageUsageRecordForSession(sessionID, agentName, model string, cost float64, usage *chat.Usage) {
	if usage == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.MessageUsageHistory = append(s.MessageUsageHistory, MessageUsageRecord{
		SessionID: sessionID,
		AgentName: agentName,
		Model:     model,
		Cost:      cost,
		Usage:     *usage,
	})
}

// MessageUsageHistorySnapshot returns a copy of the per-message usage
// records, the lock-safe read-side counterpart to AddMessageUsageRecord for
// callers on other goroutines (e.g. the TUI cost dialog).
func (s *Session) MessageUsageHistorySnapshot() []MessageUsageRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.MessageUsageHistory)
}

// AddAttachedFile records absPath as a file the user attached to this session.
// The path must be absolute; relative paths are silently dropped (with a debug
// log) since they would be ambiguous to sub-agents started in a fresh working
// directory. Empty paths and duplicates already present in AttachedFiles are
// also dropped.
//
// The recorded paths are propagated to sub-sessions created via task transfer
// so that delegated agents can read the same files without having to scan the
// workspace or guess from a bare filename.
func (s *Session) AddAttachedFile(absPath string) {
	if absPath == "" {
		return
	}
	if !filepath.IsAbs(absPath) {
		slog.Debug("ignoring non-absolute attached file path", "session_id", s.ID, "path", absPath)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.Contains(s.AttachedFiles, absPath) {
		return
	}
	s.AttachedFiles = append(s.AttachedFiles, absPath)
	s.markDirtyFieldLocked(dirtyAttachedFiles)
}

// RemoveAttachedFile removes absPath from the session's attached files and
// reports whether it was present. Removing a path only stops it from being
// propagated to future sub-agent delegations and skill prompts; file content
// already inlined in past messages is untouched.
func (s *Session) RemoveAttachedFile(absPath string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.Index(s.AttachedFiles, absPath)
	if i < 0 {
		return false
	}
	s.AttachedFiles = slices.Delete(s.AttachedFiles, i, i+1)
	s.markDirtyFieldLocked(dirtyAttachedFiles)
	return true
}

// AttachedFilesSnapshot returns a copy of the session's attached file paths.
// Callers may freely mutate the returned slice without affecting the session.
func (s *Session) AttachedFilesSnapshot() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.AttachedFiles)
}

// AttributesSnapshot returns an independent copy of the session attributes.
func (s *Session) AttributesSnapshot() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.Attributes)
}

type dirtyField uint16

const (
	dirtySafety dirtyField = 1 << iota
	dirtyToolsApproved
	dirtyPermissions
	dirtyModels
	dirtyMaxIterations
	dirtyWorkingDir
	dirtySendUserMessage
	dirtyToolset
	dirtyAttachedFiles
)

const dirtyFieldBitCount = 9

type dirtySnapshot struct {
	gen    uint64
	fields dirtyField
	attrs  map[string]struct{}
}

// DirtyMarker captures a Session's dirty-field tracking before an optimistic
// in-memory mutation so rollback on persistence failure can restore only the
// mutated fields without clobbering concurrent mutations or resurrecting cleared bits.
type DirtyMarker struct {
	fields dirtyField
}

// CaptureDirtyState snapshots the Session's current dirty field markers.
func (s *Session) CaptureDirtyState() DirtyMarker {
	if s == nil {
		return DirtyMarker{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return DirtyMarker{
		fields: s.dirtyFields,
	}
}

func (s *Session) restoreFieldDirtyMaskLocked(m DirtyMarker, mask dirtyField) {
	for i := range dirtyFieldBitCount {
		bit := dirtyField(1 << i)
		if mask&bit == 0 {
			continue
		}
		if m.fields&bit == 0 {
			s.dirtyFields &^= bit
			s.dirtyFieldGens[i] = 0
		}
	}
}

// ClearDirtyState resets dirty-attribute and dirty-field markers after
// persisting sess to a store so subsequent reused-session runs pick up fresh store state.
func (s *Session) ClearDirtyState() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dirtyAttrs = nil
	s.dirtyFields = 0
	s.dirtyFieldGens = [dirtyFieldBitCount]uint64{}
}

// clearDirtyStateUpTo clears dirty-attribute and dirty-field markers whose
// recording generation is at or before maxGen, preserving concurrent mutations
// applied after a persistence snapshot was captured and keeping dirtyToolset
// intact when savedToolset is false.
func (s *Session) clearDirtyStateUpTo(maxGen uint64, savedToolset bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, gen := range s.dirtyAttrs {
		if !savedToolset && IsToolsetAttributeKey(k) {
			continue
		}
		if gen <= maxGen {
			delete(s.dirtyAttrs, k)
		}
	}
	if len(s.dirtyAttrs) == 0 {
		s.dirtyAttrs = nil
	}
	for i := range dirtyFieldBitCount {
		bit := dirtyField(1 << i)
		if bit == dirtyToolset && !savedToolset {
			continue
		}
		if s.dirtyFields&bit != 0 && s.dirtyFieldGens[i] <= maxGen {
			s.dirtyFields &^= bit
			s.dirtyFieldGens[i] = 0
		}
	}
}

func (s *Session) dirtyGeneration() uint64 {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.dirtyGen
}

func (s *Session) dirtySnapshotLocked() dirtySnapshot {
	var attrs map[string]struct{}
	if len(s.dirtyAttrs) > 0 {
		attrs = make(map[string]struct{}, len(s.dirtyAttrs))
		for k := range s.dirtyAttrs {
			attrs[k] = struct{}{}
		}
	}
	return dirtySnapshot{
		gen:    s.dirtyGen,
		fields: s.dirtyFields,
		attrs:  attrs,
	}
}

func (s *Session) markDirtyFieldLocked(mask dirtyField) {
	if mask == 0 {
		return
	}
	s.dirtyGen++
	gen := s.dirtyGen
	s.dirtyFields |= mask
	for i := range dirtyFieldBitCount {
		if mask&(1<<i) != 0 {
			s.dirtyFieldGens[i] = gen
		}
	}
}

func (s *Session) markDirtyAttrLocked(key string) {
	s.dirtyGen++
	if s.dirtyAttrs == nil {
		s.dirtyAttrs = make(map[string]uint64)
	}
	s.dirtyAttrs[key] = s.dirtyGen
}

// SetAttribute sets a session attribute. Empty keys are ignored because they
// cannot form a meaningful namespaced metadata key.
func (s *Session) SetAttribute(key, value string) {
	if key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Attributes == nil {
		s.Attributes = make(map[string]string)
	}
	s.Attributes[key] = value
	s.markDirtyAttrLocked(key)
}

// DeleteAttribute deletes a session attribute. An empty key is a no-op,
// matching SetAttribute and WithAttributes.
func (s *Session) DeleteAttribute(key string) {
	if key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.Attributes, key)
	s.markDirtyAttrLocked(key)
}

// DelegationLineageSnapshot returns a copy of the session's delegation
// lineage. Callers may freely mutate the returned slice without affecting
// the session.
func (s *Session) DelegationLineageSnapshot() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.DelegationLineage)
}

// AllowsAgentHandoffs distinguishes routing-enabled forks from hard-pinned background tasks.
func (s *Session) AllowsAgentHandoffs() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.routing.allowHandoffs
}

// HandoffAgent returns the session-local agent selected by an intentional handoff.
func (s *Session) HandoffAgent() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.routing.handoffAgent
}

// TryAgentHandoff changes only opted-in session routing, never the initial pin.
func (s *Session) TryAgentHandoff(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.routing.allowHandoffs || name == "" {
		return false
	}
	s.routing.handoffAgent = name
	return true
}

// VisibleExchanges returns the user-visible conversation, oldest first: real user
// messages and assistant replies that are final (no tool calls). System messages,
// tool transcripts, implicit messages, and sub-session contents are excluded.
func (s *Session) VisibleExchanges() []chat.Message {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return visibleExchanges(ConversationItems(s.Messages))
}

// Prompt returns the message a run of the session starts from, and its
// position in the transcript: the conversation's last item, when it is a
// message the user wrote. A session that ends on anything else (an answer, a
// tool result, a summary, a note the runtime left) has no prompt: it is run
// again without new input. The usage of a side request is no part of the
// conversation, and can land behind a prompt before its run starts.
func (s *Session) Prompt() (chat.Message, int, bool) {
	item, position, ok := s.PromptItem()
	return item.Message, position, ok
}

// PromptItem returns the prompt with its database identity, if it was loaded from a store.
func (s *Session) PromptItem() (Message, int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for position, item := range slices.Backward(s.Messages) {
		if item.AuxiliaryUsage != nil {
			continue
		}
		if !item.IsMessage() || item.Message.Implicit || item.Message.Message.Role != chat.MessageRoleUser {
			break
		}
		normalized := item.Message.withPromptID()
		s.Messages[position].Message = normalized
		return *normalized, position, true
	}
	return Message{}, -1, false
}

// NewestRequest splits the visible conversation at the newest user request.
// It returns the request's text, the exchanges before it, and whether a
// visible reply has followed it. The request is looked up in the transcript
// itself: one with nothing visible to it, as when it is made of attachments
// only, has no text and is not mistaken for the request before it. Without
// any request, history is the whole visible conversation.
func (s *Session) NewestRequest() (request string, history []chat.Message, answered bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	items := ConversationItems(s.Messages)
	for i, item := range slices.Backward(items) {
		if item.IsMessage() && !item.Message.Implicit && item.Message.Message.Role == chat.MessageRoleUser {
			replies := visibleExchanges(items[i+1:])
			return item.Message.Message.Content, visibleExchanges(items[:i]), len(replies) > 0
		}
	}
	return "", visibleExchanges(items), false
}

func visibleExchanges(items []Item) []chat.Message {
	var out []chat.Message
	for _, item := range items {
		if !item.IsMessage() || item.Message.Implicit {
			continue
		}
		msg := item.Message.Message
		if strings.TrimSpace(msg.Content) == "" || len(msg.ToolCalls) > 0 {
			continue
		}
		if msg.Role != chat.MessageRoleUser && msg.Role != chat.MessageRoleAssistant {
			continue
		}
		out = append(out, chat.Message{Role: msg.Role, Content: msg.Content})
	}
	return out
}

// Routed reports whether hook routing owns this session's active agent.
func (s *Session) Routed() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.routing.routed
}

// SetRouted opts the session into hook routing for its lifetime.
func (s *Session) SetRouted() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routing.routed = true
}

// RouteAgent returns the session-local agent selected by routing, or "" when
// the conversation is at its entry agent.
func (s *Session) RouteAgent() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.routing.routeAgent
}

// SetRouteAgent selects the session-local active agent; "" returns to the entry agent.
func (s *Session) SetRouteAgent(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routing.routeAgent = name
}

// IsSubSession returns true if this session is a sub-session (has a parent).
func (s *Session) IsSubSession() bool {
	return s.ParentID != ""
}

// Root returns the top-level session set by WithRootOf, or s itself.
func (s *Session) Root() *Session {
	if s.root != nil {
		return s.root
	}
	return s
}

// MessageCount returns the number of items that contain a message.
func (s *Session) MessageCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	n := 0
	for _, item := range s.Messages {
		if item.IsMessage() {
			n++
		}
	}
	return n
}

// AllMessageCount returns len(GetAllMessages()) without cloning messages.
func (s *Session) AllMessageCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	n := 0
	for _, item := range s.Messages {
		switch {
		case item.IsMessage() && item.Message.Message.Role != chat.MessageRoleSystem:
			n++
		case item.IsSubSession():
			n += item.SubSession.AllMessageCount()
		}
	}
	return n
}

// ItemCount returns the total number of items in s.Messages — messages,
// sub-sessions, summaries, and recorded errors alike. Unlike MessageCount,
// it counts every item, matching what len(s.Messages) would return outside
// the lock. Hot paths that need "the index the next appended item will
// occupy" (e.g. before calling AddSubSession) should use this instead of
// reading len(sess.Messages) directly, which races with concurrent
// AddMessage/ApplyCompaction.
func (s *Session) ItemCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.Messages)
}

// AllItemCount counts items recursively, including non-message accounting records.
func (s *Session) AllItemCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	n := len(s.Messages)
	for _, item := range s.Messages {
		if item.IsSubSession() {
			n += item.SubSession.AllItemCount()
		}
	}
	return n
}

// MessagesSnapshot returns a lock-safe copy of the session's items, deep-
// copying messages and evaluations so callers cannot mutate stored records.
// It is the exported counterpart of snapshotItems for
// callers outside this package (e.g. pkg/server's ForkSession) that need to
// iterate Messages without racing session.mu; in-package callers should keep
// using snapshotItems directly.
func (s *Session) MessagesSnapshot() []Item {
	return s.snapshotItems()
}

// TotalCost computes the total cost of a session by walking all messages,
// sub-sessions, summaries, and evaluations. It does not use the session-level Cost
// field, which exists only for backward-compatible persistence.
func (s *Session) TotalCost() float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.totalCostLocked()
}

// HasUnpricedUsage reports whether the numeric total omits any recorded usage
// with unknown pricing, including in sub-sessions.
func (s *Session) HasUnpricedUsage() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, item := range s.Messages {
		if item.Unpriced || (item.IsMessage() && item.Message.Message.Unpriced) ||
			(item.AuxiliaryUsage != nil && item.AuxiliaryUsage.Cost == nil) ||
			(item.Evaluation != nil && item.Evaluation.Cost == nil) ||
			(item.IsSubSession() && item.SubSession.HasUnpricedUsage()) {
			return true
		}
	}
	return false
}

func (s *Session) totalCostLocked() float64 {
	var cost float64
	for _, item := range s.Messages {
		switch {
		case item.IsMessage():
			cost += item.Message.Message.Cost
		case item.IsSubSession():
			cost += item.SubSession.TotalCost()
		}
		if item.Evaluation != nil && item.Evaluation.Cost != nil {
			cost += *item.Evaluation.Cost
		}
		if item.AuxiliaryUsage != nil && item.AuxiliaryUsage.Cost != nil {
			cost += *item.AuxiliaryUsage.Cost
		}
		cost += item.Cost
	}
	return min(math.MaxFloat64, cost)
}

// OwnCost returns only this session's direct cost: its own messages and
// item-level costs (e.g. compaction, evaluations and side requests). It excludes sub-session costs.
// This is used for live event emissions where sub-sessions report their
// own costs separately.
func (s *Session) OwnCost() float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var cost float64
	for _, item := range s.Messages {
		if item.IsMessage() {
			cost += item.Message.Message.Cost
		}
		if item.Evaluation != nil && item.Evaluation.Cost != nil {
			cost += *item.Evaluation.Cost
		}
		if item.AuxiliaryUsage != nil && item.AuxiliaryUsage.Cost != nil {
			cost += *item.AuxiliaryUsage.Cost
		}
		cost += item.Cost
	}
	return min(math.MaxFloat64, cost)
}

// EmbeddedSubSessionCost returns the total cost of sub-sessions that were
// already embedded when this session was loaded (restored or branched
// history), excluding sub-sessions attached live via AddLiveSubSession.
// Embedded sub-sessions never emit their own TokenUsageEvents, so live
// cost reporting must fold their cost into this session's own cost;
// live sub-sessions report theirs through separate per-session events.
func (s *Session) EmbeddedSubSessionCost() float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var cost float64
	for _, item := range s.Messages {
		if item.IsSubSession() && !item.liveAttached {
			cost += item.SubSession.TotalCost()
		}
	}
	return min(math.MaxFloat64, cost)
}

// ModelStateSnapshot returns independent copies of the session's model state.
func (s *Session) ModelStateSnapshot() (map[string]string, []string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneStringMap(s.AgentModelOverrides), slices.Clone(s.CustomModelsUsed)
}

// AgentModelOverride returns the override for agentName, if present.
func (s *Session) AgentModelOverride(agentName string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	modelRef, ok := s.AgentModelOverrides[agentName]
	return modelRef, ok
}

// SetAgentModelOverride updates an override and custom-model history atomically.
func (s *Session) SetAgentModelOverride(agentName, modelRef string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markDirtyFieldLocked(dirtyModels)
	s.setAgentModelOverrideLocked(agentName, modelRef)
}

// SyncCommittedAgentModelOverride mirrors an override already committed to the
// session store onto s without marking dirtyModels or disturbing other dirty state.
func (s *Session) SyncCommittedAgentModelOverride(agentName, modelRef string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setAgentModelOverrideLocked(agentName, modelRef)
}

func (s *Session) setAgentModelOverrideLocked(agentName, modelRef string) {
	if modelRef == "" {
		delete(s.AgentModelOverrides, agentName)
		return
	}
	if s.AgentModelOverrides == nil {
		s.AgentModelOverrides = make(map[string]string)
	}
	s.AgentModelOverrides[agentName] = modelRef
	if strings.Contains(modelRef, "/") && !slices.Contains(s.CustomModelsUsed, modelRef) {
		s.CustomModelsUsed = append(s.CustomModelsUsed, modelRef)
	}
}

// ReplaceModelState atomically restores model state from independent copies.
func (s *Session) ReplaceModelState(overrides map[string]string, customModels []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markDirtyFieldLocked(dirtyModels)
	s.AgentModelOverrides = cloneStringMap(overrides)
	s.CustomModelsUsed = slices.Clone(customModels)
}

// RollbackModelState reverts model state to overrides/customModels while
// restoring only dirtyModels dirtiness captured before the optimistic mutation.
func (s *Session) RollbackModelState(overrides map[string]string, customModels []string, before DirtyMarker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.AgentModelOverrides = cloneStringMap(overrides)
	s.CustomModelsUsed = slices.Clone(customModels)
	s.restoreFieldDirtyMaskLocked(before, dirtyModels)
}

// now returns the session's current time, falling back to time.Now for
// sessions created without a clock (e.g. JSON deserialization).
func (s *Session) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

type titleMetadata struct {
	source       TitleSource
	version      int64
	autoAttempts int
	refined      bool
}

type routingState struct {
	allowHandoffs bool
	handoffAgent  string
	routed        bool
	routeAgent    string
}

// newID returns a fresh session ID using the session's generator, falling back
// to a random UUID for sessions created without one.
func (s *Session) newID() string {
	if s.idgen != nil {
		return s.idgen()
	}
	return defaultNewID()
}

// New creates a new agent session
func New(opts ...Opt) *Session {
	s := &Session{
		Origin:          "run",
		SendUserMessage: true,
	}

	for _, opt := range opts {
		opt(s)
	}

	// Generate the ID and creation time after options run so that
	// injected clock/ID sources (and WithID) can influence them. WithID short-
	// circuits the generator when an explicit ID was provided.
	if s.ID == "" {
		s.ID = s.newID()
	}
	s.CreatedAt = s.now()

	slog.Debug("Creating new session", "session_id", s.ID)
	return s
}
