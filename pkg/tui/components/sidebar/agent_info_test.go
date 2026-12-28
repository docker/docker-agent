package sidebar

import (
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/service"
)

func TestSetAgentInfo_UpdatesProviderAndModel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		agentName       string
		modelID         string
		wantProvider    string
		wantModel       string
		initialProvider string
		initialModel    string
	}{
		{
			name:            "standard provider/model format",
			agentName:       "root",
			modelID:         "openai/gpt-4o",
			wantProvider:    "openai",
			wantModel:       "gpt-4o",
			initialProvider: "anthropic",
			initialModel:    "claude-sonnet-4-0",
		},
		{
			name:            "cross-provider fallback updates provider",
			agentName:       "root",
			modelID:         "anthropic/claude-sonnet-4-0",
			wantProvider:    "anthropic",
			wantModel:       "claude-sonnet-4-0",
			initialProvider: "openai",
			initialModel:    "gpt-4o",
		},
		{
			name:            "model name containing slash",
			agentName:       "root",
			modelID:         "dmr/ai/llama3.2",
			wantProvider:    "dmr",
			wantModel:       "ai/llama3.2",
			initialProvider: "openai",
			initialModel:    "gpt-4o",
		},
		{
			name:            "model name with multiple slashes",
			agentName:       "root",
			modelID:         "provider/namespace/model/version",
			wantProvider:    "provider",
			wantModel:       "namespace/model/version",
			initialProvider: "old",
			initialModel:    "old-model",
		},
		{
			name:            "model without slash keeps only model",
			agentName:       "root",
			modelID:         "gpt-4o",
			wantProvider:    "original", // Provider should not be modified
			wantModel:       "gpt-4o",
			initialProvider: "original",
			initialModel:    "old-model",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Create a sidebar model with initial agent details
			sess := session.New()
			sessionState := service.NewSessionState(sess)
			m := New(animation.NewRuntime(), t.Context(), sessionState).(*model)

			// Set up initial availableAgents
			m.agents.available = []runtime.AgentDetails{
				{
					Name:        tt.agentName,
					Provider:    tt.initialProvider,
					Model:       tt.initialModel,
					Description: "Test agent",
				},
			}

			// Call SetAgentInfo with the new model ID
			m.SetAgentInfo(tt.agentName, tt.modelID, "Updated description", 0, "", 0)

			// Find the agent and verify
			require.Len(t, m.agents.available, 1, "should have one agent")
			agent := m.agents.available[0]

			assert.Equal(t, tt.wantProvider, agent.Provider, "provider should match")
			assert.Equal(t, tt.wantModel, agent.Model, "model should match")
		})
	}
}

func TestSetAgentInfo_OnlyUpdatesMatchingAgent(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	m := New(animation.NewRuntime(), t.Context(), sessionState).(*model)

	// Set up multiple agents
	m.agents.available = []runtime.AgentDetails{
		{Name: "agent1", Provider: "openai", Model: "gpt-4o"},
		{Name: "agent2", Provider: "anthropic", Model: "claude-sonnet-4-0"},
		{Name: "agent3", Provider: "google", Model: "gemini-2.0-flash"},
	}

	// Update only agent2
	m.SetAgentInfo("agent2", "openai/gpt-5", "New description", 0, "", 0)

	// Verify only agent2 was updated
	assert.Equal(t, "openai", m.agents.available[0].Provider, "agent1 provider should be unchanged")
	assert.Equal(t, "gpt-4o", m.agents.available[0].Model, "agent1 model should be unchanged")

	assert.Equal(t, "openai", m.agents.available[1].Provider, "agent2 provider should be updated")
	assert.Equal(t, "gpt-5", m.agents.available[1].Model, "agent2 model should be updated")

	assert.Equal(t, "google", m.agents.available[2].Provider, "agent3 provider should be unchanged")
	assert.Equal(t, "gemini-2.0-flash", m.agents.available[2].Model, "agent3 model should be unchanged")
}

func TestSetAgentInfo_EmptyModelIDNoUpdate(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	m := New(animation.NewRuntime(), t.Context(), sessionState).(*model)

	// Set up initial agent
	m.agents.available = []runtime.AgentDetails{
		{Name: "root", Provider: "openai", Model: "gpt-4o"},
	}

	// Call with empty model ID
	m.SetAgentInfo("root", "", "description", 0, "", 0)

	// Verify no change to provider/model
	assert.Equal(t, "openai", m.agents.available[0].Provider, "provider should be unchanged")
	assert.Equal(t, "gpt-4o", m.agents.available[0].Model, "model should be unchanged")
}

func TestSetAgentInfo_NonexistentAgent(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	m := New(animation.NewRuntime(), t.Context(), sessionState).(*model)

	// Set up agents without the target
	m.agents.available = []runtime.AgentDetails{
		{Name: "agent1", Provider: "openai", Model: "gpt-4o"},
	}

	// Call with non-existent agent name - should not panic
	m.SetAgentInfo("nonexistent", "anthropic/claude-sonnet-4-0", "description", 0, "", 0)

	// Verify original agent unchanged
	assert.Equal(t, "openai", m.agents.available[0].Provider)
	assert.Equal(t, "gpt-4o", m.agents.available[0].Model)
}

// TestSetAgentInfo_CompactionAttribution verifies the compaction-model cap
// attribution round-trips through SetAgentInfo and that reapplying identical
// values (including the attribution) is a no-op that skips the cache
// invalidation triggered by any actual change.
func TestSetAgentInfo_CompactionAttribution(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	m := New(animation.NewRuntime(), t.Context(), sessionState).(*model)

	m.SetAgentInfo("root", "anthropic/claude", "desc", 16_000, "local/small", 128_000)
	assert.Equal(t, "local/small", m.usage.compactionModel)
	assert.Equal(t, int64(128_000), m.usage.primaryLimit)

	// Reapplying identical values, attribution included, is a no-op.
	m.cache.dirty = false
	m.SetAgentInfo("root", "anthropic/claude", "desc", 16_000, "local/small", 128_000)
	assert.False(t, m.cache.dirty, "reapplying identical attribution must not invalidate the cache")

	// The compaction model stopping capping clears the attribution.
	m.SetAgentInfo("root", "anthropic/claude", "desc", 128_000, "", 0)
	assert.Empty(t, m.usage.compactionModel)
	assert.Zero(t, m.usage.primaryLimit)
}

func TestSetAgentInfo_CompactionChangeResyncsRoster(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	sessionState.SetCurrentAgentName("root")
	m := New(animation.NewRuntime(), t.Context(), sessionState).(*model)
	m.SetSize(40, 60)

	m.SetAgentInfo("root", "dmr/ai/llama3.2", "desc", 0, "", 0)
	m.SetTeamInfo([]runtime.AgentDetails{
		{Name: "root", Provider: "openai", Model: "gpt-4"},
	})

	// Repeating the same agent name/model/description with a changed compaction cap
	// must still resync the roster entry and rendered view.
	m.SetAgentInfo("root", "dmr/ai/llama3.2", "desc", 16_000, "local/small", 128_000)

	require.Len(t, m.agents.available, 1)
	assert.Equal(t, "dmr", m.agents.available[0].Provider)
	assert.Equal(t, "ai/llama3.2", m.agents.available[0].Model)

	view := ansi.Strip(m.View())
	assert.Contains(t, view, "dmr/ai/llama3.2")
	assert.NotContains(t, view, "openai/gpt-4")
}
