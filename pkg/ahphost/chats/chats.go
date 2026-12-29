// Package chats serves agents as AHP sessions and chats: their state, the
// turns their agents run, and the commands and actions on them.
package chats

import (
	"context"
	"sync"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

// Conversation is one conversation with an agent: the history of an AHP
// chat. Run and Continue streams must be drained to closure; at most one
// runs at a time.
type Conversation interface {
	// Run adds a user message to the history and runs a turn.
	Run(ctx context.Context, prompt *session.Message) <-chan runtime.Event
	// SetModel switches the agent to one of its models, by ID.
	SetModel(ctx context.Context, id string) error
	// SetSafety changes the safety policy of the coming tool calls.
	SetSafety(policy session.SafetyPolicy)
	// Continue runs a turn on the history as it is, to resume a failed one.
	Continue(ctx context.Context) <-chan runtime.Event
	// Resume answers the tool confirmation the running turn waits for.
	Resume(ctx context.Context, req runtime.ResumeRequest)
	// OnElicitation routes the agent's questions to handle; it is set
	// before the first turn.
	OnElicitation(handle func(*runtime.ElicitationRequestEvent))
	AnswerElicitation(ctx context.Context, id string, action tools.ElicitationAction, content map[string]any) error
	// Steer hands a message to the running turn.
	Steer(ctx context.Context, id string, message *session.Message) error
	// CancelSteer withdraws a steered message the turn has not read yet.
	CancelSteer(ctx context.Context, id string) bool
	// Tools are those the agent may call.
	Tools(ctx context.Context) ([]tools.Tool, error)
	// SetClientTools sets the tools of the session's active clients, for the
	// runs that start next.
	SetClientTools(list []tools.Tool)
	// Toolsets reports the conversation's toolsets; RestartToolset restarts one.
	Toolsets() []tools.ToolsetStatus
	RestartToolset(ctx context.Context, name string) error
	// Position is the length of the history, to cut or copy it at.
	Position() int
	Truncate(position int) error
	// Branch starts a new conversation on the history up to position, with
	// extra context the agent sees but the user did not write.
	Branch(ctx context.Context, position int, note string) (Conversation, error)
	Close(ctx context.Context) error
}

// Backend provides the agents a host serves.
type Backend interface {
	Agents() []ahptypes.AgentInfo
	DefaultProvider() string
	// Safety is the policy the server allows at most for an agent's sessions.
	Safety(provider string) session.SafetyPolicy
	NewChat(ctx context.Context, provider, workingDir string) (Conversation, error)
}

// FolderPolicy says where sessions may work.
type FolderPolicy interface {
	Check(dir string) error
}

// Chats serves the agents of a backend.
type Chats struct {
	hub          *protocol.Hub
	store        store
	backend      Backend
	trust        FolderPolicy
	workingDir   string
	now          func() time.Time
	runnerBudget *runnerWorkBudget
	// applying serializes [Chats.applySession].
	applying sync.Mutex

	mu             sync.Mutex
	runners        map[ahptypes.URI]*chatRunner
	blockedQueued  map[ahptypes.URI]uint64
	queuedRetries  map[ahptypes.URI]struct{}
	drainBlocked   bool
	drainingQueued bool
	disposed       []func(ahptypes.URI)
	closing        bool
	tasks          sync.WaitGroup
}

// New lists the backend's agents on the root channel. Sessions work in
// workingDir unless they choose another folder that trust allows.
func New(hub *protocol.Hub, backend Backend, workingDir string, trust FolderPolicy) *Chats {
	hub.Do(func(tx *protocol.Tx) {
		root := tx.Root()
		root.Agents = agentsOf(backend)
		root.ActiveSessions = new(int64(0))
	})
	cs := &Chats{
		hub: hub, store: store{hub: hub, queuedBudget: &queuedPromptBudget{limit: maxQueuedPromptBytes}, queuedAttempts: new(uint64)},
		backend: backend, trust: trust, workingDir: workingDir,
		now: time.Now, runnerBudget: &runnerWorkBudget{limit: maxRunnerWorkBytes},
		runners:       make(map[ahptypes.URI]*chatRunner),
		blockedQueued: make(map[ahptypes.URI]uint64),
		queuedRetries: make(map[ahptypes.URI]struct{}),
	}
	cs.store.onQueuedHeadChanged = cs.scheduleQueuedRetry
	cs.runnerBudget.onRelease = cs.scheduleBlockedQueued
	return cs
}

func (cs *Chats) markQueuedBlocked(uri ahptypes.URI, gen, attempt uint64) bool {
	if !cs.addBlockedQueued(uri, attempt) {
		return false
	}
	if cs.runnerBudget.releaseGeneration() != gen {
		cs.clearQueuedBlocked(uri, attempt)
		return true
	}
	return false
}

func (cs *Chats) addBlockedQueued(uri ahptypes.URI, attempt uint64) bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closing {
		return false
	}
	if attempt > cs.blockedQueued[uri] {
		cs.blockedQueued[uri] = attempt
	}
	return true
}

