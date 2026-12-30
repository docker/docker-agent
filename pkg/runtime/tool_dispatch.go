package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"uuid"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/permissions"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/handoff"
	"github.com/docker/docker-agent/pkg/tools/builtin/modelpicker"
	"github.com/docker/docker-agent/pkg/tools/builtin/skills"
	"github.com/docker/docker-agent/pkg/tools/builtin/think"
	"github.com/docker/docker-agent/pkg/tools/builtin/todo"
	todotypes "github.com/docker/docker-agent/pkg/tools/builtin/todo/types"
	"github.com/docker/docker-agent/pkg/tools/builtin/transfertask"
)

// recallGenerationKey is keyed by runtime: a background task's context carries
// its own runtime's generation beside that of the runtime that dispatched it.
type recallGenerationKey struct{ r *LocalRuntime }

func (r *LocalRuntime) withRecallGeneration(ctx context.Context, gen uint64) context.Context {
	return context.WithValue(ctx, recallGenerationKey{r}, gen)
}

// recallGenerationFrom returns the generation of r's conversation that ctx was
// dispatched from, which may have been retired since. It is the current one
// when ctx comes from none of r's streams.
func (r *LocalRuntime) recallGenerationFrom(ctx context.Context) uint64 {
	if gen, ok := ctx.Value(recallGenerationKey{r}).(uint64); ok {
		return gen
	}
	return r.recallGeneration.Load()
}

// processToolCalls builds a per-batch [toolexec.Dispatcher] and delegates
// the per-call orchestration to it. The dispatcher owns the approval flow,
// hook dispatch, tracing, telemetry, and event emission; this file only
// supplies the runtime-side adapters that bridge them to the runtime's
// EventSink.
//
// The dispatcher is constructed per call (cheap: a struct literal plus a
// small handler-binding map) so its handlers and emitter capture this
// RunStream's EventSink.
//
// Returns (stopRun, message) when a post_tool_use hook signalled a
// terminating verdict during this batch, or when evaluator spend during the
// batch exceeded the budget; the run loop then fans out the
// standard Error / notification / on_error stanzas before exiting.
// (false, "") in every other path — including user cancellation, which
// halts the *batch* but keeps the loop alive so the synthesised tool
// error responses can be sent back to the model on the next turn.
func (r *LocalRuntime) processToolCalls(ctx context.Context, sess *session.Session, caller *agent.Agent, calls []tools.ToolCall, agentTools []tools.Tool, events EventSink, journal toolexec.Journal) (stopRun bool, stopMessage string) {
	r.ensureBudgetFor(ctx)
	accounting := &evaluatorAccounting{r: r, sess: sess, a: caller, events: events}
	ctx = context.WithValue(ctx, evaluatorAccountingKey{}, accounting)

	// Bind r.toolMap handlers (session context, background agents) to the
	// current EventSink: they take an EventSink, toolexec.ToolHandler
	// doesn't. Caller-bound handlers (transfer_task, handoff, ...) are added
	// below.
	handlers := make(map[string]toolexec.ToolHandler, len(r.toolMap)+5)
	for name, h := range r.toolMap {
		handlers[name] = func(ctx context.Context, sess *session.Session, tc tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
			return h(ctx, sess, tc, events, rt)
		}
	}

	handlers[modelpicker.ToolNameChangeModel] = func(ctx context.Context, sess *session.Session, tc tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
		return r.handleChangeModel(ctx, sess, caller, tc, events)
	}
	handlers[modelpicker.ToolNameRevertModel] = func(ctx context.Context, sess *session.Session, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
		return r.handleRevertModel(ctx, sess, caller, events)
	}
	handlers[transfertask.ToolNameTransferTask] = func(ctx context.Context, sess *session.Session, tc tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
		return r.delegation.handleTaskTransfer(ctx, sess, tc, events, caller)
	}
	handlers[handoff.ToolNameHandoff] = func(ctx context.Context, sess *session.Session, tc tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
		return r.delegation.handleHandoff(ctx, sess, tc, events, caller)
	}
	handlers[skills.ToolNameRunSkill] = func(ctx context.Context, sess *session.Session, tc tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
		return r.handleRunSkill(ctx, sess, tc, events, rt, caller)
	}

	call := modelSwitchCallFrom(ctx)
	var detached bool
	if rec := runRecordFrom(ctx); rec != nil {
		call = modelSwitchCall{rec: rec}
	} else if call.id == "" && r.root().runs != nil && sess.IsSubSession() {
		call = modelSwitchCall{sessionID: sess.ID}
		detached = true
	}
	if (call.rec != nil || detached) && call.id == "" {
		for name, h := range handlers {
			handlers[name] = func(ctx context.Context, sess *session.Session, tc tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
				current := call
				current.id = tc.ID
				return h(context.WithValue(ctx, modelSwitchCallKey{}, current), sess, tc, rt)
			}
		}
	}

	d := r.toolDispatcher(caller, events)
	d.AppendThought = r.thoughtAppender(ctx, sess, caller)
	d.TodoLists = r.todoLists(ctx, sess, caller)
	d.Handlers = handlers
	d.Journal = journal
	recallGen := r.recallGenerationFrom(ctx)
	d.Recall = func(ctx context.Context, _ *session.Session, _ *agent.Agent, message string) error {
		return r.recallForGeneration(ctx, QueuedMessage{Content: message}, recallGen)
	}
	stopRun, stopMessage = d.Process(ctx, sess, calls, agentTools, &sinkEmitter{r: r, events: events, session: sess, caller: caller, detached: detached})
	if accounting.used {
		if breach := r.budgetFor(ctx).exceededFor(caller.Name()); breach != nil {
			return true, breach.Message()
		}
	}
	return stopRun, stopMessage
}

