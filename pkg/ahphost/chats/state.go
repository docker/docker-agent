package chats

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
	"github.com/docker/docker-agent/pkg/session"
)

const (
	sessionScheme = "ahp-session:"
	chatScheme    = "ahp-chat:"

	sessionFlags = ahptypes.SessionStatusIsRead | ahptypes.SessionStatusIsArchived

	maxQueuedPromptBytes = 64 << 20
)

var (
	errDefaultChat        = errors.New("the default chat lives as long as its session")
	errQueuedPromptBudget = errors.New("host queued prompt byte budget exceeded")
)

// queuedPromptBudget is shared by all chats on the host and guarded by the hub lock.
type queuedPromptBudget struct {
	limit int64
	used  int64
}

type queuedPrompt struct {
	message *session.Message
	bytes   int64
}

// sessionChannel is a session. Its summary on the root channel follows its
// state and its chats'.
type sessionChannel struct {
	uri       ahptypes.URI
	state     *ahptypes.SessionState
	createdAt string
	// dir is the native working directory of its agents.
	dir string
	// published is the summary root subscribers last saw.
	published ahptypes.SessionSummary
}

func (s *sessionChannel) Snapshot() ahptypes.SnapshotState {
	return ahptypes.SnapshotState{Session: s.state}
}

func (s *sessionChannel) Reduce(action ahptypes.StateAction) ahp.ReduceOutcome {
	return ahp.ApplyActionToSession(s.state, action)
}

func (s *sessionChannel) Applied(tx *protocol.Tx, action ahptypes.StateAction) {
	if _, ok := action.Value.(*ahptypes.SessionDefaultChatChangedAction); ok {
		s.syncMovable(tx)
	}
	s.publishSummary(tx)
}

// chatChannel is a chat of a session. Its summary in the session's
// catalog, and the input it waits for, follow its state.
type chatChannel struct {
	state   *ahptypes.ChatState
	session *sessionChannel
	runner  *chatRunner
	// queuedPrompts holds the materialized attachments as accepted, by pending message ID.
	queuedPrompts map[string]queuedPrompt
	queuedBudget  *queuedPromptBudget
	// needed is the chat's open input published on its session, encoded, by ID.
	needed map[string][]byte
	// before is the summary ahead of the action being applied.
	before ahptypes.ChatSummary
	// queuedHeadChanged reports whether the last Reduce changed the first queued message.
	queuedHeadChanged   bool
	onQueuedHeadChanged func(ahptypes.URI)
}

func (c *chatChannel) Snapshot() ahptypes.SnapshotState {
	return ahptypes.SnapshotState{Chat: c.state}
}

func (c *chatChannel) Reduce(action ahptypes.StateAction) ahp.ReduceOutcome {
	c.before = chatSummaryOf(c.state)
	c.queuedHeadChanged = false
	var beforeHead string
	trackHead := false
	switch action.Value.(type) {
	case *ahptypes.ChatPendingMessageRemovedAction, *ahptypes.ChatQueuedMessagesReorderedAction:
		trackHead = true
		beforeHead = firstQueuedID(c.state)
	}
	outcome := ahp.ApplyActionToChat(c.state, action)
	if trackHead && outcome == ahp.ReduceOutcomeApplied {
		c.queuedHeadChanged = firstQueuedID(c.state) != beforeHead
	}
	if a, ok := action.Value.(*ahptypes.ChatPendingMessageRemovedAction); ok && outcome == ahp.ReduceOutcomeApplied {
		c.forgetQueuedPrompt(a.Id)
	}
	return outcome
}

func (c *chatChannel) forgetQueuedPrompt(id string) {
	c.queuedBudget.used -= c.queuedPrompts[id].bytes
	delete(c.queuedPrompts, id)
	if len(c.queuedPrompts) == 0 {
		c.queuedPrompts = nil
	}
}

