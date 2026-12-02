package api

import (
	"time"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/session"
)

type Message struct {
	Role         chat.MessageRole   `json:"role"`
	Content      string             `json:"content"`
	MultiContent []chat.MessagePart `json:"multi_content,omitempty"`
}

// Agent represents an agent in the API
type Agent struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Multi       bool     `json:"multi"`
	Commands    []string `json:"commands,omitempty"`
}

// ErrCodeUnknownSession is the [ErrorResponse.Code] for a request that names
// a session the server does not know. Distinguishing it matters to clients
// like the board: a 404 with this code means "the server is current but the
// session does not exist (yet)" — keep waiting or recreate the session —
// while a 404 without it means the route itself is missing (an older binary
// that predates the endpoint).
const ErrCodeUnknownSession = "unknown_session"

// [ErrorResponse.Code] values returned by POST /api/sessions/:id/compact
// alongside 409 Conflict / 501 Not Implemented, so clients can tell a
// session that must be run first from one that is merely busy.
const (
	// ErrCodeSessionNotRunning: the session exists but has no active runtime
	// on this server (it never ran here, or it was deleted/detached).
	ErrCodeSessionNotRunning = "session_not_running"
	// ErrCodeSessionBusy: the session is running a turn or another
	// server-side operation; retry once it is idle.
	ErrCodeSessionBusy = "session_busy"
	// ErrCodeCompactionInProgress: another compaction of the session (e.g. a
	// TUI /compact) is already running.
	ErrCodeCompactionInProgress = "compaction_in_progress"
	// ErrCodeCompactionUnsupported: the session's runtime cannot compact on
	// demand (e.g. a remote runtime).
	ErrCodeCompactionUnsupported = "compaction_unsupported"
)

// ErrorResponse is the body of an API error that clients may need to react
// to programmatically. Message is human-readable; Code, when set, is a
// stable machine-readable classifier (e.g. [ErrCodeUnknownSession]).
type ErrorResponse struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

// CreateAgentRequest represents a request to create an agent
type CreateAgentRequest struct {
	Prompt string `json:"prompt"`
}

// CreateAgentResponse represents the response from creating an agent
type CreateAgentResponse struct {
	Path string `json:"path"`
	Out  string `json:"out"`
}

// CreateAgentConfigRequest represents a request to create an agent manually
type CreateAgentConfigRequest struct {
	Filename    string `json:"filename"`
	Model       string `json:"model"`
	Description string `json:"description"`
	Instruction string `json:"instruction"`
}

// CreateAgentConfigResponse represents the response from creating an agent config
type CreateAgentConfigResponse struct {
	Filepath string `json:"filepath"`
}

// EditAgentConfigRequest represents a request to edit an agent config
type EditAgentConfigRequest struct {
	AgentConfig latest.Config `json:"agent_config"`
	Filename    string        `json:"filename"`
}

// EditAgentConfigResponse represents the response from editing an agent config
type EditAgentConfigResponse struct {
	Message string `json:"message"`
	Path    string `json:"path"`
	Config  any    `json:"config"`
}

// ImportAgentRequest represents a request to import an agent
type ImportAgentRequest struct {
	FilePath string `json:"file_path"`
}

// ImportAgentResponse represents the response from importing an agent
type ImportAgentResponse struct {
	OriginalPath string `json:"originalPath"`
	TargetPath   string `json:"targetPath"`
	Description  string `json:"description"`
}

// ExportAgentsResponse represents the response from exporting agents
type ExportAgentsResponse struct {
	ZipPath      string `json:"zipPath"`
	ZipFile      string `json:"zipFile"`
	ZipDirectory string `json:"zipDirectory"`
	AgentsDir    string `json:"agentsDir"`
	CreatedAt    string `json:"createdAt"`
}

// PullAgentRequest represents a request to pull an agent
type PullAgentRequest struct {
	Name string `json:"name"`
}

// PullAgentResponse represents the response from pulling an agent
type PullAgentResponse struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// PushAgentRequest represents a request to push an agent
type PushAgentRequest struct {
	Filepath string `json:"filepath"`
	Tag      string `json:"tag"`
}

