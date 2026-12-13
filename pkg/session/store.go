package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/concurrent"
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

	// Close releases any resources held by the store (e.g., database connections).
	Close() error
}

type InMemorySessionStore struct {
	sessions         *concurrent.Map[string, *Session]
	generatedFiles   *concurrent.Map[string, GeneratedFile] // keyed by generatedFileKey
	generatedBlobs   *concurrent.Map[string, []byte]        // keyed by generatedFileKey
	metaMu           sync.Mutex                             // serializes metadata/title state merges against concurrent writers
	scratchpadMu     sync.Mutex
	scratchpads      map[string]map[ScratchpadKey][]string
	scratchpadOwners map[string]string
	messageID        atomic.Int64 // counter for message IDs, incremented via Add(1)
}

func NewInMemorySessionStore() Store {
	return &InMemorySessionStore{
		sessions:       concurrent.NewMap[string, *Session](),
		generatedFiles: concurrent.NewMap[string, GeneratedFile](),
		generatedBlobs: concurrent.NewMap[string, []byte](),
	}
}

func (s *InMemorySessionStore) AddSession(_ context.Context, session *Session) error {
	if session.ID == "" {
		return ErrEmptyID
	}
	if _, loaded := s.sessions.LoadOrStore(session.ID, session); loaded {
		return fmt.Errorf("add session %q: %w", session.ID, ErrAlreadyExists)
	}
	session.syncEvaluationCosts()
	return nil
}

func (s *InMemorySessionStore) GetSession(_ context.Context, id string) (*Session, error) {
	if id == "" {
		return nil, ErrEmptyID
	}
	session, exists := s.sessions.Load(id)
	if !exists {
		return nil, ErrNotFound
	}
	return session, nil
}

func (s *InMemorySessionStore) GetSessionByOrigin(_ context.Context, id, origin string) (*Session, error) {
	if id == "" {
		return nil, ErrEmptyID
	}
	session, exists := s.sessions.Load(id)
	if !exists || session.Origin != origin {
		return nil, ErrNotFound
	}
	return session, nil
}

func (s *InMemorySessionStore) GetSessions(_ context.Context) ([]*Session, error) {
	sessions := make([]*Session, 0, s.sessions.Length())
	s.sessions.Range(func(key string, value *Session) bool {
		sessions = append(sessions, value)
		return true
	})
	return sessions, nil
}

func (s *InMemorySessionStore) GetSessionSummaries(_ context.Context) ([]Summary, error) {
	summaries := make([]Summary, 0, s.sessions.Length())
	s.sessions.Range(func(_ string, value *Session) bool {
		if value.ParentID != "" {
			return true
		}
		_, _, cost := value.TokensAndCost()
		summaries = append(summaries, Summary{
			ID:          value.ID,
			Title:       value.TitleSnapshot(),
			CreatedAt:   value.CreatedAt,
			Starred:     value.Starred,
			NumMessages: value.MessageCount(),
			Cost:        cost,
			WorkingDir:  value.WorkingDir,
			Attributes:  value.AttributesSnapshot(),
		})
		return true
	})
	slices.SortFunc(summaries, func(a, b Summary) int {
		return b.CreatedAt.Compare(a.CreatedAt)
	})
	return summaries, nil
}

func (s *InMemorySessionStore) DeleteSession(ctx context.Context, id string) error {
	if id == "" {
		return ErrEmptyID
	}
	if _, exists := s.sessions.Load(id); !exists {
		return ErrNotFound
	}
	children := make(map[string][]string)
	var sessions []*Session
	s.sessions.Range(func(_ string, sess *Session) bool {
		sessions = append(sessions, sess)
		return true
	})
	visited := make(map[*Session]bool)
	for len(sessions) > 0 {
		sess := sessions[len(sessions)-1]
		sessions = sessions[:len(sessions)-1]
		if visited[sess] {
			continue
		}
		visited[sess] = true
		sess.mu.RLock()
		children[sess.ParentID] = append(children[sess.ParentID], sess.ID)
		for _, item := range sess.Messages {
			if item.SubSession != nil {
				children[sess.ID] = append(children[sess.ID], item.SubSession.ID)
				sessions = append(sessions, item.SubSession)
			}
		}
		sess.mu.RUnlock()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.scratchpadMu.Lock()
	defer s.scratchpadMu.Unlock()
	pending := []string{id}
	seen := make(map[string]struct{})
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if _, visited := seen[id]; visited {
			continue
		}
		seen[id] = struct{}{}
		pending = append(pending, children[id]...)
		s.sessions.Delete(id)
		s.deleteGeneratedFiles(id)
		s.deleteGeneratedBlobs(id)
	}
	for rootID, entries := range s.scratchpads {
		if _, deleted := seen[rootID]; deleted {
			delete(s.scratchpads, rootID)
			continue
		}
		for key := range entries {
			if _, deleted := seen[key.SessionID]; deleted {
				delete(entries, key)
			}
		}
	}
	for sessionID, rootID := range s.scratchpadOwners {
		_, sessionDeleted := seen[sessionID]
		_, rootDeleted := seen[rootID]
		if sessionDeleted || rootDeleted {
			delete(s.scratchpadOwners, sessionID)
		}
	}
	return nil
}

// UpdateSession updates an existing session, or creates it if it doesn't exist (upsert).
// This enables lazy session persistence - sessions are only stored when they have content.
// Note: Like SQLite, this only stores metadata. Messages are stored separately via AddMessage.
func (s *InMemorySessionStore) UpdateSession(_ context.Context, session *Session) error {
	if session.ID == "" {
		return ErrEmptyID
	}

	// Snapshot the input session under its mu so the field copy
	// doesn't race with concurrent writers (e.g. the runtime stream
	// goroutine updating token counts via SetUsage).
	// MAINTENANCE: when adding new persisted fields to Session, add them here too.
	session.mu.RLock()
	incomingTitle := session.titleStateLocked()
	newSession := &Session{
		ID:                  session.ID,
		Origin:              session.Origin,
		Title:               incomingTitle.Title,
		titleSource:         incomingTitle.Source,
		titleVersion:        incomingTitle.Version,
		titleAutoAttempts:   incomingTitle.AutoAttempts,
		titleAutoModelCalls: incomingTitle.AutoModelCalls,
		titleRefined:        incomingTitle.Refined,
		Evals:               session.Evals,
		CreatedAt:           session.CreatedAt,
		ToolsApproved:       session.ToolsApproved,
		SafetyPolicy:        session.SafetyPolicy,
		HideToolResults:     session.HideToolResults,
		WorkingDir:          session.WorkingDir,
		SendUserMessage:     session.SendUserMessage,
		MaxIterations:       session.MaxIterations,
		Starred:             session.Starred,
		InputTokens:         session.InputTokens,
		OutputTokens:        session.OutputTokens,
		Cost:                session.persistenceCostLocked(),
		Permissions:         session.Permissions.Clone(),
		Attributes:          maps.Clone(session.Attributes),
		AgentModelOverrides: cloneStringMap(session.AgentModelOverrides),
		CustomModelsUsed:    slices.Clone(session.CustomModelsUsed),
		InstructionContext:  cloneInstructionContext(session.InstructionContext),
		AttachedFiles:       slices.Clone(session.AttachedFiles),
		ParentID:            session.ParentID,
	}
	session.mu.RUnlock()

	var (
		reconcileTitle    TitleState
		hasReconcileTitle bool
	)
	s.metaMu.Lock()
	// Preserve existing messages, enforce monotonic/manual-winning title state,
	// and reject origin changes if session already exists.
	if existing, exists := s.sessions.Load(session.ID); exists {
		existing.mu.RLock()
		if existing.Origin != newSession.Origin {
			existing.mu.RUnlock()
			s.metaMu.Unlock()
			return fmt.Errorf("update session %q: %w", session.ID, ErrOriginMismatch)
		}
		existingTitle := existing.titleStateLocked()
		newSession.Messages = make([]Item, len(existing.Messages))
		copy(newSession.Messages, existing.Messages)
		existing.mu.RUnlock()

		mergedTitle := mergeTitleState(existingTitle, incomingTitle)
		newSession.setTitleStateLocked(mergedTitle)
		if mergedTitle.Version > incomingTitle.Version ||
			(mergedTitle.Version == incomingTitle.Version && mergedTitle.Source == TitleSourceManual && incomingTitle.Source != TitleSourceManual) {
			reconcileTitle = mergedTitle
			hasReconcileTitle = true
		}
	}

	s.sessions.Store(session.ID, newSession)
	s.metaMu.Unlock()

	if hasReconcileTitle {
		session.reconcileCommittedTitle(reconcileTitle)
	}
	return nil
}

// SetSessionStarred sets the starred status of a session.
func (s *InMemorySessionStore) SetSessionStarred(_ context.Context, id string, starred bool) error {
	if id == "" {
		return ErrEmptyID
	}
	session, exists := s.sessions.Load(id)
	if !exists {
		return ErrNotFound
	}
	session.Starred = starred
	s.sessions.Store(id, session)
	return nil
}

// AddMessage adds a message to a session at the next position.
// Returns the ID of the created message (for in-memory, this is a simple counter).
func (s *InMemorySessionStore) AddMessage(_ context.Context, sessionID string, msg *Message) (int64, error) {
	if sessionID == "" {
		return 0, ErrEmptyID
	}
	session, exists := s.sessions.Load(sessionID)
	if !exists {
		return 0, ErrNotFound
	}
	// Deep-copy before mutating ID. The caller's pointer may be held
	// concurrently by another goroutine (snapshotItems → cloneMessage),
	// and writing msg.ID directly races with those reads.
	stored := cloneMessage(msg)
	id := s.messageID.Add(1)
	stored.ID = id
	session.AddMessage(stored)
	return id, nil
}

// UpdateMessage updates a message belonging to sessionID by its ID.
func (s *InMemorySessionStore) UpdateMessage(_ context.Context, sessionID string, messageID int64, msg *Message) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	session, exists := s.sessions.Load(sessionID)
	if !exists {
		return ErrNotFound
	}

	// Create a deep copy of the message to avoid mutating the caller's pointer,
	// which may be shared with another Session object.
	updated := cloneMessage(msg)
	updated.ID = messageID

	session.mu.Lock()
	defer session.mu.Unlock()
	for i := range session.Messages {
		if session.Messages[i].Message == nil || session.Messages[i].Message.ID != messageID {
			continue
		}
		session.Messages[i].Message = updated
		return nil
	}
	return ErrNotFound
}

// AddSubSession creates a sub-session and links it to the parent.
func (s *InMemorySessionStore) AddSubSession(_ context.Context, parentSessionID string, subSession *Session) error {
	if parentSessionID == "" {
		return ErrEmptyID
	}
	parent, exists := s.sessions.Load(parentSessionID)
	if !exists {
		return ErrNotFound
	}
	subSession.mu.Lock()
	subSession.ParentID = parentSessionID
	subSession.mu.Unlock()
	subSession.syncEvaluationCosts()
	s.sessions.Store(subSession.ID, subSession)
	parent.AddSubSession(subSession)
	return nil
}