func (c *chatChannel) acceptPending(id string, prompt queuedPrompt) {
	if prompt.message == nil {
		c.forgetQueuedPrompt(id)
		return
	}
	if c.queuedPrompts == nil {
		c.queuedPrompts = make(map[string]queuedPrompt)
	}
	c.queuedBudget.used += prompt.bytes - c.queuedPrompts[id].bytes
	c.queuedPrompts[id] = prompt
}

func (c *chatChannel) dispose(tx *protocol.Tx) {
	for _, prompt := range c.queuedPrompts {
		c.queuedBudget.used -= prompt.bytes
	}
	c.queuedPrompts = nil
	tx.Remove(c.state.Resource)
}

func (c *chatChannel) Applied(tx *protocol.Tx, _ ahptypes.StateAction) {
	headChanged := c.queuedHeadChanged
	c.queuedHeadChanged = false
	c.syncSummary(tx)
	c.syncInputNeeded(tx)
	c.session.publishSummary(tx)
	if headChanged && c.onQueuedHeadChanged != nil && c.state.ActiveTurn == nil {
		c.onQueuedHeadChanged(c.state.Resource)
	}
}

func sessionOf(tx *protocol.Tx, uri ahptypes.URI) *sessionChannel {
	s, _ := tx.Channel(uri).(*sessionChannel)
	return s
}

func chatOf(tx *protocol.Tx, uri ahptypes.URI) *chatChannel {
	c, _ := tx.Channel(uri).(*chatChannel)
	return c
}

// syncSummary mirrors a chat's inlined summary fields into its session's
// catalog, as the protocol requires of producers.
func (c *chatChannel) syncSummary(tx *protocol.Tx) {
	before, after := c.before, chatSummaryOf(c.state)
	var changes ahptypes.PartialChatSummary
	changed := false
	if after.Status != before.Status {
		changes.Status, changed = &after.Status, true
	}
	if after.ModifiedAt != before.ModifiedAt {
		changes.ModifiedAt, changed = &after.ModifiedAt, true
	}
	if !equalPtr(after.Activity, before.Activity) && after.Activity != nil {
		changes.Activity, changed = after.Activity, true
	}
	// A partial summary can neither clear activity nor carry movable:
	// republish the whole summary.
	if !equalPtr(after.Movable, before.Movable) || (before.Activity != nil && after.Activity == nil) {
		tx.Dispatch(c.session.uri, ahptypes.StateAction{Value: &ahptypes.SessionChatAddedAction{
			Type: ahptypes.ActionTypeSessionChatAdded, Summary: after,
		}})
		return
	}
	if !changed {
		return
	}
	tx.Dispatch(c.session.uri, ahptypes.StateAction{Value: &ahptypes.SessionChatUpdatedAction{
		Type: ahptypes.ActionTypeSessionChatUpdated, Chat: c.state.Resource, Changes: changes,
	}})
}

// syncInputNeeded mirrors what a chat waits for from the user into its
// session's inputNeeded, so clients see it without subscribing to the chat.
func (c *chatChannel) syncInputNeeded(tx *protocol.Tx) {
	next := make(map[string][]byte)
	var order []string
	for _, request := range inputNeeded(c.state) {
		raw, err := json.Marshal(request)
		if err != nil {
			continue
		}
		id, _ := inputNeededID(request)
		next[id] = raw
		order = append(order, id)
	}
	for id := range c.needed {
		if _, still := next[id]; !still {
			tx.Dispatch(c.session.uri, ahptypes.StateAction{Value: &ahptypes.SessionInputNeededRemovedAction{
				Type: ahptypes.ActionTypeSessionInputNeededRemoved, Id: id,
			}})
		}
	}
	for _, id := range order {
		if bytes.Equal(c.needed[id], next[id]) {
			continue
		}
		// A copy: the chat's reducer keeps mutating its own.
		var request ahptypes.SessionInputRequest
		if json.Unmarshal(next[id], &request) != nil {
			continue
		}
		tx.Dispatch(c.session.uri, ahptypes.StateAction{Value: &ahptypes.SessionInputNeededSetAction{
			Type: ahptypes.ActionTypeSessionInputNeededSet, Request: request,
		}})
	}
	c.needed = next
}

