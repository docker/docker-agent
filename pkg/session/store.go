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
	"github.com/docker/docker-agent/pkg/internal/sessioncleanup"
	todo "github.com/docker/docker-agent/pkg/tools/builtin/todo/types"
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

type InMemorySessionStore struct {
	sessions         *concurrent.Map[string, *Session]
	generatedFiles   *concurrent.Map[string, GeneratedFile] // keyed by generatedFileKey
	generatedBlobs   *concurrent.Map[string, []byte]        // keyed by generatedFileKey
	titleMu          sync.Mutex
	scratchpadMu     sync.Mutex
	scratchpads      map[string]map[ScratchpadKey][]string
	scratchpadOwners map[string]string
	todoListMu       sync.Mutex
	todoLists        map[string]map[TodoListKey]todo.List
	todoListOwners   map[string]string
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
	session.normalizePromptIDs()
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

func (s *InMemorySessionStore) GetSessionSummaries(ctx context.Context) ([]Summary, error) {
	titlesOnly, _ := ctx.Value(titlesOnlyKey{}).(bool)
	summaries := make([]Summary, 0, s.sessions.Length())
	s.sessions.Range(func(_ string, value *Session) bool {
		if value.ParentID != "" {
			return true
		}
		if titlesOnly {
			summaries = append(summaries, Summary{ID: value.ID, Title: value.TitleSnapshot()})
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
	if titlesOnly {
		return summaries, nil
	}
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
	if root, ok := ctx.Value(sessioncleanup.CompletedTreeKey{}).(*Session); ok && root.ID == id {
		// A drained chat run already has every descendant, including nested agents.
		sessions = append(sessions, root)
	} else {
		s.sessions.Range(func(_ string, sess *Session) bool {
			sessions = append(sessions, sess)
			return true
		})
	}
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
	s.todoListMu.Lock()
	defer s.todoListMu.Unlock()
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
	s.deleteTodoListsLocked(seen)
	return nil
}

// UpdateSession updates an existing session, or creates it if it doesn't exist (upsert).
// This enables lazy session persistence - sessions are only stored when they have content.
// Note: Like SQLite, this only stores metadata. Messages are stored separately via AddMessage.
func (s *InMemorySessionStore) UpdateSession(_ context.Context, session *Session) error {
	if session.ID == "" {
		return ErrEmptyID
	}

	session.mu.RLock()
	newSession := session.storeSnapshotLocked(session.persistenceCostLocked())
	newSession.Evals = session.Evals
	newSession.AttachedFiles = slices.Clone(session.AttachedFiles)
	session.mu.RUnlock()

	s.titleMu.Lock()
	defer s.titleMu.Unlock()

	// Preserve existing messages and reject origin changes if session already exists.
	if existing, exists := s.sessions.Load(session.ID); exists {
		existing.mu.RLock()
		if existing.Origin != newSession.Origin {
			existing.mu.RUnlock()
			return fmt.Errorf("update session %q: %w", session.ID, ErrOriginMismatch)
		}
		mergedTitle := mergeTitleState(existing.titleStateLocked(), newSession.titleStateLocked())
		newSession.setTitleStateLocked(mergedTitle)
		newSession.Messages = make([]Item, len(existing.Messages))
		copy(newSession.Messages, existing.Messages)
		existing.mu.RUnlock()
		// The offset was relative to the caller's history, which may lack items
		// the store retains: rebase only the inherited portion onto the store's
		// history so neither retained items nor pending charges are counted twice.
		if newSession.inheritedCostOffset > 0 {
			newSession.inheritedCostOffset = max(0, newSession.inheritedCost-newSession.totalCostLocked())
		}
	}

	s.sessions.Store(session.ID, newSession)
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
	session.mu.Lock()
	session.Starred = starred
	session.mu.Unlock()
	s.sessions.Store(id, session)
	return nil
}

// UpdateTurnSession merges dirty metadata and attributes of session onto any
// existing in-memory session without overwriting Starred or non-dirty fields.
func (s *InMemorySessionStore) UpdateTurnSession(ctx context.Context, session *Session, saveToolset bool) error {
	_, _, err := s.updateTurnSession(ctx, session, saveToolset, false)
	return err
}

func (s *InMemorySessionStore) updateTurnSession(_ context.Context, session *Session, saveToolset, rollback bool) (uint64, bool, error) {
	if session.ID == "" {
		return 0, false, ErrEmptyID
	}

	session.mu.RLock()
	newSession := session.storeSnapshotLocked(session.persistenceCostLocked())
	newSession.Evals = session.Evals
	newSession.AttachedFiles = slices.Clone(session.AttachedFiles)
	priorSafety := session.PriorSafetyPolicy
	dirty := session.dirtySnapshotLocked()
	session.mu.RUnlock()

	s.titleMu.Lock()
	defer s.titleMu.Unlock()

	existing, exists := s.sessions.Load(session.ID)
	if !exists {
		newSession.PriorSafetyPolicy = priorSafety
		s.sessions.Store(session.ID, newSession)
		return dirty.gen, true, nil
	}
	if existing == session {
		// Decouple stored snapshot from live session pointer (matching
		// UpdateSession) so subsequent store.AddMessage calls never append
		// twice to the live session's Messages slice.
		existing.mu.RLock()
		decoupled := existing.storeSnapshotLocked(existing.persistenceCostLocked())
		decoupled.Evals = existing.Evals
		decoupled.AttachedFiles = slices.Clone(existing.AttachedFiles)
		decoupled.Messages = make([]Item, len(existing.Messages))
		copy(decoupled.Messages, existing.Messages)
		decoupledGen := existing.dirtyGen
		existing.mu.RUnlock()
		s.sessions.Store(session.ID, decoupled)
		return decoupledGen, true, nil
	}

	existing.mu.Lock()
	defer existing.mu.Unlock()
	if existing.Origin != newSession.Origin {
		return 0, false, fmt.Errorf("update session %q: %w", session.ID, ErrOriginMismatch)
	}
	existing.setTitleStateLocked(mergeTitleState(existing.titleStateLocked(), newSession.titleStateLocked()))
	if rollback {
		existing.InputTokens = newSession.InputTokens
		existing.OutputTokens = newSession.OutputTokens
		existing.Cost = newSession.Cost
		existing.InstructionContext = newSession.InstructionContext.Clone()
	} else {
		existing.InputTokens = max(existing.InputTokens, newSession.InputTokens)
		existing.OutputTokens = max(existing.OutputTokens, newSession.OutputTokens)
		existing.Cost = max(existing.Cost, newSession.Cost)
		if existing.InstructionContext == nil && newSession.InstructionContext != nil {
			existing.InstructionContext = newSession.InstructionContext.Clone()
		}
	}
	if dirty.fields&dirtySafety != 0 {
		existing.SafetyPolicy = newSession.SafetyPolicy
		existing.PriorSafetyPolicy = priorSafety
		existing.ToolsApproved = newSession.ToolsApproved
	} else if dirty.fields&dirtyToolsApproved != 0 {
		existing.ToolsApproved = newSession.ToolsApproved
		if newSession.ToolsApproved && existing.SafetyPolicy == "" {
			existing.SafetyPolicy = SafetyPolicyAutonomous
		}
	}
	if dirty.fields&dirtyPermissions != 0 {
		existing.Permissions = newSession.Permissions.Clone()
	}
	if dirty.fields&dirtyModels != 0 {
		existing.AgentModelOverrides = cloneStringMap(newSession.AgentModelOverrides)
		existing.CustomModelsUsed = slices.Clone(newSession.CustomModelsUsed)
	}
	if dirty.fields&dirtyMaxIterations != 0 {
		existing.MaxIterations = newSession.MaxIterations
	}
	if dirty.fields&dirtyWorkingDir != 0 {
		existing.WorkingDir = newSession.WorkingDir
	}
	if dirty.fields&dirtySendUserMessage != 0 {
		existing.SendUserMessage = newSession.SendUserMessage
	}
	if dirty.fields&dirtyAttachedFiles != 0 {
		existing.AttachedFiles = slices.Clone(newSession.AttachedFiles)
	}
	existing.Attributes = mergeTurnAttributes(existing.Attributes, newSession.Attributes, dirty.attrs, saveToolset)
	return dirty.gen, saveToolset, nil
}

// UpdateToolsetAttributes updates only runtime-managed toolset attributes on
// an existing in-memory session without overwriting unrelated fields.
func (s *InMemorySessionStore) UpdateToolsetAttributes(ctx context.Context, sessionID, origin string, attrs map[string]string) error {
	return s.UpdateAgentToolsetAttributes(ctx, sessionID, origin, "", attrs)
}

// UpdateAgentToolsetAttributes updates runtime-managed toolset attributes for
// agentName (or all agents when agentName is empty) without overwriting other agents.
func (s *InMemorySessionStore) UpdateAgentToolsetAttributes(_ context.Context, sessionID, origin, agentName string, attrs map[string]string) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	existing, exists := s.sessions.Load(sessionID)
	if !exists {
		return ErrNotFound
	}

	existing.mu.Lock()
	defer existing.mu.Unlock()

	if existing.Origin != origin {
		return fmt.Errorf("update session %q: %w", sessionID, ErrOriginMismatch)
	}
	replaceToolsetAttributesLocked(existing, agentName, attrs)
	return nil
}

// AddMessage adds a message to a session at the next position.
// Returns the ID of the created message (for in-memory, this is a simple counter).
func (s *InMemorySessionStore) AddMessage(_ context.Context, sessionID string, msg *Message) (int64, error) {
	return s.addMessage(sessionID, msg, false)
}

func (s *InMemorySessionStore) AddRunPrompt(_ context.Context, sessionID string, msg *Message) (int64, error) {
	return s.addMessage(sessionID, msg, true)
}

func (s *InMemorySessionStore) addMessage(sessionID string, msg *Message, runPrompt bool) (int64, error) {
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
	session.mu.Lock()
	defer session.mu.Unlock()
	if promptID, rowID := stored.userMessageKey(); runPrompt && (promptID != "" || rowID != 0) {
		for _, item := range slices.Backward(session.Messages) {
			if item.Message != nil {
				storedPrompt, storedRow := item.Message.userMessageKey()
				if (promptID != "" && promptID == storedPrompt) || (rowID != 0 && rowID == storedRow) {
					return item.Message.ID, nil
				}
			}
		}
	}
	id := s.messageID.Add(1)
	stored.ID = id
	session.addMessageLocked(stored)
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
		PriorSafetyPolicy:   s.PriorSafetyPolicy,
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
}

// sessionSelectColumns is the canonical SELECT list for the sessions table.
// The column order matches what scanSession expects; all read paths use this
// constant so that adding a column requires updating exactly one place.
const sessionSelectColumns = `id, origin, tools_approved, safety_policy, input_tokens, output_tokens, title, title_source, title_version, title_auto_attempts, title_refined, cost, send_user_message, max_iterations, working_dir, created_at, starred, permissions, agent_model_overrides, custom_models_used, thinking, parent_id, instruction_context, attributes`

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
	s.titleMu.Lock()
	defer s.titleMu.Unlock()
	session, exists := s.sessions.Load(sessionID)
	if !exists {
		return ErrNotFound
	}
	session.SetTitle(title)
	return nil
}

func (s *InMemorySessionStore) UpdateTitleState(ctx context.Context, id, origin string, change TitleChange) (TitleState, bool, error) {
	s.titleMu.Lock()
	defer s.titleMu.Unlock()
	stored, err := s.GetSession(ctx, id)
	if err != nil {
		return TitleState{}, false, err
	}
	if stored.Origin != origin {
		return TitleState{}, false, ErrOriginMismatch
	}
	return stored.changeTitle(change)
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

	// Imported sessions can contain prompts that never passed through AddMessage.
	session.normalizePromptIDs()
	for position, item := range session.MessagesSnapshot() {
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
		safetyPolicy            sql.NullString
		titleSource             string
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
		&sess.Title, &titleSource, &sess.titleMeta.version, &sess.titleMeta.autoAttempts, &sess.titleMeta.refined,
		&sess.Cost, &sess.SendUserMessage, &sess.MaxIterations,
		&workingDir, &createdAtStr, &sess.Starred, &permissionsJSON,
		&agentModelOverridesJSON, &customModelsUsedJSON, &thinking, &parentID, &instructionContextJSON, &attributesJSON,
	)
	if err != nil {
		return nil, err
	}

	sess.titleMeta.source = normalizeTitleSource(sess.Title, TitleSource(titleSource))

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
		sess.InstructionContext = &InstructionContextState{
			Initial: make(map[string]InstructionValue),
			Current: make(map[string]InstructionValue),
		}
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
	id             int64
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
	unpriced       bool
	compactionID   string
}

// loadSessionItems loads all items for a session from session_items.
// Used both as the public read path and recursively from loadSession when
// resolving sub-sessions (q is s.db in both cases today).
func (s *SQLiteSessionStore) loadSessionItems(ctx context.Context, q querier, sessionID string) ([]Item, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, position, item_type, agent_name, message_json, implicit, subsession_id, summary_text, COALESCE(first_kept_entry, 0), cost, COALESCE(model, ''), COALESCE(usage_json, ''), unpriced, COALESCE(compaction_id, '')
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
		if err := rows.Scan(&row.id, &row.position, &row.itemType, &row.agentName, &row.messageJSON, &row.implicit, &row.subsessionID, &row.summaryText, &row.firstKeptEntry, &row.cost, &row.model, &row.usageJSON, &row.unpriced, &row.compactionID); err != nil {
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
			msg := &Message{AgentName: row.agentName.String, Message: chatMsg, Implicit: row.implicit}
			if !row.implicit && chatMsg.Role == chat.MessageRoleUser && chatMsg.MessageID == "" {
				msg.ID = row.id
			}
			items = append(items, NewMessageItem(msg))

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
			item := Item{CompactionID: row.compactionID, Summary: row.summaryText.String, FirstKeptEntry: row.firstKeptEntry, Cost: row.cost, Model: row.model, Unpriced: row.unpriced}
			if row.compactionID == "" {
				item.RowID = row.id
			}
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
	if _, err := tx.ExecContext(ctx, subtree+"DELETE FROM todo_lists WHERE session_id IN (SELECT id FROM subtree) OR root_id IN (SELECT id FROM subtree)", id); err != nil {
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

	if err := s.updateSessionTx(ctx, tx, session); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteSessionStore) updateSessionTx(ctx context.Context, tx *sql.Tx, session *Session) error {
	session.mu.RLock()
	snapshot := session.storeSnapshotLocked(session.persistenceCostLocked())
	session.mu.RUnlock()

	fields, err := sessionPersistedFieldsOf(snapshot)
	if err != nil {
		return err
	}

	result, err := tx.ExecContext(ctx,
		`INSERT INTO sessions (
			id, origin, tools_approved, safety_policy, input_tokens, output_tokens,
			title, title_source, title_version, title_auto_attempts, title_refined,
			cost, send_user_message, max_iterations, working_dir, created_at, starred, permissions,
			agent_model_overrides, custom_models_used, thinking, parent_id, instruction_context, attributes
		)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   title = CASE
		     WHEN sessions.title_source = 'manual' AND excluded.title_source != 'manual' THEN sessions.title
		     WHEN excluded.title_source = 'manual' AND sessions.title_source != 'manual' THEN excluded.title
		     WHEN sessions.title_version > excluded.title_version THEN sessions.title
		     WHEN sessions.title_version = excluded.title_version AND sessions.title_source = 'manual' AND TRIM(sessions.title) != '' AND TRIM(excluded.title) = '' THEN sessions.title
		     ELSE excluded.title
		   END,
		   title_source = CASE
		     WHEN sessions.title_source = 'manual' OR excluded.title_source = 'manual' THEN 'manual'
		     WHEN sessions.title_version > excluded.title_version THEN sessions.title_source
		     ELSE excluded.title_source
		   END,
		   title_version = MAX(sessions.title_version, excluded.title_version),
		   title_auto_attempts = MAX(sessions.title_auto_attempts, excluded.title_auto_attempts),
		   title_refined = MAX(sessions.title_refined, excluded.title_refined),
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
		snapshot.Title, string(snapshot.titleMeta.source), snapshot.titleMeta.version, snapshot.titleMeta.autoAttempts, snapshot.titleMeta.refined,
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
		return fmt.Errorf("update session %q: %w", session.ID, ErrOriginMismatch)
	}

	// Note: Messages are NOT persisted here. They are persisted via events
	// (UserMessageEvent, MessageAddedEvent, etc.) to avoid duplication.

	return nil
}

// UpdateTurnSession merges turn-changed metadata and attributes of session onto
// an existing SQLite row inside a single write transaction without overwriting
// independent columns such as starred or non-dirty host attributes.
func (s *SQLiteSessionStore) UpdateTurnSession(ctx context.Context, session *Session, saveToolset bool) error {
	_, _, err := s.updateTurnSession(ctx, session, saveToolset, false)
	return err
}

func (s *SQLiteSessionStore) updateTurnSession(ctx context.Context, session *Session, saveToolset, rollback bool) (uint64, bool, error) {
	if session.ID == "" {
		return 0, false, ErrEmptyID
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()

	snapGen, didSaveToolset, err := s.updateTurnSessionTx(ctx, tx, session, saveToolset, false, rollback)
	if err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return snapGen, didSaveToolset, nil
}

func (s *SQLiteSessionStore) updateTurnSessionTx(ctx context.Context, tx *sql.Tx, session *Session, saveToolset, autoToolset, rollback bool) (uint64, bool, error) {
	session.mu.RLock()
	snapshot := session.storeSnapshotLocked(session.persistenceCostLocked())
	dirty := session.dirtySnapshotLocked()
	session.mu.RUnlock()
	if autoToolset && dirty.fields&dirtyToolset != 0 {
		saveToolset = true
	}

	fields, err := sessionPersistedFieldsOf(snapshot)
	if err != nil {
		return 0, false, err
	}

	// Acquire the write lock first via ON CONFLICT DO NOTHING so concurrent
	// writes (SetSessionStarred, UpdateToolsetAttributes) cannot commit
	// between reading attributes and writing the merged row.
	insertRes, err := tx.ExecContext(ctx,
		`INSERT INTO sessions (
			id, origin, tools_approved, safety_policy, input_tokens, output_tokens,
			title, title_source, title_version, title_auto_attempts, title_refined,
			cost, send_user_message, max_iterations, working_dir, created_at, starred, permissions,
			agent_model_overrides, custom_models_used, thinking, parent_id, instruction_context, attributes
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO NOTHING`,
		snapshot.ID, snapshot.Origin, snapshot.ToolsApproved, string(snapshot.SafetyPolicy), snapshot.InputTokens, snapshot.OutputTokens,
		snapshot.Title, string(snapshot.titleMeta.source), snapshot.titleMeta.version, snapshot.titleMeta.autoAttempts, snapshot.titleMeta.refined,
		snapshot.Cost, snapshot.SendUserMessage, snapshot.MaxIterations, snapshot.WorkingDir,
		snapshot.CreatedAt.Format(time.RFC3339), snapshot.Starred, fields.PermissionsJSON, fields.AgentModelOverridesJSON,
		fields.CustomModelsUsedJSON, false, fields.ParentID, fields.InstructionContextJSON, fields.AttributesJSON)
	if err != nil {
		return 0, false, err
	}
	inserted, err := insertRes.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	if inserted > 0 {
		return dirty.gen, true, nil
	}

	var storedOrigin string
	var rawAttrs sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT origin, attributes FROM sessions WHERE id = ?", snapshot.ID).Scan(&storedOrigin, &rawAttrs); err != nil {
		return 0, false, err
	}
	if storedOrigin != snapshot.Origin {
		return 0, false, fmt.Errorf("update session %q: %w", session.ID, ErrOriginMismatch)
	}

	existingAttrs := make(map[string]string)
	if rawAttrs.Valid && rawAttrs.String != "" && rawAttrs.String != "{}" {
		if err := json.Unmarshal([]byte(rawAttrs.String), &existingAttrs); err != nil {
			return 0, false, fmt.Errorf("decoding session %q attributes: %w", session.ID, err)
		}
		if existingAttrs == nil {
			existingAttrs = make(map[string]string)
		}
	}
	mergedAttrs := mergeTurnAttributes(existingAttrs, snapshot.Attributes, dirty.attrs, saveToolset)
	encodedAttrs := "{}"
	if len(mergedAttrs) > 0 {
		bytes, err := json.Marshal(mergedAttrs)
		if err != nil {
			return 0, false, fmt.Errorf("encoding session %q attributes: %w", session.ID, err)
		}
		encodedAttrs = string(bytes)
	}

	updateSafety := dirty.fields&dirtySafety != 0
	updateToolsApproved := dirty.fields&(dirtyToolsApproved|dirtySafety) != 0
	updatePermissions := dirty.fields&dirtyPermissions != 0
	updateModels := dirty.fields&dirtyModels != 0
	updateMaxIterations := dirty.fields&dirtyMaxIterations != 0
	updateWorkingDir := dirty.fields&dirtyWorkingDir != 0
	updateSendUserMessage := dirty.fields&dirtySendUserMessage != 0

	res, err := tx.ExecContext(ctx,
		`UPDATE sessions SET
		   title = CASE
		     WHEN title_source = 'manual' AND ? != 'manual' THEN title
		     WHEN ? = 'manual' AND title_source != 'manual' THEN ?
		     WHEN title_version > ? THEN title
		     WHEN title_version = ? AND title_source = 'manual' AND TRIM(title) != '' AND TRIM(?) = '' THEN title
		     ELSE ?
		   END,
		   title_source = CASE
		     WHEN title_source = 'manual' OR ? = 'manual' THEN 'manual'
		     WHEN title_version > ? THEN title_source
		     ELSE ?
		   END,
		   title_version = MAX(title_version, ?),
		   title_auto_attempts = MAX(title_auto_attempts, ?),
		   title_refined = MAX(title_refined, ?),
		   tools_approved = CASE WHEN ? THEN ? ELSE tools_approved END,
		   safety_policy = CASE WHEN ? THEN ? WHEN ? AND ? AND safety_policy = '' THEN 'autonomous' ELSE safety_policy END,
		   input_tokens = CASE WHEN ? THEN ? ELSE MAX(input_tokens, ?) END,
		   output_tokens = CASE WHEN ? THEN ? ELSE MAX(output_tokens, ?) END,
		   cost = CASE WHEN ? THEN ? ELSE MAX(cost, ?) END,
		   send_user_message = CASE WHEN ? THEN ? ELSE send_user_message END,
		   max_iterations = CASE WHEN ? THEN ? ELSE max_iterations END,
		   working_dir = CASE WHEN ? THEN ? ELSE working_dir END,
		   permissions = CASE WHEN ? THEN ? ELSE permissions END,
		   agent_model_overrides = CASE WHEN ? THEN ? ELSE agent_model_overrides END,
		   custom_models_used = CASE WHEN ? THEN ? ELSE custom_models_used END,
		   instruction_context = CASE WHEN ? OR COALESCE(instruction_context, '') = '' THEN ? ELSE instruction_context END,
		   attributes = ?
		 WHERE id = ? AND origin = ?`,
		string(snapshot.titleMeta.source), string(snapshot.titleMeta.source), snapshot.Title, snapshot.titleMeta.version, snapshot.titleMeta.version, snapshot.Title, snapshot.Title,
		string(snapshot.titleMeta.source), snapshot.titleMeta.version, string(snapshot.titleMeta.source),
		snapshot.titleMeta.version, snapshot.titleMeta.autoAttempts, snapshot.titleMeta.refined,
		updateToolsApproved, snapshot.ToolsApproved,
		updateSafety, string(snapshot.SafetyPolicy),
		!updateSafety && updateToolsApproved, snapshot.ToolsApproved,
		rollback, snapshot.InputTokens, snapshot.InputTokens,
		rollback, snapshot.OutputTokens, snapshot.OutputTokens,
		rollback, snapshot.Cost, snapshot.Cost,
		updateSendUserMessage, snapshot.SendUserMessage,
		updateMaxIterations, snapshot.MaxIterations,
		updateWorkingDir, snapshot.WorkingDir,
		updatePermissions, fields.PermissionsJSON,
		updateModels, fields.AgentModelOverridesJSON,
		updateModels, fields.CustomModelsUsedJSON,
		rollback, fields.InstructionContextJSON,
		encodedAttrs,
		snapshot.ID, snapshot.Origin,
	)
	if err != nil {
		return 0, false, err
	}
	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	if rowsAffected == 0 {
		return 0, false, fmt.Errorf("update session %q: %w", session.ID, ErrOriginMismatch)
	}
	return dirty.gen, saveToolset, nil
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

// UpdateToolsetAttributes persists only runtime-managed toolset attributes in
// SQLite without overwriting unrelated columns such as starred, title, or host
// attributes.
func (s *SQLiteSessionStore) UpdateToolsetAttributes(ctx context.Context, sessionID, origin string, attrs map[string]string) error {
	return s.UpdateAgentToolsetAttributes(ctx, sessionID, origin, "", attrs)
}

// UpdateAgentToolsetAttributes persists runtime-managed toolset attributes for
// agentName (or all agents when agentName is empty) inside a transaction so other
// agents' attributes are never removed.
func (s *SQLiteSessionStore) UpdateAgentToolsetAttributes(ctx context.Context, sessionID, origin, agentName string, attrs map[string]string) error {
	if sessionID == "" {
		return ErrEmptyID
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Acquire the write lock first so concurrent writers cannot race between
	// reading origin/attributes and upgrading to a SQLite RESERVED lock.
	lockRes, err := tx.ExecContext(ctx, "UPDATE sessions SET origin = origin WHERE id = ?", sessionID)
	if err != nil {
		return err
	}
	rowsAffected, err := lockRes.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return ErrNotFound
	}

	var storedOrigin string
	var rawAttrs sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT origin, attributes FROM sessions WHERE id = ?", sessionID).Scan(&storedOrigin, &rawAttrs); err != nil {
		return err
	}
	if storedOrigin != origin {
		return fmt.Errorf("update session %q: %w", sessionID, ErrOriginMismatch)
	}

	merged := make(map[string]string)
	if rawAttrs.Valid && rawAttrs.String != "" && rawAttrs.String != "{}" {
		if err := json.Unmarshal([]byte(rawAttrs.String), &merged); err != nil {
			return fmt.Errorf("decoding session %q attributes: %w", sessionID, err)
		}
		if merged == nil {
			merged = make(map[string]string)
		}
	}
	for k := range merged {
		if IsAgentToolsetAttributeKey(k, agentName) {
			delete(merged, k)
		}
	}
	for k, v := range attrs {
		if IsAgentToolsetAttributeKey(k, agentName) {
			merged[k] = v
		}
	}

	encoded := "{}"
	if len(merged) > 0 {
		bytes, err := json.Marshal(merged)
		if err != nil {
			return err
		}
		encoded = string(bytes)
	}

	if _, err := tx.ExecContext(ctx, "UPDATE sessions SET attributes = ? WHERE id = ? AND origin = ?", encoded, sessionID, origin); err != nil {
		return err
	}
	return tx.Commit()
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

const storedUserMessage = `SELECT id FROM session_items
	WHERE session_id = ? AND item_type = 'message' AND NOT COALESCE(implicit, 0)
	AND json_extract(message_json, '$.role') = 'user'
	AND (id = ? OR NULLIF(json_extract(message_json, '$.message_id'), '') = ?)
	ORDER BY position DESC LIMIT 1`

// AddMessage adds a message to a session at the next position and returns its item ID.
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

// AddRunPrompt records the initial prompt only once across repeated runs.
func (s *SQLiteSessionStore) AddRunPrompt(ctx context.Context, sessionID string, msg *Message) (int64, error) {
	if sessionID == "" {
		return 0, ErrEmptyID
	}
	promptID, rowID := msg.userMessageKey()
	if promptID == "" && rowID == 0 {
		return s.AddMessage(ctx, sessionID, msg)
	}
	data, err := json.Marshal(msg.Message)
	if err != nil {
		return 0, fmt.Errorf("marshaling prompt: %w", err)
	}
	return s.addUserMessage(ctx, sessionID, promptID, rowID, string(data), msg.AgentName)
}

// Check and insert in one statement so writers cannot append the same prompt twice.
func (s *SQLiteSessionStore) addUserMessage(ctx context.Context, sessionID, promptID string, rowID int64, messageJSON, agentName string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO session_items (session_id, position, item_type, agent_name, message_json, implicit)
		 SELECT ?, (SELECT COALESCE(MAX(position), -1) + 1 FROM session_items WHERE session_id = ?), 'message', ?, ?, 0
		 WHERE NOT EXISTS (`+storedUserMessage+`) RETURNING id`,
		sessionID, sessionID, agentName, messageJSON, sessionID, rowID, promptID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.db.QueryRowContext(ctx, storedUserMessage, sessionID, rowID, promptID).Scan(&id)
	}
	if err != nil {
		return 0, fmt.Errorf("storing user message: %w", err)
	}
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
		if err := s.updateSessionTx(ctx, tx, subSession); err != nil {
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
			title, title_source, title_version, title_auto_attempts, title_refined,
			cost, send_user_message, max_iterations, working_dir, created_at, starred, permissions,
			agent_model_overrides, custom_models_used, thinking, parent_id, instruction_context, attributes
		)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		session.ID, session.Origin, session.ToolsApproved, string(session.SafetyPolicy), session.InputTokens, session.OutputTokens,
		titleState.Title, string(titleState.Source), titleState.Version, titleState.AutoAttempts, titleState.Refined,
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
			`INSERT INTO session_items (session_id, position, item_type, summary_text, first_kept_entry, cost, model, usage_json, message_json, unpriced, compaction_id)
			 VALUES (?, ?, 'summary', ?, ?, ?, ?, ?, ?, ?, ?)`,
			sessionID, position, item.Summary, item.FirstKeptEntry, item.Cost, item.Model, usageJSON, compactionJSON, item.Unpriced, item.CompactionID)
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
			title, title_source, title_version, title_auto_attempts, title_refined,
			cost, send_user_message, max_iterations, working_dir, created_at, starred, permissions,
			agent_model_overrides, custom_models_used, thinking, parent_id, instruction_context, attributes
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			input_tokens = excluded.input_tokens,
			output_tokens = excluded.output_tokens,
			cost = excluded.cost
		WHERE sessions.origin = excluded.origin`,
		snapshot.ID, snapshot.Origin, snapshot.ToolsApproved, string(snapshot.SafetyPolicy), snapshot.InputTokens, snapshot.OutputTokens,
		snapshot.Title, string(snapshot.titleMeta.source), snapshot.titleMeta.version, snapshot.titleMeta.autoAttempts, snapshot.titleMeta.refined,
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
		`INSERT INTO session_items (session_id, position, item_type, summary_text, first_kept_entry, cost, model, usage_json, message_json, unpriced, compaction_id)
		 VALUES (?, (SELECT COALESCE(MAX(position), -1) + 1 FROM session_items WHERE session_id = ?), 'summary', ?, ?, ?, ?, ?, ?, ?, ?)`,
		snapshot.ID, snapshot.ID, item.Summary, item.FirstKeptEntry, item.Cost, item.Model, usageJSON, compactionJSON, item.Unpriced, item.CompactionID)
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
		`INSERT INTO session_items (session_id, position, item_type, summary_text, first_kept_entry, cost, model, usage_json, message_json, unpriced, compaction_id)
		 VALUES (?, (SELECT COALESCE(MAX(position), -1) + 1 FROM session_items WHERE session_id = ?), 'summary', ?, ?, ?, ?, ?, ?, ?, ?)`,
		sessionID, sessionID, item.Summary, item.FirstKeptEntry, item.Cost, item.Model, usageJSON, compactionJSON, item.Unpriced, item.CompactionID)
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

// UpdateSessionTitle updates only the title, marking it as manual and bumping version.
func (s *SQLiteSessionStore) UpdateSessionTitle(ctx context.Context, sessionID, title string) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	_, err := s.db.ExecContext(ctx,
		"UPDATE sessions SET title = ?, title_source = ?, title_version = title_version + 1 WHERE id = ?",
		title, string(TitleSourceManual), sessionID)
	return err
}

func (s *SQLiteSessionStore) UpdateTitleState(ctx context.Context, id, origin string, change TitleChange) (TitleState, bool, error) {
	if id == "" {
		return TitleState{}, false, ErrEmptyID
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TitleState{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var storedOrigin string
	var state TitleState
	err = tx.QueryRowContext(ctx,
		`SELECT origin, title, title_source, title_version, title_auto_attempts, title_refined
         FROM sessions WHERE id = ?`, id,
	).Scan(&storedOrigin, &state.Title, &state.Source, &state.Version, &state.AutoAttempts, &state.Refined)
	if errors.Is(err, sql.ErrNoRows) {
		return TitleState{}, false, ErrNotFound
	}
	if err != nil {
		return TitleState{}, false, err
	}
	if storedOrigin != origin {
		return TitleState{}, false, ErrOriginMismatch
	}
	state.Source = normalizeTitleSource(state.Title, state.Source)
	next := state
	if !change(&next) {
		return state, false, nil
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE sessions SET title = ?, title_source = ?, title_version = ?, title_auto_attempts = ?, title_refined = ? WHERE id = ?`,
		next.Title, next.Source, next.Version, next.AutoAttempts, next.Refined, id)
	if err != nil {
		return TitleState{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return TitleState{}, false, err
	}
	return next, true, nil
}
