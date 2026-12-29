// Package protocol is the Agent Host Protocol engine: JSON-RPC over
// WebSocket, channels whose state changes through the protocol's reducers
// in one order, subscriptions and reconnection. It knows no feature:
// features register the commands and client actions they handle.
package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"sync"

	"github.com/gorilla/websocket"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// Rule is how a client action is checked, and what it does once applied.
type Rule struct {
	// Validate runs under the hub lock with the action's channel. A nil
	// Validate accepts the action on any channel.
	Validate func(ch Channel) error
	// Effect runs once the action is applied and echoed, after the effects
	// of the actions the channel accepted before it.
	Effect func()
	// EffectBytes is the byte size of materialized data owned by Effect
	// beyond the received action payload.
	EffectBytes int64
	// EffectSize, if non-nil, runs read-only under the hub lock before
	// Validate to add channel-dependent bytes retained by Effect.
	EffectSize func(ch Channel) int64
}

// Reject is the rule of an action that is always refused.
func Reject(err error) Rule {
	return Rule{Validate: func(Channel) error { return err }}
}

type method struct {
	run func(ctx context.Context, params json.RawMessage) (any, error)
	// query marks a read-only method, which may run alongside others.
	query bool
}

type actionRule func(ctx context.Context, channel ahptypes.URI, action ahptypes.StateAction) Rule

// Server serves the commands and actions features register on a hub.
// Registration happens while the host is assembled, before it serves.
//
// A client's commands and actions run in the order they arrive, except
// queries, which run concurrently: a slow read never holds up what comes
// after it. A query sees every change requested before it, and may see
// changes requested after it.
type Server struct {
	hub          *Hub
	info         *ahptypes.Implementation
	methods      map[string]method
	rules        map[reflect.Type]actionRule
	initializers []func(*ahptypes.InitializeResult)
	closers      []func(context.Context)
	disconnects  []func(clientID string)

	mu    sync.Mutex
	conns map[*conn]struct{}
	// ids are the clients of initialized connections.
	ids map[*conn]string
	// served counts the connections still handling messages.
	served  sync.WaitGroup
	closing bool
}

func NewServer(info *ahptypes.Implementation) *Server {
	return &Server{
		hub:     newHub(),
		info:    info,
		methods: make(map[string]method),
		rules:   make(map[reflect.Type]actionRule),
		conns:   make(map[*conn]struct{}),
		ids:     make(map[*conn]string),
	}
}

func (s *Server) Hub() *Hub { return s.hub }

// Handle registers a command. ctx is the server's, which outlives the
// request, and carries the Caller.
func Handle[P, R any](s *Server, name string, run func(ctx context.Context, p P) (R, error)) {
	s.register(name, method{run: decoded(run)})
}

// HandleQuery registers a command that changes nothing, so may run
// concurrently with others. ctx is as in Handle.
func HandleQuery[P, R any](s *Server, name string, run func(ctx context.Context, p P) (R, error)) {
	s.register(name, method{run: decoded(run), query: true})
}

// HandleCommand registers a command whose result is null.
func HandleCommand[P any](s *Server, name string, run func(ctx context.Context, p P) error) {
	s.register(name, method{run: decoded(func(ctx context.Context, p P) (any, error) { return nil, run(ctx, p) })})
}

// Pure adapts a command that depends on its params only.
func Pure[P, R any](run func(P) (R, error)) func(context.Context, P) (R, error) {
	return func(_ context.Context, p P) (R, error) { return run(p) }
}

func decoded[P, R any](run func(ctx context.Context, p P) (R, error)) func(context.Context, json.RawMessage) (any, error) {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := decodeParams[P](raw)
		if err != nil {
			return nil, err
		}
		return run(ctx, p)
	}
}

func (s *Server) register(name string, m method) {
	if _, dup := s.methods[name]; dup {
		panic(fmt.Sprintf("AHP method %s registered twice", name))
	}
	s.methods[name] = m
}

// OnAction registers the rule of a client action type, such as
// *ahptypes.ChatTurnStartedAction. Actions with no rule are rejected.
// The rule is built before the hub lock is taken, with ctx as in Handle.
func OnAction[A any](s *Server, rule func(ctx context.Context, channel ahptypes.URI, a A) Rule) {
	key := reflect.TypeFor[A]()
	if _, dup := s.rules[key]; dup {
		panic(fmt.Sprintf("AHP action %s registered twice", key))
	}
	s.rules[key] = func(ctx context.Context, channel ahptypes.URI, action ahptypes.StateAction) Rule {
		return rule(ctx, channel, action.Value.(A))
	}
}

// OnInitialize adds to every initialize result. It runs under the hub
// lock and must not call the hub.
func (s *Server) OnInitialize(fill func(*ahptypes.InitializeResult)) {
	s.initializers = append(s.initializers, fill)
}