func compactionSessionSnapshot(session *Session, inputTokens, outputTokens int64, item Item) (*Session, float64) {
	session.mu.RLock()
	defer session.mu.RUnlock()
	titleState := session.titleStateLocked()
	resultingCost := session.totalCostLocked() + item.Cost
	return &Session{
		ID:                  session.ID,
		Origin:              session.Origin,
		Title:               titleState.Title,
		titleSource:         titleState.Source,
		titleVersion:        titleState.Version,
		titleAutoAttempts:   titleState.AutoAttempts,
		titleAutoModelCalls: titleState.AutoModelCalls,
		titleRefined:        titleState.Refined,
		CreatedAt:           session.CreatedAt,
		ToolsApproved:       session.ToolsApproved,
		SafetyPolicy:        session.SafetyPolicy,
		HideToolResults:     session.HideToolResults,
		WorkingDir:          session.WorkingDir,
		SendUserMessage:     session.SendUserMessage,
		MaxIterations:       session.MaxIterations,
		Starred:             session.Starred,
		InputTokens:         inputTokens,
		OutputTokens:        outputTokens,
		Cost:                resultingCost,
		Permissions:         session.Permissions.Clone(),
		Attributes:          maps.Clone(session.Attributes),
		AgentModelOverrides: cloneStringMap(session.AgentModelOverrides),
		CustomModelsUsed:    slices.Clone(session.CustomModelsUsed),
		InstructionContext:  cloneInstructionContext(session.InstructionContext),
		ParentID:            session.ParentID,
	}, resultingCost
}

// PersistCompaction atomically reflects a successful compaction in the stored
// session and applies it to compacted. The common in-memory case stores the
// live session pointer, so the operation must append exactly once.
func (s *InMemorySessionStore) PersistCompaction(_ context.Context, compacted *Session, inputTokens, outputTokens int64, item Item) error {
	if compacted.ID == "" {
		return ErrEmptyID
	}
	snapshot, resultingCost := compactionSessionSnapshot(compacted, inputTokens, outputTokens, item)
	stored, exists := s.sessions.Load(snapshot.ID)
	if !exists {
		compacted.applyCompaction(inputTokens, outputTokens, resultingCost, item)
		s.sessions.Store(snapshot.ID, compacted)
		return nil
	}
	if stored.Origin != snapshot.Origin {
		return fmt.Errorf("persist compaction %q: %w", snapshot.ID, ErrOriginMismatch)
	}
	if stored == compacted {
		compacted.applyCompaction(inputTokens, outputTokens, resultingCost, item)
		return nil
	}
	stored.applyCompaction(inputTokens, outputTokens, resultingCost, item)
	compacted.applyCompaction(inputTokens, outputTokens, resultingCost, item)
	return nil
}

// AddSummary adds a summary item to a session at the next position.
func (s *InMemorySessionStore) AddSummary(_ context.Context, sessionID string, item Item) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	session, exists := s.sessions.Load(sessionID)
	if !exists {
		return ErrNotFound
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	session.Messages = append(session.Messages, item)
	return nil
}

// AddError appends a recorded error item to a session at the next position.
func (s *InMemorySessionStore) AddError(_ context.Context, sessionID string, e *Error) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	session, exists := s.sessions.Load(sessionID)
	if !exists {
		return ErrNotFound
	}
	errCopy := *e
	session.AddError(&errCopy)
	return nil
}

func (s *InMemorySessionStore) AddRoutingDecision(_ context.Context, sessionID string, decision *RoutingDecision) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	sess, exists := s.sessions.Load(sessionID)
	if !exists {
		return ErrNotFound
	}
	sess.AddRoutingDecision(decision)
	return nil
}

func (s *InMemorySessionStore) AddEvaluation(_ context.Context, sessionID string, e *Evaluation) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	sess, exists := s.sessions.Load(sessionID)
	if !exists {
		return ErrNotFound
	}
	sess.AddEvaluation(e)
	return nil
}

// querier is an interface that abstracts *sql.DB and *sql.Tx for query operations.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// SQLiteSessionStore implements Store using SQLite
type SQLiteSessionStore struct {
	db *sql.DB

	// Optional test seams invoked after SQLite commits and before updating the
	// in-memory Session.
	beforeApplyManualTitle func()
	beforeApplyAutoTitle   func()
	beforeApplyManualRegen func()
}

// sessionSelectColumns is the canonical SELECT list for the sessions table.
// The column order matches what scanSession expects; all read paths use this
// constant so that adding a column requires updating exactly one place.
const sessionSelectColumns = `id, origin, tools_approved, safety_policy, input_tokens, output_tokens, title, title_source, title_version, title_auto_attempts, title_auto_model_calls, title_refined, cost, send_user_message, max_iterations, working_dir, created_at, starred, permissions, agent_model_overrides, custom_models_used, thinking, parent_id, instruction_context, attributes`

// titleIncomingWinsSQL mirrors mergeTitleState for SQLite ON CONFLICT upserts:
// manual titles always beat non-manual titles, higher versions beat lower
// versions within the same provenance class, and stale snapshots never clobber
// newer or manual titles.
const titleIncomingWinsSQL = `(
	(excluded.title_source = 'manual' AND NOT (sessions.title_source = 'manual' OR (sessions.title_source = '' AND TRIM(sessions.title) != '')))
	OR (excluded.title_source = 'manual' AND (sessions.title_source = 'manual' OR (sessions.title_source = '' AND TRIM(sessions.title) != '')) AND excluded.title_version > sessions.title_version)
	OR (excluded.title_source != 'manual' AND NOT (sessions.title_source = 'manual' OR (sessions.title_source = '' AND TRIM(sessions.title) != '')) AND (
		excluded.title_version > sessions.title_version
		OR (excluded.title_version = sessions.title_version AND sessions.title_source = '' AND TRIM(sessions.title) = '' AND excluded.title_source = 'auto')
	))
)`

// sessionPersistedFields holds the encoded form of a Session's JSON-bearing
// columns plus the SQL representation of parent_id (nil for the empty
// string, which keeps the foreign key constraint happy).
type sessionPersistedFields struct {
	PermissionsJSON         string
	AgentModelOverridesJSON string
	CustomModelsUsedJSON    string
	InstructionContextJSON  string
	AttributesJSON          string
	ParentID                any // string or nil
}

// sessionPersistedFieldsOf marshals the JSON-bearing columns of session and
// derives the SQL parent_id value. INSERT/UPDATE call sites use this helper
// so the marshaling rules ("" / "{}" / "[]" defaults, NULL parent_id) live
// in one place.
func sessionPersistedFieldsOf(session *Session) (sessionPersistedFields, error) {
	var f sessionPersistedFields

	attributes := session.AttributesSnapshot()
	f.AttributesJSON = "{}"
	if len(attributes) > 0 {
		attributesBytes, err := json.Marshal(attributes)
		if err != nil {
			return f, err
		}
		f.AttributesJSON = string(attributesBytes)
	}

	if session.Permissions != nil {
		permBytes, err := json.Marshal(session.Permissions)
		if err != nil {
			return f, err
		}
		f.PermissionsJSON = string(permBytes)
	}

	f.AgentModelOverridesJSON = "{}"
	if len(session.AgentModelOverrides) > 0 {
		overridesBytes, err := json.Marshal(session.AgentModelOverrides)
		if err != nil {
			return f, err
		}
		f.AgentModelOverridesJSON = string(overridesBytes)
	}

	f.CustomModelsUsedJSON = "[]"
	if len(session.CustomModelsUsed) > 0 {
		customBytes, err := json.Marshal(session.CustomModelsUsed)
		if err != nil {
			return f, err
		}
		f.CustomModelsUsedJSON = string(customBytes)
	}

	if session.InstructionContext != nil {
		contextBytes, err := json.Marshal(session.InstructionContext)
		if err != nil {
			return f, err
		}
		f.InstructionContextJSON = string(contextBytes)
	}

	// Use NULL for empty parent_id to avoid foreign key constraint issues.
	if session.ParentID != "" {
		f.ParentID = session.ParentID
	}

	return f, nil
}

