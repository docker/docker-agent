package server

import (
	"context"
	"io"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/skills"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
)

// signInToolSet waits for the user like an MCP server's unmanaged OAuth flow.
type signInToolSet struct {
	waiting    chan struct{}
	authorized chan struct{}
}

func (s *signInToolSet) Start(ctx context.Context) error {
	select {
	case s.waiting <- struct{}{}:
	default: // a canceled run may try again
	}
	select {
	case <-s.authorized:
		tools.NotifyScopedOAuthSuccess(ctx)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (*signInToolSet) Stop(context.Context) error { return nil }
func (*signInToolSet) Tools(context.Context) ([]tools.Tool, error) {
	return []tools.Tool{{Name: "issues"}}, nil
}

// skillModel calls run_skill, then answers for the fork and for the parent.
type skillModel struct{ calls int }

func (*skillModel) ID() modelsdev.ID        { return modelsdev.ParseIDOrZero("test/mock-model") }
func (*skillModel) BaseConfig() base.Config { return base.Config{} }

func (m *skillModel) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	m.calls++
	if m.calls > 1 {
		return &oneShotStream{reply: "done"}, nil
	}
	return &toolCallStream{call: tools.ToolCall{ID: "skill", Type: "function", Function: tools.FunctionCall{
		Name: "run_skill", Arguments: `{"name":"triage","task":"go"}`,
	}}}, nil
}

type toolCallStream struct {
	call tools.ToolCall
	step int
}

func (s *toolCallStream) Recv() (chat.MessageStreamResponse, error) {
	s.step++
	switch s.step {
	case 1:
		return chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{ToolCalls: []tools.ToolCall{s.call}}}}}, nil
	case 2:
		return chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonToolCalls}}}, nil
	}
	return chat.MessageStreamResponse{}, io.EOF
}

func (*toolCallStream) Close() {}

// The user signs in to a fork skill's MCP server only after the API response:
// draining it must not abort the sign-in, stopping the run or the session must.
func TestRunSession_SkillSignInOutlivesResponse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                      string
		disconnect, deleteSession bool
	}{
		{name: "authorized after the response"},
		{name: "client stops the run", disconnect: true},
		{name: "session deleted after the response", deleteSession: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				signIn := &signInToolSet{waiting: make(chan struct{}, 1), authorized: make(chan struct{})}
				managed := tools.NewStartable(signIn)
				st := skillstool.New([]skills.Skill{{Name: "triage", Context: "fork", InlineContent: "Triage."}}, "")
				st.SetForkToolSets(map[string][]tools.ToolSet{"triage": {managed}})

				store := session.NewInMemorySessionStore()
				sess := session.New(session.WithToolsApproved(true))
				require.NoError(t, store.AddSession(t.Context(), sess))
				tm := team.New(team.WithAgents(agent.New("root", "", agent.WithToolSets(st), agent.WithModel(&skillModel{}))))
				rt, err := runtime.NewLocalRuntime(t.Context(), tm,
					runtime.WithSessionCompaction(false), runtime.WithModelStore(noPricing{}), runtime.WithSessionStore(store))
				require.NoError(t, err)
				t.Cleanup(func() { _ = rt.Close() })

				sm := NewSessionManager(t.Context(), config.Sources{}, store, 0, &config.RuntimeConfig{})
				rt.OnBackgroundEvent(sm.sessionElicitationSink(sess.ID))
				sm.runtimeSessions.Store(sess.ID, &activeRuntimes{runtime: rt, team: tm, session: sess})

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				events, err := sm.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: "go"}}, "")
				require.NoError(t, err)
				if tc.disconnect {
					go func() {
						<-signIn.waiting
						cancel()
					}()
				}
				for range events {
				}
				cancel() // the HTTP server does so once the handler returns
				synctest.Wait()

				_, inFlight := managed.TryState()
				if tc.disconnect {
					assert.False(t, inFlight, "stopping the run must end the sign-in")
					return
				}
				require.True(t, inFlight, "a drained response must not abort the sign-in")

				if tc.deleteSession {
					require.NoError(t, sm.DeleteSession(t.Context(), sess.ID))
					synctest.Wait()
					_, inFlight = managed.TryState()
					assert.False(t, inFlight, "deleting the session must end the sign-in")
					return
				}

				close(signIn.authorized)
				synctest.Wait()
				started, _ := managed.TryState()
				assert.True(t, started)
				log, ok := sm.eventLogs.Load(sess.ID)
				require.True(t, ok, "the session's event log must report the sign-in")
				reported := 0
				for _, ev := range log.log.buf {
					if _, ok := ev.event.(*runtime.AuthorizationEvent); ok {
						reported++
					}
				}
				assert.Equal(t, 1, reported)
			})
		})
	}
}
