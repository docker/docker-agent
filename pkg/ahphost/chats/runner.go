package chats

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
	"uuid"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/protocol"
	"github.com/docker/docker-agent/pkg/ahphost/translate"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

var (
	errChatClosed    = errors.New("chat is closed")
	errSteerHandedIn = errors.New("the agent has already read this message")
)

// chatRunner runs a chat's work against its agent. Turns, resumes and
// truncations run in order on one worker, so a truncation lands between
// the turns around it. Cancellations, confirmations, answers and steering
// reach the running turn directly.
//
// It never calls the hub while holding mu: the hub calls into it, under
// its own lock, to validate client actions.
type chatRunner struct {
	// ctx is the chat's lifetime, for what the runtime asks of it outside
	// any turn.
	ctx context.Context //nolint:containedctx // the chat's lifetime
	uri ahptypes.URI
	// state identifies the chat channel this runner serves: once disposed
	// of, its URI may name another chat.
	state   *ahptypes.ChatState
	session ahptypes.URI
	chat    Conversation
	hub     *protocol.Hub
	now     func() time.Time
	// idle runs after each turn, to start the next queued message.
	idle func()
	// onConsumeSteer is an optional test hook run just before consumeSteer acquires the hub lock.
	onConsumeSteer func()

	wake chan struct{}
	stop chan struct{}

	mu sync.Mutex
	// spans locate completed turns in the history.
	spans map[string]turnSpan
	// runs are the turns started and not yet finished, by ID.
	runs   map[string]*turnRun
	active *turnRun
	// steers were handed to the running turn and not read yet, in order;
	// held ones wait for a turn to run.
	steers []steer
	held   []steer
	inputs map[string]*translate.Elicitation
	// clientCalls carries clients' results to the calls of their tools.
	clientCalls clientCalls
	// callIDs maps the AHP IDs of the running turn's tool calls to the
	// runtime's, which repeat within a turn.
	callIDs map[string]string
	queue   []func()
	closed  bool
}

type turnSpan struct{ start, end int }

type steer struct {
	id      string
	message *session.Message
}

type turnRun struct {
	id     string
	ctx    context.Context //nolint:containedctx // the turn's own lifetime, cancelled with it
	cancel context.CancelFunc
	// pending is the tool call the turn waits on a confirmation for.
	pending *pendingConfirmation
	// streaming marks a turn whose message is in the history: what is
	// steered to it comes after.
	streaming bool
	// cancelled marks a turn whose cancellation or truncation was accepted,
	// before its cancel effect runs.
	cancelled bool
}

type pendingConfirmation struct {
	toolCallID string
	toolName   string
}

func newChatRunner(ctx context.Context, state *ahptypes.ChatState, sessionURI ahptypes.URI, chat Conversation, hub *protocol.Hub, now func() time.Time, idle func()) *chatRunner {
	r := &chatRunner{
		ctx: ctx, uri: state.Resource, state: state, session: sessionURI, chat: chat, hub: hub, now: now, idle: idle,
		wake: make(chan struct{}, 1), stop: make(chan struct{}),
		spans: make(map[string]turnSpan), runs: make(map[string]*turnRun), inputs: make(map[string]*translate.Elicitation),
		callIDs: make(map[string]string),
	}
	chat.OnElicitation(r.onElicitation)
	go r.work()
	return r
}

// work runs the queued work in order until the runner closes.
func (r *chatRunner) work() {
	defer close(r.stop)
	for {
		r.mu.Lock()
		if len(r.queue) == 0 {
			closed := r.closed
			r.mu.Unlock()
			if closed {
				return
			}
			<-r.wake
			continue
		}
		op := r.queue[0]
		r.queue = r.queue[1:]
		r.mu.Unlock()
		op()
	}
}

// enqueue adds work after what is already queued.
func (r *chatRunner) enqueue(op func()) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return errChatClosed
	}
	r.queue = append(r.queue, op)
	r.signal()
	return nil
}

