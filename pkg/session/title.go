package session

import (
	"context"
	"strings"

	"github.com/docker/docker-agent/pkg/chat"
)

// TitleSource identifies how the session's current title was established.
type TitleSource string

const (
	// TitleSourceUnset means no title has been set yet.
	TitleSourceUnset TitleSource = ""
	// TitleSourceAuto means the title was generated automatically and may be
	// refined once automatically until refined or attempts are exhausted.
	TitleSourceAuto TitleSource = "auto"
	// TitleSourceManual means the title was explicitly configured or set by the
	// user/caller (or inherited from a legacy nonempty title) and must never be
	// overwritten by automatic title generation or refinement.
	TitleSourceManual TitleSource = "manual"
)

const (
	// MaxAutoTitleAttempts bounds the total number of automatic title
	// generation and refinement attempts (including failures) over a session's
	// lifetime.
	MaxAutoTitleAttempts = 3

	// MaxAutoTitleModelCalls bounds the total number of actual provider or
	// completer calls (including fallbacks) made by automatic title generation
	// and refinement over a session's lifetime.
	MaxAutoTitleModelCalls = 6

	// AutoTitleRefinementTurn is the user-turn threshold at which an
	// automatically generated title becomes eligible for its single refinement.
	AutoTitleRefinementTurn = 3
)

// TitleAttemptKind distinguishes initial auto-title generation from refinement.
type TitleAttemptKind int

const (
	TitleAttemptNone TitleAttemptKind = iota
	TitleAttemptInitial
	TitleAttemptRefinement
)

// TitleState is a lock-safe snapshot of a session's title and provenance state.
type TitleState struct {
	Title          string
	Source         TitleSource
	Version        int64
	AutoAttempts   int
	AutoModelCalls int
	Refined        bool
}

// CanStartAutoAttempt reports whether this title state is eligible to start an
// automatic initial generation or refinement attempt.
func (s TitleState) CanStartAutoAttempt(userTurns int, supportsRefinement bool) bool {
	if s.Source == TitleSourceManual || s.AutoAttempts >= MaxAutoTitleAttempts || s.AutoModelCalls >= MaxAutoTitleModelCalls {
		return false
	}
	switch s.Source {
	case TitleSourceUnset:
		return userTurns >= 1
	case TitleSourceAuto:
		return supportsRefinement && !s.Refined && userTurns >= AutoTitleRefinementTurn
	default:
		return false
	}
}

// TitleAttemptClaim represents a reserved automatic title job bound to the
// session's title version and reserved model-call budget when the job started.
type TitleAttemptClaim struct {
	Kind            TitleAttemptKind
	ExpectedVersion int64
	AttemptNumber   int
	BaseModelCalls  int
	ReservedCalls   int
	MaxModelCalls   int
	CurrentTitle    string
	StoreClaimed    bool
}

func (c TitleAttemptClaim) canCommit(title string, changed bool) bool {
	switch c.Kind {
	case TitleAttemptInitial:
		return strings.TrimSpace(title) != ""
	case TitleAttemptRefinement:
		return !changed || strings.TrimSpace(title) != ""
	default:
		return false
	}
}

// TitleStateStore provides atomic storage operations for automatic and manual
// title state transitions. Implemented by SQLiteSessionStore and
// InMemorySessionStore.
type TitleStateStore interface {
	// ClaimAutoTitleAttempt atomically checks eligibility against persisted
	// state (inserting the session row with the durable reservation if it has
	// not been persisted yet), syncs newer persisted state onto sess,
	// increments title_auto_attempts, and reserves up to candidateCount
	// remaining calls from MaxAutoTitleModelCalls so concurrent or
	// independently loaded handles cannot overspend the session's automatic
	// title budget.
	ClaimAutoTitleAttempt(ctx context.Context, sess *Session, userTurns int, supportsRefinement bool, candidateCount int) (TitleAttemptClaim, bool, error)

	// SettleAutoTitleAttempt adjusts a previously claimed reservation to the
	// actual number of model/completer calls executed and syncs sess.
	SettleAutoTitleAttempt(ctx context.Context, sess *Session, claim TitleAttemptClaim, actualModelCalls int) error

	// CommitAutoTitle conditionally persists an automatic title result if and
	// only if the stored session is not manual and still matches
	// claim.ExpectedVersion, while settling the claim's reserved calls to
	// actualModelCalls in the same transaction. Returns the resulting state and
	// applied=true when committed, applied=false when rejected by a concurrent
	// manual edit or newer version, or ErrNotFound when the session has not
	// been persisted yet.
	CommitAutoTitle(ctx context.Context, sess *Session, claim TitleAttemptClaim, title string, changed bool, actualModelCalls int) (TitleState, bool, error)

	// SaveManualTitle persists an explicit manual title edit, inserting the
	// session if needed and bumping title_version strictly above any stored
	// version so user edits always win over background or external writes.
	SaveManualTitle(ctx context.Context, sess *Session, title string) error

	// CommitManualRegeneratedTitle conditionally persists a manually requested
	// regeneration as manual if and only if the stored session still matches
	// expectedVersion. Returns (TitleState{}, false, ErrNotFound) when the
	// session has not been persisted yet.
	CommitManualRegeneratedTitle(ctx context.Context, sess *Session, expectedVersion int64, title string) (TitleState, bool, error)
}