// syncMovable makes every chat but the default movable, as the protocol
// requires of the default chat.
func (s *sessionChannel) syncMovable(tx *protocol.Tx) {
	for _, entry := range s.state.Chats {
		c := chatOf(tx, entry.Resource)
		if c == nil {
			continue
		}
		movable := s.state.DefaultChat == nil || *s.state.DefaultChat != entry.Resource
		if c.state.Movable == nil || *c.state.Movable != movable {
			tx.Dispatch(entry.Resource, ahptypes.StateAction{Value: &ahptypes.ChatMovableChangedAction{
				Type: ahptypes.ActionTypeChatMovableChanged, Movable: movable,
			}})
		}
	}
}

// publishSummary tells root subscribers which summary fields of the
// session changed since they last heard about it.
func (s *sessionChannel) publishSummary(tx *protocol.Tx) {
	next := s.summary(tx)
	prev := s.published
	s.published = next

	var changes ahptypes.PartialSessionSummary
	changed := false
	if next.Title != prev.Title {
		changes.Title, changed = &next.Title, true
	}
	if next.Status != prev.Status {
		changes.Status, changed = &next.Status, true
	}
	// Partial summaries omit empty fields, which clients take as unchanged:
	// clearing one takes an explicit value.
	cleared := map[string]json.RawMessage{}
	if prev.Activity != nil && next.Activity == nil {
		cleared["activity"] = json.RawMessage("null")
	}
	if prev.DefaultChat != nil && next.DefaultChat == nil {
		cleared["defaultChat"] = json.RawMessage("null")
	}
	if len(prev.Chats) > 0 && len(next.Chats) == 0 {
		cleared["chats"] = json.RawMessage("[]")
	}
	if !equalPtr(next.Activity, prev.Activity) && next.Activity != nil {
		changes.Activity, changed = next.Activity, true
	}
	if next.ModifiedAt != prev.ModifiedAt {
		changes.ModifiedAt, changed = &next.ModifiedAt, true
	}
	if !equalPtr(next.DefaultChat, prev.DefaultChat) && next.DefaultChat != nil {
		changes.DefaultChat, changed = next.DefaultChat, true
	}
	if !slices.EqualFunc(next.Chats, prev.Chats, equalSessionChat) {
		changes.Chats, changed = next.Chats, true
	}
	if !changed && len(cleared) == 0 {
		return
	}
	tx.Notify(ahptypes.RootResourceURI, "root/sessionSummaryChanged", summaryChanged(s.uri, changes, cleared))
}

// summaryChanged is the root/sessionSummaryChanged of changes, with the
// cleared fields' explicit values.
func summaryChanged(sessionURI ahptypes.URI, changes ahptypes.PartialSessionSummary, cleared map[string]json.RawMessage) any {
	params := ahptypes.SessionSummaryChangedParams{Channel: ahptypes.RootResourceURI, Session: sessionURI, Changes: changes}
	if len(cleared) == 0 {
		return params
	}
	fields := map[string]json.RawMessage{}
	if raw, err := json.Marshal(changes); err == nil {
		_ = json.Unmarshal(raw, &fields)
	}
	maps.Copy(fields, cleared)
	return struct {
		Channel ahptypes.URI               `json:"channel"`
		Session ahptypes.URI               `json:"session"`
		Changes map[string]json.RawMessage `json:"changes"`
	}{params.Channel, sessionURI, fields}
}

