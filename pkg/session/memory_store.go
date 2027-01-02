package session

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/internal/sessioncleanup"
	todo "github.com/docker/docker-agent/pkg/tools/builtin/todo/types"
)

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
	session.Starred = starred
	s.sessions.Store(id, session)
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
