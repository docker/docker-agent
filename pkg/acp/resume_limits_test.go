package acp

import (
	"context"
	"testing"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/teamloader"
)

func TestResumeUsesCurrentLimits(t *testing.T) {
	t.Parallel()
	store := session.NewInMemorySessionStore()
	saved := session.New(session.WithWorkingDir(t.TempDir()), session.WithMaxIterations(50))
	require.NoError(t, store.AddSession(t.Context(), saved))
	a := NewAgent(nil, &config.RuntimeConfig{}, store)
	a.team = team.New()
	a.loadTeam = func(context.Context, string) (*teamloader.LoadResult, error) {
		root := agent.New("root", "", agent.WithModel(&mockProvider{id: modelsdev.NewID("test", "limits")}),
			agent.WithMaxIterations(3), agent.WithMaxToolResultTokens(200))
		return &teamloader.LoadResult{Team: team.New(team.WithAgents(root))}, nil
	}
	t.Cleanup(func() { require.NoError(t, a.Stop(t.Context())) })

	_, err := a.ResumeSession(t.Context(), acpsdk.ResumeSessionRequest{SessionId: acpsdk.SessionId(saved.ID)})
	require.NoError(t, err)
	assert.Equal(t, 3, a.sessions[saved.ID].sess.MaxIterations)
	assert.Equal(t, 200, a.sessions[saved.ID].sess.MaxToolResultTokens)
}