func (r *LocalRuntime) toolDispatcher(caller *agent.Agent, events EventSink) *toolexec.Dispatcher {
	return &toolexec.Dispatcher{
		Tracer:              r.tracer,
		Hooks:               &hookDispatcher{hooks: &r.hooks, events: events},
		Resume:              r.control.resumeChan,
		PrepareConfirmation: r.control.armResume,
		AgentFor:            func(*session.Session) *agent.Agent { return caller },
		Permissions:         r.permissionCheckers,
		Approval:            r.toolApproval,
	}
}

// permissionCheckers returns the ordered list of permission checkers to
// evaluate (session-level first, then team-level). The tiers matter:
// session ask rules beat every safety mode, team ask rules yield to
// Balanced/Restricted/Autonomous — see [toolexec.Decide].
func (r *LocalRuntime) permissionCheckers(sess *session.Session) []toolexec.NamedChecker {
	var checkers []toolexec.NamedChecker
	if perms := sess.ClonePermissions(); perms != nil {
		checkers = append(checkers, toolexec.NamedChecker{
			Checker: permissions.NewChecker(&latest.PermissionsConfig{
				Allow: perms.Allow,
				Ask:   perms.Ask,
				Deny:  perms.Deny,
			}),
			Source: "session permissions",
			Tier:   toolexec.TierSession,
		})
	}
	if tc := r.team.Permissions(); tc != nil {
		checkers = append(checkers, toolexec.NamedChecker{
			Checker: tc,
			Source:  "permissions configuration",
			Tier:    toolexec.TierTeam,
		})
	}
	return checkers
}

// sinkEmitter adapts an [EventSink] into a [toolexec.Emitter]. It's the
// only place where the dispatcher's typed event surface meets the
// runtime's EventSink; new dispatcher events grow this type in
// lockstep with the [toolexec.Emitter] interface.
type sinkEmitter struct {
	session  *session.Session
	caller   *agent.Agent
	r        *LocalRuntime
	events   EventSink
	detached bool
}