// AddRoutingDecision appends a control-decision record once per decision ID.
func (s *SQLiteSessionStore) AddRoutingDecision(ctx context.Context, sessionID string, decision *RoutingDecision) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	if decision == nil {
		return nil
	}
	decisionJSON, err := json.Marshal(decision)
	if err != nil {
		return fmt.Errorf("marshaling routing decision: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO session_items (session_id, position, item_type, message_json)
		 SELECT ?, (SELECT COALESCE(MAX(position), -1) + 1 FROM session_items WHERE session_id = ?), 'routing_decision', ?
		 WHERE NOT EXISTS (SELECT 1 FROM session_items WHERE session_id = ? AND item_type = 'routing_decision' AND json_extract(message_json, '$.id') = ?)`,
		sessionID, sessionID, string(decisionJSON), sessionID, decision.ID)
	return err
}

// UpdateSessionTokens updates only token/cost fields.
func (s *InMemorySessionStore) UpdateSessionTokens(_ context.Context, sessionID string, inputTokens, outputTokens int64, cost float64) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	session, exists := s.sessions.Load(sessionID)
	if !exists {
		return ErrNotFound
	}
	session.SetTokensAndCost(inputTokens, outputTokens, cost)
	return nil
}

// UpdateSessionTitle updates only the title.
func (s *InMemorySessionStore) UpdateSessionTitle(_ context.Context, sessionID, title string) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	session, exists := s.sessions.Load(sessionID)
	if !exists {
		return ErrNotFound
	}
	session.SetTitle(title)
	return nil
}

// ClaimAutoTitleAttempt atomically checks eligibility against stored state
// (inserting the session row with the durable reservation if it has not been
// persisted yet), syncs newer stored state onto sess, increments
// title_auto_attempts, and reserves up to candidateCount remaining calls from
// MaxAutoTitleModelCalls.
func (s *InMemorySessionStore) ClaimAutoTitleAttempt(_ context.Context, sess *Session, userTurns int, supportsRefinement bool, candidateCount int) (TitleAttemptClaim, bool, error) {
	if sess == nil || sess.ID == "" {
		return TitleAttemptClaim{}, false, ErrEmptyID
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	stored, exists := s.sessions.Load(sess.ID)
	if !exists {
		localState := sess.TitleState()
		if !localState.CanStartAutoAttempt(userTurns, supportsRefinement) {
			return TitleAttemptClaim{}, false, nil
		}
		kind := TitleAttemptInitial
		if localState.Source == TitleSourceAuto {
			kind = TitleAttemptRefinement
		}
		remaining := MaxAutoTitleModelCalls - localState.AutoModelCalls
		reserved := min(remaining, max(1, candidateCount))
		attemptNumber := localState.AutoAttempts + 1

		reservedState := localState
		reservedState.AutoAttempts = attemptNumber
		reservedState.AutoModelCalls = localState.AutoModelCalls + reserved
		newSession := snapshotSessionMetadata(sess, reservedState)
		s.sessions.Store(sess.ID, newSession)

		sess.syncFromStoreState(localState, attemptNumber)
		return TitleAttemptClaim{
			Kind:            kind,
			ExpectedVersion: localState.Version,
			AttemptNumber:   attemptNumber,
			BaseModelCalls:  localState.AutoModelCalls,
			ReservedCalls:   reserved,
			MaxModelCalls:   reserved,
			CurrentTitle:    localState.Title,
			StoreClaimed:    true,
		}, true, nil
	}
	storedState := stored.TitleState()
	localState := sess.TitleState()
	merged := mergeTitleState(storedState, localState)
	if !merged.CanStartAutoAttempt(userTurns, supportsRefinement) {
		if stored != sess {
			sess.syncFromStoreState(storedState, storedState.AutoAttempts)
		}
		return TitleAttemptClaim{}, false, nil
	}

	kind := TitleAttemptInitial
	if merged.Source == TitleSourceAuto {
		kind = TitleAttemptRefinement
	}
	remaining := MaxAutoTitleModelCalls - merged.AutoModelCalls
	reserved := min(remaining, max(1, candidateCount))
	attemptNumber := merged.AutoAttempts + 1

	stored.mu.Lock()
	stored.titleAutoAttempts = attemptNumber
	stored.titleAutoModelCalls = merged.AutoModelCalls + reserved
	stored.mu.Unlock()

	if stored != sess {
		sess.syncFromStoreState(merged, attemptNumber)
	}

	return TitleAttemptClaim{
		Kind:            kind,
		ExpectedVersion: merged.Version,
		AttemptNumber:   attemptNumber,
		BaseModelCalls:  merged.AutoModelCalls,
		ReservedCalls:   reserved,
		MaxModelCalls:   reserved,
		CurrentTitle:    merged.Title,
		StoreClaimed:    true,
	}, true, nil
}

// SettleAutoTitleAttempt adjusts a previously claimed reservation to the
// actual number of model/completer calls executed and syncs sess.
func (s *InMemorySessionStore) SettleAutoTitleAttempt(_ context.Context, sess *Session, claim TitleAttemptClaim, actualModelCalls int) error {
	if sess == nil || sess.ID == "" {
		return ErrEmptyID
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	stored, exists := s.sessions.Load(sess.ID)
	if !exists {
		return ErrNotFound
	}
	stored.mu.Lock()
	if claim.AttemptNumber > stored.titleAutoAttempts {
		stored.titleAutoAttempts = claim.AttemptNumber
	}
	if claim.StoreClaimed {
		delta := max(0, actualModelCalls) - claim.ReservedCalls
		stored.titleAutoModelCalls = max(0, stored.titleAutoModelCalls+delta)
	} else if total := claim.BaseModelCalls + max(0, actualModelCalls); total > stored.titleAutoModelCalls {
		stored.titleAutoModelCalls = total
	}
	settled := stored.titleAutoModelCalls
	stored.mu.Unlock()

	if !claim.StoreClaimed {
		sess.releaseReservedModelCalls(claim.ReservedCalls)
	}
	if stored != sess {
		sess.setAutoModelCalls(settled)
	}
	return nil
}

// CommitAutoTitle conditionally commits an automatic title result if the
// stored session has not been frozen as manual and still matches expectedVersion,
// settling the reserved model calls in the same critical section.
func (s *InMemorySessionStore) CommitAutoTitle(_ context.Context, sess *Session, claim TitleAttemptClaim, title string, changed bool, actualModelCalls int) (TitleState, bool, error) {
	if sess == nil || sess.ID == "" {
		return TitleState{}, false, ErrEmptyID
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	stored, exists := s.sessions.Load(sess.ID)
	if !exists {
		return TitleState{}, false, ErrNotFound
	}

	stored.mu.Lock()
	if claim.AttemptNumber > stored.titleAutoAttempts {
		stored.titleAutoAttempts = claim.AttemptNumber
	}
	if claim.StoreClaimed {
		delta := max(0, actualModelCalls) - claim.ReservedCalls
		stored.titleAutoModelCalls = max(0, stored.titleAutoModelCalls+delta)
	} else if total := claim.BaseModelCalls + max(0, actualModelCalls); total > stored.titleAutoModelCalls {
		stored.titleAutoModelCalls = total
	}
	settledCalls := stored.titleAutoModelCalls
	storedState := stored.titleStateLocked()

	canApply := claim.canCommit(title, changed) &&
		storedState.Source != TitleSourceManual &&
		storedState.Version == claim.ExpectedVersion
	if canApply && stored != sess {
		liveState := sess.TitleState()
		if liveState.Source == TitleSourceManual || liveState.Version != claim.ExpectedVersion {
			canApply = false
		}
	}

	applied := false
	if canApply {
		switch claim.Kind {
		case TitleAttemptInitial:
			if storedState.Source == TitleSourceUnset {
				stored.Title = title
				stored.titleSource = TitleSourceAuto
				stored.titleRefined = false
				stored.titleVersion++
				applied = true
			}
		case TitleAttemptRefinement:
			if storedState.Source == TitleSourceAuto && !storedState.Refined {
				if changed {
					stored.Title = title
				}
				stored.titleRefined = true
				stored.titleVersion++
				applied = true
			}
		}
	}
	finalState := stored.titleStateLocked()
	stored.mu.Unlock()

	if stored != sess {
		if applied {
			finalState, applied = sess.applyStoreCommittedAutoTitle(claim, title, changed, finalState.Version, settledCalls)
		} else {
			if !claim.StoreClaimed {
				sess.releaseReservedModelCalls(claim.ReservedCalls)
			}
			sess.setAutoModelCalls(settledCalls)
		}
	} else if !claim.StoreClaimed {
		sess.releaseReservedModelCalls(claim.ReservedCalls)
	}
	return finalState, applied, nil
}

// SaveManualTitle persists an explicit manual title edit, inserting the
// session if needed and bumping title_version strictly above any stored version.
func (s *InMemorySessionStore) SaveManualTitle(ctx context.Context, sess *Session, title string) error {
	if sess == nil || sess.ID == "" {
		return ErrEmptyID
	}
	sess.mu.RLock()
	incomingState := sess.titleStateLocked()
	origin := sess.Origin
	sess.mu.RUnlock()

	s.metaMu.Lock()
	if existing, exists := s.sessions.Load(sess.ID); exists {
		existing.mu.RLock()
		existingOrigin := existing.Origin
		existingVersion := existing.titleVersion
		existing.mu.RUnlock()
		if existingOrigin != origin {
			s.metaMu.Unlock()
			return fmt.Errorf("update session %q: %w", sess.ID, ErrOriginMismatch)
		}
		newVersion := max(existingVersion, incomingState.Version) + 1
		existing.applyCommittedManualTitle(title, newVersion)
		if existing != sess {
			sess.applyCommittedManualTitle(title, newVersion)
		}
		s.metaMu.Unlock()
		return nil
	}
	s.metaMu.Unlock()

	sess.SetTitle(title)
	return s.UpdateSession(ctx, sess)
}

// CommitManualRegeneratedTitle conditionally commits a manually requested
// title regeneration as manual if the stored session still matches expectedVersion.
func (s *InMemorySessionStore) CommitManualRegeneratedTitle(_ context.Context, sess *Session, expectedVersion int64, title string) (TitleState, bool, error) {
	if sess == nil || sess.ID == "" {
		return TitleState{}, false, ErrEmptyID
	}
	if strings.TrimSpace(title) == "" {
		return sess.TitleState(), false, nil
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	stored, exists := s.sessions.Load(sess.ID)
	if !exists {
		return TitleState{}, false, ErrNotFound
	}
	if stored == sess {
		st, applied := sess.ApplyManualRegeneratedTitle(expectedVersion, title)
		return st, applied, nil
	}
	if sess.TitleState().Version != expectedVersion {
		return sess.TitleState(), false, nil
	}
	storedState, applied := stored.ApplyManualRegeneratedTitle(expectedVersion, title)
	if !applied {
		return sess.TitleState(), false, nil
	}
	st, applied := sess.applyStoreCommittedManualRegeneratedTitle(expectedVersion, title, storedState.Version)
	return st, applied, nil
}

func snapshotSessionMetadata(sess *Session, titleState TitleState) *Session {
	sess.mu.RLock()
	defer sess.mu.RUnlock()
	return &Session{
		ID:                  sess.ID,
		Origin:              sess.Origin,
		Title:               titleState.Title,
		titleSource:         titleState.Source,
		titleVersion:        titleState.Version,
		titleAutoAttempts:   titleState.AutoAttempts,
		titleAutoModelCalls: titleState.AutoModelCalls,
		titleRefined:        titleState.Refined,
		Evals:               sess.Evals,
		CreatedAt:           sess.CreatedAt,
		ToolsApproved:       sess.ToolsApproved,
		SafetyPolicy:        sess.SafetyPolicy,
		HideToolResults:     sess.HideToolResults,
		WorkingDir:          sess.WorkingDir,
		SendUserMessage:     sess.SendUserMessage,
		MaxIterations:       sess.MaxIterations,
		Starred:             sess.Starred,
		InputTokens:         sess.InputTokens,
		OutputTokens:        sess.OutputTokens,
		Cost:                sess.persistenceCostLocked(),
		Permissions:         sess.Permissions.Clone(),
		Attributes:          maps.Clone(sess.Attributes),
		AgentModelOverrides: cloneStringMap(sess.AgentModelOverrides),
		CustomModelsUsed:    slices.Clone(sess.CustomModelsUsed),
		InstructionContext:  cloneInstructionContext(sess.InstructionContext),
		AttachedFiles:       slices.Clone(sess.AttachedFiles),
		ParentID:            sess.ParentID,
	}
}

// Close is a no-op for in-memory stores.
func (s *InMemorySessionStore) Close() error {
	return nil
}

// NewSQLiteSessionStoreFromDB wraps an already-open *sql.DB in a session store,
// running the bootstrap schema and migrations against it. The caller retains
// ownership of db: it is not closed on error, and Store.Close() will close it
// when the store is closed.
//
// This is intended primarily for tests that want to use an in-memory database
// (sql.Open("sqlite", ":memory:")) or pre-seed a database with non-default
// state. Production callers should use sqlitestore.New.
func NewSQLiteSessionStoreFromDB(ctx context.Context, db *sql.DB) (*SQLiteSessionStore, error) {
	if db == nil {
		return nil, errors.New("db is nil")
	}
	if err := setupAndMigrate(ctx, db); err != nil {
		return nil, err
	}
	return &SQLiteSessionStore{db: db}, nil
}

// setupAndMigrate creates the bootstrap sessions table (if missing) and runs
// all pending schema migrations. The bootstrap schema only declares the
// columns the very first migration expects to find; later columns are added
// by subsequent ALTER TABLE migrations.
func setupAndMigrate(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS sessions (
			id TEXT PRIMARY KEY,
			messages TEXT,
			created_at TEXT
		)
	`)
	if err != nil {
		return err
	}

	migrationManager := NewMigrationManager(db)
	return migrationManager.InitializeMigrations(ctx)
}

// parseCreatedAt parses a created_at column value. A corrupt timestamp in a
// single row must not make every session unloadable, so parse failures are
// logged and the zero time is returned instead of an error.
func parseCreatedAt(createdAtStr string) time.Time {
	t, err := time.Parse(time.RFC3339, createdAtStr)
	if err != nil {
		slog.Warn("Invalid created_at in session database, using zero time", "value", createdAtStr, "error", err)
		return time.Time{}
	}
	return t
}

// AddSession adds a new session to the store, including any messages
func (s *SQLiteSessionStore) AddSession(ctx context.Context, session *Session) error {
	if session.ID == "" {
		return ErrEmptyID
	}

	// Use a transaction to insert session and its items
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.addSessionTx(ctx, tx, session); err != nil {
		return err
	}

	// Insert all messages into session_items
	for position, item := range session.Messages {
		if err := s.addItemTx(ctx, tx, session.ID, position, item); err != nil {
			return fmt.Errorf("adding item at position %d: %w", position, err)
		}
	}

	return tx.Commit()
}

