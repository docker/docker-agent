package root

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/programresume"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
)

const resumeLimitsManifest = `agents:
  root:
    model: openai/gpt-5-mini
    instruction: test agent
  analyst:
    model: openai/gpt-5-mini
    instruction: test agent
    max_iterations: 3
    max_consecutive_tool_calls: 9
    max_old_tool_call_tokens: 100
    max_tool_result_tokens: 200
`

func TestResumeUsesSelectedAgentLimits(t *testing.T) {
	t.Parallel()

	resumes := map[string]func(*testing.T, *runExecFlags, config.Source, session.Store, *session.Session) *session.Session{
		"session flag": func(t *testing.T, f *runExecFlags, source config.Source, store session.Store, saved *session.Session) *session.Session {
			t.Helper()
			loaded, err := f.loadAgentFrom(t.Context(), f.loadTeamRequest(source))
			require.NoError(t, err)
			t.Cleanup(func() { stopToolSets(t.Context(), loaded.Team) })
			rt, sess, err := f.createLocalRuntimeAndSession(t.Context(), loaded,
				runtime.CreateSessionRequest{AgentName: f.agentName, ResumeSessionID: saved.ID}, store)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, rt.Close()) })
			return sess
		},
		"instance tab": func(t *testing.T, f *runExecFlags, source config.Source, store session.Store, saved *session.Session) *session.Session {
			t.Helper()
			canonical, err := filepath.EvalSymlinks(saved.WorkingDir)
			require.NoError(t, err)
			_, sess, _, cleanup, err := f.createInstanceTabRuntimeAndSession(t.Context(), source, store,
				programresume.Tab{SessionID: saved.ID, WorkingDir: saved.WorkingDir, Canonical: canonical})
			require.NoError(t, err)
			t.Cleanup(cleanup)
			return sess
		},
	}
	for path, resume := range resumes {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "session.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			saved := session.New(session.WithWorkingDir(t.TempDir()), session.WithMaxIterations(50))
			require.NoError(t, store.AddSession(t.Context(), saved))

			f, _ := testListenFlags(t)
			f.runConfig.ModelsDevStoreOverride = modelsdev.NewDatabaseStore(&modelsdev.Database{})
			f.agentName = "analyst"

			sess := resume(t, f, config.NewBytesSource("agent.yaml", []byte(resumeLimitsManifest)), store, saved)
			assert.Equal(t, [4]int{3, 9, 100, 200}, [4]int{sess.MaxIterations, sess.MaxConsecutiveToolCalls, sess.MaxOldToolCallTokens, sess.MaxToolResultTokens})
		})
	}
}