func (r *chatRunner) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// start runs a turn with a new user message, on model, or the agent's own
// model when it is empty: a selection lasts one turn.
func (r *chatRunner) start(ctx context.Context, turnID string, prompt *session.Message, model string, startedAt time.Time) error {
	run := r.newRun(ctx, turnID)
	return r.enqueue(func() {
		r.execute(run, startedAt, false, func(ctx context.Context) <-chan runtime.Event {
			if err := r.chat.SetModel(ctx, model); err != nil {
				// Not resumable: the prompt never reached the history.
				return failedTurn(errorCodeModelSwitch, fmt.Errorf("switch to model %q: %w", model, err))
			}
			return r.chat.Run(ctx, prompt)
		})
	})
}

// errorCodeModelSwitch fails a turn whose model could not be switched to.
const errorCodeModelSwitch = "model_switch_failed"

// failedTurn is the stream of a turn that fails before it runs.
func failedTurn(code string, err error) <-chan runtime.Event {
	events := make(chan runtime.Event, 1)
	events <- runtime.ErrorWithCode(code, err.Error())
	close(events)
	return events
}

// resume runs a failed turn again, on the history as it is.
func (r *chatRunner) resume(ctx context.Context, turnID string) error {
	run := r.newRun(ctx, turnID)
	return r.enqueue(func() {
		r.execute(run, r.now(), true, r.chat.Continue)
	})
}

// newRun registers a run of a turn the chat state has started. A cancel
// or truncation applied before it was registered found no run to stop, so
// the run then checks that its turn is still the active one.
func (r *chatRunner) newRun(ctx context.Context, turnID string) *turnRun {
	runCtx, cancel := context.WithCancel(ctx)
	run := &turnRun{id: turnID, ctx: runCtx, cancel: cancel}
	r.mu.Lock()
	r.runs[turnID] = run
	r.mu.Unlock()
	if !r.turnActive(turnID) {
		cancel()
	}
	return run
}

func (r *chatRunner) turnActive(turnID string) bool {
	active := false
	r.hub.Do(func(tx *protocol.Tx) {
		if c := r.channel(tx); c != nil {
			active = c.state.ActiveTurn != nil && c.state.ActiveTurn.Id == turnID
		}
	})
	return active
}

// channel is the chat channel of this runner, or nil once disposed of.
func (r *chatRunner) channel(tx *protocol.Tx) *chatChannel {
	if c := chatOf(tx, r.uri); c != nil && c.state == r.state {
		return c
	}
	return nil
}

// publish dispatches actions on the chat's channels while it has them.
func (r *chatRunner) publish(channel ahptypes.URI, actions ...ahptypes.StateAction) {
	r.hub.Do(func(tx *protocol.Tx) {
		if r.channel(tx) == nil {
			return
		}
		for _, action := range actions {
			tx.Dispatch(channel, action)
		}
	})
}

func (r *chatRunner) execute(run *turnRun, startedAt time.Time, resuming bool, stream func(context.Context) <-chan runtime.Event) {
	defer run.cancel()
	// A resumed turn goes on from when it started, and what it used.
	var used *ahptypes.UsageInfo
	if resuming {
		r.hub.Do(func(tx *protocol.Tx) {
			if c := r.channel(tx); c != nil && c.state.ActiveTurn != nil && c.state.ActiveTurn.Id == run.id {
				if t, err := time.Parse(time.RFC3339, c.state.ActiveTurn.StartedAt); err == nil {
					startedAt = t
				}
				used = c.state.ActiveTurn.Usage
			}
		})
	}
	tr := translate.NewTurn(run.id, startedAt, r.now, resuming)
	if used != nil {
		tr.CarryUsage(*used)
	}

	start := r.chat.Position()
	if span, ok := r.span(run.id); ok && resuming {
		start = span.start
	}
	// A turn cancelled before it ran is still a turn to truncate at: it
	// spans nothing.
	if run.ctx.Err() == nil {
		// Active before it streams: the agent may ask a question at once.
		r.activate(run)
		events := stream(run.ctx)
		r.begin(run)
		for event := range events {
			actions := tr.Translate(event)
			// Before the actions are published: clients may answer at once.
			r.observe(run, event, tr)
			r.publish(r.uri, actions...)
		}
		r.mu.Lock()
		run.streaming = false
		r.mu.Unlock()
	}
	r.mu.Lock()
	r.spans[run.id] = turnSpan{start: start, end: r.chat.Position()}
	r.mu.Unlock()
	// A turn the client cancelled or truncated away has already ended:
	// these are no-ops then.
	r.publish(r.uri, tr.Finish(run.ctx.Err() != nil)...)
	r.end(run)
	if r.idle != nil {
		r.idle()
	}
}

