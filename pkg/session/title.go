package session

import (
	"context"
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

// TitleAttemptKind distinguishes initial auto-title generation from refinement.
type TitleAttemptKind int

const (
	TitleAttemptNone TitleAttemptKind = iota
	TitleAttemptInitial
	TitleAttemptRefinement
)

// TitleState is a lock-safe snapshot of a session's title and provenance.
type TitleState struct {
	Title        string
	Source       TitleSource
	Version      int64
	AutoAttempts int
	Refined      bool
}

// NextAutoAttemptKind checks turn-independent eligibility before inspecting
// conversation history. Returns TitleAttemptNone when manual, exhausted, or
// already refined.
func (s TitleState) NextAutoAttemptKind(supportsRefinement bool) TitleAttemptKind {
	if s.Source == TitleSourceManual || s.AutoAttempts >= MaxAutoTitleAttempts {
		return TitleAttemptNone
	}
	switch s.Source {
	case TitleSourceUnset:
		if strings.TrimSpace(s.Title) != "" {
			return TitleAttemptNone
		}
		return TitleAttemptInitial
	case TitleSourceAuto:
		if supportsRefinement && !s.Refined {
			return TitleAttemptRefinement
		}
		return TitleAttemptNone
	default:
		return TitleAttemptNone
	}
}

// NeedsAutoTitle reports which automatic title operation should run given the
// current user turn count.
func (s TitleState) NeedsAutoTitle(userTurns int, supportsRefinement bool) TitleAttemptKind {
	switch s.NextAutoAttemptKind(supportsRefinement) {
	case TitleAttemptInitial:
		if userTurns >= 1 {
			return TitleAttemptInitial
		}
	case TitleAttemptRefinement:
		if userTurns >= AutoTitleRefinementTurn {
			return TitleAttemptRefinement
		}
	}
	return TitleAttemptNone
}

// TitleStore provides atomic persistence for manual and automatic title updates.
type TitleStore interface {
	// SaveManualTitle persists an explicit manual title. When expectedVersion < 0,
	// it unconditionally sets the manual title and bumps version. When
	// expectedVersion >= 0 (manual /title regeneration), it commits only if the
	// stored version still matches expectedVersion.
	SaveManualTitle(ctx context.Context, sess *Session, title string, expectedVersion int64) (TitleState, bool, error)

	// SaveAutoTitle atomically records attempts and conditionally commits an
	// automatic title or refinement unless the session is already manual.
	SaveAutoTitle(ctx context.Context, sess *Session, title string, refined bool, attempts int) (TitleState, bool, error)
}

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
	merged.AutoAttempts = max(stored.AutoAttempts, incoming.AutoAttempts)
	merged.Refined = stored.Refined || incoming.Refined

	switch {
	case stored.Source == TitleSourceManual && incoming.Source != TitleSourceManual:
		merged.Title = stored.Title
		merged.Source = TitleSourceManual
		merged.Version = max(stored.Version, incoming.Version)
	case incoming.Source == TitleSourceManual && stored.Source != TitleSourceManual:
		merged.Version = max(stored.Version, incoming.Version)
	case stored.Version > incoming.Version:
		merged.Title = stored.Title
		merged.Source = stored.Source
		merged.Version = stored.Version
	case stored.Version == incoming.Version && stored.Source == TitleSourceManual && strings.TrimSpace(stored.Title) != "" && strings.TrimSpace(incoming.Title) == "":
		merged.Title = stored.Title
		merged.Source = stored.Source
	}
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

func (s *Session) titleStateLocked() TitleState {
	return TitleState{
		Title:        s.Title,
		Source:       normalizeTitleSource(s.Title, s.titleSource),
		Version:      s.titleVersion,
		AutoAttempts: s.titleAutoAttempts,
		Refined:      s.titleRefined,
	}
}

func (s *Session) setTitleStateLocked(st TitleState) {
	s.Title = st.Title
	s.titleSource = normalizeTitleSource(st.Title, st.Source)
	s.titleVersion = st.Version
	s.titleAutoAttempts = st.AutoAttempts
	s.titleRefined = st.Refined
}

func (s *Session) syncTitleState(st TitleState) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setTitleStateLocked(st)
}

// RestoreTitleState restores a previously snapshotted TitleState on rollback.
func (s *Session) RestoreTitleState(st TitleState) {
	s.syncTitleState(st)
}

// SetDerivedTitle sets the initial title of a cloned, branched, or forked
// session while preserving ownership semantics from the parent state.
func (s *Session) SetDerivedTitle(title string, parent TitleState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(title) == "" {
		s.Title = ""
		s.titleSource = TitleSourceUnset
		s.titleVersion = 0
		s.titleAutoAttempts = 0
		s.titleRefined = false
		return
	}
	s.Title = title
	s.titleVersion = 1
	s.titleAutoAttempts = 0
	if parent.Source == TitleSourceAuto {
		s.titleSource = TitleSourceAuto
		s.titleRefined = parent.Refined
	} else {
		s.titleSource = TitleSourceManual
		s.titleRefined = false
	}
}

// ApplyAutoTitle applies an automatic title or refinement in memory (used when
// no TitleStore is attached).
func (s *Session) ApplyAutoTitle(title string, refined bool, attempts int) (TitleState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cur := s.titleStateLocked()
	next := applyAutoTitleTransition(cur, title, refined, attempts)
	s.setTitleStateLocked(next)
	return next, cur.Source != TitleSourceManual
}

func applyAutoTitleTransition(cur TitleState, title string, refined bool, attempts int) TitleState {
	cur.AutoAttempts = max(cur.AutoAttempts, attempts)
	if cur.Source == TitleSourceManual {
		return cur
	}
	cur.Refined = cur.Refined || refined
	trimmed := strings.TrimSpace(title)
	if trimmed != "" && trimmed != cur.Title {
		cur.Title = trimmed
		cur.Source = TitleSourceAuto
		cur.Version++
	}
	return cur
}

// ApplyRemoteManualTitle updates s after a manual PATCH succeeds on a remote
// server, adopting serverVersion (> 0) or bumping locally for older servers.
func (s *Session) ApplyRemoteManualTitle(title string, serverVersion int64) TitleState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if serverVersion > 0 {
		if serverVersion < s.titleVersion || (serverVersion == s.titleVersion && s.titleSource == TitleSourceManual) {
			return s.titleStateLocked()
		}
		s.Title = title
		s.titleSource = TitleSourceManual
		s.titleVersion = serverVersion
		return s.titleStateLocked()
	}
	s.Title = title
	s.titleSource = TitleSourceManual
	s.titleVersion++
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
// reasoning, and binary parts), plus the count of non-empty user turns.
func (s *Session) TitleConversationMessages() (messages []chat.Message, userTurns int) {
	own := s.OwnMessages()
	messages = make([]chat.Message, 0, len(own))
	for i := range own {
		if own[i].Implicit {
			continue
		}
		role := own[i].Message.Role
		if role != chat.MessageRoleUser && role != chat.MessageRoleAssistant {
			continue
		}
		text := visibleMessageText(&own[i].Message)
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

func visibleMessageText(msg *chat.Message) string {
	if msg == nil {
		return ""
	}
	if text := strings.TrimSpace(msg.Content); text != "" {
		return text
	}
	if len(msg.MultiContent) == 0 {
		return ""
	}
	var parts []string
	for _, part := range msg.MultiContent {
		if part.Type != chat.MessagePartTypeText {
			continue
		}
		if text := strings.TrimSpace(part.Text); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}