func (e *sinkEmitter) EmitToolCall(toolCall tools.ToolCall, tool tools.Tool, agentName string) {
	e.events.Emit(ToolCall(toolCall, tool, agentName))
}

func (e *sinkEmitter) EmitToolCallOutput(toolCallID string, tool tools.Tool, output, agentName string) {
	e.events.Emit(ToolCallOutput(toolCallID, tool, output, agentName))
}

func (e *sinkEmitter) EmitToolCallResponse(toolCallID string, tool tools.Tool, result *tools.ToolCallResult, output, agentName string) {
	var app *MCPAppEvent
	if result != nil && result.MCPApp != nil {
		if e.r.apps != nil && e.session != nil && !e.session.IsSubSession() && !e.session.NonInteractive && !e.r.delegation.isBackground() && result.MCPApp.Source != nil {
			app = e.r.apps.register(e.session, e.caller, toolCallID, result.MCPApp)
		}
		public := *result
		public.MCPApp = nil
		result = &public
	}
	e.events.Emit(ToolCallResponse(toolCallID, tool, result, output, agentName))
	if app != nil {
		e.events.Emit(app)
	}
}

func (e *sinkEmitter) EmitToolCallConfirmation(toolCall tools.ToolCall, tool tools.Tool, agentName string, metadata map[string]string) {
	e.events.Emit(ToolCallConfirmation(toolCall, tool, agentName, metadata))
}

func (e *sinkEmitter) EmitHookBlocked(toolCall tools.ToolCall, tool tools.Tool, message, agentName string) {
	e.events.Emit(HookBlocked(toolCall, tool, message, agentName))
}

func (e *sinkEmitter) AddMessage(ctx context.Context, sess *session.Session, msg *session.Message, agentName string) {
	e.r.addMessage(ctx, sess, msg, agentName, e.events)
	if callID := msg.Message.ToolCallID; e.detached && callID != "" && ctx.Err() == nil {
		root := e.r.root()
		root.modelSwitchMu.Lock()
		defer root.modelSwitchMu.Unlock()
		root.settleModelSwitches(sess.Root().ID, modelSwitchCall{sessionID: sess.ID, id: callID})
	}
}

// hookDispatcher adapts the runtime's per-agent [hooks.Executor] machinery
// into the small [toolexec.HookDispatcher] interface. The EventSink
// is captured here so [hookRunner.dispatch] can surface SystemMessage
// as a Warning event during dispatch.
type hookDispatcher struct {
	hooks  *hookRunner
	events EventSink
}

func (h *hookDispatcher) Dispatch(ctx context.Context, a *agent.Agent, event hooks.EventType, in *hooks.Input) *hooks.Result {
	return h.hooks.dispatch(ctx, a, event, in, h.events)
}

// DispatchQuiet is Dispatch for a call whose input no event carries: its
// events leave out the hooks' messages, errors and warnings, which may quote it.
func (h *hookDispatcher) DispatchQuiet(ctx context.Context, a *agent.Agent, event hooks.EventType, in *hooks.Input) *hooks.Result {
	if h.events == nil {
		return h.hooks.dispatch(ctx, a, event, in, nil)
	}
	return h.hooks.dispatch(ctx, a, event, in, EventSinkFunc(func(e Event) {
		switch e := e.(type) {
		case *HookFinishedEvent:
			quiet := *e
			quiet.Message, quiet.Error = "", ""
			h.events.Emit(&quiet)
		case *WarningEvent:
		default:
			h.events.Emit(e)
		}
	}))
}

func (h *hookDispatcher) NotifyUserInput(ctx context.Context, a *agent.Agent, sessionID, label string) {
	h.hooks.onUserInput(ctx, a, sessionID, label)
}

func (h *hookDispatcher) NotifyApprovalDecision(ctx context.Context, sess *session.Session, a *agent.Agent, tc tools.ToolCall, decision, source, safetyLabel string) {
	h.hooks.onToolApprovalDecision(ctx, sess, a, tc, decision, source, safetyLabel)
}

