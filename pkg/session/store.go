package session

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker-agent/pkg/chat"
)

var (
	ErrEmptyID        = errors.New("session ID cannot be empty")
	ErrNotFound       = errors.New("session not found")
	ErrAlreadyExists  = errors.New("session already exists")
	ErrOriginMismatch = errors.New("session origin cannot be changed")
	ErrNewerDatabase  = errors.New("session database was created by a newer version of docker-agent")
)

// IsRelativeSessionRef reports whether ref is a relative session reference
// (e.g., "-1", "-2"). Explicit IDs (anything else, including UUIDs) return
// false. Callers use this to distinguish a user-supplied concrete ID — which
// may legitimately not exist yet — from a relative offset that must resolve
// against existing sessions.
func IsRelativeSessionRef(ref string) bool {
	_, isRelative := parseRelativeSessionRef(ref)
	return isRelative
}

// parseRelativeSessionRef checks if ref is a relative session reference (e.g., "-1", "-2")
// and returns the offset and whether it's a relative reference.
// Returns (1, true) for "-1", (2, true) for "-2", etc.
// Returns (0, false) if not a relative reference.
func parseRelativeSessionRef(ref string) (offset int, isRelative bool) {
	if !strings.HasPrefix(ref, "-") {
		return 0, false
	}

	// Try to parse as negative integer
	n, err := strconv.Atoi(ref)
	if err != nil || n >= 0 {
		return 0, false
	}

	return -n, true
}

// ResolveSessionID resolves a session reference to an actual session ID.
// Supports relative references like "-1" (last session), "-2" (second to last), etc.
// If the reference is not relative, it returns the input unchanged.
func ResolveSessionID(ctx context.Context, store Store, ref string) (string, error) {
	offset, isRelative := parseRelativeSessionRef(ref)
	if !isRelative {
		return ref, nil
	}

	summaries, err := store.GetSessionSummaries(ctx)
	if err != nil {
		return "", fmt.Errorf("getting session summaries: %w", err)
	}

	index := offset - 1
	if index >= len(summaries) {
		return "", fmt.Errorf("session offset %d out of range (have %d sessions)", offset, len(summaries))
	}

	return summaries[index].ID, nil
}

type titlesOnlyKey struct{}

// GetSessionTitles requests unordered top-level titles so in-memory stores can skip counting messages.
func GetSessionTitles(ctx context.Context, store Store) ([]string, error) {
	summaries, err := store.GetSessionSummaries(context.WithValue(ctx, titlesOnlyKey{}, true))
	if err != nil {
		return nil, err
	}
	titles := make([]string, len(summaries))
	for index, summary := range summaries {
		titles[index] = summary.Title
	}
	return titles, nil
}

// Summary contains lightweight session metadata for listing purposes.
// This is used instead of loading full Session objects with all messages.
type Summary struct {
	ID          string
	Title       string
	CreatedAt   time.Time
	Starred     bool
	NumMessages int
	Cost        float64
	WorkingDir  string
	Attributes  map[string]string
}