// summary derives the session's summary. Its activity comes from the
// default chat, or the most recently modified one; InputNeeded and Error
// from any chat.
func (s *sessionChannel) summary(tx *protocol.Tx) ahptypes.SessionSummary {
	st := s.state
	summary := ahptypes.SessionSummary{
		Provider: st.Provider, Title: st.Title, Status: st.Status, Activity: st.Activity,
		WorkingDirectories: st.WorkingDirectories, Resource: s.uri,
		CreatedAt: s.createdAt, ModifiedAt: s.createdAt, DefaultChat: st.DefaultChat,
	}
	// lead gives the session its activity; a chat that waits for input or
	// failed takes over, as it gives the session its status.
	var lead, inputChat, errorChat *ahptypes.ChatState
	for _, entry := range st.Chats {
		c := chatOf(tx, entry.Resource)
		if c == nil {
			continue
		}
		status := c.state.Status
		summary.Chats = append(summary.Chats, ahptypes.SessionChatSummary{
			Resource: entry.Resource, Title: entry.Title, Origin: entry.Origin, Status: &status,
		})
		summary.ModifiedAt = max(summary.ModifiedAt, c.state.ModifiedAt)
		if inputChat == nil && status.Has(ahptypes.SessionStatusInputNeeded) {
			inputChat = c.state
		}
		if errorChat == nil && status.Has(ahptypes.SessionStatusError) {
			errorChat = c.state
		}
		if lead == nil || c.state.ModifiedAt > lead.ModifiedAt {
			lead = c.state
		}
	}
	if st.DefaultChat != nil {
		if c := chatOf(tx, *st.DefaultChat); c != nil {
			lead = c.state
		}
	}
	if lead != nil {
		activity := lead.Status &^ sessionFlags
		switch {
		case inputChat != nil:
			lead, activity = inputChat, ahptypes.SessionStatusInputNeeded
		case errorChat != nil:
			lead, activity = errorChat, ahptypes.SessionStatusError
		}
		summary.Status = (st.Status & sessionFlags) | activity
		summary.Activity = cmp.Or(lead.Activity, st.Activity)
	}
	return summary
}

// store is the sessions' and chats' state on the hub.
type store struct {
	hub                 *protocol.Hub
	queuedBudget        *queuedPromptBudget
	queuedAttempts      *uint64
	onQueuedHeadChanged func(ahptypes.URI)
}

type initialTurn struct {
	turnID    string
	message   ahptypes.Message
	prompt    *session.Message
	startedAt time.Time
	reserved  int64
}

// addSession registers a new session and announces it on the root channel.
func (st store) addSession(uri ahptypes.URI, state *ahptypes.SessionState, createdAt, dir string) error {
	var err error
	st.hub.Do(func(tx *protocol.Tx) {
		s := &sessionChannel{uri: uri, state: state, createdAt: createdAt, dir: dir}
		if err = tx.Add(uri, s); err != nil {
			return
		}
		s.published = s.summary(tx)
		tx.Notify(ahptypes.RootResourceURI, "root/sessionAdded", ahptypes.SessionAddedParams{Channel: ahptypes.RootResourceURI, Summary: s.published})
		updateActiveSessions(tx)
	})
	return err
}

// removeSession drops a session and its chats, and returns the URIs of the chats.
func (st store) removeSession(uri ahptypes.URI) ([]ahptypes.URI, error) {
	var chats []ahptypes.URI
	err := protocol.ErrChannelNotFound
	st.hub.Do(func(tx *protocol.Tx) {
		s := sessionOf(tx, uri)
		if s == nil {
			return
		}
		for _, c := range s.state.Chats {
			chats = append(chats, c.Resource)
			if chat := chatOf(tx, c.Resource); chat != nil {
				chat.dispose(tx)
			}
		}
		tx.Remove(uri)
		tx.Notify(ahptypes.RootResourceURI, "root/sessionRemoved", ahptypes.SessionRemovedParams{Channel: ahptypes.RootResourceURI, Session: uri})
		updateActiveSessions(tx)
		err = nil
	})
	return chats, err
}

func updateActiveSessions(tx *protocol.Tx) {
	var n int64
	for _, ch := range tx.Channels() {
		if _, ok := ch.(*sessionChannel); ok {
			n++
		}
	}
	tx.Dispatch(ahptypes.RootResourceURI, ahptypes.StateAction{Value: &ahptypes.RootActiveSessionsChangedAction{
		Type: ahptypes.ActionTypeRootActiveSessionsChanged, ActiveSessions: n,
	}})
}