// scanSession scans a single row into a Session struct.
// Note: Messages are loaded separately from session_items table.
// The thinking column is read but discarded — it is kept in the schema for
// backward compatibility with older docker-agent versions that wrote it.
func scanSession(scanner interface {
	Scan(dest ...any) error
},
) (*Session, error) {
	var (
		sess                    Session
		titleSource             string
		safetyPolicy            sql.NullString
		workingDir              sql.NullString
		permissionsJSON         sql.NullString
		parentID                sql.NullString
		agentModelOverridesJSON string
		customModelsUsedJSON    string
		instructionContextJSON  sql.NullString
		attributesJSON          sql.NullString
		createdAtStr            string
		thinking                bool // discarded
	)

	err := scanner.Scan(
		&sess.ID, &sess.Origin, &sess.ToolsApproved, &safetyPolicy, &sess.InputTokens, &sess.OutputTokens,
		&sess.Title, &titleSource, &sess.titleVersion, &sess.titleAutoAttempts, &sess.titleAutoModelCalls, &sess.titleRefined,
		&sess.Cost, &sess.SendUserMessage, &sess.MaxIterations,
		&workingDir, &createdAtStr, &sess.Starred, &permissionsJSON,
		&agentModelOverridesJSON, &customModelsUsedJSON, &thinking, &parentID, &instructionContextJSON, &attributesJSON,
	)
	if err != nil {
		return nil, err
	}

	sess.titleSource = normalizeTitleSource(sess.Title, TitleSource(titleSource))

	sess.CreatedAt = parseCreatedAt(createdAtStr)
	sess.SafetyPolicy = SafetyPolicy(safetyPolicy.String)
	sess.WorkingDir = workingDir.String
	sess.ParentID = parentID.String

	if permissionsJSON.Valid && permissionsJSON.String != "" {
		sess.Permissions = &PermissionsConfig{}
		if err := json.Unmarshal([]byte(permissionsJSON.String), sess.Permissions); err != nil {
			return nil, err
		}
	}

	if agentModelOverridesJSON != "" && agentModelOverridesJSON != "{}" {
		if err := json.Unmarshal([]byte(agentModelOverridesJSON), &sess.AgentModelOverrides); err != nil {
			return nil, err
		}
	}

	if customModelsUsedJSON != "" && customModelsUsedJSON != "[]" {
		if err := json.Unmarshal([]byte(customModelsUsedJSON), &sess.CustomModelsUsed); err != nil {
			return nil, err
		}
	}

	if instructionContextJSON.Valid && instructionContextJSON.String != "" {
		sess.InstructionContext = &InstructionContextState{}
		if err := json.Unmarshal([]byte(instructionContextJSON.String), sess.InstructionContext); err != nil {
			return nil, err
		}
	}

	sess.Attributes, err = decodeAttributes(attributesJSON)
	if err != nil {
		return nil, fmt.Errorf("unmarshaling session attributes: %w", err)
	}

	return &sess, nil
}

func decodeAttributes(value sql.NullString) (map[string]string, error) {
	if !value.Valid || strings.TrimSpace(value.String) == "" {
		return nil, nil
	}
	var attributes map[string]string
	if err := json.Unmarshal([]byte(value.String), &attributes); err != nil {
		return nil, err
	}
	if len(attributes) == 0 {
		return nil, nil
	}
	return attributes, nil
}

// GetSession retrieves a session by ID
func (s *SQLiteSessionStore) GetSession(ctx context.Context, id string) (*Session, error) {
	if id == "" {
		return nil, ErrEmptyID
	}
	return s.loadSession(ctx, s.db, id)
}

// sessionItemRow holds the raw data from a session_items row
type sessionItemRow struct {
	position       int
	itemType       string
	agentName      sql.NullString
	messageJSON    sql.NullString
	implicit       bool
	subsessionID   sql.NullString
	summaryText    sql.NullString
	firstKeptEntry int
	cost           float64
	model          string
	usageJSON      string
}