// PushAgentResponse represents the response from pushing an agent
type PushAgentResponse struct {
	Filepath string `json:"filepath"`
	Tag      string `json:"tag"`
	Digest   string `json:"digest"`
}

// DeleteAgentRequest represents a request to delete an agent
type DeleteAgentRequest struct {
	FilePath string `json:"file_path"`
}

// DeleteAgentResponse represents the response from deleting an agent
type DeleteAgentResponse struct {
	FilePath string `json:"filePath"`
}

// SessionsResponse represents a session in the sessions list
type SessionsResponse struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	CreatedAt    string `json:"created_at"`
	NumMessages  int    `json:"num_messages"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	WorkingDir   string `json:"working_dir,omitempty"`
	Streaming    bool   `json:"streaming,omitempty"`
}

// SessionResponse represents a detailed session
type SessionResponse struct {
	ID            string                     `json:"id"`
	Title         string                     `json:"title"`
	Messages      []session.Message          `json:"messages,omitempty"`
	CreatedAt     time.Time                  `json:"created_at"`
	ToolsApproved bool                       `json:"tools_approved"`
	SafetyPolicy  session.SafetyPolicy       `json:"safety_policy,omitempty"`
	InputTokens   int64                      `json:"input_tokens"`
	OutputTokens  int64                      `json:"output_tokens"`
	WorkingDir    string                     `json:"working_dir,omitempty"`
	Permissions   *session.PermissionsConfig `json:"permissions,omitempty"`
}

// UpdateSessionPermissionsRequest represents a request to update session permissions.
type UpdateSessionPermissionsRequest struct {
	Permissions *session.PermissionsConfig `json:"permissions"`
}

// UpdateSessionSafetyPolicyRequest represents a request to change a
// session's safety mode mid-session. Accepts "strict", "balanced",
// "restricted", "autonomous", "" (legacy default), and the deprecated
// aliases "unsafe" / "safer" / "safe-auto".
type UpdateSessionSafetyPolicyRequest struct {
	SafetyPolicy session.SafetyPolicy `json:"safety_policy"`
}

// ResumeSessionRequest represents a request to resume a session.
// Confirmation is one of "approve", "approve-balanced",
// "approve-autonomous", "approve-tool", "reject" (deprecated aliases
// "approve-session", "approve-safe", "approve-safer" stay accepted).
type ResumeSessionRequest struct {
	Confirmation string `json:"confirmation"`
	Reason       string `json:"reason,omitempty"`    // e.g reason for tool call rejection
	ToolName     string `json:"tool_name,omitempty"` // tool name for approve-tool confirmation
}

// DesktopTokenResponse represents the response from getting a desktop token
type DesktopTokenResponse struct {
	Token string `json:"token"`
}

// ResumeElicitationRequest represents a request to resume with an elicitation response
type ResumeElicitationRequest struct {
	Action  string         `json:"action"`  // "accept", "decline", or "cancel"
	Content map[string]any `json:"content"` // The submitted form data (only present when action is "accept")
	// ElicitationID correlates this response with a specific concurrent
	// elicitation request (see the elicitation_id field on the
	// ElicitationRequestEvent stream event). Optional and additive: when
	// empty, the server falls back to resolving the sole pending request,
	// for backward compatibility with clients that predate per-request
	// correlation (#3584).
	ElicitationID string `json:"elicitation_id,omitempty"`
}

// SteerSessionRequest represents a request to inject user messages into a
// running agent session. The messages are picked up by the agent loop between
// tool execution and the next LLM call.
type SteerSessionRequest struct {
	Messages []Message `json:"messages"`
}

// FollowUpResponse is the response to POST /api/sessions/:id/followup.
//
// Status is one of:
//   - "queued_streaming": delivered; a turn is running (or starting).
//   - "queued_idle": delivered to an idle headless session; it will run on the
//     next turn.
//   - "duplicate": a request with the same Idempotency-Key already landed, so
//     this one was acknowledged without delivering the follow-up again.
//
// Duplicate mirrors the "duplicate" status as a boolean for convenience.
type FollowUpResponse struct {
	Status    string `json:"status"`
	Duplicate bool   `json:"duplicate"`
}

// UpdateSessionTitleRequest represents a request to update a session's title
type UpdateSessionTitleRequest struct {
	Title string `json:"title"`
}

// ForkSessionRequest represents a request to fork a session at the Nth
// user message. UserMessageIndex is a 0-based ordinal counting only
// user-role messages in the parent's flat, user-visible message list;
// the targeted message is excluded from the fork so clients can
// prefill it into the chat input.
type ForkSessionRequest struct {
	UserMessageIndex int `json:"user_message_index"`
}

// UpdateSessionTitleResponse represents the response from updating a session's title
type UpdateSessionTitleResponse struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// AddMessageRequest represents a request to add a message to a session
type AddMessageRequest struct {
	Message *session.Message `json:"message"`
}

// UpdateMessageRequest represents a request to update a message in a session
type UpdateMessageRequest struct {
	Message *session.Message `json:"message"`
}

// CompactSessionRequest is the optional body of POST /api/sessions/:id/compact.
// The whole body may be omitted.
type CompactSessionRequest struct {
	// AdditionalPrompt carries extra summarization instructions, exactly
	// like the argument of the TUI's /compact command.
	AdditionalPrompt string `json:"additional_prompt,omitempty"`
}

// CompactionStatus is the outcome reported by [CompactSessionResponse.Status].
type CompactionStatus string

const (
	// CompactionStatusCompacted means a summary replaced part of the history.
	CompactionStatusCompacted CompactionStatus = "compacted"
	// CompactionStatusSkipped means the request was a no-op: nothing to
	// compact, the model produced no summary, the compaction budget is
	// exhausted, or a hook vetoed it.
	CompactionStatusSkipped CompactionStatus = "skipped"
)

// MaxCompactAdditionalPromptBytes is the maximum size of
// [CompactSessionRequest.AdditionalPrompt], in bytes.
const MaxCompactAdditionalPromptBytes = 32 << 10

// CompactSessionResponse is the response to POST /api/sessions/:id/compact.
//
// Token counts are the session's input/output tallies right before and
// right after the compaction (after a successful one, the input tally is
// the summary's size). Summary, FirstKeptEntry, Cost and Model describe the
// applied summary and are only set when Status is "compacted"; Reason
// explains a "skipped" status.
type CompactSessionResponse struct {
	SessionID          string           `json:"session_id"`
	Status             CompactionStatus `json:"status"`
	Reason             string           `json:"reason,omitempty"`
	Summary            string           `json:"summary,omitempty"`
	FirstKeptEntry     int              `json:"first_kept_entry,omitempty"`
	Cost               float64          `json:"cost,omitempty"`
	Model              string           `json:"model,omitempty"`
	InputTokensBefore  int64            `json:"input_tokens_before"`
	OutputTokensBefore int64            `json:"output_tokens_before"`
	InputTokensAfter   int64            `json:"input_tokens_after"`
	OutputTokensAfter  int64            `json:"output_tokens_after"`
}

// AddSummaryRequest represents a request to add a summary to a session
type AddSummaryRequest struct {
	Summary string `json:"summary"`
	// Tokens is the legacy wire name for FirstKeptEntry, kept so older
	// clients keep working. Deprecated: use FirstKeptEntry.
	Tokens int `json:"tokens,omitempty"`
	// FirstKeptEntry is the index of the first message kept verbatim
	// during the compaction this summary came from.
	FirstKeptEntry int         `json:"first_kept_entry,omitempty"`
	Cost           float64     `json:"cost,omitempty"`
	Model          string      `json:"model,omitempty"`
	Usage          *chat.Usage `json:"usage,omitempty"`
}

// UpdateSessionTokensRequest represents a request to update session token counts
type UpdateSessionTokensRequest struct {
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	Cost         float64 `json:"cost,omitempty"`
}

// SetSessionStarredRequest represents a request to star or unstar a session
type SetSessionStarredRequest struct {
	Starred bool `json:"starred"`
}

// BatchDeleteSessionsRequest represents a request to delete multiple sessions
type BatchDeleteSessionsRequest struct {
	SessionIDs []string `json:"session_ids"`
}

// BatchDeleteSessionsResponse represents the response from batch delete
type BatchDeleteSessionsResponse struct {
	DeletedCount int      `json:"deleted_count"`
	FailedCount  int      `json:"failed_count"`
	FailedIDs    []string `json:"failed_ids,omitempty"`
}

// BatchExportSessionsRequest represents a request to export multiple sessions
type BatchExportSessionsRequest struct {
	SessionIDs []string `json:"session_ids"`
	Format     string   `json:"format,omitempty"` // "json" (default) or "zip"
}

// BatchExportSessionsResponse represents the response from batch export
type BatchExportSessionsResponse struct {
	ExportFormat string `json:"export_format"`
	DataURL      string `json:"data_url,omitempty"`  // Base64 data URL for small exports
	FilePath     string `json:"file_path,omitempty"` // Temporary file path for large exports
	SessionCount int    `json:"session_count"`
}

// HealthResponse represents the response from the health check endpoint
type HealthResponse struct {
	Status  string `json:"status"`
	Version string `json:"version"`
}

// ReadyResponse represents the response from the readiness check endpoint
type ReadyResponse struct {
	Ready          bool   `json:"ready"`
	ActiveSessions int    `json:"active_sessions"`
	StoreConnected bool   `json:"store_connected"`
	ToolsetHealth  string `json:"toolset_health,omitempty"`
	LatestError    string `json:"latest_error,omitempty"`
}

// QueueDepthResponse represents the queue depth information for a session
type QueueDepthResponse struct {
	Steer struct {
		Depth    int `json:"depth"`
		Capacity int `json:"capacity"`
	} `json:"steer"`
	Followup struct {
		Depth    int `json:"depth"`
		Capacity int `json:"capacity"`
	} `json:"followup"`
}

// SessionStatusResponse represents the current runtime state of a session.
// Designed for late-joining SSE consumers that need a state snapshot on connect.
type SessionStatusResponse struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Streaming    bool   `json:"streaming"`
	Agent        string `json:"agent,omitempty"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	NumMessages  int    `json:"num_messages"`
}