// activate makes run the active turn, whose questions the chat shows.
func (r *chatRunner) activate(run *turnRun) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active = run
}

// begin hands the active turn the held steers. The user message is in
// the history by now, so they follow it.
func (r *chatRunner) begin(run *turnRun) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run.streaming = true
	r.deliverSteersLocked()
}

// end retires run. Steers it did not read wait for the next turn, steers
// it read without an event leave the pending list, and unanswered questions
// are declined.
func (r *chatRunner) end(run *turnRun) {
	var inputs map[string]*translate.Elicitation
	r.hub.Do(func(tx *protocol.Tx) {
		var consumed []string
		r.mu.Lock()
		// A resume may have registered the turn again already.
		if r.runs[run.id] == run {
			delete(r.runs, run.id)
		}
		if r.active == run {
			r.active = nil
			clear(r.callIDs)
		}
		var unread []steer
		for _, s := range r.steers {
			if r.chat.CancelSteer(context.WithoutCancel(run.ctx), s.id) {
				unread = append(unread, s)
			} else {
				consumed = append(consumed, s.id)
			}
		}
		r.held = append(unread, r.held...)
		r.steers = nil
		inputs = r.inputs
		r.inputs = make(map[string]*translate.Elicitation)
		r.mu.Unlock()

		if r.channel(tx) == nil {
			return
		}
		for _, id := range consumed {
			tx.Dispatch(r.uri, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
				Type: ahptypes.ActionTypeChatPendingMessageRemoved, Kind: ahptypes.PendingMessageKindSteering, Id: id,
			}})
		}
	})

	for _, in := range inputs {
		_ = r.chat.AnswerElicitation(context.WithoutCancel(run.ctx), in.ElicitationID, tools.ElicitationActionDecline, nil)
	}
}

// observe handles what events mean beyond their chat actions.
func (r *chatRunner) observe(run *turnRun, event runtime.Event, tr *translate.Turn) {
	switch e := event.(type) {
	case *runtime.PartialToolCallEvent:
		r.mapCall(tr, e.AgentName, e.ToolCall.ID)
	case *runtime.ToolCallEvent:
		r.mapCall(tr, e.AgentName, e.ToolCall.ID)
	case *runtime.ToolCallConfirmationEvent:
		r.mapCall(tr, e.AgentName, e.ToolCall.ID)
		r.mu.Lock()
		run.pending = &pendingConfirmation{toolCallID: e.ToolCall.ID, toolName: e.ToolCall.Function.Name}
		r.mu.Unlock()
	case *runtime.UserMessageEvent:
		if r.consumeSteer(e.QueuedMessageID) {
			r.deliverSteers()
		}
	case *runtime.SessionTitleEvent:
		if e.Title != "" {
			r.publish(r.session, ahptypes.StateAction{Value: &ahptypes.SessionTitleChangedAction{
				Type: ahptypes.ActionTypeSessionTitleChanged, Title: e.Title,
			}})
		}
	}
}

