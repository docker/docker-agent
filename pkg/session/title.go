package session

import (
	"context"
	"errors"
	"strings"

	"github.com/docker/docker-agent/pkg/chat"
)

// TitleSource identifies how a session's current title was established.
type TitleSource string

const (
	TitleSourceUnset  TitleSource = ""
	TitleSourceAuto   TitleSource = "auto"
	TitleSourceManual TitleSource = "manual"
)

const (
	// MaxAutoTitleAttempts bounds total automatic title generation and
	// refinement attempts (including failures) over a session's lifetime.
	MaxAutoTitleAttempts = 3

	// AutoTitleRefinementTurn is the user-turn count at which an
	// automatically generated title is refined once.
	AutoTitleRefinementTurn = 3
)

// TitleState is a lock-safe snapshot of a session's title and provenance.
type TitleState struct {
	Title        string
	Source       TitleSource
	Version      int64
	AutoAttempts int
	Refined      bool
}

// AutoTitleTurn returns the first eligible user turn, or zero to skip history collection.
func (s TitleState) AutoTitleTurn(supportsRefinement bool) int {
	if s.Refined || s.AutoAttempts >= MaxAutoTitleAttempts {
		return 0
	}
	if s.Source == TitleSourceUnset && strings.TrimSpace(s.Title) == "" {
		return 1
	}
	if s.Source == TitleSourceAuto && supportsRefinement {
		return AutoTitleRefinementTurn
	}
	return 0
}

// TitleChange runs under the store's write lock. Returning false skips the write.
type TitleChange func(*TitleState) bool

func normalizeTitleSource(title string, source TitleSource) TitleSource {
	switch source {
	case TitleSourceAuto, TitleSourceManual:
		return source
	default:
		if strings.TrimSpace(title) != "" {
			return TitleSourceManual
		}
		return TitleSourceUnset
	}
}

func mergeTitleState(stored, incoming TitleState) TitleState {
	merged := incoming
	// Manual ownership takes precedence even for legacy, unversioned titles.
	switch {
	case stored.Source != incoming.Source && (stored.Source == TitleSourceManual || incoming.Source == TitleSourceManual):
		if stored.Source == TitleSourceManual {
			merged = stored
		}
	case stored.Version > incoming.Version:
		merged = stored
	case stored.Version == incoming.Version && stored.Source == TitleSourceManual && strings.TrimSpace(incoming.Title) == "":
		merged = stored
	}
	merged.Version = max(stored.Version, incoming.Version)
	merged.AutoAttempts = max(stored.AutoAttempts, incoming.AutoAttempts)
	merged.Refined = stored.Refined || incoming.Refined
	return merged
}

// TitleState returns a lock-safe snapshot of the session's title state.
func (s *Session) TitleState() TitleState {
	if s == nil {
		return TitleState{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.titleStateLocked()
}

// MergeTitleState merges st into the session's title state under s.mu,
// preserving manual ownership, higher versions, attempt counts, and refinement.
func (s *Session) MergeTitleState(st TitleState) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setTitleStateLocked(mergeTitleState(s.titleStateLocked(), st))
}

func (s *Session) titleStateLocked() TitleState {
	return TitleState{
		Title:        s.Title,
		Source:       normalizeTitleSource(s.Title, s.titleMeta.source),
		Version:      s.titleMeta.version,
		AutoAttempts: s.titleMeta.autoAttempts,
		Refined:      s.titleMeta.refined,
	}
}

func (s *Session) setTitleStateLocked(st TitleState) {
	s.Title = st.Title
	s.titleMeta.source = normalizeTitleSource(st.Title, st.Source)
	s.titleMeta.version = st.Version
	s.titleMeta.autoAttempts = st.AutoAttempts
	s.titleMeta.refined = st.Refined
}

func (s *Session) updateTitle(ctx context.Context, store Store, change TitleChange) (TitleState, bool, error) {
	if store == nil {
		return s.changeTitle(change)
	}
	state, applied, err := store.UpdateTitleState(ctx, s.ID, s.Origin, change)
	if err != nil {
		return TitleState{}, false, err
	}
	// A newer commit may already have reached this handle.
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setTitleStateLocked(mergeTitleState(s.titleStateLocked(), state))
	return state, applied, nil
}

func (s *Session) changeTitle(change TitleChange) (TitleState, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.titleStateLocked()
	if !change(&state) {
		return s.titleStateLocked(), false, nil
	}
	s.setTitleStateLocked(state)
	return state, true, nil
}

// SaveManualTitle checks the starting version for regeneration. Explicit edits use -1.
func (s *Session) SaveManualTitle(ctx context.Context, store Store, title string, expectedVersion int64) (TitleState, bool, error) {
	return s.updateTitle(ctx, store, func(st *TitleState) bool {
		if expectedVersion >= 0 && st.Version != expectedVersion {
			return false
		}
		st.Title = title
		st.Source = TitleSourceManual
		st.Version++
		return true
	})
}

// RenameTitle persists an explicit manual title. A session without messages
// can be named before its first turn creates the stored row.
func (s *Session) RenameTitle(ctx context.Context, store Store, title string) (TitleState, error) {
	state, _, err := s.SaveManualTitle(ctx, store, title, -1)
	if !errors.Is(err, ErrNotFound) || s.OwnMessageCount() != 0 {
		return state, err
	}
	initial := s.Clone()
	initial.SetTitle(title)
	if err := store.AddSession(ctx, initial); err != nil {
		return TitleState{}, err
	}
	s.SetTitle(title)
	return s.TitleState(), nil
}

// ClaimAutoTitle spends one attempt before calling the provider, including failures.
func (s *Session) ClaimAutoTitle(ctx context.Context, store Store, start TitleState) (TitleState, bool, error) {
	return s.updateTitle(ctx, store, func(st *TitleState) bool {
		if *st != start || st.AutoTitleTurn(true) == 0 {
			return false
		}
		st.AutoAttempts++
		return true
	})
}

// SaveAutoTitle accepts only the latest claim. KEEP completes refinement without renaming.
func (s *Session) SaveAutoTitle(ctx context.Context, store Store, claim TitleState, title string) (TitleState, bool, error) {
	title = strings.TrimSpace(title)
	return s.updateTitle(ctx, store, func(st *TitleState) bool {
		if *st != claim || st.Refined || st.Source == TitleSourceManual || st.AutoAttempts == 0 {
			return false
		}
		st.Refined = st.Source == TitleSourceAuto
		if title != "" && title != st.Title {
			st.Title = title
			st.Source = TitleSourceAuto
			st.Version++
		}
		return true
	})
}

// SetDerivedTitle sets the initial title of a cloned, branched, or forked
// session while preserving ownership semantics from the parent state.
func (s *Session) SetDerivedTitle(title string, parent TitleState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var state TitleState
	if strings.TrimSpace(title) != "" {
		state = TitleState{Title: title, Source: TitleSourceManual, Version: 1}
		if parent.Source == TitleSourceAuto {
			state.Source = TitleSourceAuto
			state.Refined = parent.Refined
		}
	}
	s.setTitleStateLocked(state)
}

// ApplyRemoteManualTitle updates s after a manual PATCH succeeds on a remote
// server, adopting serverVersion (> 0) or bumping locally for older servers.
func (s *Session) ApplyRemoteManualTitle(title string, serverVersion int64) TitleState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if serverVersion > 0 {
		if serverVersion < s.titleMeta.version || (serverVersion == s.titleMeta.version && s.titleMeta.source == TitleSourceManual) {
			return s.titleStateLocked()
		}
		s.Title = title
		s.titleMeta.source = TitleSourceManual
		s.titleMeta.version = serverVersion
		return s.titleStateLocked()
	}
	s.Title = title
	s.titleMeta.source = TitleSourceManual
	s.titleMeta.version++
	return s.titleStateLocked()
}