// sessionRef identifies one session: its URI may name another once it is
// disposed of.
type sessionRef struct {
	uri   ahptypes.URI
	state *ahptypes.SessionState
}

// session returns the session ref names, while it exists.
func (ref sessionRef) session(tx *protocol.Tx) *sessionChannel {
	if s := sessionOf(tx, ref.uri); s != nil && s.state == ref.state {
		return s
	}
	return nil
}

// dispatchOn dispatches action on the session ref names, while it exists.
func (st store) dispatchOn(ref sessionRef, action ahptypes.StateAction) {
	st.hub.Do(func(tx *protocol.Tx) {
		if ref.session(tx) != nil {
			tx.Dispatch(ref.uri, action)
		}
	})
}

// addChat registers a chat and adds it to its session's catalog. When initial
// is non-nil, the initial turn is admitted and published in the same hub
// transaction so the chat is never exposed without its initial turn active.
func (st store) addChat(ctx context.Context, owner sessionRef, state *ahptypes.ChatState, runner *chatRunner, makeDefault bool, initial *initialTurn) error {
	var err error
	sessionURI := owner.uri
	st.hub.Do(func(tx *protocol.Tx) {
		s := owner.session(tx)
		if s == nil {
			err = protocol.ErrChannelNotFound
			return
		}
		if tx.Channel(state.Resource) != nil {
			err = protocol.ErrChannelExists
			return
		}
		if initial != nil {
			if err = runner.startReserved(ctx, initial.turnID, initial.prompt, modelID(initial.message), initial.startedAt, initial.reserved); err != nil {
				return
			}
			initial.reserved = 0
		}
		state.Movable = new(!makeDefault)
		if err = tx.Add(state.Resource, &chatChannel{state: state, session: s, runner: runner, queuedBudget: st.queuedBudget, onQueuedHeadChanged: st.onQueuedHeadChanged}); err != nil {
			return
		}
		tx.Dispatch(sessionURI, ahptypes.StateAction{Value: &ahptypes.SessionChatAddedAction{
			Type: ahptypes.ActionTypeSessionChatAdded, Summary: chatSummaryOf(state),
		}})
		if makeDefault {
			uri := state.Resource
			tx.Dispatch(sessionURI, ahptypes.StateAction{Value: &ahptypes.SessionDefaultChatChangedAction{
				Type: ahptypes.ActionTypeSessionDefaultChatChanged, DefaultChat: &uri,
			}})
		}
		if initial != nil {
			tx.Dispatch(state.Resource, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
				Type: ahptypes.ActionTypeChatTurnStarted, TurnId: initial.turnID, StartedAt: wire.Timestamp(initial.startedAt), Message: initial.message,
			}})
		}
	})
	return err
}

// removeChat drops a chat from its session, unless it is the default chat.
func (st store) removeChat(uri ahptypes.URI) error {
	err := protocol.ErrChannelNotFound
	st.hub.Do(func(tx *protocol.Tx) {
		c := chatOf(tx, uri)
		if c == nil {
			return
		}
		if def := c.session.state.DefaultChat; def != nil && *def == uri {
			err = errDefaultChat
			return
		}
		for id := range c.needed {
			tx.Dispatch(c.session.uri, ahptypes.StateAction{Value: &ahptypes.SessionInputNeededRemovedAction{
				Type: ahptypes.ActionTypeSessionInputNeededRemoved, Id: id,
			}})
		}
		tx.Dispatch(c.session.uri, ahptypes.StateAction{Value: &ahptypes.SessionChatRemovedAction{
			Type: ahptypes.ActionTypeSessionChatRemoved, Chat: uri,
		}})
		c.dispose(tx)
		err = nil
	})
	return err
}

