package chats

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"uuid"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
	"github.com/docker/docker-agent/pkg/session"
)

// track registers work that close waits for; false once closing.
func (cs *Chats) track() bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closing {
		return false
	}
	cs.tasks.Add(1)
	return true
}

// close stops every chat, once the work in flight is done.
func (cs *Chats) close() {
	cs.mu.Lock()
	cs.closing = true
	runners := cs.runners
	cs.runners = map[ahptypes.URI]*chatRunner{}
	cs.mu.Unlock()

	cs.tasks.Wait()
	var wg sync.WaitGroup
	for _, r := range runners {
		wg.Go(r.close)
	}
	wg.Wait()
}

// createSession registers the session, then readies it in the background,
// with a default chat, as the protocol has session/ready follow creation.
// ctx parents the session's agents and turns: it outlives the request.
func (cs *Chats) createSession(ctx context.Context, p ahptypes.CreateSessionParams) error {
	if !strings.HasPrefix(p.Channel, sessionScheme) || len(p.Channel) == len(sessionScheme) {
		return protocol.InvalidParams("session URIs use the %s scheme", sessionScheme)
	}
	provider := cs.backend.DefaultProvider()
	if p.Provider != nil {
		provider = *p.Provider
	}
	if !cs.hasProvider(provider) {
		return protocol.Errorf(ahptypes.ErrorCodeProviderNotFound, "no agent provider %q", provider)
	}
	if p.ActiveClient != nil {
		if err := claimActive(ctx, *p.ActiveClient); err != nil {
			return protocol.InvalidParams("%v", err)
		}
	}
	// Without multipleWorkingDirectories, only the first entry counts.
	workingDir := cs.workingDir
	if len(p.WorkingDirectories) > 0 {
		dir, err := wire.LocalDir(p.WorkingDirectories[0])
		if err != nil {
			return protocol.InvalidParams("working directory: %v", err)
		}
		workingDir = dir
	}
	if err := cs.trust.Check(workingDir); err != nil {
		return err
	}
	ceiling := cs.backend.Safety(provider)
	values, err := resolveSessionValues(ceiling, p.Config)
	if err != nil {
		return protocol.InvalidParams("%v", err)
	}
	if !cs.track() {
		return protocol.Errorf(ahptypes.ErrorCodeInternalError, "the host is shutting down")
	}

	now := wire.Timestamp(cs.now())
	state := &ahptypes.SessionState{
		Provider:           provider,
		Title:              "New Session",
		Status:             ahptypes.SessionStatusIdle,
		WorkingDirectories: []ahptypes.URI{wire.FileURI(workingDir)},
		Lifecycle:          ahptypes.SessionLifecycleCreating,
		ActiveClients:      []ahptypes.SessionActiveClient{},
		Chats:              []ahptypes.ChatSummary{},
		Config:             &ahptypes.SessionConfigState{Schema: sessionConfigSchema(ceiling), Values: values},
	}
	if p.ActiveClient != nil {
		state.ActiveClients = append(state.ActiveClients, *p.ActiveClient)
	}
	if err := cs.store.addSession(p.Channel, state, now, workingDir); err != nil {
		cs.tasks.Done()
		if errors.Is(err, protocol.ErrChannelExists) {
			return protocol.Errorf(ahptypes.ErrorCodeSessionAlreadyExists, "session %s already exists", p.Channel)
		}
		return err
	}
	go func() {
		defer cs.tasks.Done()
		chatURI := chatScheme + "/" + uuid.NewV4().String()
		if err := cs.openChat(ctx, p.Channel, chatURI, provider, workingDir, defaultTitle, true); err != nil {
			slog.ErrorContext(ctx, "Failed to create AHP session", "session", p.Channel, "error", err)
			cs.hub.Dispatch(p.Channel, ahptypes.StateAction{Value: &ahptypes.SessionCreationFailedAction{
				Type:  ahptypes.ActionTypeSessionCreationFailed,
				Error: ahptypes.ErrorInfo{ErrorType: "creationFailed", Message: err.Error()},
			}})
			return
		}
		cs.publishServerTools(ctx, p.Channel, chatURI)
		cs.refreshCustomizations(p.Channel)
		cs.hub.Dispatch(p.Channel, ahptypes.StateAction{Value: &ahptypes.SessionReadyAction{Type: ahptypes.ActionTypeSessionReady}})
	}()
	return nil
}

