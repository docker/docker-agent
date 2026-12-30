package chats

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
)

// defaultTitle names a chat its creator did not name.
const defaultTitle = "Chat"

// openChat starts a conversation with a fresh history.
func (cs *Chats) openChat(ctx context.Context, owner sessionRef, chatURI ahptypes.URI, provider, workingDir, title string, makeDefault bool, initial *initialTurn) error {
	chat, err := cs.backend.NewChat(ctx, provider, workingDir)
	if err != nil {
		return err
	}
	state := cs.newChatState(chatURI, title, ahptypes.ChatOrigin{Value: &ahptypes.ChatUserOrigin{Kind: ahptypes.ChatOriginKindUser}})
	return cs.addChat(ctx, owner, state, chat, nil, makeDefault, initial)
}

func (cs *Chats) newChatState(uri ahptypes.URI, title string, origin ahptypes.ChatOrigin) *ahptypes.ChatState {
	return &ahptypes.ChatState{
		Resource:   uri,
		Title:      title,
		Status:     ahptypes.SessionStatusIdle,
		ModifiedAt: wire.Timestamp(cs.now()),
		Origin:     &origin,
		Turns:      []ahptypes.Turn{},
	}
}

// addChat runs chat behind a new chat channel of the session. spans locate
// the turns state starts with in the chat's history.
func (cs *Chats) addChat(ctx context.Context, owner sessionRef, state *ahptypes.ChatState, chat Conversation, spans map[string]turnSpan, makeDefault bool, initial *initialTurn) error {
	uri, sessionURI := state.Resource, owner.uri
	runner := newChatRunner(ctx, state, sessionURI, chat, cs.hub, cs.runnerBudget, cs.now, func() {
		cs.refreshCustomizations(sessionURI)
		cs.consumeQueued(ctx, uri)
	})
	maps.Copy(runner.spans, spans)

	cs.mu.Lock()
	var err error
	switch {
	case cs.closing:
		err = errors.New("the host is shutting down")
	case cs.runners[uri] != nil:
		err = protocol.ErrChannelExists
	default:
		cs.runners[uri] = runner
	}
	cs.mu.Unlock()
	if err != nil {
		runner.close()
		return err
	}

	// Under the session's settings before any client can see it, and so
	// start a turn in it.
	cs.applySession(sessionURI, runner)
	if err := cs.store.addChat(ctx, owner, state, runner, makeDefault, initial); err != nil {
		cs.mu.Lock()
		delete(cs.runners, uri)
		cs.mu.Unlock()
		runner.close()
		return err
	}
	cs.applySession(sessionURI)
	return nil
}

func (cs *Chats) createChat(ctx context.Context, p ahptypes.CreateChatParams) error {
	if !strings.HasPrefix(p.Chat, chatScheme) || len(p.Chat) == len(chatScheme) {
		return protocol.InvalidParams("chat URIs use the %s scheme", chatScheme)
	}
	if len(p.WorkingDirectories) > 0 {
		return protocol.InvalidParams("this host does not restrict chats to working directories")
	}
	var provider string
	var ready, found bool
	owner := sessionRef{uri: p.Channel}
	found = cs.store.sessionState(p.Channel, func(s *ahptypes.SessionState) {
		owner.state = s
		provider, ready = s.Provider, s.Lifecycle == ahptypes.SessionLifecycleReady
	})
	switch {
	case !found:
		return protocol.Errorf(ahptypes.ErrorCodeSessionNotFound, "no session %s", p.Channel)
	case !ready:
		return protocol.InvalidParams("session %s is not ready", p.Channel)
	case p.Provider != nil && *p.Provider != provider:
		return protocol.InvalidParams("this host does not mix agent providers in a session")
	}
	var initial *initialTurn
	if p.InitialMessage != nil {
		if err := cs.checkModel(provider, *p.InitialMessage); err != nil {
			return protocol.InvalidParams("initial message: %v", err)
		}
		initialPrompt, err := cs.prompt(*p.InitialMessage)
		if err != nil {
			return protocol.InvalidParams("initial message: %v", err)
		}
		turnID := newTurnID()
		cost := startOpBytes(turnID, modelID(*p.InitialMessage), initialPrompt)
		if !cs.runnerBudget.tryReserve(cost) {
			return errRunnerWorkBudget
		}
		initial = &initialTurn{
			turnID:    turnID,
			message:   *p.InitialMessage,
			prompt:    initialPrompt,
			startedAt: cs.now(),
			reserved:  cost,
		}
		defer func() {
			if initial.reserved > 0 {
				if cs.runnerBudget.release(initial.reserved) {
					cs.runnerBudget.notify()
				}
			}
		}()
	}

	title := labelOr(p.Title, defaultTitle)
	var err error
	if p.Source != nil {
		err = cs.branchChat(ctx, owner, p.Chat, title, p.Source, initial)
	} else {
		err = cs.openChat(ctx, owner, p.Chat, provider, cs.sessionDir(p.Channel), title, false, initial)
	}
	if errors.Is(err, protocol.ErrChannelExists) {
		return protocol.Errorf(ahptypes.ErrorCodeAlreadyExists, "%s already exists", p.Chat)
	}
	return err
}