// normalizeTitleSource resolves persisted or zero-value provenance safely.
// Any nonempty legacy or unknown-provenance title is treated as manual/frozen
// rather than guessing whether it was automatic.
func normalizeTitleSource(title string, source TitleSource) TitleSource {
	switch source {
	case TitleSourceManual:
		return TitleSourceManual
	case TitleSourceAuto:
		if strings.TrimSpace(title) == "" {
			return TitleSourceUnset
		}
		return TitleSourceAuto
	default:
		if strings.TrimSpace(title) != "" {
			return TitleSourceManual
		}
		return TitleSourceUnset
	}
}

// mergeTitleState resolves an existing stored title state against an incoming
// full-session snapshot. Manual titles can never be overwritten by non-manual
// snapshots, title_version never regresses, and title_auto_attempts never
// decreases.
func mergeTitleState(stored, incoming TitleState) TitleState {
	stored.Source = normalizeTitleSource(stored.Title, stored.Source)
	incoming.Source = normalizeTitleSource(incoming.Title, incoming.Source)

	attempts := max(stored.AutoAttempts, incoming.AutoAttempts)
	// Preserve stored.AutoModelCalls on existing persisted rows so out-of-order
	// full-session snapshots never regress recorded calls or undo reservation
	// settlements managed by Claim/Settle/Commit.
	modelCalls := stored.AutoModelCalls

	var incomingWins bool
	switch {
	case stored.Source == TitleSourceManual && incoming.Source != TitleSourceManual:
		incomingWins = false
	case stored.Source == TitleSourceManual && incoming.Source == TitleSourceManual:
		incomingWins = incoming.Version > stored.Version
	case stored.Source != TitleSourceManual && incoming.Source == TitleSourceManual:
		incomingWins = true
	default:
		incomingWins = incoming.Version > stored.Version ||
			(incoming.Version == stored.Version && stored.Source == TitleSourceUnset && incoming.Source == TitleSourceAuto)
	}

	if !incomingWins {
		stored.AutoAttempts = attempts
		stored.AutoModelCalls = modelCalls
		return stored
	}

	version := incoming.Version
	if version <= stored.Version {
		version = stored.Version + 1
	}
	return TitleState{
		Title:          incoming.Title,
		Source:         incoming.Source,
		Version:        version,
		AutoAttempts:   attempts,
		AutoModelCalls: modelCalls,
		Refined:        incoming.Refined,
	}
}

// TitleState returns a lock-safe snapshot of the session's title and
// provenance state.
func (s *Session) TitleState() TitleState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.titleStateLocked()
}

func (s *Session) titleStateLocked() TitleState {
	return TitleState{
		Title:          s.Title,
		Source:         normalizeTitleSource(s.Title, s.titleSource),
		Version:        s.titleVersion,
		AutoAttempts:   s.titleAutoAttempts,
		AutoModelCalls: s.titleAutoModelCalls,
		Refined:        s.titleRefined,
	}
}

func (s *Session) setTitleStateLocked(state TitleState) {
	s.Title = state.Title
	s.titleSource = normalizeTitleSource(state.Title, state.Source)
	s.titleVersion = state.Version
	s.titleAutoAttempts = state.AutoAttempts
	s.titleAutoModelCalls = state.AutoModelCalls
	s.titleRefined = state.Refined
}