// addMessage appends msg to sess, stores it and emits MessageAdded.
func (r *LocalRuntime) addMessage(ctx context.Context, sess *session.Session, msg *session.Message, agentName string, events EventSink) {
	sess.AddMessage(msg)
	r.storeMessage(ctx, sess, msg)
	events.Emit(MessageAdded(sess.ID, msg, agentName))
}

// addAgentMessage records a chat message of a in the session, storing it in
// place of the draft it streamed into, if any. Used for messages the runtime
// records outside the dispatcher (assistant turns, stop messages, cached and
// harness responses, structured-output results).
func (r *LocalRuntime) addAgentMessage(ctx context.Context, sess *session.Session, a *agent.Agent, draft *answerDraft, msg *chat.Message, events EventSink) {
	// Synthetic answers have no streaming phase; announce their text on the wire too.
	synthetic := msg.Role == chat.MessageRoleAssistant && msg.MessageID == ""
	if synthetic {
		msg.MessageID = uuid.NewV4().String()
	}
	agentMsg := session.NewAgentMessage(a.Name(), msg)
	sess.AddMessage(agentMsg)
	r.storeAnswer(ctx, sess, draft, agentMsg)
	if synthetic && msg.Content != "" {
		events.Emit(AgentChoice(a.Name(), sess.ID, chat.VisibleAssistantContent(msg.Content), msg.MessageID))
	}
	events.Emit(MessageAdded(sess.ID, agentMsg, a.Name()))
}

// scratchpadRootKey carries this stream's immutable lineage, never telemetry baggage.
type scratchpadRootKey struct{}

func thinkOwners(caller *agent.Agent, extras []tools.ToolSet) map[*think.ToolSet]string {
	return toolsetOwners[*think.ToolSet](caller, extras)
}

// toolsetOwners keys each T among the caller's and the session's extra
// toolsets by its position among them.
func toolsetOwners[T comparable](caller *agent.Agent, extras []tools.ToolSet) map[T]string {
	owners := make(map[T]string)
	for category, sets := range [][]tools.ToolSet{caller.ToolSets(), extras} {
		prefix := "cfg"
		if category == 1 {
			prefix = "extra"
		}
		ordinal := 0
		for _, ts := range sets {
			tools.Walk(ts, func(ts tools.ToolSet) bool {
				if owner, ok := ts.(T); ok {
					if _, seen := owners[owner]; !seen {
						owners[owner] = fmt.Sprintf("%s:%d", prefix, ordinal)
						ordinal++
					}
				}
				return true
			})
		}
	}
	return owners
}

func (r *LocalRuntime) thoughtAppender(streamCtx context.Context, sess *session.Session, caller *agent.Agent) func(context.Context, any, string) ([]string, error) {
	owners := thinkOwners(caller, sess.ExtraToolSets)
	store, supported := r.sessionStore.(session.ThinkScratchpadStore)
	var root string
	var rootErr error
	if len(owners) != 0 && supported {
		root, rootErr = r.thoughtRoot(streamCtx, sess)
	}
	return func(ctx context.Context, owner any, thought string) ([]string, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ts, ok := owner.(*think.ToolSet)
		if !ok {
			return nil, errors.New("unknown think scratchpad owner")
		}
		key, ok := owners[ts]
		if !ok {
			return nil, errors.New("unknown think scratchpad owner")
		}
		if !supported {
			return nil, errors.New("session store does not support think scratchpads")
		}
		if rootErr != nil {
			return nil, rootErr
		}
		return store.AppendThought(ctx, root, session.ScratchpadKey{SessionID: sess.ID, AgentName: caller.Name(), ToolsetKey: key}, thought)
	}
}

func (r *LocalRuntime) thoughtRoot(ctx context.Context, sess *session.Session) (string, error) {
	return r.stateRoot(ctx, sess, "think", session.ErrScratchpadOwner)
}

