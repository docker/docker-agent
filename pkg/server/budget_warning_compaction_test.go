package server

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider/contracts"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

type summaryBudgetModel struct{ recallBudgetModel }

func (m *summaryBudgetModel) BaseConfig() contracts.Config {
	return contracts.Config{RebuildProvider: func(context.Context, *latest.ModelConfig, ...options.Opt) (contracts.Provider, error) { return m, nil }}
}

// Drive the real synchronous summarizer inside the POST that owns its stream.
type compactingPOSTRuntime struct {
	*runtime.LocalRuntime

	once sync.Once
	run  func(context.Context, *session.Session, chan<- runtime.Event)
}

func (r *compactingPOSTRuntime) RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event {
	stream := make(chan runtime.Event, 16)
	go func() {
		defer close(stream)
		r.once.Do(func() { r.run(ctx, sess, stream) })
	}()
	return stream
}

func TestRunAgentCompactionBudgetWarningPreservesFIFOAfterFailedFlush(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sess := session.New(session.WithTitle("compaction FIFO"), session.WithUserMessage("initial"))
	sm := newTestSessionManager(t, sess, &fakeRuntime{})
	retired, _ := sm.runtimeSessions.Load(sess.ID)
	root := agent.New("root", "reply", agent.WithModel(&recallBudgetModel{}), agent.WithCompactionModel(&summaryBudgetModel{}))
	local, err := runtime.NewLocalRuntime(ctx, team.New(team.WithAgents(root)), runtime.WithBudget(&latest.BudgetConfig{MaxTokens: 180}), runtime.WithSessionStore(sm.sessionStore), runtime.WithSessionCompaction(false), runtime.WithModelStore(recallBudgetModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, local.Close()) })
	// Spend 150 tokens. The next model to start, the summarizer, claims the warning.
	for event := range local.RunStream(ctx, sess) {
		if w, ok := event.(*runtime.WarningEvent); ok {
			require.False(t, w.IsBudgetWarning())
		}
	}

	first := &runtime.WarningEvent{Type: "warning", SessionID: sess.ID, Message: "first FIFO warning", BudgetWarningID: "fifo-first"}
	third := &runtime.WarningEvent{Type: "warning", SessionID: sess.ID, Message: "retired FIFO warning", BudgetWarningID: "fifo-retired"}
	writer := newStalledBudgetWriter(first.Message, true)
	claimed := make(chan bool, 1)
	rt := &compactingPOSTRuntime{LocalRuntime: local, run: func(ctx context.Context, s *session.Session, stream chan<- runtime.Event) {
		stream <- first
		select {
		case <-writer.started:
		case <-ctx.Done():
			return
		}
		sawWarning := false
		local.Summarize(ctx, s, "", runtime.EventSinkFunc(func(e runtime.Event) {
			if w, ok := e.(*runtime.WarningEvent); ok && w.IsBudgetWarning() {
				stream <- w
				sawWarning = true
			}
		}))
		claimed <- sawWarning
	}}
	a := sm.AttachRuntime(ctx, sess.ID, rt, sess)
	a.rs.budgetWarningMirrored = true
	srv := NewWithManager(sm, "")
	done := startBudgetPost(ctx, srv, writer, sess.ID)
	release := sync.OnceFunc(func() { close(writer.release) })
	defer func() { release(); <-done }()
	require.True(t, budgetReceive(t, claimed, 5*time.Second, "synchronous summary did not finish"), "summary must emit the warning")
	require.True(t, sm.retainPOSTWarningFor(sess.ID, retired, third))
	release()
	<-done
	require.Eventually(t, func() bool { return !sm.postRunBusy(sess.ID) }, 5*time.Second, time.Millisecond)

	replay := serveBudgetPOST(srv.e, ctx, sess.ID, "reconnect")
	require.Equal(t, http.StatusOK, replay.Code)
	body := replay.Body.String()
	after := serveBudgetPOST(srv.e, ctx, sess.ID, "again")
	require.Equal(t, http.StatusOK, after.Code)
	last := -1
	for _, message := range []string{first.Message, foregroundBudgetWarningText, third.Message} {
		require.Equal(t, 1, strings.Count(body, message), body)
		offset := strings.Index(body, message)
		require.Greater(t, offset, last, body)
		last = offset
		require.NotContains(t, after.Body.String(), message)
	}
}