// TitleOrder tracks monotonic title updates so delayed or lower-version auto
// updates cannot overwrite manual or newer titles.
type TitleOrder struct {
	Version int64
	Source  TitleSource
	Title   string
}

// Accept reports whether an incoming title update is accepted and advances o.
func (o *TitleOrder) Accept(title string, version int64, source TitleSource) bool {
	if strings.TrimSpace(title) == "" {
		return false
	}
	if o.Source == TitleSourceManual && source != TitleSourceManual {
		return false
	}
	if version > 0 {
		if version < o.Version {
			return false
		}
		if version == o.Version && o.Source == source && o.Title != "" && o.Title != title {
			return false
		}
		o.Version = version
		if source != TitleSourceUnset {
			o.Source = source
		}
		o.Title = title
		return true
	}
	if o.Version > 0 {
		return false
	}
	if source == TitleSourceManual && o.Source == TitleSourceManual && o.Title != "" && o.Title != title {
		return false
	}
	if source != TitleSourceUnset {
		o.Source = source
	}
	o.Title = title
	return true
}

// RecordManual records a confirmed or optimistic manual title edit.
func (o *TitleOrder) RecordManual(title string, version int64) {
	if version > 0 {
		if version < o.Version || (version == o.Version && o.Source == TitleSourceManual) {
			return
		}
		o.Version = version
	}
	o.Source = TitleSourceManual
	o.Title = title
}

// TitleConversationMessages returns non-implicit user and assistant messages
// stripped to plain visible text (excluding tool outputs, tool calls, schemas,
// reasoning, binary parts, and tool-produced recalls), plus the count of
// non-empty user turns.
func (s *Session) TitleConversationMessages() (messages []chat.Message, userTurns int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, item := range ConversationItems(s.Messages) {
		if !item.IsMessage() || item.Message.Implicit || item.Message.Message.Recall {
			continue
		}
		role := item.Message.Message.Role
		if role != chat.MessageRoleUser && role != chat.MessageRoleAssistant {
			continue
		}
		text := TitleMessageText(&item.Message.Message)
		if text == "" {
			continue
		}
		if role == chat.MessageRoleUser {
			userTurns++
		}
		messages = append(messages, chat.Message{
			Role:    role,
			Content: text,
		})
	}
	return messages, userTurns
}

// TitleMessageText extracts only visible text from a conversation message.
func TitleMessageText(msg *chat.Message) string {
	if msg == nil {
		return ""
	}
	text := strings.TrimSpace(msg.Content)
	if text == "" {
		var parts []string
		for _, part := range msg.MultiContent {
			if part.Type != chat.MessagePartTypeText {
				continue
			}
			if t := strings.TrimSpace(part.Text); t != "" {
				parts = append(parts, t)
			}
		}
		text = strings.Join(parts, "\n")
	}
	if msg.Role == chat.MessageRoleAssistant {
		text = strings.TrimSpace(chat.VisibleAssistantContent(text))
	}
	return text
}