// stateRoot resolves the persisted root session that owns the conversation
// state a toolset keeps for sess.
func (r *LocalRuntime) stateRoot(ctx context.Context, sess *session.Session, kind string, errOwner error) (string, error) {
	root, _ := ctx.Value(scratchpadRootKey{}).(string)
	// Resumed children and their descendants may inherit an intermediate ancestor.
	// Resolve stored ancestry once per batch, never from a mutable live registry.
	if sess.ParentID == "" {
		root = sess.ID
	} else {
		if root == "" {
			root = sess.ParentID
		}
		seen := make(map[string]bool)
		for {
			if seen[root] {
				return "", errOwner
			}
			seen[root] = true
			parent, err := r.sessionStore.GetSession(ctx, root)
			if err != nil {
				return "", fmt.Errorf("resolve %s root: %w", kind, err)
			}
			if parent.ParentID == "" {
				break
			}
			root = parent.ParentID
		}
	}
	// Delegated children need not have the protocol origin of their root.
	if root == sess.ID {
		if _, err := r.sessionStore.GetSessionByOrigin(ctx, root, sess.Origin); err != nil {
			return "", fmt.Errorf("%s root unavailable: %w", kind, err)
		}
	}
	return root, nil
}

// todoLists binds the caller's todo toolsets to the conversation's lists, or
// returns nil when the session store cannot keep them.
func (r *LocalRuntime) todoLists(streamCtx context.Context, sess *session.Session, caller *agent.Agent) todotypes.ConversationLists {
	if !todo.ConversationListsEnabled {
		return nil
	}
	lineage, _ := streamCtx.Value(scratchpadRootKey{}).(string)
	return r.bindTodoLists(sess, caller, func(ctx context.Context) (string, error) {
		return r.stateRoot(context.WithValue(ctx, scratchpadRootKey{}, lineage), sess, "todo", session.ErrTodoListOwner)
	}, nil)
}

// bindTodoLists binds caller's todo toolsets to sess's lists. storeSession, when
// set, stores a session that no turn has stored before its first list change.
func (r *LocalRuntime) bindTodoLists(sess *session.Session, caller *agent.Agent, resolveRoot func(context.Context) (string, error), storeSession func(context.Context) error) todotypes.ConversationLists {
	store, supported := r.sessionStore.(session.TodoListStore)
	if !supported {
		return nil
	}
	all := toolsetOwners[*todo.ToolSet](caller, sess.ExtraToolSets)
	owners := make(map[*todo.ToolSet]string, len(all))
	for ts, key := range all {
		if !ts.KeepsOwnList() {
			owners[ts] = key
		}
	}
	if len(owners) == 0 {
		return nil
	}
	return &conversationTodoLists{
		store:        store,
		owners:       owners,
		sessionID:    sess.ID,
		agentName:    caller.Name(),
		resolveRoot:  resolveRoot,
		storeSession: storeSession,
		seed: sync.OnceValue(func() todotypes.List {
			// A recorded result does not say which toolset, shared ones
			// included, it came from.
			if len(all) != 1 {
				return todotypes.List{}
			}
			return todoListFromHistory(sess, caller.Name())
		}),
	}
}

type conversationTodoLists struct {
	store        session.TodoListStore
	owners       map[*todo.ToolSet]string
	sessionID    string
	agentName    string
	resolveRoot  func(context.Context) (string, error)
	storeSession func(context.Context) error
	seed         func() todotypes.List

	rootMu sync.Mutex
	root   string
}

// rootID resolves the root on the first call that needs it, since that loads
// stored sessions. Only a resolved root is kept: a failure may be transient.
func (l *conversationTodoLists) rootID(ctx context.Context) (string, error) {
	l.rootMu.Lock()
	defer l.rootMu.Unlock()
	if l.root == "" {
		root, err := l.resolveRoot(ctx)
		if err != nil {
			return "", err
		}
		l.root = root
	}
	return l.root, nil
}