// reconcileCommittedTitle updates s's title, provenance, version, and refined
// state together whenever persisted is strictly newer than s's current version
// (or upgrades provenance to manual at the same version). Keeping title text
// and version coupled prevents metadata saves from advancing s.titleVersion
// without installing the winning title text.
func (s *Session) reconcileCommittedTitle(persisted TitleState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	persisted.Source = normalizeTitleSource(persisted.Title, persisted.Source)
	local := s.titleStateLocked()
	if persisted.Version > local.Version ||
		(persisted.Version == local.Version && persisted.Source == TitleSourceManual && local.Source != TitleSourceManual) {
		s.Title = persisted.Title
		s.titleSource = persisted.Source
		s.titleVersion = persisted.Version
		s.titleRefined = persisted.Refined
	}
}

// applyCommittedManualTitle installs a store-committed manual title onto s
// only if version is strictly newer than s's current title version, preventing
// concurrent manual edits completing out of order from reverting or promoting
// stale text.
func (s *Session) applyCommittedManualTitle(title string, version int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if version <= s.titleVersion {
		return
	}
	s.Title = title
	s.titleSource = TitleSourceManual
	s.titleVersion = version
}

func (s *Session) setAutoModelCalls(totalCalls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if totalCalls < 0 {
		totalCalls = 0
	}
	s.titleAutoModelCalls = totalCalls
}

// SetDerivedTitle sets a title derived from a parent session (for branch/fork),
// preserving manual ownership from manual or legacy nonempty parents and
// carrying auto-refinement state from automatic parents. An empty title leaves
// the derived session untitled so automatic generation can run.
func (s *Session) SetDerivedTitle(title string, parent TitleState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Title = title
	if strings.TrimSpace(title) == "" {
		s.titleSource = TitleSourceUnset
		s.titleAutoAttempts = 0
		s.titleAutoModelCalls = 0
		s.titleRefined = false
		return
	}
	switch normalizeTitleSource(parent.Title, parent.Source) {
	case TitleSourceAuto:
		s.titleSource = TitleSourceAuto
		s.titleAutoAttempts = parent.AutoAttempts
		s.titleAutoModelCalls = parent.AutoModelCalls
		s.titleRefined = parent.Refined
	default:
		s.titleSource = TitleSourceManual
		s.titleAutoAttempts = 0
		s.titleAutoModelCalls = 0
		s.titleRefined = false
	}
}

func (s *Session) syncFromStoreState(stored TitleState, attemptCount int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	local := s.titleStateLocked()
	merged := mergeTitleState(local, stored)
	merged.AutoAttempts = max(merged.AutoAttempts, attemptCount)
	merged.AutoModelCalls = stored.AutoModelCalls
	s.setTitleStateLocked(merged)
}

func (s *Session) releaseReservedModelCalls(reserved int) {
	if reserved <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.titleReservedModelCalls = max(0, s.titleReservedModelCalls-reserved)
}

func (s *Session) applyStoreCommittedAutoTitle(claim TitleAttemptClaim, title string, changed bool, persistedVersion int64, settledModelCalls int) (TitleState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !claim.StoreClaimed && claim.ReservedCalls > 0 {
		s.titleReservedModelCalls = max(0, s.titleReservedModelCalls-claim.ReservedCalls)
	}
	if claim.AttemptNumber > s.titleAutoAttempts {
		s.titleAutoAttempts = claim.AttemptNumber
	}
	if settledModelCalls >= 0 {
		s.titleAutoModelCalls = settledModelCalls
	}

	var (
		expectedTitle   string
		expectedRefined bool
	)
	switch claim.Kind {
	case TitleAttemptInitial:
		expectedTitle = title
		expectedRefined = false
	case TitleAttemptRefinement:
		expectedRefined = true
		if changed {
			expectedTitle = title
		} else {
			expectedTitle = claim.CurrentTitle
		}
	default:
		return s.titleStateLocked(), false
	}

	state := s.titleStateLocked()
	// A concurrent metadata save (UpdateSession / BeginRun) between the DB
	// commit and this in-memory install may have already reconciled our own
	// committed state onto s. Treat an exact match at persistedVersion as
	// applied so UI title events are not suppressed, while rejecting any
	// superseding write (higher version, manual source, or different state).
	if state.Version == persistedVersion &&
		state.Source == TitleSourceAuto &&
		state.Title == expectedTitle &&
		state.Refined == expectedRefined {
		return state, true
	}
	if state.Source == TitleSourceManual || state.Version != claim.ExpectedVersion || persistedVersion <= state.Version {
		return state, false
	}

	switch claim.Kind {
	case TitleAttemptInitial:
		if state.Source != TitleSourceUnset {
			return state, false
		}
		s.Title = title
		s.titleSource = TitleSourceAuto
		s.titleRefined = false
		s.titleVersion = persistedVersion
	case TitleAttemptRefinement:
		if state.Source != TitleSourceAuto || state.Refined {
			return state, false
		}
		if changed {
			s.Title = title
		}
		s.titleRefined = true
		s.titleVersion = persistedVersion
	default:
		return state, false
	}

	return s.titleStateLocked(), true
}