// Store defines the interface for session storage
type Store interface {
	// === Core session operations ===
	AddSession(ctx context.Context, session *Session) error
	// GetSession retrieves a session by ID.
	GetSession(ctx context.Context, id string) (*Session, error)
	// GetSessionByOrigin retrieves a session by ID only when it belongs to origin.
	GetSessionByOrigin(ctx context.Context, id, origin string) (*Session, error)
	GetSessions(ctx context.Context) ([]*Session, error)
	GetSessionSummaries(ctx context.Context) ([]Summary, error)
	// DeleteSession removes the session subtree and its stored media, not workspace files.
	// Callers must stop writers before deleting their sessions.
	DeleteSession(ctx context.Context, id string) error
	UpdateSession(ctx context.Context, session *Session) error // Updates metadata only (not messages/items)
	SetSessionStarred(ctx context.Context, id string, starred bool) error

	// === Granular item operations ===

	// AddMessage adds a message to a session at the next position.
	// Returns the ID of the created message item.
	AddMessage(ctx context.Context, sessionID string, msg *Message) (int64, error)

	// UpdateMessage updates a message belonging to sessionID by its ID.
	// This is called on each streaming delta to keep the persisted message
	// in sync with the in-progress content, and once more with the final
	// payload when the message completes.
	UpdateMessage(ctx context.Context, sessionID string, messageID int64, msg *Message) error

	// AddSubSession creates a sub-session and links it to the parent.
	// The sub-session is stored as a separate session row with parent_id set.
	AddSubSession(ctx context.Context, parentSessionID string, subSession *Session) error

	// PersistCompaction atomically upserts session metadata and its summary item.
	// A missing row is created (matching UpdateSession); an existing row is only
	// updated when its origin matches. Implementations must apply resulting cost
	// and must not append twice when session aliases the stored live object.
	PersistCompaction(ctx context.Context, session *Session, inputTokens, outputTokens int64, item Item) error

	// AddSummary adds a summary item to a session at the next position.
	// item.FirstKeptEntry is the index of the first message kept verbatim during
	// compaction; item.Cost/Model/Usage attribute the summary's spend (zero
	// values when nothing was billed).
	AddSummary(ctx context.Context, sessionID string, item Item) error

	// AddError appends a recorded error item to a session at the next position.
	// Persisting failures lets them survive a reload and travel with a JSON export.
	AddError(ctx context.Context, sessionID string, e *Error) error

	// AddEvaluation appends evaluator usage once per evaluation ID.
	AddEvaluation(ctx context.Context, sessionID string, e *Evaluation) error
	AddRoutingDecision(ctx context.Context, sessionID string, decision *RoutingDecision) error

	// === Granular metadata updates ===

	// UpdateSessionTokens updates only token/cost fields
	UpdateSessionTokens(ctx context.Context, sessionID string, inputTokens, outputTokens int64, cost float64) error

	// UpdateSessionTitle updates only the title
	UpdateSessionTitle(ctx context.Context, sessionID, title string) error

	// UpdateTitleState atomically changes an existing session's title metadata.
	UpdateTitleState(ctx context.Context, id, origin string, change TitleChange) (TitleState, bool, error)

	// Close releases any resources held by the store (e.g., database connections).
	Close() error
}

// storeSnapshotLocked copies persisted metadata while the caller holds s.mu.
// Messages are stored separately. Compaction computes cost from the new summary.
func (s *Session) storeSnapshotLocked(cost float64) *Session {
	return &Session{
		ID:     s.ID,
		Origin: s.Origin,
		Title:  s.Title,
		titleMeta: titleMetadata{
			source:       normalizeTitleSource(s.Title, s.titleMeta.source),
			version:      s.titleMeta.version,
			autoAttempts: s.titleMeta.autoAttempts,
			refined:      s.titleMeta.refined,
		},
		CreatedAt:           s.CreatedAt,
		ToolsApproved:       s.ToolsApproved,
		SafetyPolicy:        s.SafetyPolicy,
		HideToolResults:     s.HideToolResults,
		WorkingDir:          s.WorkingDir,
		SendUserMessage:     s.SendUserMessage,
		MaxIterations:       s.MaxIterations,
		Starred:             s.Starred,
		InputTokens:         s.InputTokens,
		OutputTokens:        s.OutputTokens,
		Cost:                cost,
		inheritedCost:       s.inheritedCost,
		inheritedCostOffset: s.inheritedCostOffset,
		Permissions:         s.Permissions.Clone(),
		Attributes:          maps.Clone(s.Attributes),
		AgentModelOverrides: cloneStringMap(s.AgentModelOverrides),
		modelOverrideRev:    maps.Clone(s.modelOverrideRev),
		CustomModelsUsed:    slices.Clone(s.CustomModelsUsed),
		InstructionContext:  s.InstructionContext.Clone(),
		ParentID:            s.ParentID,
	}
}

func compactionSessionSnapshot(session *Session, inputTokens, outputTokens int64, item Item) (*Session, float64) {
	session.mu.RLock()
	defer session.mu.RUnlock()
	resultingCost := session.totalCostLocked() + session.inheritedCostOffset + item.Cost
	snapshot := session.storeSnapshotLocked(resultingCost)
	snapshot.InputTokens = inputTokens
	snapshot.OutputTokens = outputTokens
	return snapshot, resultingCost
}

// Only explicit user messages are idempotent. Assistant stream attempts and
// other internal messages have their own persistence rules.
func (m *Message) userMessageKey() (promptID string, rowID int64) {
	if m.Implicit || m.Message.Role != chat.MessageRoleUser {
		return "", 0
	}
	if m.Message.MessageID != "" {
		return m.Message.MessageID, 0
	}
	return "", m.ID
}