// loadSessionItems loads all items for a session from session_items.
// Used both as the public read path and recursively from loadSession when
// resolving sub-sessions (q is s.db in both cases today).
func (s *SQLiteSessionStore) loadSessionItems(ctx context.Context, q querier, sessionID string) ([]Item, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT position, item_type, agent_name, message_json, implicit, subsession_id, summary_text, COALESCE(first_kept_entry, 0), cost, COALESCE(model, ''), COALESCE(usage_json, '')
		 FROM session_items WHERE session_id = ? ORDER BY position`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// First, collect all raw row data so we can close the result set
	// before making any recursive calls (SQLite doesn't allow concurrent queries)
	var rawRows []sessionItemRow
	for rows.Next() {
		var row sessionItemRow
		if err := rows.Scan(&row.position, &row.itemType, &row.agentName, &row.messageJSON, &row.implicit, &row.subsessionID, &row.summaryText, &row.firstKeptEntry, &row.cost, &row.model, &row.usageJSON); err != nil {
			return nil, err
		}
		rawRows = append(rawRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(rawRows) == 0 {
		return nil, nil
	}

	// Now process the collected rows, making recursive calls as needed
	var items []Item
	for _, row := range rawRows {
		switch row.itemType {
		case "message":
			var chatMsg chat.Message
			if err := json.Unmarshal([]byte(row.messageJSON.String), &chatMsg); err != nil {
				return nil, fmt.Errorf("unmarshaling message at position %d: %w", row.position, err)
			}
			items = append(items, Item{
				Message: &Message{
					AgentName: row.agentName.String,
					Message:   chatMsg,
					Implicit:  row.implicit,
				},
			})

		case "subsession":
			// Skip if subsession_id is NULL (can happen if the sub-session was deleted
			// and the foreign key set the reference to NULL)
			if !row.subsessionID.Valid || row.subsessionID.String == "" {
				slog.WarnContext(ctx, "Skipping subsession item with NULL reference", "session_id", sessionID, "position", row.position)
				continue
			}
			// Recursively load sub-session
			subSession, err := s.loadSession(ctx, q, row.subsessionID.String)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					// Sub-session was deleted but item reference remains (orphaned reference)
					slog.WarnContext(ctx, "Skipping orphaned subsession reference", "session_id", sessionID, "subsession_id", row.subsessionID.String)
					continue
				}
				return nil, fmt.Errorf("getting sub-session %s: %w", row.subsessionID.String, err)
			}
			items = append(items, Item{SubSession: subSession})

		case "summary":
			item := Item{Summary: row.summaryText.String, FirstKeptEntry: row.firstKeptEntry, Cost: row.cost, Model: row.model}
			if row.usageJSON != "" {
				var usage chat.Usage
				if err := json.Unmarshal([]byte(row.usageJSON), &usage); err != nil {
					return nil, fmt.Errorf("unmarshaling summary usage at position %d: %w", row.position, err)
				}
				item.Usage = &usage
			}
			if row.messageJSON.Valid && row.messageJSON.String != "" {
				var compaction chat.CompactionResult
				if err := json.Unmarshal([]byte(row.messageJSON.String), &compaction); err != nil {
					return nil, fmt.Errorf("unmarshaling summary compaction at position %d: %w", row.position, err)
				}
				item.Compaction = &compaction
			}
			items = append(items, item)

		case "auxiliary_usage":
			var record AuxiliaryUsage
			if err := json.Unmarshal([]byte(row.messageJSON.String), &record); err != nil {
				return nil, fmt.Errorf("unmarshaling auxiliary usage at position %d: %w", row.position, err)
			}
			items = append(items, Item{AuxiliaryUsage: &record})

		case "evaluation":
			var evaluation Evaluation
			if err := json.Unmarshal([]byte(row.messageJSON.String), &evaluation); err != nil {
				return nil, fmt.Errorf("unmarshaling evaluation at position %d: %w", row.position, err)
			}
			items = append(items, Item{Evaluation: &evaluation})

		case "routing_decision":
			var decision RoutingDecision
			if err := json.Unmarshal([]byte(row.messageJSON.String), &decision); err != nil {
				return nil, fmt.Errorf("unmarshaling routing decision at position %d: %w", row.position, err)
			}
			items = append(items, Item{RoutingDecision: &decision})

		case "error":
			var e Error
			if row.messageJSON.Valid && row.messageJSON.String != "" {
				if err := json.Unmarshal([]byte(row.messageJSON.String), &e); err != nil {
					return nil, fmt.Errorf("unmarshaling error at position %d: %w", row.position, err)
				}
			}
			items = append(items, Item{Error: &e})

		case "termination":
			var term Termination
			if row.messageJSON.Valid && row.messageJSON.String != "" {
				if err := json.Unmarshal([]byte(row.messageJSON.String), &term); err != nil {
					return nil, fmt.Errorf("unmarshaling termination at position %d: %w", row.position, err)
				}
			}
			items = append(items, Item{Termination: &term})
		}
	}

	return items, nil
}

func (s *SQLiteSessionStore) GetSessionByOrigin(ctx context.Context, id, origin string) (*Session, error) {
	if id == "" {
		return nil, ErrEmptyID
	}
	row := s.db.QueryRowContext(ctx,
		"SELECT "+sessionSelectColumns+" FROM sessions WHERE id = ? AND origin = ?", id, origin)
	return s.loadSessionRow(ctx, s.db, id, row)
}

// loadSession retrieves a session by ID using the supplied querier.
func (s *SQLiteSessionStore) loadSession(ctx context.Context, q querier, id string) (*Session, error) {
	row := q.QueryRowContext(ctx,
		"SELECT "+sessionSelectColumns+" FROM sessions WHERE id = ?", id)
	return s.loadSessionRow(ctx, q, id, row)
}

func (s *SQLiteSessionStore) loadSessionRow(ctx context.Context, q querier, id string, row *sql.Row) (*Session, error) {
	sess, err := scanSession(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	sess.Messages, err = s.loadSessionItems(ctx, q, id)
	if err != nil {
		return nil, fmt.Errorf("loading session items: %w", err)
	}

	return sess, nil
}

// GetSessions retrieves all root sessions (excludes sub-sessions)
func (s *SQLiteSessionStore) GetSessions(ctx context.Context) ([]*Session, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+sessionSelectColumns+" FROM sessions WHERE parent_id IS NULL OR parent_id = '' ORDER BY created_at DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// Collect sessions first to close the rows before loading items
	var sessions []*Session
	for rows.Next() {
		session, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Load messages for each session
	for _, session := range sessions {
		items, err := s.loadSessionItems(ctx, s.db, session.ID)
		if err != nil {
			return nil, fmt.Errorf("loading items for session %s: %w", session.ID, err)
		}
		session.Messages = items
	}

	return sessions, nil
}

// GetSessionSummaries retrieves lightweight session metadata for listing (excludes sub-sessions).
// This is much faster than GetSessions as it doesn't load message content.
func (s *SQLiteSessionStore) GetSessionSummaries(ctx context.Context) ([]Summary, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT s.id, s.title, s.created_at, s.starred, s.cost, s.working_dir, s.attributes,
		        (SELECT COUNT(*) FROM session_items si WHERE si.session_id = s.id AND si.item_type = 'message')
		 FROM sessions s
		 WHERE s.parent_id IS NULL OR s.parent_id = ''
		 ORDER BY s.created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var summaries []Summary
	for rows.Next() {
		var (
			summary        Summary
			createdAtStr   string
			workingDir     sql.NullString
			attributesJSON sql.NullString
		)
		if err := rows.Scan(&summary.ID, &summary.Title, &createdAtStr, &summary.Starred, &summary.Cost, &workingDir, &attributesJSON, &summary.NumMessages); err != nil {
			return nil, err
		}
		summary.CreatedAt = parseCreatedAt(createdAtStr)
		summary.WorkingDir = workingDir.String
		summary.Attributes, err = decodeAttributes(attributesJSON)
		if err != nil {
			return nil, fmt.Errorf("unmarshaling session attributes for %s: %w", summary.ID, err)
		}
		summaries = append(summaries, summary)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return summaries, nil
}

// DeleteSession deletes a session by ID
func (s *SQLiteSessionStore) DeleteSession(ctx context.Context, id string) error {
	if id == "" {
		return ErrEmptyID
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := deleteSessionTreeTx(ctx, tx, id); err != nil {
		return err
	}
	return tx.Commit()
}

// deleteSessionTreeTx deletes a session and its descendants. It reports
// ErrNotFound when there is no such session.
func deleteSessionTreeTx(ctx context.Context, tx *sql.Tx, id string) error {
	// These tables carry no foreign keys because media may be recorded before
	// the lazily persisted session row exists, so prune them explicitly.
	// Prune descendants' non-FK media before cascading away their ancestry.
	const subtree = `WITH RECURSIVE subtree(id) AS (
		SELECT id FROM sessions WHERE id = ?
		UNION
		SELECT sessions.id FROM sessions JOIN subtree ON sessions.parent_id = subtree.id
	) `
	if _, err := tx.ExecContext(ctx, subtree+"DELETE FROM generated_media_blobs WHERE session_id IN (SELECT id FROM subtree)", id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, subtree+"DELETE FROM generated_media_manifest WHERE session_id IN (SELECT id FROM subtree)", id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, subtree+"DELETE FROM think_scratchpad WHERE session_id IN (SELECT id FROM subtree) OR root_id IN (SELECT id FROM subtree)", id); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE id = ?", id)
	if err != nil {
		return err
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}

	if rowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateSession updates an existing session's metadata, or creates it if it doesn't exist (upsert).
// Only metadata is modified - use AddMessage, AddSubSession, AddSummary for items.
// Messages are persisted separately via events to avoid duplication.
func (s *SQLiteSessionStore) UpdateSession(ctx context.Context, session *Session) error {
	if session.ID == "" {
		return ErrEmptyID
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	persistedTitle, hasPersistedTitle, err := s.updateSessionTx(ctx, tx, session)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if hasPersistedTitle {
		session.reconcileCommittedTitle(persistedTitle)
	}
	return nil
}

func (s *SQLiteSessionStore) updateSessionTx(ctx context.Context, tx *sql.Tx, session *Session) (TitleState, bool, error) {
	// Snapshot the persisted fields under session.mu so the reads below
	// don't race with concurrent writers on the runtime stream goroutine
	// (SetUsage / ApplyCompaction update InputTokens/OutputTokens while a
	// stream is running). Mirrors InMemorySessionStore.UpdateSession.
	// MAINTENANCE: when adding new persisted fields to Session, add them here too.
	session.mu.RLock()
	titleState := session.titleStateLocked()
	snapshot := &Session{
		ID:                  session.ID,
		Origin:              session.Origin,
		Title:               titleState.Title,
		titleSource:         titleState.Source,
		titleVersion:        titleState.Version,
		titleAutoAttempts:   titleState.AutoAttempts,
		titleAutoModelCalls: titleState.AutoModelCalls,
		titleRefined:        titleState.Refined,
		CreatedAt:           session.CreatedAt,
		ToolsApproved:       session.ToolsApproved,
		SafetyPolicy:        session.SafetyPolicy,
		HideToolResults:     session.HideToolResults,
		WorkingDir:          session.WorkingDir,
		SendUserMessage:     session.SendUserMessage,
		MaxIterations:       session.MaxIterations,
		Starred:             session.Starred,
		InputTokens:         session.InputTokens,
		OutputTokens:        session.OutputTokens,
		Cost:                session.persistenceCostLocked(),
		Permissions:         session.Permissions.Clone(),
		Attributes:          maps.Clone(session.Attributes),
		AgentModelOverrides: cloneStringMap(session.AgentModelOverrides),
		CustomModelsUsed:    slices.Clone(session.CustomModelsUsed),
		InstructionContext:  cloneInstructionContext(session.InstructionContext),
		ParentID:            session.ParentID,
	}
	session.mu.RUnlock()

	fields, err := sessionPersistedFieldsOf(snapshot)
	if err != nil {
		return TitleState{}, false, err
	}

	result, err := tx.ExecContext(ctx,
		`INSERT INTO sessions (
			id, origin, tools_approved, safety_policy, input_tokens, output_tokens,
			title, title_source, title_version, title_auto_attempts, title_auto_model_calls, title_refined,
			cost, send_user_message, max_iterations, working_dir, created_at, starred,
			permissions, agent_model_overrides, custom_models_used, thinking, parent_id,
			instruction_context, attributes
		)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   title = CASE WHEN `+titleIncomingWinsSQL+` THEN excluded.title ELSE sessions.title END,
		   title_source = CASE WHEN `+titleIncomingWinsSQL+` THEN excluded.title_source ELSE CASE WHEN sessions.title_source = '' AND TRIM(sessions.title) != '' THEN 'manual' ELSE sessions.title_source END END,
		   title_version = CASE WHEN `+titleIncomingWinsSQL+` THEN CASE WHEN excluded.title_version > sessions.title_version THEN excluded.title_version ELSE sessions.title_version + 1 END ELSE sessions.title_version END,
		   title_auto_attempts = MAX(sessions.title_auto_attempts, excluded.title_auto_attempts),
		   title_refined = CASE WHEN `+titleIncomingWinsSQL+` THEN excluded.title_refined ELSE sessions.title_refined END,
		   tools_approved = excluded.tools_approved,
		   safety_policy = excluded.safety_policy,
		   input_tokens = excluded.input_tokens,
		   output_tokens = excluded.output_tokens,
		   cost = excluded.cost,
		   send_user_message = excluded.send_user_message,
		   max_iterations = excluded.max_iterations,
		   working_dir = excluded.working_dir,
		   starred = excluded.starred,
		   permissions = excluded.permissions,
		   agent_model_overrides = excluded.agent_model_overrides,
		   custom_models_used = excluded.custom_models_used,
		   thinking = excluded.thinking,
		   parent_id = excluded.parent_id,
		   instruction_context = excluded.instruction_context,
		   attributes = excluded.attributes
		 WHERE sessions.origin = excluded.origin`,
		snapshot.ID, snapshot.Origin, snapshot.ToolsApproved, string(snapshot.SafetyPolicy), snapshot.InputTokens, snapshot.OutputTokens,
		snapshot.Title, string(snapshot.titleSource), snapshot.titleVersion, snapshot.titleAutoAttempts, snapshot.titleAutoModelCalls, snapshot.titleRefined,
		snapshot.Cost, snapshot.SendUserMessage, snapshot.MaxIterations, snapshot.WorkingDir,
		snapshot.CreatedAt.Format(time.RFC3339), snapshot.Starred, fields.PermissionsJSON, fields.AgentModelOverridesJSON,
		fields.CustomModelsUsedJSON, false, fields.ParentID, fields.InstructionContextJSON, fields.AttributesJSON)
	if err != nil {
		return TitleState{}, false, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return TitleState{}, false, err
	}
	if rowsAffected == 0 {
		return TitleState{}, false, fmt.Errorf("update session %q: %w", session.ID, ErrOriginMismatch)
	}

	var (
		persistedTitle  TitleState
		persistedSource string
	)
	if err := tx.QueryRowContext(ctx,
		`SELECT title, title_source, title_version, title_refined
		 FROM sessions
		 WHERE id = ?`,
		snapshot.ID,
	).Scan(&persistedTitle.Title, &persistedSource, &persistedTitle.Version, &persistedTitle.Refined); err != nil {
		return TitleState{}, false, err
	}
	persistedTitle.Source = normalizeTitleSource(persistedTitle.Title, TitleSource(persistedSource))

	// Note: Messages are NOT persisted here. They are persisted via events
	// (UserMessageEvent, MessageAddedEvent, etc.) to avoid duplication.

	return persistedTitle, true, nil
}

// SetSessionStarred sets the starred status of a session.
func (s *SQLiteSessionStore) SetSessionStarred(ctx context.Context, id string, starred bool) error {
	if id == "" {
		return ErrEmptyID
	}

	result, err := s.db.ExecContext(ctx, "UPDATE sessions SET starred = ? WHERE id = ?", starred, id)
	if err != nil {
		return err
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}

	if rowsAffected == 0 {
		return ErrNotFound
	}

	return nil
}

// closeDrainTimeout bounds how long Close waits for in-use connections.
const closeDrainTimeout = 5 * time.Second

// Close closes the database connection, waiting for in-flight statements to
// release it so the file can be removed immediately afterwards. sql.DB.Close
// only closes idle connections; a background persistence write still holding
// one keeps the file open on Windows until it returns.
//
// Mirrors sqliteutil.CloseDB; duplicated so pkg/session stays free of the
// SQLite driver (see pkg/session/sqlitestore).
func (s *SQLiteSessionStore) Close() error {
	err := s.db.Close()
	deadline := time.Now().Add(closeDrainTimeout)
	for s.db.Stats().OpenConnections > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	return err
}

// AddMessage adds a message to a session at the next position.
// Returns the ID of the created message item.
func (s *SQLiteSessionStore) AddMessage(ctx context.Context, sessionID string, msg *Message) (int64, error) {
	if sessionID == "" {
		return 0, ErrEmptyID
	}

	msgJSON, err := json.Marshal(msg.Message)
	if err != nil {
		return 0, fmt.Errorf("marshaling message: %w", err)
	}

	// Insert a new message at the next position
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO session_items (session_id, position, item_type, agent_name, message_json, implicit)
		 VALUES (?, (SELECT COALESCE(MAX(position), -1) + 1 FROM session_items WHERE session_id = ?), 'message', ?, ?, ?)`,
		sessionID, sessionID, msg.AgentName, string(msgJSON), msg.Implicit)
	if err != nil {
		return 0, fmt.Errorf("inserting message: %w", err)
	}

	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("getting last insert id: %w", err)
	}

	slog.DebugContext(ctx, "[STORE] AddMessage", "session_id", sessionID, "message_id", id, "role", msg.Message.Role, "agent", msg.AgentName)
	return id, nil
}

// UpdateMessage updates a message belonging to sessionID by its ID.
func (s *SQLiteSessionStore) UpdateMessage(ctx context.Context, sessionID string, messageID int64, msg *Message) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	msgJSON, err := json.Marshal(msg.Message)
	if err != nil {
		return fmt.Errorf("marshaling message: %w", err)
	}

	result, err := s.db.ExecContext(ctx,
		`UPDATE session_items SET message_json = ?, implicit = ? WHERE session_id = ? AND id = ?`,
		string(msgJSON), msg.Implicit, sessionID, messageID)
	if err != nil {
		return fmt.Errorf("updating message: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return ErrNotFound
	}

	return nil
}

