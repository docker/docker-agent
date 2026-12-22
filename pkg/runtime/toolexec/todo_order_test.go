package toolexec_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	todo "github.com/docker/docker-agent/pkg/tools/builtin/todo/types"
)

type memoryTodoLists struct {
	mu   sync.Mutex
	list todo.List
}

func (l *memoryTodoLists) UpdateTodoList(_ context.Context, _ any, update func(todo.List) (todo.List, error)) (todo.List, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	next, err := update(todo.List{Todos: slices.Clone(l.list.Todos), LastID: l.list.LastID})
	if err != nil {
		return todo.List{}, err
	}
	l.list = next
	return next, nil
}

func (l *memoryTodoLists) ReadTodoList(context.Context, any) (todo.List, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return todo.List{Todos: slices.Clone(l.list.Todos), LastID: l.list.LastID}, nil
}

// slowTransform holds back the transform of one call's result until another
// call's result is recorded, or a while has passed.
type slowTransform struct {
	stubHookDispatcher

	slow     string
	recorded <-chan struct{}
}

func (h *slowTransform) Dispatch(ctx context.Context, a *agent.Agent, event hooks.EventType, in *hooks.Input) *hooks.Result {
	if event == hooks.EventToolResponseTransform && in.ToolUseID == h.slow {
		select {
		case <-h.recorded:
		case <-time.After(200 * time.Millisecond):
		}
	}
	return h.stubHookDispatcher.Dispatch(ctx, a, event, in)
}

type recordWatcher struct {
	captureEmitter

	callID string
	once   sync.Once
	seen   chan struct{}
}

func (e *recordWatcher) AddMessage(ctx context.Context, sess *session.Session, msg *session.Message, agentName string) {
	e.captureEmitter.AddMessage(ctx, sess, msg, agentName)
	if msg.Message.ToolCallID == e.callID {
		e.once.Do(func() { close(e.seen) })
	}
}

func TestDispatcherRecordsTodoResultsInListOrder(t *testing.T) {
	t.Parallel()
	firstChanged := make(chan struct{})
	tool := tools.Tool{Name: "add_todo", Handler: func(ctx context.Context, tc tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
		if tc.ID == "second" {
			<-firstChanged
		}
		list, err := rt.(todo.ConversationLists).UpdateTodoList(ctx, nil, func(list todo.List) (todo.List, error) {
			list.LastID++
			list.Todos = append(list.Todos, todo.Todo{ID: fmt.Sprintf("todo_%d", list.LastID), Status: "pending"})
			return list, nil
		})
		if tc.ID == "first" {
			close(firstChanged)
		}
		if err != nil {
			return nil, err
		}
		return &tools.ToolCallResult{Output: tc.ID, Meta: list.Todos}, nil
	}}
	emitter := &recordWatcher{callID: "second", seen: make(chan struct{})}
	a := newAgent()
	d := &toolexec.Dispatcher{
		AgentFor:  func(*session.Session) *agent.Agent { return a },
		Hooks:     &slowTransform{slow: "first", recorded: emitter.seen},
		TodoLists: &memoryTodoLists{},
	}
	sess := session.New()
	sess.ToolsApproved = true

	calls := []tools.ToolCall{
		{ID: "first", Function: tools.FunctionCall{Name: "add_todo", Arguments: `{}`}},
		{ID: "second", Function: tools.FunctionCall{Name: "add_todo", Arguments: `{}`}},
	}
	d.Process(t.Context(), sess, calls, []tools.Tool{tool}, emitter)

	messages := sess.GetAllMessages()
	require.Len(t, messages, 2)
	assert.Equal(t, "first", messages[0].Message.ToolCallID, "a call that changed the list later records its result later")
	last, ok := tools.DecodeResultMeta[[]todo.Todo](messages[1].Message.ToolResultMeta)
	require.True(t, ok)
	assert.Len(t, last, 2, "the last todo result recorded is the newest list")
}