// consumeSteer pops a read steer and removes it from the chat's pending
// list atomically under the hub lock.
func (r *chatRunner) consumeSteer(id string) bool {
	if id == "" {
		return false
	}
	if r.onConsumeSteer != nil {
		r.onConsumeSteer()
	}
	consumed := false
	r.hub.Do(func(tx *protocol.Tx) {
		if r.channel(tx) == nil {
			return
		}
		if !r.readSteer(id) {
			return
		}
		tx.Dispatch(r.uri, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
			Type: ahptypes.ActionTypeChatPendingMessageRemoved, Kind: ahptypes.PendingMessageKindSteering, Id: id,
		}})
		consumed = true
	})
	return consumed
}

// readSteer matches a steered message the agent read by its handoff ID.
func (r *chatRunner) readSteer(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, s := range r.steers {
		if s.id == id {
			r.steers = append(r.steers[:i:i], r.steers[i+1:]...)
			return true
		}
	}
	return false
}

func (r *chatRunner) span(turnID string) (turnSpan, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	span, ok := r.spans[turnID]
	return span, ok
}

// cancel stops a turn, running or waiting to run.
func (r *chatRunner) cancel(turnID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run := r.runs[turnID]; run != nil {
		run.cancelled = true
		run.cancel()
	}
}

// markCancelled stops new steers from reaching turnID before its cancel effect runs.
func (r *chatRunner) markCancelled(turnID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run := r.runs[turnID]; run != nil {
		run.cancelled = true
	}
}

// markAllCancelled stops new steers from reaching any running turn before a truncation effect runs.
func (r *chatRunner) markAllCancelled() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, run := range r.runs {
		run.cancelled = true
	}
}

// truncate drops the history after turnID, or all of it. Every turn
// started before is stopped: the truncation drops them.
func (r *chatRunner) truncate(turnID *string) error {
	r.mu.Lock()
	for _, run := range r.runs {
		run.cancel()
	}
	r.mu.Unlock()
	return r.enqueue(func() {
		position := 0
		if turnID != nil {
			span, ok := r.span(*turnID)
			if !ok {
				slog.Warn("Truncating an AHP chat at an unknown turn", "chat", r.uri, "turn_id", *turnID)
				return
			}
			position = span.end
		}
		if err := r.chat.Truncate(position); err != nil {
			slog.Error("Failed to truncate AHP chat", "chat", r.uri, "error", err)
			return
		}
		r.forgetSpansAfter(position)
	})
}

// forgetSpansAfter drops the spans of the turns a truncation cut.
func (r *chatRunner) forgetSpansAfter(position int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, span := range r.spans {
		if span.end > position {
			delete(r.spans, id)
		}
	}
}

// branchPoint is where a fork or side chat of turnID copies the history
// up to: the end of a completed turn, or the current history of the
// running one.
func (r *chatRunner) branchPoint(turnID string) (int, bool) {
	if span, ok := r.span(turnID); ok {
		return span.end, true
	}
	r.mu.Lock()
	running := r.active != nil && r.active.id == turnID
	r.mu.Unlock()
	if running {
		return r.chat.Position(), true
	}
	return 0, false
}