// AddSubSession atomically stores a completed sub-session snapshot and its parent link.
func (s *SQLiteSessionStore) AddSubSession(ctx context.Context, parentSessionID string, subSession *Session) error {
	if parentSessionID == "" || subSession.ID == "" {
		return ErrEmptyID
	}
	snapshot := subSession.Clone()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if err := s.saveSubSessionTx(ctx, tx, parentSessionID, snapshot); err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO session_items (session_id, position, item_type, subsession_id)
		 SELECT ?, (SELECT COALESCE(MAX(position), -1) + 1 FROM session_items WHERE session_id = ?), 'subsession', ?
		 WHERE NOT EXISTS (SELECT 1 FROM session_items WHERE session_id = ? AND item_type = 'subsession' AND subsession_id = ?)`,
		parentSessionID, parentSessionID, snapshot.ID, parentSessionID, snapshot.ID)
	if err != nil {
		return fmt.Errorf("inserting subsession reference: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	subSession.mu.Lock()
	defer subSession.mu.Unlock()
	if subSession.ParentID != parentSessionID {
		subSession.ParentID = parentSessionID
	}
	return nil
}

func (s *SQLiteSessionStore) saveSubSessionTx(ctx context.Context, tx *sql.Tx, parentID string, subSession *Session) error {
	if subSession.ID == "" {
		return ErrEmptyID
	}
	if subSession.ID == parentID {
		return fmt.Errorf("session %q cannot be its own parent", subSession.ID)
	}
	var origin string
	var storedParent sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT origin, parent_id FROM sessions WHERE id = ?", subSession.ID).Scan(&origin, &storedParent)
	subSession.ParentID = parentID
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if err := s.addSessionTx(ctx, tx, subSession); err != nil {
			return fmt.Errorf("inserting sub-session: %w", err)
		}
	case err != nil:
		return fmt.Errorf("reading sub-session: %w", err)
	default:
		if origin != subSession.Origin {
			return fmt.Errorf("update sub-session %q: %w", subSession.ID, ErrOriginMismatch)
		}
		if storedParent.String != parentID {
			return fmt.Errorf("sub-session %q belongs to another parent: %w", subSession.ID, ErrAlreadyExists)
		}
		if err := s.validateSubSessionItems(ctx, tx, subSession); err != nil {
			return err
		}
		if _, _, err := s.updateSessionTx(ctx, tx, subSession); err != nil {
			return err
		}
		// Metadata writes and compaction may have persisted only part of this history.
		if _, err := tx.ExecContext(ctx, "DELETE FROM session_items WHERE session_id = ?", subSession.ID); err != nil {
			return fmt.Errorf("replacing sub-session items: %w", err)
		}
	}
	for i, item := range subSession.Messages {
		if err := s.addItemTx(ctx, tx, subSession.ID, i, item); err != nil {
			return fmt.Errorf("inserting sub-session item %d: %w", i, err)
		}
	}
	return nil
}

// Refuse a stale completion snapshot rather than erase independently persisted work.
func (s *SQLiteSessionStore) validateSubSessionItems(ctx context.Context, tx *sql.Tx, subSession *Session) error {
	stored, err := s.loadSessionItems(ctx, tx, subSession.ID)
	if err != nil {
		return err
	}
	next := 0
	for _, item := range stored {
		key, err := subSessionItemKey(item)
		if err != nil {
			return err
		}
		matched := false
		for next < len(subSession.Messages) {
			candidate, err := subSessionItemKey(subSession.Messages[next])
			if err != nil {
				return err
			}
			next++
			if candidate == key {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("sub-session %q has stored history missing from completion snapshot: %w", subSession.ID, ErrAlreadyExists)
		}
	}
	return nil
}

func subSessionItemKey(item Item) (string, error) {
	if item.SubSession != nil {
		// Each child's history is checked separately when it is saved.
		return "subsession:" + item.SubSession.ID, nil
	}
	if item.Message != nil {
		message := *item.Message
		message.ID = 0
		item.Message = &message
	}
	encoded, err := json.Marshal(item)
	return string(encoded), err
}

// addSessionTx inserts a session within a transaction.
func (s *SQLiteSessionStore) addSessionTx(ctx context.Context, tx *sql.Tx, session *Session) error {
	fields, err := sessionPersistedFieldsOf(session)
	if err != nil {
		return err
	}
	session.mu.RLock()
	cost := session.persistenceCostLocked()
	titleState := session.titleStateLocked()
	session.mu.RUnlock()

	_, err = tx.ExecContext(ctx,
		`INSERT INTO sessions (
			id, origin, tools_approved, safety_policy, input_tokens, output_tokens,
			title, title_source, title_version, title_auto_attempts, title_auto_model_calls, title_refined,
			cost, send_user_message, max_iterations, working_dir, created_at, starred,
			permissions, agent_model_overrides, custom_models_used, thinking, parent_id,
			instruction_context, attributes
		)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		session.ID, session.Origin, session.ToolsApproved, string(session.SafetyPolicy), session.InputTokens, session.OutputTokens,
		titleState.Title, string(titleState.Source), titleState.Version, titleState.AutoAttempts, titleState.AutoModelCalls, titleState.Refined,
		cost, session.SendUserMessage, session.MaxIterations,
		session.WorkingDir, session.CreatedAt.Format(time.RFC3339), session.Starred,
		fields.PermissionsJSON, fields.AgentModelOverridesJSON, fields.CustomModelsUsedJSON, false,
		fields.ParentID, fields.InstructionContextJSON, fields.AttributesJSON)
	return err
}

// addItemTx inserts a session item within a transaction.
func (s *SQLiteSessionStore) addItemTx(ctx context.Context, tx *sql.Tx, sessionID string, position int, item Item) error {
	switch {
	case item.Message != nil:
		msgJSON, err := json.Marshal(item.Message.Message)
		if err != nil {
			return fmt.Errorf("marshaling message: %w", err)
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO session_items (session_id, position, item_type, agent_name, message_json, implicit)
			 VALUES (?, ?, 'message', ?, ?, ?)`,
			sessionID, position, item.Message.AgentName, string(msgJSON), item.Message.Implicit)
		return err

	case item.SubSession != nil:
		subSession := item.SubSession
		if err := s.saveSubSessionTx(ctx, tx, sessionID, subSession); err != nil {
			return err
		}

		_, err := tx.ExecContext(ctx,
			`INSERT INTO session_items (session_id, position, item_type, subsession_id)
			 VALUES (?, ?, 'subsession', ?)`,
			sessionID, position, subSession.ID)
		return err

	case item.Summary != "":
		usageJSON, compactionJSON, err := summaryColumns(item)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO session_items (session_id, position, item_type, summary_text, first_kept_entry, cost, model, usage_json, message_json)
			 VALUES (?, ?, 'summary', ?, ?, ?, ?, ?, ?)`,
			sessionID, position, item.Summary, item.FirstKeptEntry, item.Cost, item.Model, usageJSON, compactionJSON)
		return err

	case item.AuxiliaryUsage != nil:
		data, err := json.Marshal(item.AuxiliaryUsage)
		if err != nil {
			return fmt.Errorf("marshaling auxiliary usage: %w", err)
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO session_items (session_id, position, item_type, message_json) VALUES (?, ?, 'auxiliary_usage', ?)`,
			sessionID, position, string(data))
		return err

	case item.Evaluation != nil:
		evaluationJSON, err := json.Marshal(item.Evaluation)
		if err != nil {
			return fmt.Errorf("marshaling evaluation: %w", err)
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO session_items (session_id, position, item_type, message_json)
			 VALUES (?, ?, 'evaluation', ?)`,
			sessionID, position, string(evaluationJSON))
		return err

	case item.RoutingDecision != nil:
		decisionJSON, err := json.Marshal(item.RoutingDecision)
		if err != nil {
			return fmt.Errorf("marshaling routing decision: %w", err)
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO session_items (session_id, position, item_type, message_json)
			 VALUES (?, ?, 'routing_decision', ?)`,
			sessionID, position, string(decisionJSON))
		return err

	case item.Error != nil:
		errJSON, err := json.Marshal(item.Error)
		if err != nil {
			return fmt.Errorf("marshaling error: %w", err)
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO session_items (session_id, position, item_type, message_json)
			 VALUES (?, ?, 'error', ?)`,
			sessionID, position, string(errJSON))
		return err

	case item.Termination != nil:
		// Terminations reuse the message_json column like error items;
		// item_type discriminates the row, so no schema migration is needed.
		termJSON, err := json.Marshal(item.Termination)
		if err != nil {
			return fmt.Errorf("marshaling termination: %w", err)
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO session_items (session_id, position, item_type, message_json)
			 VALUES (?, ?, 'termination', ?)`,
			sessionID, position, string(termJSON))
		return err

	default:
		return nil // Empty item, skip
	}
}

// PersistCompaction commits the compaction metadata and summary row in one
// transaction so a reload cannot observe only half of the continuation state.
func (s *SQLiteSessionStore) PersistCompaction(ctx context.Context, compacted *Session, inputTokens, outputTokens int64, item Item) error {
	if compacted.ID == "" {
		return ErrEmptyID
	}
	usageJSON, compactionJSON, err := summaryColumns(item)
	if err != nil {
		return err
	}
	snapshot, resultingCost := compactionSessionSnapshot(compacted, inputTokens, outputTokens, item)
	fields, err := sessionPersistedFieldsOf(snapshot)
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(ctx,
		`INSERT INTO sessions (
			id, origin, tools_approved, safety_policy, input_tokens, output_tokens,
			title, title_source, title_version, title_auto_attempts, title_auto_model_calls, title_refined,
			cost, send_user_message, max_iterations, working_dir, created_at, starred,
			permissions, agent_model_overrides, custom_models_used, thinking, parent_id,
			instruction_context, attributes
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			input_tokens = excluded.input_tokens,
			output_tokens = excluded.output_tokens,
			cost = excluded.cost
		WHERE sessions.origin = excluded.origin`,
		snapshot.ID, snapshot.Origin, snapshot.ToolsApproved, string(snapshot.SafetyPolicy), snapshot.InputTokens, snapshot.OutputTokens,
		snapshot.Title, string(snapshot.titleSource), snapshot.titleVersion, snapshot.titleAutoAttempts, snapshot.titleAutoModelCalls, snapshot.titleRefined,
		snapshot.Cost, snapshot.SendUserMessage, snapshot.MaxIterations, snapshot.WorkingDir,
		snapshot.CreatedAt.Format(time.RFC3339), snapshot.Starred, fields.PermissionsJSON, fields.AgentModelOverridesJSON,
		fields.CustomModelsUsedJSON, false, fields.ParentID, fields.InstructionContextJSON, fields.AttributesJSON)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return fmt.Errorf("persist compaction %q: %w", snapshot.ID, ErrOriginMismatch)
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO session_items (session_id, position, item_type, summary_text, first_kept_entry, cost, model, usage_json, message_json)
		 VALUES (?, (SELECT COALESCE(MAX(position), -1) + 1 FROM session_items WHERE session_id = ?), 'summary', ?, ?, ?, ?, ?, ?)`,
		snapshot.ID, snapshot.ID, item.Summary, item.FirstKeptEntry, item.Cost, item.Model, usageJSON, compactionJSON)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	compacted.applyCompaction(inputTokens, outputTokens, resultingCost, item)
	return nil
}

// AddSummary adds a summary item to a session at the next position.
func (s *SQLiteSessionStore) AddSummary(ctx context.Context, sessionID string, item Item) error {
	if sessionID == "" {
		return ErrEmptyID
	}

	usageJSON, compactionJSON, err := summaryColumns(item)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO session_items (session_id, position, item_type, summary_text, first_kept_entry, cost, model, usage_json, message_json)
		 VALUES (?, (SELECT COALESCE(MAX(position), -1) + 1 FROM session_items WHERE session_id = ?), 'summary', ?, ?, ?, ?, ?, ?)`,
		sessionID, sessionID, item.Summary, item.FirstKeptEntry, item.Cost, item.Model, usageJSON, compactionJSON)
	if err != nil {
		return err
	}

	return nil
}

// summaryColumns serializes a summary item's usage and native compaction for
// the usage_json and message_json columns. Nil maps to the empty string and
// NULL respectively so old rows and plain LLM summaries look the same on load.
func summaryColumns(item Item) (usageJSON string, compactionJSON sql.NullString, err error) {
	if item.Usage != nil {
		b, err := json.Marshal(item.Usage)
		if err != nil {
			return "", sql.NullString{}, fmt.Errorf("marshaling summary usage: %w", err)
		}
		usageJSON = string(b)
	}
	if item.Compaction != nil {
		b, err := json.Marshal(item.Compaction)
		if err != nil {
			return "", sql.NullString{}, fmt.Errorf("marshaling summary compaction: %w", err)
		}
		compactionJSON = sql.NullString{String: string(b), Valid: true}
	}
	return usageJSON, compactionJSON, nil
}

// AddError appends a recorded error item to a session at the next position.
// The error payload is stored as JSON in the message_json column, reusing the
// existing schema (item_type discriminates the row).
func (s *SQLiteSessionStore) AddError(ctx context.Context, sessionID string, e *Error) error {
	if sessionID == "" {
		return ErrEmptyID
	}

	errJSON, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("marshaling error: %w", err)
	}

	_, err = s.db.ExecContext(ctx,
		`INSERT INTO session_items (session_id, position, item_type, message_json)
		 VALUES (?, (SELECT COALESCE(MAX(position), -1) + 1 FROM session_items WHERE session_id = ?), 'error', ?)`,
		sessionID, sessionID, string(errJSON))
	return err
}

// AddEvaluation stores the payload in message_json, including nullable cost.
func (s *SQLiteSessionStore) AddEvaluation(ctx context.Context, sessionID string, e *Evaluation) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	if e == nil {
		return nil
	}
	evaluationJSON, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("marshaling evaluation: %w", err)
	}
	// Deduplicate in the same statement so concurrent deliveries cannot race.
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO session_items (session_id, position, item_type, message_json)
		 SELECT ?, (SELECT COALESCE(MAX(position), -1) + 1 FROM session_items WHERE session_id = ?), 'evaluation', ?
		 WHERE NOT EXISTS (SELECT 1 FROM session_items WHERE session_id = ? AND item_type = 'evaluation' AND json_extract(message_json, '$.id') = ?)`,
		sessionID, sessionID, string(evaluationJSON), sessionID, e.ID)
	return err
}

// UpdateSessionTokens updates only token/cost fields.
func (s *SQLiteSessionStore) UpdateSessionTokens(ctx context.Context, sessionID string, inputTokens, outputTokens int64, cost float64) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	_, err := s.db.ExecContext(ctx,
		"UPDATE sessions SET input_tokens = ?, output_tokens = ?, cost = ? WHERE id = ?",
		inputTokens, outputTokens, cost, sessionID)
	return err
}