func (s *Session) applyStoreCommittedManualRegeneratedTitle(expectedVersion int64, title string, persistedVersion int64) (TitleState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	state := s.titleStateLocked()
	if strings.TrimSpace(title) == "" {
		return state, false
	}
	// Distinguish our own already-reconciled commit (installed by an
	// intervening metadata save at the exact persistedVersion) from a
	// superseding write (higher version or different title).
	if state.Version == persistedVersion &&
		state.Source == TitleSourceManual &&
		state.Title == title {
		return state, true
	}
	if state.Version != expectedVersion || persistedVersion <= state.Version {
		return state, false
	}

	s.Title = title
	s.titleSource = TitleSourceManual
	s.titleVersion = persistedVersion
	return s.titleStateLocked(), true
}

// ClaimAutoTitleAttempt checks whether the session is eligible for automatic
// initial title generation or refinement, increments the session's automatic
// attempt counter, and reserves up to candidateCount remaining calls from
// MaxAutoTitleModelCalls in ephemeral memory (without inflating persisted
// titleAutoModelCalls before calls execute). Callers using a persistent store
// should prefer TitleStateStore.ClaimAutoTitleAttempt to coordinate across handles.
func (s *Session) ClaimAutoTitleAttempt(userTurns int, supportsRefinement bool, candidateCount int) (TitleAttemptClaim, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	state := s.titleStateLocked()
	effectiveCalls := state.AutoModelCalls + s.titleReservedModelCalls
	effectiveState := state
	effectiveState.AutoModelCalls = effectiveCalls
	if !effectiveState.CanStartAutoAttempt(userTurns, supportsRefinement) {
		return TitleAttemptClaim{}, false
	}

	kind := TitleAttemptInitial
	if state.Source == TitleSourceAuto {
		kind = TitleAttemptRefinement
	}

	remaining := MaxAutoTitleModelCalls - effectiveCalls
	reserved := min(remaining, max(1, candidateCount))

	s.titleAutoAttempts++
	s.titleReservedModelCalls += reserved
	return TitleAttemptClaim{
		Kind:            kind,
		ExpectedVersion: state.Version,
		AttemptNumber:   s.titleAutoAttempts,
		BaseModelCalls:  state.AutoModelCalls,
		ReservedCalls:   reserved,
		MaxModelCalls:   reserved,
		CurrentTitle:    state.Title,
	}, true
}

// SettleAutoTitleAttempt releases an in-memory reservation made by
// ClaimAutoTitleAttempt and charges actualModelCalls to titleAutoModelCalls.
func (s *Session) SettleAutoTitleAttempt(claim TitleAttemptClaim, actualModelCalls int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if claim.AttemptNumber > s.titleAutoAttempts {
		s.titleAutoAttempts = claim.AttemptNumber
	}
	if !claim.StoreClaimed {
		s.titleReservedModelCalls = max(0, s.titleReservedModelCalls-claim.ReservedCalls)
	}
	s.titleAutoModelCalls = max(0, s.titleAutoModelCalls+max(0, actualModelCalls))
}

// ApplyAutoTitle conditionally commits an automatic initial or refined title
// if and only if the session's title has not been frozen as manual and its
// version still matches claim.ExpectedVersion. It always settles the reserved
// model calls to actualModelCalls.
func (s *Session) ApplyAutoTitle(claim TitleAttemptClaim, title string, changed bool, actualModelCalls int) (TitleState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if claim.AttemptNumber > s.titleAutoAttempts {
		s.titleAutoAttempts = claim.AttemptNumber
	}
	if !claim.StoreClaimed {
		s.titleReservedModelCalls = max(0, s.titleReservedModelCalls-claim.ReservedCalls)
	}
	s.titleAutoModelCalls = max(0, s.titleAutoModelCalls+max(0, actualModelCalls))

	if !claim.canCommit(title, changed) {
		return s.titleStateLocked(), false
	}

	state := s.titleStateLocked()
	if state.Source == TitleSourceManual || state.Version != claim.ExpectedVersion {
		return state, false
	}

	switch claim.Kind {
	case TitleAttemptInitial:
		if state.Source != TitleSourceUnset {
			return state, false
		}
		s.Title = title
		s.titleSource = TitleSourceAuto
		s.titleRefined = false
		s.titleVersion++
	case TitleAttemptRefinement:
		if state.Source != TitleSourceAuto || state.Refined {
			return state, false
		}
		if changed {
			s.Title = title
		}
		s.titleRefined = true
		s.titleVersion++
	default:
		return state, false
	}

	return s.titleStateLocked(), true
}