// branch starts a conversation on this chat's history up to position.
// Spans of the turns it keeps come along.
func (r *chatRunner) branch(ctx context.Context, position int, note string) (Conversation, map[string]turnSpan, error) {
	chat, err := r.chat.Branch(ctx, position, note)
	if err != nil {
		return nil, nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	spans := make(map[string]turnSpan)
	for id, span := range r.spans {
		if span.end <= position {
			spans[id] = span
		}
	}
	return chat, spans, nil
}

// mapCall records the AHP ID of an agent's invocation with a runtime call ID.
func (r *chatRunner) mapCall(tr *translate.Turn, agent, runtimeID string) {
	if id, ok := tr.CallID(agent, runtimeID); ok {
		r.mu.Lock()
		r.callIDs[id] = runtimeID
		r.mu.Unlock()
	}
}

// runtimeCallID is the runtime's ID of the call with an AHP ID.
func (r *chatRunner) runtimeCallID(id string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	runtimeID, ok := r.callIDs[id]
	return runtimeID, ok
}

// completeClientCall hands a client's result to the call of its tool.
func (r *chatRunner) completeClientCall(id string, result *tools.ToolCallResult) {
	if runtimeID, ok := r.runtimeCallID(id); ok {
		r.clientCalls.deliver(runtimeID, result)
	}
}

// confirm answers the confirmation the turn waits for.
func (r *chatRunner) confirm(ctx context.Context, a *ahptypes.ChatToolCallConfirmedAction) bool {
	runtimeID, _ := r.runtimeCallID(a.ToolCallId)
	r.mu.Lock()
	run := r.active
	if run == nil || run.id != a.TurnId || run.pending == nil || run.pending.toolCallID != runtimeID {
		r.mu.Unlock()
		return false
	}
	pending := run.pending
	run.pending = nil
	r.mu.Unlock()

	r.chat.Resume(ctx, translate.Resume(a, pending.toolName))
	return true
}

// sameSteer reports whether id is tracked with the same materialized message.
func (r *chatRunner) sameSteer(id string, message *session.Message) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.held {
		if s.id == id {
			return equalSessionMessage(s.message, message)
		}
	}
	for _, s := range r.steers {
		if s.id == id {
			return equalSessionMessage(s.message, message)
		}
	}
	return false
}

// stageSteer records or replaces a steering submission while validated under
// the hub lock. Handoff to the runtime happens in deliverSteers outside it.
func (r *chatRunner) stageSteer(id string, message *session.Message, replacing bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, s := range r.held {
		if s.id == id {
			r.held[i].message = message
			return nil
		}
	}
	for i, s := range r.steers {
		if s.id == id {
			if !r.chat.CancelSteer(r.ctx, id) {
				return errSteerHandedIn
			}
			r.steers = append(r.steers[:i:i], r.steers[i+1:]...)
			r.held = append(r.held, steer{id: id, message: message})
			return nil
		}
	}
	if replacing {
		return errSteerHandedIn
	}
	r.held = append(r.held, steer{id: id, message: message})
	return nil
}

// deliverSteers hands staged steers to the active streaming turn.
func (r *chatRunner) deliverSteers() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deliverSteersLocked()
}

func (r *chatRunner) deliverSteersLocked() {
	if r.active == nil || !r.active.streaming || r.active.cancelled || r.active.ctx.Err() != nil || len(r.held) == 0 {
		return
	}
	held := r.held
	r.held = nil
	for i, s := range held {
		if err := r.chat.Steer(r.active.ctx, s.id, s.message); err != nil {
			r.held = append(r.held, held[i:]...)
			return
		}
		r.steers = append(r.steers, s)
	}
}

// withdrawSteer takes back a steered message, which fails once the agent
// has read it.
func (r *chatRunner) withdrawSteer(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, s := range r.held {
		if s.id == id {
			r.held = append(r.held[:i:i], r.held[i+1:]...)
			return nil
		}
	}
	for i, s := range r.steers {
		if s.id == id {
			if !r.chat.CancelSteer(r.ctx, id) {
				return errSteerHandedIn
			}
			r.steers = append(r.steers[:i:i], r.steers[i+1:]...)
			return nil
		}
	}
	return errSteerHandedIn
}

// newTurnID names a turn the host starts.
func newTurnID() string { return uuid.NewV4().String() }

// close cancels every turn, waits for the worker, and releases the agent.
func (r *chatRunner) close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		<-r.stop
		return
	}
	r.closed = true
	for _, run := range r.runs {
		run.cancel()
	}
	r.signal()
	r.mu.Unlock()
	<-r.stop
	if err := r.chat.Close(context.WithoutCancel(r.ctx)); err != nil {
		slog.Warn("Failed to close AHP chat runtime", "chat", r.uri, "error", err)
	}
}