// SessionSnapshotResponse is the full, self-contained state of a session: its
// stored fields (messages, tokens, permissions), its live runtime state
// (streaming, current agent), and the sequence number of the most recent
// event on its /events stream.
//
// It exists so a client can rebuild a session's state in a single call and
// then continue without a gap: read the snapshot, then connect to
// GET /api/sessions/:id/events?since=<last_event_seq>. Any event that occurs
// between the snapshot and the stream connecting is buffered and replayed, so
// no transition is lost.
type SessionSnapshotResponse struct {
	ID            string                     `json:"id"`
	Title         string                     `json:"title"`
	CreatedAt     time.Time                  `json:"created_at"`
	WorkingDir    string                     `json:"working_dir,omitempty"`
	Messages      []session.Message          `json:"messages"`
	ToolsApproved bool                       `json:"tools_approved"`
	SafetyPolicy  session.SafetyPolicy       `json:"safety_policy,omitempty"`
	Permissions   *session.PermissionsConfig `json:"permissions,omitempty"`
	InputTokens   int64                      `json:"input_tokens"`
	OutputTokens  int64                      `json:"output_tokens"`

	// Streaming is true when a turn is currently running.
	Streaming bool `json:"streaming"`
	// Agent is the session's current agent, when an active runtime is
	// attached (empty otherwise).
	Agent string `json:"agent,omitempty"`
	// LastEventSeq is the sequence number of the most recent event on the
	// session's /events stream. Connect to /events?since=<LastEventSeq>
	// right after reading the snapshot to tail without missing anything.
	// Zero when the session has no event stream (no events yet, or not
	// attached to a control plane).
	LastEventSeq uint64 `json:"last_event_seq"`
	// Cost is the session's cumulative cost in US dollars, including
	// sub-sessions and item-level costs (e.g. compaction). Clients should
	// prefer it over summing per-message costs, which misses those.
	Cost float64 `json:"cost"`
}

// RunAgentRequest is the body of POST /api/sessions/:id/agent/:agent[/:agent_name].
// It carries the user messages to enqueue plus an optional Model override
// applied to the session's current agent before the turn starts. The
// override is persistent (mirrors what setting a model on the session
// would do) so subsequent turns reuse it. An empty Model leaves the
// current override untouched.
type RunAgentRequest struct {
	Messages []Message `json:"messages"`
	Model    string    `json:"model,omitempty"`
}