// UpdateSessionTitle updates only the title as a manual/frozen title.
func (s *SQLiteSessionStore) UpdateSessionTitle(ctx context.Context, sessionID, title string) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions
		 SET title = ?,
		     title_source = ?,
		     title_version = title_version + 1
		 WHERE id = ?`,
		title, string(TitleSourceManual), sessionID)
	return err
}

// ClaimAutoTitleAttempt atomically checks eligibility against SQLite (inserting
// the session row with the durable reservation if it has not been persisted
// yet), syncs newer stored state onto sess, increments title_auto_attempts, and
// reserves up to candidateCount remaining calls from MaxAutoTitleModelCalls so
// independently loaded handles or processes cannot overspend the session's
// automatic title budget.
func (s *SQLiteSessionStore) ClaimAutoTitleAttempt(ctx context.Context, sess *Session, userTurns int, supportsRefinement bool, candidateCount int) (TitleAttemptClaim, bool, error) {
	if sess == nil || sess.ID == "" {
		return TitleAttemptClaim{}, false, ErrEmptyID
	}

	const maxCASRetries = 5
	for range maxCASRetries {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return TitleAttemptClaim{}, false, err
		}

		var (
			storedTitle  string
			storedSource string
			stored       TitleState
		)
		err = tx.QueryRowContext(ctx,
			`SELECT title, title_source, title_version, title_auto_attempts, title_auto_model_calls, title_refined
			 FROM sessions
			 WHERE id = ?`,
			sess.ID,
		).Scan(&storedTitle, &storedSource, &stored.Version, &stored.AutoAttempts, &stored.AutoModelCalls, &stored.Refined)
		if errors.Is(err, sql.ErrNoRows) {
			localState := sess.TitleState()
			if !localState.CanStartAutoAttempt(userTurns, supportsRefinement) {
				_ = tx.Rollback()
				return TitleAttemptClaim{}, false, nil
			}
			kind := TitleAttemptInitial
			if localState.Source == TitleSourceAuto {
				kind = TitleAttemptRefinement
			}
			remaining := MaxAutoTitleModelCalls - localState.AutoModelCalls
			reserved := min(remaining, max(1, candidateCount))
			attemptNumber := localState.AutoAttempts + 1
			reservedState := localState
			reservedState.AutoAttempts = attemptNumber
			reservedState.AutoModelCalls = localState.AutoModelCalls + reserved

			snapshot := snapshotSessionMetadata(sess, reservedState)
			fields, fieldErr := sessionPersistedFieldsOf(snapshot)
			if fieldErr != nil {
				_ = tx.Rollback()
				return TitleAttemptClaim{}, false, fieldErr
			}

			res, insErr := tx.ExecContext(ctx,
				`INSERT INTO sessions (
					id, origin, tools_approved, safety_policy, input_tokens, output_tokens,
					title, title_source, title_version, title_auto_attempts, title_auto_model_calls, title_refined,
					cost, send_user_message, max_iterations, working_dir, created_at, starred,
					permissions, agent_model_overrides, custom_models_used, thinking, parent_id,
					instruction_context, attributes
				)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				 ON CONFLICT(id) DO NOTHING`,
				snapshot.ID, snapshot.Origin, snapshot.ToolsApproved, string(snapshot.SafetyPolicy), snapshot.InputTokens, snapshot.OutputTokens,
				snapshot.Title, string(snapshot.titleSource), snapshot.titleVersion, snapshot.titleAutoAttempts, snapshot.titleAutoModelCalls, snapshot.titleRefined,
				snapshot.Cost, snapshot.SendUserMessage, snapshot.MaxIterations, snapshot.WorkingDir,
				snapshot.CreatedAt.Format(time.RFC3339), snapshot.Starred, fields.PermissionsJSON, fields.AgentModelOverridesJSON,
				fields.CustomModelsUsedJSON, false, fields.ParentID, fields.InstructionContextJSON, fields.AttributesJSON,
			)
			if insErr != nil {
				_ = tx.Rollback()
				return TitleAttemptClaim{}, false, insErr
			}
			rowsAffected, raErr := res.RowsAffected()
			if raErr != nil {
				_ = tx.Rollback()
				return TitleAttemptClaim{}, false, raErr
			}
			if rowsAffected == 0 {
				_ = tx.Rollback()
				continue
			}
			if commitErr := tx.Commit(); commitErr != nil {
				return TitleAttemptClaim{}, false, commitErr
			}

			sess.syncFromStoreState(localState, attemptNumber)
			return TitleAttemptClaim{
				Kind:            kind,
				ExpectedVersion: localState.Version,
				AttemptNumber:   attemptNumber,
				BaseModelCalls:  localState.AutoModelCalls,
				ReservedCalls:   reserved,
				MaxModelCalls:   reserved,
				CurrentTitle:    localState.Title,
				StoreClaimed:    true,
			}, true, nil
		}
		if err != nil {
			_ = tx.Rollback()
			return TitleAttemptClaim{}, false, err
		}
		stored.Title = storedTitle
		stored.Source = normalizeTitleSource(storedTitle, TitleSource(storedSource))

		merged := mergeTitleState(stored, sess.TitleState())
		if !merged.CanStartAutoAttempt(userTurns, supportsRefinement) {
			_ = tx.Rollback()
			sess.syncFromStoreState(stored, stored.AutoAttempts)
			return TitleAttemptClaim{}, false, nil
		}

		kind := TitleAttemptInitial
		if merged.Source == TitleSourceAuto {
			kind = TitleAttemptRefinement
		}
		remaining := MaxAutoTitleModelCalls - stored.AutoModelCalls
		reserved := min(remaining, max(1, candidateCount))
		attemptNumber := merged.AutoAttempts + 1
		newModelCalls := stored.AutoModelCalls + reserved

		res, err := tx.ExecContext(ctx,
			`UPDATE sessions
			 SET title_auto_attempts = ?,
			     title_auto_model_calls = ?
			 WHERE id = ?
			   AND title_version = ?
			   AND title_auto_attempts = ?
			   AND title_auto_model_calls = ?
			   AND title_source != 'manual'
			   AND NOT (title_source = '' AND TRIM(title) != '')`,
			attemptNumber, newModelCalls,
			sess.ID,
			stored.Version, stored.AutoAttempts, stored.AutoModelCalls,
		)
		if err != nil {
			_ = tx.Rollback()
			return TitleAttemptClaim{}, false, err
		}
		rowsAffected, err := res.RowsAffected()
		if err != nil {
			_ = tx.Rollback()
			return TitleAttemptClaim{}, false, err
		}
		if rowsAffected == 0 {
			_ = tx.Rollback()
			continue
		}

		if err := tx.Commit(); err != nil {
			return TitleAttemptClaim{}, false, err
		}

		sess.syncFromStoreState(stored, attemptNumber)
		return TitleAttemptClaim{
			Kind:            kind,
			ExpectedVersion: stored.Version,
			AttemptNumber:   attemptNumber,
			BaseModelCalls:  stored.AutoModelCalls,
			ReservedCalls:   reserved,
			MaxModelCalls:   reserved,
			CurrentTitle:    stored.Title,
			StoreClaimed:    true,
		}, true, nil
	}
	return TitleAttemptClaim{}, false, nil
}

// SettleAutoTitleAttempt adjusts a previously claimed reservation in SQLite to
// the actual number of model/completer calls executed and syncs sess.
func (s *SQLiteSessionStore) SettleAutoTitleAttempt(ctx context.Context, sess *Session, claim TitleAttemptClaim, actualModelCalls int) error {
	if sess == nil || sess.ID == "" {
		return ErrEmptyID
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var res sql.Result
	if claim.StoreClaimed {
		delta := max(0, actualModelCalls) - claim.ReservedCalls
		res, err = tx.ExecContext(ctx,
			`UPDATE sessions
			 SET title_auto_attempts = MAX(title_auto_attempts, ?),
			     title_auto_model_calls = MAX(0, title_auto_model_calls + ?)
			 WHERE id = ?`,
			claim.AttemptNumber, delta, sess.ID,
		)
	} else {
		total := claim.BaseModelCalls + max(0, actualModelCalls)
		res, err = tx.ExecContext(ctx,
			`UPDATE sessions
			 SET title_auto_attempts = MAX(title_auto_attempts, ?),
			     title_auto_model_calls = MAX(title_auto_model_calls, ?)
			 WHERE id = ?`,
			claim.AttemptNumber, total, sess.ID,
		)
	}
	if err != nil {
		return err
	}
	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return ErrNotFound
	}

	var settledCalls int
	if err := tx.QueryRowContext(ctx, "SELECT title_auto_model_calls FROM sessions WHERE id = ?", sess.ID).Scan(&settledCalls); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if !claim.StoreClaimed {
		sess.releaseReservedModelCalls(claim.ReservedCalls)
	}
	sess.setAutoModelCalls(settledCalls)
	return nil
}

// CommitAutoTitle conditionally persists an automatic title result if and only
// if the stored session is not manual and still matches claim.ExpectedVersion,
// settling the claim's reserved model calls to actualModelCalls in the same
// transaction. Even if rejected by a concurrent manual edit, actualModelCalls
// is settled when the session row exists.
func (s *SQLiteSessionStore) CommitAutoTitle(ctx context.Context, sess *Session, claim TitleAttemptClaim, title string, changed bool, actualModelCalls int) (TitleState, bool, error) {
	if sess == nil || sess.ID == "" {
		return TitleState{}, false, ErrEmptyID
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TitleState{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	canApply := claim.canCommit(title, changed)
	if canApply {
		state := sess.TitleState()
		if state.Source == TitleSourceManual || state.Version != claim.ExpectedVersion {
			canApply = false
		}
	}

	delta := max(0, actualModelCalls) - claim.ReservedCalls
	fallbackTotal := claim.BaseModelCalls + max(0, actualModelCalls)

	var rowsAffected int64
	if canApply {
		applyTitle := claim.Kind == TitleAttemptInitial || (claim.Kind == TitleAttemptRefinement && changed)
		markRefined := claim.Kind == TitleAttemptRefinement

		var result sql.Result
		if claim.StoreClaimed {
			result, err = tx.ExecContext(ctx,
				`UPDATE sessions
				 SET title = CASE WHEN ? THEN ? ELSE title END,
				     title_source = ?,
				     title_refined = CASE WHEN ? THEN 1 ELSE title_refined END,
				     title_version = title_version + 1,
				     title_auto_attempts = MAX(title_auto_attempts, ?),
				     title_auto_model_calls = MAX(0, title_auto_model_calls + ?)
				 WHERE id = ?
				   AND title_version = ?
				   AND title_source != 'manual'
				   AND NOT (title_source = '' AND TRIM(title) != '')
				   AND (
				     (? = ? AND title_source = '' AND TRIM(title) = '')
				     OR
				     (? = ? AND title_source = 'auto' AND title_refined = 0)
				   )`,
				applyTitle, title,
				string(TitleSourceAuto),
				markRefined,
				claim.AttemptNumber,
				delta,
				sess.ID,
				claim.ExpectedVersion,
				int(claim.Kind), int(TitleAttemptInitial),
				int(claim.Kind), int(TitleAttemptRefinement),
			)
		} else {
			result, err = tx.ExecContext(ctx,
				`UPDATE sessions
				 SET title = CASE WHEN ? THEN ? ELSE title END,
				     title_source = ?,
				     title_refined = CASE WHEN ? THEN 1 ELSE title_refined END,
				     title_version = title_version + 1,
				     title_auto_attempts = MAX(title_auto_attempts, ?),
				     title_auto_model_calls = MAX(title_auto_model_calls, ?)
				 WHERE id = ?
				   AND title_version = ?
				   AND title_source != 'manual'
				   AND NOT (title_source = '' AND TRIM(title) != '')
				   AND (
				     (? = ? AND title_source = '' AND TRIM(title) = '')
				     OR
				     (? = ? AND title_source = 'auto' AND title_refined = 0)
				   )`,
				applyTitle, title,
				string(TitleSourceAuto),
				markRefined,
				claim.AttemptNumber,
				fallbackTotal,
				sess.ID,
				claim.ExpectedVersion,
				int(claim.Kind), int(TitleAttemptInitial),
				int(claim.Kind), int(TitleAttemptRefinement),
			)
		}
		if err != nil {
			return TitleState{}, false, err
		}
		rowsAffected, err = result.RowsAffected()
		if err != nil {
			return TitleState{}, false, err
		}
	}

	if rowsAffected == 0 {
		// Settle attempts/model calls even when the title update itself was
		// skipped or superseded, and detect missing rows in the same statement.
		var res sql.Result
		if claim.StoreClaimed {
			res, err = tx.ExecContext(ctx,
				`UPDATE sessions
				 SET title_auto_attempts = MAX(title_auto_attempts, ?),
				     title_auto_model_calls = MAX(0, title_auto_model_calls + ?)
				 WHERE id = ?`,
				claim.AttemptNumber, delta, sess.ID,
			)
		} else {
			res, err = tx.ExecContext(ctx,
				`UPDATE sessions
				 SET title_auto_attempts = MAX(title_auto_attempts, ?),
				     title_auto_model_calls = MAX(title_auto_model_calls, ?)
				 WHERE id = ?`,
				claim.AttemptNumber, fallbackTotal, sess.ID,
			)
		}
		if err != nil {
			return TitleState{}, false, err
		}
		updated, err := res.RowsAffected()
		if err != nil {
			return TitleState{}, false, err
		}
		if updated == 0 {
			return TitleState{}, false, ErrNotFound
		}
		var settledCalls int
		if err := tx.QueryRowContext(ctx, "SELECT title_auto_model_calls FROM sessions WHERE id = ?", sess.ID).Scan(&settledCalls); err != nil {
			return TitleState{}, false, err
		}
		if err := tx.Commit(); err != nil {
			return TitleState{}, false, err
		}
		if !claim.StoreClaimed {
			sess.releaseReservedModelCalls(claim.ReservedCalls)
		}
		sess.setAutoModelCalls(settledCalls)
		return sess.TitleState(), false, nil
	}

	var (
		persistedVersion int64
		settledCalls     int
	)
	if err := tx.QueryRowContext(ctx, "SELECT title_version, title_auto_model_calls FROM sessions WHERE id = ?", sess.ID).Scan(&persistedVersion, &settledCalls); err != nil {
		return TitleState{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return TitleState{}, false, err
	}
	if s.beforeApplyAutoTitle != nil {
		s.beforeApplyAutoTitle()
	}

	state, applied := sess.applyStoreCommittedAutoTitle(claim, title, changed, persistedVersion, settledCalls)
	return state, applied, nil
}

// SaveManualTitle persists an explicit manual title edit, inserting the
// session row if needed and bumping title_version strictly above any stored
// version so user edits always win over background or external writes without
// clobbering concurrent non-title fields.
func (s *SQLiteSessionStore) SaveManualTitle(ctx context.Context, sess *Session, title string) error {
	if sess == nil || sess.ID == "" {
		return ErrEmptyID
	}

	sess.mu.RLock()
	titleState := sess.titleStateLocked()
	snapshot := &Session{
		ID:                  sess.ID,
		Origin:              sess.Origin,
		Title:               title,
		titleSource:         TitleSourceManual,
		titleVersion:        titleState.Version + 1,
		titleAutoAttempts:   titleState.AutoAttempts,
		titleAutoModelCalls: titleState.AutoModelCalls,
		titleRefined:        titleState.Refined,
		CreatedAt:           sess.CreatedAt,
		ToolsApproved:       sess.ToolsApproved,
		SafetyPolicy:        sess.SafetyPolicy,
		HideToolResults:     sess.HideToolResults,
		WorkingDir:          sess.WorkingDir,
		SendUserMessage:     sess.SendUserMessage,
		MaxIterations:       sess.MaxIterations,
		Starred:             sess.Starred,
		InputTokens:         sess.InputTokens,
		OutputTokens:        sess.OutputTokens,
		Cost:                sess.persistenceCostLocked(),
		Permissions:         sess.Permissions.Clone(),
		Attributes:          maps.Clone(sess.Attributes),
		AgentModelOverrides: cloneStringMap(sess.AgentModelOverrides),
		CustomModelsUsed:    slices.Clone(sess.CustomModelsUsed),
		InstructionContext:  cloneInstructionContext(sess.InstructionContext),
		ParentID:            sess.ParentID,
	}
	sess.mu.RUnlock()

	fields, err := sessionPersistedFieldsOf(snapshot)
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(ctx,
		`INSERT INTO sessions (
			id, origin, tools_approved, safety_policy, input_tokens, output_tokens,
			title, title_source, title_version, title_auto_attempts, title_auto_model_calls, title_refined,
			cost, send_user_message, max_iterations, working_dir, created_at, starred,
			permissions, agent_model_overrides, custom_models_used, thinking, parent_id,
			instruction_context, attributes
		)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   title = excluded.title,
		   title_source = 'manual',
		   title_version = CASE WHEN excluded.title_version > sessions.title_version THEN excluded.title_version ELSE sessions.title_version + 1 END
		 WHERE sessions.origin = excluded.origin`,
		snapshot.ID, snapshot.Origin, snapshot.ToolsApproved, string(snapshot.SafetyPolicy), snapshot.InputTokens, snapshot.OutputTokens,
		snapshot.Title, string(snapshot.titleSource), snapshot.titleVersion, snapshot.titleAutoAttempts, snapshot.titleAutoModelCalls, snapshot.titleRefined,
		snapshot.Cost, snapshot.SendUserMessage, snapshot.MaxIterations, snapshot.WorkingDir,
		snapshot.CreatedAt.Format(time.RFC3339), snapshot.Starred, fields.PermissionsJSON, fields.AgentModelOverridesJSON,
		fields.CustomModelsUsedJSON, false, fields.ParentID, fields.InstructionContextJSON, fields.AttributesJSON,
	)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return fmt.Errorf("update session %q: %w", sess.ID, ErrOriginMismatch)
	}

	var persistedVersion int64
	if err := tx.QueryRowContext(ctx, "SELECT title_version FROM sessions WHERE id = ?", sess.ID).Scan(&persistedVersion); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if s.beforeApplyManualTitle != nil {
		s.beforeApplyManualTitle()
	}
	sess.applyCommittedManualTitle(title, persistedVersion)
	return nil
}

// CommitManualRegeneratedTitle conditionally persists a manually requested
// regeneration as manual if and only if the stored session still matches
// expectedVersion.
func (s *SQLiteSessionStore) CommitManualRegeneratedTitle(ctx context.Context, sess *Session, expectedVersion int64, title string) (TitleState, bool, error) {
	if sess == nil || sess.ID == "" {
		return TitleState{}, false, ErrEmptyID
	}
	if strings.TrimSpace(title) == "" {
		return sess.TitleState(), false, nil
	}
	if sess.TitleState().Version != expectedVersion {
		return sess.TitleState(), false, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TitleState{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(ctx,
		`UPDATE sessions
		 SET title = ?,
		     title_source = ?,
		     title_version = title_version + 1
		 WHERE id = ?
		   AND title_version = ?`,
		title, string(TitleSourceManual), sess.ID, expectedVersion,
	)
	if err != nil {
		return TitleState{}, false, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return TitleState{}, false, err
	}
	if rowsAffected == 0 {
		var exists int
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM sessions WHERE id = ?", sess.ID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return TitleState{}, false, ErrNotFound
		}
		if err != nil {
			return TitleState{}, false, err
		}
		return sess.TitleState(), false, nil
	}
	var persistedVersion int64
	if err := tx.QueryRowContext(ctx, "SELECT title_version FROM sessions WHERE id = ?", sess.ID).Scan(&persistedVersion); err != nil {
		return TitleState{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return TitleState{}, false, err
	}
	if s.beforeApplyManualRegen != nil {
		s.beforeApplyManualRegen()
	}
	st, applied := sess.applyStoreCommittedManualRegeneratedTitle(expectedVersion, title, persistedVersion)
	return st, applied, nil
}