// sessionState runs read with the state of a session.
// removeActiveClient takes a client out of every session it is active in,
// and returns those sessions.
func (st store) removeActiveClient(clientID string) []ahptypes.URI {
	var left []ahptypes.URI
	st.hub.Do(func(tx *protocol.Tx) {
		for uri, ch := range tx.Channels() {
			s, ok := ch.(*sessionChannel)
			if !ok || !slices.ContainsFunc(s.state.ActiveClients, func(c ahptypes.SessionActiveClient) bool { return c.ClientId == clientID }) {
				continue
			}
			tx.Dispatch(uri, ahptypes.StateAction{Value: &ahptypes.SessionActiveClientRemovedAction{
				Type: ahptypes.ActionTypeSessionActiveClientRemoved, ClientId: clientID,
			}})
			left = append(left, uri)
		}
	})
	return left
}

func (st store) sessionState(uri ahptypes.URI, read func(*ahptypes.SessionState)) bool {
	found := false
	st.hub.Do(func(tx *protocol.Tx) {
		if s := sessionOf(tx, uri); s != nil {
			read(s.state)
			found = true
		}
	})
	return found
}

// sessionDir returns the working directory of a session.
func (st store) sessionDir(uri ahptypes.URI) (string, bool) {
	var dir string
	found := false
	st.hub.Do(func(tx *protocol.Tx) {
		if s := sessionOf(tx, uri); s != nil {
			dir, found = s.dir, true
		}
	})
	return dir, found
}

func (st store) listSessions() []ahptypes.SessionSummary {
	items := []ahptypes.SessionSummary{}
	st.hub.Do(func(tx *protocol.Tx) {
		for _, ch := range tx.Channels() {
			if s, ok := ch.(*sessionChannel); ok {
				items = append(items, s.summary(tx))
			}
		}
	})
	slices.SortFunc(items, func(a, b ahptypes.SessionSummary) int {
		return cmp.Or(strings.Compare(b.ModifiedAt, a.ModifiedAt), strings.Compare(a.Resource, b.Resource))
	})
	return items
}

// reorderChat moves a movable chat of a session right after another, or first.
func (st store) reorderChat(chat ahptypes.URI, after *ahptypes.URI) (ahptypes.URI, error) {
	var sessionURI ahptypes.URI
	err := protocol.ErrChannelNotFound
	st.hub.Do(func(tx *protocol.Tx) {
		c := chatOf(tx, chat)
		if c == nil {
			return
		}
		if c.state.Movable == nil || !*c.state.Movable {
			err = errors.New("the chat is not movable")
			return
		}
		order := make([]ahptypes.URI, 0, len(c.session.state.Chats))
		for _, entry := range c.session.state.Chats {
			if entry.Resource != chat {
				order = append(order, entry.Resource)
			}
		}
		at := 0
		if after != nil {
			if *after == chat {
				err = errors.New("a chat cannot follow itself")
				return
			}
			i := slices.Index(order, *after)
			if i < 0 {
				err = errors.New("the anchor is not a chat of this session")
				return
			}
			at = i + 1
		}
		order = slices.Insert(order, at, chat)
		tx.Dispatch(c.session.uri, ahptypes.StateAction{Value: &ahptypes.SessionChatsReorderedAction{
			Type: ahptypes.ActionTypeSessionChatsReordered, Chats: order,
		}})
		sessionURI, err = c.session.uri, nil
	})
	return sessionURI, err
}

// chatSession returns the session that owns a chat.
func (st store) chatSession(chat ahptypes.URI) (ahptypes.URI, bool) {
	var sessionURI ahptypes.URI
	found := false
	st.hub.Do(func(tx *protocol.Tx) {
		if c := chatOf(tx, chat); c != nil {
			sessionURI, found = c.session.uri, true
		}
	})
	return sessionURI, found
}