// offersModel reports whether an agent may switch to a model.
func (cs *Chats) offersModel(provider, model string) bool {
	for _, a := range cs.backend.Agents() {
		if a.Provider == provider {
			return slices.ContainsFunc(a.Models, func(m ahptypes.SessionModelInfo) bool { return m.Id == model })
		}
	}
	return false
}

func (cs *Chats) hasProvider(name string) bool {
	for _, a := range cs.backend.Agents() {
		if a.Provider == name {
			return true
		}
	}
	return false
}

func (cs *Chats) disposeSession(uri ahptypes.URI) error {
	chats, err := cs.store.removeSession(uri)
	if err != nil {
		return protocol.Errorf(ahptypes.ErrorCodeSessionNotFound, "no session %s", uri)
	}
	cs.mu.Lock()
	runners := make([]*chatRunner, 0, len(chats))
	for _, c := range chats {
		if r := cs.runners[c]; r != nil {
			runners = append(runners, r)
			delete(cs.runners, c)
		}
	}
	cs.mu.Unlock()
	for _, r := range runners {
		go r.close()
	}
	for _, fn := range cs.disposed {
		fn(uri)
	}
	return nil
}

// resolveSessionConfig validates the choices a session would start with.
func (cs *Chats) resolveSessionConfig(p ahptypes.ResolveSessionConfigParams) (ahptypes.ResolveSessionConfigResult, error) {
	if p.Provider != nil && !cs.hasProvider(*p.Provider) {
		return ahptypes.ResolveSessionConfigResult{}, protocol.Errorf(ahptypes.ErrorCodeProviderNotFound, "no agent provider %q", *p.Provider)
	}
	workingDir := cs.workingDir
	if p.WorkingDirectory != nil {
		dir, err := wire.LocalDir(*p.WorkingDirectory)
		if err != nil {
			return ahptypes.ResolveSessionConfigResult{}, protocol.InvalidParams("working directory: %v", err)
		}
		workingDir = dir
	}
	if err := cs.trust.Check(workingDir); err != nil {
		return ahptypes.ResolveSessionConfigResult{}, err
	}
	ceiling := cs.backend.Safety(labelOr(p.Provider, cs.backend.DefaultProvider()))
	values, err := resolveSessionValues(ceiling, p.Config)
	if err != nil {
		return ahptypes.ResolveSessionConfigResult{}, protocol.InvalidParams("%v", err)
	}
	return ahptypes.ResolveSessionConfigResult{Schema: sessionConfigSchema(ceiling), Values: values}, nil
}

// sessionPolicy is the safety policy a session's settings choose.
func (cs *Chats) sessionPolicy(uri ahptypes.URI) session.SafetyPolicy {
	var policy session.SafetyPolicy
	cs.store.sessionState(uri, func(s *ahptypes.SessionState) {
		policy = cs.backend.Safety(s.Provider)
		if s.Config != nil {
			policy = sessionSafety(s.Config.Values, policy)
		}
	})
	return policy
}

// applySessionSettings carries a session's settings to its chats' agents.
func (cs *Chats) applySessionSettings(uri ahptypes.URI) {
	policy := cs.sessionPolicy(uri)
	for _, r := range cs.sessionRunners(uri) {
		r.chat.SetSafety(policy)
	}
}

// sessionDir is the working directory of a session's agents.
func (cs *Chats) sessionDir(uri ahptypes.URI) string {
	if dir, ok := cs.store.sessionDir(uri); ok {
		return dir
	}
	return cs.workingDir
}

func (cs *Chats) runner(chat ahptypes.URI) *chatRunner {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.runners[chat]
}

func (cs *Chats) listSessions(p ahptypes.ListSessionsParams) (ahptypes.ListSessionsResult, error) {
	if p.Cursor != nil {
		// Every list fits in one page: no cursor is ever handed out.
		return ahptypes.ListSessionsResult{}, protocol.InvalidParams("unknown cursor")
	}
	return ahptypes.ListSessionsResult{Items: cs.store.listSessions()}, nil
}