func (l *conversationTodoLists) key(ctx context.Context, owner any) (string, session.TodoListKey, error) {
	if err := ctx.Err(); err != nil {
		return "", session.TodoListKey{}, err
	}
	ts, ok := owner.(*todo.ToolSet)
	if !ok {
		return "", session.TodoListKey{}, errors.New("unknown todo list owner")
	}
	key, ok := l.owners[ts]
	if !ok {
		return "", session.TodoListKey{}, errors.New("unknown todo list owner")
	}
	root, err := l.rootID(ctx)
	if err != nil {
		return "", session.TodoListKey{}, err
	}
	return root, session.TodoListKey{SessionID: l.sessionID, AgentName: l.agentName, ToolsetKey: key}, nil
}

// seeded returns list, or for a list never written, the list the
// conversation's history last showed: a branch, a fork or a conversation
// recorded before lists were stored keeps the IDs its history refers to.
func (l *conversationTodoLists) seeded(list todotypes.List) todotypes.List {
	if list.LastID != 0 || len(list.Todos) != 0 {
		return list
	}
	seed := l.seed()
	return todotypes.List{Todos: slices.Clone(seed.Todos), LastID: seed.LastID}
}

func (l *conversationTodoLists) UpdateTodoList(ctx context.Context, owner any, update func(todotypes.List) (todotypes.List, error)) (todotypes.List, error) {
	root, key, err := l.key(ctx, owner)
	if l.storeSession != nil && errors.Is(err, session.ErrNotFound) {
		if err = l.storeSession(ctx); err == nil {
			root, key, err = l.key(ctx, owner)
		}
	}
	if err != nil {
		return todotypes.List{}, err
	}
	return l.store.UpdateTodoList(ctx, root, key, func(list todotypes.List) (todotypes.List, error) {
		return update(l.seeded(list))
	})
}

func (l *conversationTodoLists) ReadTodoList(ctx context.Context, owner any) (todotypes.List, error) {
	root, key, err := l.key(ctx, owner)
	if l.storeSession != nil && errors.Is(err, session.ErrNotFound) {
		// A session never stored has no list written.
		return l.seeded(todotypes.List{}), nil
	}
	if err != nil {
		return todotypes.List{}, err
	}
	list, err := l.store.ReadTodoList(ctx, root, key)
	if err != nil {
		return todotypes.List{}, err
	}
	return l.seeded(list), nil
}

// todoListFromHistory returns the newest of agentName's todo results in sess,
// its sub-sessions aside: IDs only grow, and results may be out of order.
func todoListFromHistory(sess *session.Session, agentName string) todotypes.List {
	var list todotypes.List
	todoCalls := make(map[string]bool)
	for _, item := range sess.MessagesSnapshot() {
		if !item.IsMessage() || item.Message.AgentName != agentName {
			continue
		}
		msg := item.Message.Message
		switch msg.Role {
		case chat.MessageRoleAssistant:
			for _, call := range msg.ToolCalls {
				todoCalls[call.ID] = isTodoTool(call.Function.Name)
			}
		case chat.MessageRoleTool:
			if !todoCalls[msg.ToolCallID] || msg.IsError {
				continue
			}
			todos, ok := tools.DecodeResultMeta[[]todotypes.Todo](msg.ToolResultMeta)
			if !ok {
				continue
			}
			if last := highestTodoID(todos); last >= list.LastID {
				list = todotypes.List{Todos: todos, LastID: last}
			}
		}
	}
	return list
}

func highestTodoID(todos []todotypes.Todo) int {
	highest := 0
	for _, item := range todos {
		if n, ok := strings.CutPrefix(item.ID, "todo_"); ok {
			if id, err := strconv.Atoi(n); err == nil && id > highest {
				highest = id
			}
		}
	}
	return highest
}

func isTodoTool(name string) bool {
	switch name {
	case todo.ToolNameCreateTodo, todo.ToolNameCreateTodos, todo.ToolNameUpdateTodos, todo.ToolNameListTodos:
		return true
	}
	return false
}