// turnsThrough copies a chat's completed turns up to and including turnID,
// and reports whether turnID is one of them.
func (st store) turnsThrough(chat ahptypes.URI, turnID string) ([]ahptypes.Turn, bool) {
	var turns []ahptypes.Turn
	found := false
	st.hub.Do(func(tx *protocol.Tx) {
		c := chatOf(tx, chat)
		if c == nil {
			return
		}
		if i := slices.IndexFunc(c.state.Turns, func(t ahptypes.Turn) bool { return t.Id == turnID }); i >= 0 {
			turns, found = copyTurns(c.state.Turns[:i+1]), true
		}
	})
	return turns, found
}

// activeReply is the text a chat's running turn turnID has replied so far.
func (st store) activeReply(chat ahptypes.URI, turnID string) string {
	var reply []string
	st.hub.Do(func(tx *protocol.Tx) {
		c := chatOf(tx, chat)
		if c == nil || c.state.ActiveTurn == nil || c.state.ActiveTurn.Id != turnID {
			return
		}
		for _, part := range c.state.ActiveTurn.ResponseParts {
			if md, ok := part.Value.(*ahptypes.MarkdownResponsePart); ok {
				reply = append(reply, md.Content)
			}
		}
	})
	return strings.Join(reply, "\n")
}

// takeQueued starts a turn with the oldest queued message of an idle chat,
// as the protocol asks: the message leaves the queue, then the turn starts.
// It returns a monotonic attempt token linearized under the hub lock so
// concurrent callers cannot clobber a newer blocked registration.
func (st store) takeQueued(ctx context.Context, chat ahptypes.URI, turnID string, startedAt time.Time) (uint64, error) {
	var attempt uint64
	var err error
	st.hub.Do(func(tx *protocol.Tx) {
		if st.queuedAttempts != nil {
			*st.queuedAttempts++
			attempt = *st.queuedAttempts
		}
		c := chatOf(tx, chat)
		if c == nil || c.state.ActiveTurn != nil || c.runner == nil {
			return
		}
		for _, m := range c.state.QueuedMessages {
			if m.Kind != nil && *m.Kind != ahptypes.PendingMessageKindQueued {
				continue
			}
			id := m.Id
			if startErr := c.runner.start(ctx, turnID, c.queuedPrompts[id].message, modelID(m.Message), startedAt); startErr != nil {
				err = startErr
				return
			}
			tx.Dispatch(chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
				Type: ahptypes.ActionTypeChatPendingMessageRemoved, Kind: ahptypes.PendingMessageKindQueued, Id: id,
			}})
			tx.Dispatch(chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
				Type: ahptypes.ActionTypeChatTurnStarted, TurnId: turnID, StartedAt: wire.Timestamp(startedAt), Message: m.Message, QueuedMessageId: &id,
			}})
			return
		}
	})
	return attempt, err
}

// transcript renders a chat's completed turns through endTurn, or through
// its latest completed turn.
func (st store) transcript(chat ahptypes.URI, endTurn *string) (string, error) {
	var text string
	err := fmt.Errorf("no chat %s", chat)
	st.hub.Do(func(tx *protocol.Tx) {
		c := chatOf(tx, chat)
		if c == nil {
			return
		}
		turns := c.state.Turns
		if endTurn != nil {
			i := slices.IndexFunc(turns, func(t ahptypes.Turn) bool { return t.Id == *endTurn })
			if i < 0 {
				err = fmt.Errorf("no completed turn %s", *endTurn)
				return
			}
			turns = turns[:i+1]
		}
		text, err = transcriptText(turns), nil
	})
	return text, err
}

func chatSummaryOf(c *ahptypes.ChatState) ahptypes.ChatSummary {
	return ahptypes.ChatSummary{
		Resource: c.Resource, Title: c.Title, Status: c.Status, Activity: c.Activity,
		ModifiedAt: c.ModifiedAt, Origin: c.Origin, Provider: c.Provider, WorkingDirectories: c.WorkingDirectories,
		Movable: c.Movable,
	}
}

func equalSessionChat(a, b ahptypes.SessionChatSummary) bool {
	return a.Resource == b.Resource && a.Title == b.Title && equalPtr(a.Status, b.Status)
}

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