// branchChat creates a chat on another chat's history: a fork shows the
// turns it copies, a side chat only gives them to the agent as context.
func (cs *Chats) branchChat(ctx context.Context, owner sessionRef, uri ahptypes.URI, title string, source *ahptypes.ChatSource, initial *initialTurn) error {
	var sourceChat ahptypes.URI
	var turnID, note string
	var origin ahptypes.ChatOrigin
	fork := false
	switch s := source.Value.(type) {
	case *ahptypes.ForkChatSource:
		fork, sourceChat, turnID = true, s.Chat, s.TurnId
		origin.Value = &ahptypes.ChatForkOrigin{Kind: ahptypes.ChatOriginKindFork, Chat: s.Chat, TurnId: s.TurnId}
	case *ahptypes.SideChatSource:
		sourceChat, turnID = s.Chat, s.TurnId
		origin.Value = &ahptypes.ChatSideChatOrigin{Kind: ahptypes.ChatOriginKindSideChat, Chat: s.Chat, TurnId: s.TurnId, Selection: s.Selection}
		if s.Selection != nil {
			if s.Selection.Text == "" {
				return protocol.InvalidParams("a side chat selection needs text")
			}
			note = "The user selected this part of the conversation:\n\n" + s.Selection.Text
		}
	default:
		return protocol.InvalidParams("unknown chat source")
	}
	if sourceChat == uri {
		return protocol.InvalidParams("a chat cannot be its own source")
	}
	if source, ok := cs.store.chatSession(sourceChat); !ok || source != owner.uri {
		return protocol.InvalidParams("the source chat is not in this session")
	}
	runner := cs.runner(sourceChat)
	turns, completed := cs.store.turnsThrough(sourceChat, turnID)
	if runner == nil || (fork && !completed) {
		return protocol.InvalidParams("no completed turn %s in the source chat", turnID)
	}
	position, ok := runner.branchPoint(turnID)
	if !ok {
		return protocol.InvalidParams("no turn %s in the source chat", turnID)
	}
	if !completed {
		// The running turn's reply is not in the history yet: what the user
		// sees of it goes along.
		if reply := cs.store.activeReply(sourceChat, turnID); reply != "" {
			note = strings.TrimSpace("The assistant's reply so far:\n\n" + reply + "\n\n" + note)
		}
	}

	chat, spans, err := runner.branch(ctx, position, note)
	if err != nil {
		return err
	}
	state := cs.newChatState(uri, title, origin)
	if fork {
		state.Turns = turns
	} else {
		spans = nil
	}
	return cs.addChat(ctx, owner, state, chat, spans, false, initial)
}

func (cs *Chats) disposeChat(uri ahptypes.URI) error {
	switch err := cs.store.removeChat(uri); {
	case errors.Is(err, protocol.ErrChannelNotFound):
		return protocol.Errorf(ahptypes.ErrorCodeNotFound, "no chat %s", uri)
	case err != nil:
		return protocol.InvalidParams("%v", err)
	}
	cs.mu.Lock()
	r := cs.runners[uri]
	delete(cs.runners, uri)
	delete(cs.blockedQueued, uri)
	delete(cs.queuedRetries, uri)
	cs.mu.Unlock()
	if r != nil {
		r.discardPending()
		go r.close()
	}
	return nil
}

func modelID(m ahptypes.Message) string {
	if m.Model == nil {
		return ""
	}
	return m.Model.Id
}

// consumeQueued starts a turn with the oldest queued message of an idle chat.
func (cs *Chats) consumeQueued(ctx context.Context, chat ahptypes.URI) {
	for {
		gen := cs.runnerBudget.releaseGeneration()
		attempt, err := cs.store.takeQueued(ctx, chat, newTurnID(), cs.now())
		if !errors.Is(err, errRunnerWorkBudget) {
			cs.clearQueuedBlocked(chat, attempt)
			return
		}
		if !cs.markQueuedBlocked(chat, gen, attempt) {
			return
		}
	}
}

// copyTurns deep-copies turns, which share pointers with the state.
func copyTurns(turns []ahptypes.Turn) []ahptypes.Turn {
	out := []ahptypes.Turn{}
	raw, err := json.Marshal(turns)
	if err == nil {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

// moveChat reorders a chat within its session. Moves to another session
// rely on chat/moved, which the protocol does not mark stable yet: they
// are refused as unsupported destinations, as it allows.
func (cs *Chats) moveChat(p ahptypes.MoveChatParams) (ahptypes.MoveChatResult, error) {
	owner, ok := cs.store.chatSession(p.Channel)
	if !ok {
		return ahptypes.MoveChatResult{}, protocol.Errorf(ahptypes.ErrorCodeNotFound, "no chat %s", p.Channel)
	}
	dest, ok := p.Destination.Value.(*ahptypes.ChatMoveToSessionDestination)
	if !ok || dest.Session != owner {
		return ahptypes.MoveChatResult{}, protocol.InvalidParams("this host moves chats within their session only")
	}
	owner, err := cs.store.reorderChat(p.Channel, dest.After)
	if err != nil {
		return ahptypes.MoveChatResult{}, protocol.InvalidParams("%v", err)
	}
	return ahptypes.MoveChatResult{Session: owner}, nil
}