// ApplyManualRegeneratedTitle commits a manually requested title regeneration
// if and only if no manual edit superseded expectedVersion while regeneration
// was in flight. The resulting title is marked manual so later automatic
// refinement will never overwrite an explicitly regenerated title.
func (s *Session) ApplyManualRegeneratedTitle(expectedVersion int64, title string) (TitleState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	state := s.titleStateLocked()
	if state.Version != expectedVersion || strings.TrimSpace(title) == "" {
		return state, false
	}

	s.Title = title
	s.titleSource = TitleSourceManual
	s.titleVersion++
	return s.titleStateLocked(), true
}

// TitleOrder tracks the latest accepted title version and provenance for a
// session so downstream consumers (remote clients, event streams, and UI
// surfaces) ignore delayed or replayed SessionTitleEvents superseded by a
// newer version or a manual edit.
type TitleOrder struct {
	Version int64
	Source  TitleSource
	Title   string
	pinned  bool
}

// Accept reports whether an incoming title update is not superseded by o,
// advancing o when accepted. Empty titles are never applied as title text.
func (o *TitleOrder) Accept(title string, version int64, source TitleSource) bool {
	if strings.TrimSpace(title) == "" {
		return false
	}
	if o.Source == TitleSourceManual && source == TitleSourceAuto {
		return false
	}
	if version > 0 {
		switch {
		case version < o.Version:
			return false
		case version == o.Version:
			if o.Source == TitleSourceManual && source != TitleSourceManual {
				return false
			}
			if o.Source == source && o.Title != "" && o.Title != title {
				return false
			}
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
	switch source {
	case TitleSourceManual:
		if (o.Source == TitleSourceManual || o.pinned) && o.Title != "" && o.Title != title {
			return false
		}
		o.Source = TitleSourceManual
		o.Title = title
		return true
	case TitleSourceAuto:
		if o.pinned {
			return false
		}
		o.Source = TitleSourceAuto
		o.Title = title
		return true
	default:
		if o.pinned {
			return false
		}
		o.Title = title
		return true
	}
}

// RecordManual records a confirmed manual title commit so any subsequent
// delayed automatic or lower-version title event is rejected.
func (o *TitleOrder) RecordManual(title string, version int64) {
	if version > 0 {
		if version < o.Version || (version == o.Version && o.Source == TitleSourceManual) {
			return
		}
		o.Version = version
	}
	o.Source = TitleSourceManual
	o.Title = title
	o.pinned = true
}

// SyncRemoteManualTitle installs a manually committed title from a remote
// server, adopting serverVersion when provided (> 0) or advancing the local
// version monotonically for older servers that omit title_version.
func (s *Session) SyncRemoteManualTitle(title string, serverVersion int64) TitleState {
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

// SyncRemoteTitleEvent updates s from an incoming remote SessionTitleEvent if
// and only if it is not superseded by s's current title state. Returns true
// when the event is acceptable for downstream delivery.
func (s *Session) SyncRemoteTitleEvent(title string, version int64, source TitleSource) bool {
	if strings.TrimSpace(title) == "" {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.titleStateLocked()
	order := TitleOrder{Version: cur.Version, Source: cur.Source, Title: cur.Title}
	if !order.Accept(title, version, source) {
		return false
	}
	s.Title = order.Title
	if order.Source != TitleSourceUnset {
		s.titleSource = order.Source
	} else {
		// Unversioned remote title events must not be promoted to legacy manual
		// by normalizeTitleSource, so subsequent unversioned updates remain accepted
		// until an explicit manual edit occurs.
		s.titleSource = TitleSourceAuto
	}
	if order.Version > s.titleVersion {
		s.titleVersion = order.Version
	}
	return true
}

// TitleConversationMessages returns this session's non-implicit user and
// assistant messages stripped to plain visible text (excluding tool outputs,
// tool calls, tool schemas, reasoning, system messages, and binary parts).
// It also returns the count of non-empty user turns.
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