func (cs *Chats) clearQueuedBlocked(uri ahptypes.URI, attempt uint64) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cur, ok := cs.blockedQueued[uri]; ok && cur <= attempt {
		delete(cs.blockedQueued, uri)
	}
}

func (cs *Chats) scheduleBlockedQueued() {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closing || len(cs.blockedQueued) == 0 {
		return
	}
	cs.drainBlocked = true
	if cs.drainingQueued {
		return
	}
	cs.drainingQueued = true
	cs.tasks.Add(1)
	go cs.drainQueued()
}

func (cs *Chats) scheduleQueuedRetry(uri ahptypes.URI) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closing {
		return
	}
	cs.queuedRetries[uri] = struct{}{}
	if cs.drainingQueued {
		return
	}
	cs.drainingQueued = true
	cs.tasks.Add(1)
	go cs.drainQueued()
}

func (cs *Chats) takeQueuedWork() []ahptypes.URI {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	var uris []ahptypes.URI
	var seen map[ahptypes.URI]struct{}
	if len(cs.queuedRetries) > 0 {
		seen = make(map[ahptypes.URI]struct{}, len(cs.queuedRetries))
		for uri := range cs.queuedRetries {
			uris = append(uris, uri)
			seen[uri] = struct{}{}
		}
		cs.queuedRetries = make(map[ahptypes.URI]struct{})
	}
	if cs.drainBlocked {
		cs.drainBlocked = false
		for uri := range cs.blockedQueued {
			if _, ok := seen[uri]; !ok {
				uris = append(uris, uri)
			}
		}
		cs.blockedQueued = make(map[ahptypes.URI]uint64)
	}
	if len(uris) == 0 {
		cs.drainingQueued = false
		return nil
	}
	return uris
}

func (cs *Chats) drainQueued() {
	defer cs.tasks.Done()
	for {
		uris := cs.takeQueuedWork()
		if len(uris) == 0 {
			return
		}
		for _, uri := range uris {
			if r := cs.runner(uri); r != nil {
				cs.consumeQueued(r.ctx, uri)
			}
		}
	}
}

// agentsOf lists the backend's agents with what this host supports for them.
func agentsOf(b Backend) []ahptypes.AgentInfo {
	agents := b.Agents()
	for i := range agents {
		agents[i].Capabilities = &ahptypes.AgentCapabilities{
			MultipleChats: &ahptypes.MultipleChatsCapability{Fork: new(true), SideChat: new(true)},
		}
	}
	return agents
}

func (cs *Chats) Register(s *protocol.Server) {
	protocol.HandleQuery(s, "listSessions", protocol.Pure(cs.listSessions))
	protocol.HandleQuery(s, "resolveSessionConfig", protocol.Pure(cs.resolveSessionConfig))
	protocol.HandleQuery(s, "sessionConfigCompletions", protocol.Pure(cs.sessionConfigCompletions))
	protocol.HandleCommand(s, "createSession", cs.createSession)
	protocol.HandleCommand(s, "disposeSession", func(_ context.Context, p ahptypes.DisposeSessionParams) error {
		return cs.disposeSession(p.Channel)
	})
	protocol.HandleCommand(s, "createChat", cs.createChat)
	protocol.HandleCommand(s, "disposeChat", func(_ context.Context, p ahptypes.DisposeChatParams) error {
		return cs.disposeChat(p.Channel)
	})
	protocol.Handle(s, "moveChat", protocol.Pure(cs.moveChat))
	protocol.HandleQuery(s, "completions", protocol.Pure(cs.completions))
	protocol.HandleCommand(s, "fetchTurns", func(context.Context, ahptypes.FetchTurnsParams) error {
		// Snapshots hold every turn: no cursor is ever handed out.
		return protocol.InvalidParams("unknown cursor")
	})
	protocol.HandleCommand(s, "authenticate", func(_ context.Context, p ahptypes.AuthenticateParams) error {
		// No agent of this host declares protected resources.
		return protocol.InvalidParams("no protected resource %q", p.Resource)
	})
	cs.registerSessionActions(s)
	cs.registerChatActions(s)
	s.OnInitialize(func(r *ahptypes.InitializeResult) {
		r.DefaultDirectory = new(wire.FileURI(cs.workingDir))
		r.CompletionTriggerCharacters = []string{mentionTrigger}
	})
	// A client that left runs no more tools: its waiting calls fail.
	s.OnDisconnect(func(clientID string) {
		for _, session := range cs.store.removeActiveClient(clientID) {
			cs.applySession(session)
		}
	})
	s.OnClose(func(context.Context) { cs.close() })
}

// ChatSession returns the session a chat belongs to.
func (cs *Chats) ChatSession(chat ahptypes.URI) (ahptypes.URI, bool) {
	return cs.store.chatSession(chat)
}

// OnSessionDisposed runs fn with each session disposed of, once it is gone.
// Call it while the host is assembled.
func (cs *Chats) OnSessionDisposed(fn func(session ahptypes.URI)) {
	cs.disposed = append(cs.disposed, fn)
}