// OnDisconnect runs when a client's last connection ends, outside shutdown.
func (s *Server) OnDisconnect(fn func(clientID string)) {
	s.disconnects = append(s.disconnects, fn)
}

// OnClose runs at shutdown, after every client is disconnected, in the
// reverse order of registration.
func (s *Server) OnClose(fn func(ctx context.Context)) {
	s.closers = append(s.closers, fn)
}

type callerKey struct{}

// Caller is the ID of the client a command or action comes from.
func Caller(ctx context.Context) string {
	id, _ := ctx.Value(callerKey{}).(string)
	return id
}

// Handler upgrades every request to an AHP connection, served until ctx ends.
func (s *Server) Handler(ctx context.Context) http.Handler {
	// The default origin check refuses cross-site pages; other clients
	// send no Origin.
	upgrader := websocket.Upgrader{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		c := newConn(ws, s)
		if !s.addConn(c) {
			c.close()
			return
		}
		defer s.served.Done()
		c.serve(ctx)
		if id := s.removeConn(c); id != "" {
			for _, fn := range s.disconnects {
				fn(id)
			}
		}
	})
}

func (s *Server) addConn(c *conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	s.conns[c] = struct{}{}
	s.served.Add(1)
	return true
}

// identify records the client a connection serves.
func (s *Server) identify(c *conn, clientID string) {
	c.clientID, c.initialized = clientID, true
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids[c] = clientID
}

// removeConn forgets a connection. It returns its client when that client
// has no other connection left, outside shutdown.
func (s *Server) removeConn(c *conn) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, c)
	id := s.ids[c]
	delete(s.ids, c)
	if id == "" || s.closing {
		return ""
	}
	for _, other := range s.ids {
		if other == id {
			return ""
		}
	}
	return id
}

// Close disconnects every client and waits for what they asked to finish,
// closes the features, then releases what channels remain releasable. ctx
// bounds what features flush.
func (s *Server) Close(ctx context.Context) {
	s.mu.Lock()
	s.closing = true
	conns := s.conns
	s.conns = map[*conn]struct{}{}
	s.mu.Unlock()

	for c := range conns {
		c.close()
	}
	s.served.Wait()
	for _, fn := range slices.Backward(s.closers) {
		fn(ctx)
	}
	s.hub.releaseAll()
}

func (s *Server) handleRequest(ctx context.Context, c *conn, msg *rpcMessage) {
	if (msg.Method == "initialize" || msg.Method == "reconnect") && c.initialized {
		// A connection serves one client: its identity is what cleanup keys on.
		c.replyError(msg.ID, Errorf(ahptypes.ErrorCodeInvalidRequest, "the connection is already initialized"))
		return
	}
	switch msg.Method {
	case "initialize":
		s.initialize(c, msg)
		return
	case "reconnect":
		s.reconnect(c, msg)
		return
	case "ping":
		c.reply(msg.ID, nil)
		return
	}
	if !c.initialized {
		c.replyError(msg.ID, Errorf(ahptypes.ErrorCodeInvalidRequest, "initialize first"))
		return
	}
	if msg.Method == "subscribe" {
		// Answered under the hub lock, ahead of the channel's next actions.
		s.subscribe(c, msg)
		return
	}

	m, ok := s.methods[msg.Method]
	if !ok {
		slog.WarnContext(ctx, "Unsupported AHP method", "method", msg.Method, "client_id", c.clientID)
		c.replyError(msg.ID, Errorf(ahptypes.ErrorCodeMethodNotFound, "method %q is not supported by this host", msg.Method))
		return
	}
	ctx = context.WithValue(ctx, callerKey{}, c.clientID)
	answer := func() {
		result, err := m.run(ctx, msg.Params)
		if err != nil {
			c.replyError(msg.ID, err)
			return
		}
		c.reply(msg.ID, result)
	}
	if m.query {
		if !c.concurrently(answer) {
			c.replyError(msg.ID, Errorf(ahptypes.ErrorCodeInternalError, "too many requests in flight; retry once one completes"))
		}
		return
	}
	answer()
}

func (s *Server) handleNotification(ctx context.Context, c *conn, msg *rpcMessage) {
	if !c.initialized {
		return
	}
	switch msg.Method {
	case "unsubscribe":
		if p, err := decodeParams[ahptypes.UnsubscribeParams](msg.Params); err == nil {
			s.hub.unsubscribe(c, p.Channel)
		}
	case "dispatchAction":
		if p, err := decodeParams[ahptypes.DispatchActionParams](msg.Params); err == nil {
			s.dispatchAction(context.WithValue(ctx, callerKey{}, c.clientID), c, p, int64(len(msg.Params)))
		}
	}
}

