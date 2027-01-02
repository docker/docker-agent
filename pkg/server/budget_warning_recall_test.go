package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider/contracts"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
)

type recallBudgetModel struct{}

func (*recallBudgetModel) ID() modelsdev.ID             { return modelsdev.ParseIDOrZero("test/model") }
func (*recallBudgetModel) BaseConfig() contracts.Config { return contracts.Config{} }
func (*recallBudgetModel) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	return &apiBudgetStream{responses: []chat.MessageStreamResponse{
		{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: "reply"}}}},
		{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonStop}}, Usage: &chat.Usage{InputTokens: 100, OutputTokens: 50}},
	}}, nil
}

type recallBudgetModelStore struct{ runtime.ModelStore }

func (recallBudgetModelStore) GetModel(context.Context, modelsdev.ID) (*modelsdev.Model, error) {
	return &modelsdev.Model{Limit: modelsdev.Limit{Context: 100000}, Cost: &modelsdev.Cost{}}, nil
}

func recallWarningIndices(sm *SessionManager, id string) (int, int, int) {
	pe, ok := sm.eventLogReg.logs.Load(id)
	if !ok {
		return -1, -1, 0
	}
	pe.log.mu.Lock()
	defer pe.log.mu.Unlock()
	w, s, n := -1, -1, 0
	for i, item := range pe.log.backlogLocked(nil) {
		switch e := item.event.(type) {
		case *runtime.WarningEvent:
			if e.IsBudgetWarning() {
				n++
				if w < 0 {
					w = i
				}
			}
		case *runtime.BudgetExceededEvent:
			if s < 0 {
				s = i
			}
		}
	}
	return w, s, n
}

func TestBudgetWarningRecallGETBeforeStop(t *testing.T) {
	for _, attached := range []bool{false, true} {
		t.Run(fmt.Sprintf("attached=%v", attached), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				sess := session.New(session.WithTitle("Recall warning"))
				sm := newTestSessionManager(t, sess, &fakeRuntime{})
				worker := agent.New("child", "reply", agent.WithModel(&recallBudgetModel{}))
				root := agent.New("root", "reply", agent.WithModel(&recallBudgetModel{}), agent.WithSubAgents(worker))
				rt, err := runtime.NewLocalRuntime(ctx, team.New(team.WithAgents(root, worker)), runtime.WithSessionStore(sm.sessionStore), runtime.WithSessionCompaction(false), runtime.WithBudget(&latest.BudgetConfig{MaxTokens: 180}), runtime.WithModelStore(recallBudgetModelStore{}))
				require.NoError(t, err)
				defer func() { require.NoError(t, rt.Close()) }()
				active, _ := sm.runtimeSessions.Load(sess.ID)
				active.runtime = rt
				if attached {
					// The real --listen wiring can have a newly registered event source
					// while its ready handshake is pending (and the follow-up injector is
					// not installed). A plain attached runtime also supports this form.
					a := sm.AttachRuntime(ctx, sess.ID, rt, sess)
					defer a.Detach()
					ready := make(chan struct{})
					start := make(chan struct{})
					defer close(ready)
					go a.RegisterEventSourceAndWait(func(ctx context.Context, _ func(any)) { close(start); <-ctx.Done() }, ready)
					<-start
				} else {
					active.budgetWarningMirrored = true
					rt.SetBackgroundBudgetWarningMirroring(true)
				}
				entered, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				rt.OnBackgroundBudgetWarning(func(_ context.Context, w *runtime.WarningEvent) bool {
					close(entered)
					if attached {
						return false
					} // App has no published current owner during wiring.
					<-release
					sm.appendSessionEvent(sess.ID, w)
					return true
				})
				initial := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, sess.ID, "root"))
				require.EqualValues(t, 150, initial.Budgets[0].Tokens)
				done := make(chan *agenttool.RunResult, 1)
				runChild := func() *agenttool.RunResult {
					return rt.RunAgent(ctx, agenttool.RunParams{AgentName: "child", Task: "work", ParentSession: sess})
				}
				go func() { done <- runChild() }()
				<-entered
				if attached {
					require.Empty(t, (<-done).ErrMsg)
				} else {
					require.Empty(t, runChild().ErrMsg)
				} // concurrent spend crosses hard cap.
				require.NoError(t, sm.recallSession(runtime.WithBudgetWarningMirrors(ctx), sess.ID, runtime.QueuedMessage{Content: "auto recall", Recall: true}))
				synctest.Wait()
				_, premature, _ := recallWarningIndices(sm, sess.ID)
				if !attached && premature >= 0 {
					t.Error("recall GET hard stop overtook unaccepted GET callback")
				}
				unblock()
				if !attached {
					require.Empty(t, (<-done).ErrMsg)
				}
				synctest.Wait()
				w, s, n := recallWarningIndices(sm, sess.ID)
				t.Logf("GET warning=%d hardstop=%d warnings=%d", w, s, n)
				require.Equal(t, 1, n)
				require.GreaterOrEqual(t, w, 0)
				require.GreaterOrEqual(t, s, 0)
				require.Less(t, w, s)
				// Its independent POST copy is still delivered once, before hard stop.
				srv := NewWithManager(sm, "")
				post := func() string {
					rec := serveBudgetPOST(srv.e, ctx, sess.ID, "continue")
					require.Equal(t, http.StatusOK, rec.Code)
					return rec.Body.String()
				}
				body := post()
				require.Equal(t, 1, strings.Count(body, foregroundBudgetWarningText))
				require.NotEmpty(t, budgetWarningIDFromSSE(t, body, foregroundBudgetWarningText))
				warningIndex := strings.Index(body, foregroundBudgetWarningText)
				stopIndex := strings.Index(body, `"type":"budget_exceeded"`)
				require.GreaterOrEqual(t, warningIndex, 0)
				require.GreaterOrEqual(t, stopIndex, 0)
				require.Less(t, warningIndex, stopIndex)
				repeat := post()
				require.Contains(t, repeat, `"type":"budget_exceeded"`)
				require.NotContains(t, repeat, foregroundBudgetWarningText)
			})
		})
	}
}