// dispatchAction validates a client action, applies and echoes it, then
// carries out its effect. A rejected action is echoed with its reason and
// has no effect.
func (s *Server) dispatchAction(ctx context.Context, c *conn, p ahptypes.DispatchActionParams, actionBytes int64) {
	rule := s.rule(ctx, p.Channel, p.Action)
	origin := ahptypes.ActionOrigin{ClientId: c.clientID, ClientSeq: p.ClientSeq}
	effects, err := s.hub.dispatchClient(c, p.Channel, p.Action, origin, rule, actionBytes)
	if err != nil {
		if !errors.Is(err, ErrChannelNotFound) {
			slog.WarnContext(ctx, "Rejected AHP action", "action", actionType(p.Action), "channel", p.Channel, "client_id", c.clientID, "reason", err)
		}
		return
	}
	if effects != nil {
		effects.drain()
	}
}

func (s *Server) rule(ctx context.Context, channel ahptypes.URI, action ahptypes.StateAction) Rule {
	if action.Value != nil {
		if rule := s.rules[reflect.TypeOf(action.Value)]; rule != nil {
			return rule(ctx, channel, action)
		}
	}
	return Reject(fmt.Errorf("%s is not supported by this host", actionType(action)))
}

// actionType returns the wire type of an action, as sent.
func actionType(action ahptypes.StateAction) string {
	raw, err := action.MarshalJSON()
	if err != nil {
		return "unknown action"
	}
	var probe struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &probe) != nil || probe.Type == "" {
		return "unknown action"
	}
	return probe.Type
}

func (s *Server) initialize(c *conn, msg *rpcMessage) {
	p, err := decodeParams[ahptypes.InitializeParams](msg.Params)
	if err != nil {
		c.replyError(msg.ID, err)
		return
	}
	version, err := ahptypes.NegotiateProtocolVersion(p.ProtocolVersions)
	if err != nil || version == "" {
		c.replyError(msg.ID, &Error{
			Code:    ahptypes.ErrorCodeUnsupportedProtocolVersion,
			Message: "no supported protocol version offered",
			Data:    ahptypes.UnsupportedProtocolVersionErrorData{SupportedVersions: ahptypes.SupportedProtocolVersions()},
		})
		c.closeAfterFlush()
		return
	}
	if p.ClientId == "" {
		c.replyError(msg.ID, InvalidParams("clientId is required"))
		return
	}
	s.identify(c, p.ClientId)

	s.hub.subscribe(c, p.InitialSubscriptions, func(seq int64, snapshots []ahptypes.Snapshot) {
		result := ahptypes.InitializeResult{ProtocolVersion: version, ServerSeq: seq, ServerInfo: s.info, Snapshots: snapshots}
		for _, fill := range s.initializers {
			fill(&result)
		}
		c.reply(msg.ID, result)
	})
}

func (s *Server) reconnect(c *conn, msg *rpcMessage) {
	p, err := decodeParams[ahptypes.ReconnectParams](msg.Params)
	if err != nil {
		c.replyError(msg.ID, err)
		return
	}
	if p.ClientId == "" {
		c.replyError(msg.ID, InvalidParams("clientId is required"))
		return
	}
	s.identify(c, p.ClientId)

	// Windowed subscriptions are not offered: p.Windows is ignored, and so
	// left out of the result.
	s.hub.resume(c, p.LastSeenServerSeq, p.Subscriptions, func(replay []json.RawMessage, snapshots []ahptypes.Snapshot, missing []ahptypes.URI) {
		if replay != nil {
			c.reply(msg.ID, struct {
				Type    string            `json:"type"`
				Actions []json.RawMessage `json:"actions"`
				Missing []ahptypes.URI    `json:"missing"`
			}{"replay", replay, missing})
			return
		}
		c.reply(msg.ID, ahptypes.ReconnectResult{Value: &ahptypes.ReconnectSnapshotResult{Snapshots: snapshots}})
	})
}

func (s *Server) subscribe(c *conn, msg *rpcMessage) {
	// delivery, view and flowControl are hints: every update is sent as it
	// happens, with every retained turn.
	p, err := decodeParams[ahptypes.SubscribeParams](msg.Params)
	if err != nil {
		c.replyError(msg.ID, err)
		return
	}
	s.hub.subscribe(c, []ahptypes.URI{p.Channel}, func(_ int64, snapshots []ahptypes.Snapshot) {
		if len(snapshots) == 0 {
			c.replyError(msg.ID, Errorf(ahptypes.ErrorCodeNotFound, "no channel %s", p.Channel))
			return
		}
		c.reply(msg.ID, ahptypes.SubscribeResult{Snapshot: &snapshots[0]})
	})
}
