package tui

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/harness"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/inspection"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/service"
)

type harnessEffortTestRuntime struct {
	stubRuntime

	levels []effort.Level
	err    error
}

func (harnessEffortTestRuntime) SupportsModelSwitching() bool                        { return true }
func (harnessEffortTestRuntime) SetAgentModel(context.Context, string, string) error { return nil }
func (harnessEffortTestRuntime) AvailableModels(context.Context) []modelcatalog.ModelChoice {
	return nil
}

var _ runtime.ModelSwitcher = harnessEffortTestRuntime{}

func (r harnessEffortTestRuntime) ResolveCurrentAgentThinkingLevels(context.Context) ([]effort.Level, error) {
	return r.levels, r.err
}

func TestHandleSwitchAgentNoOpForCurrentAgent(t *testing.T) {
	t.Parallel()

	m, _ := newTestModel(t)
	m.activeTab.sessionState = service.NewSessionState(session.New())
	m.activeTab.sessionState.SetCurrentAgentName("agent1")

	_, cmd := m.handleSwitchAgent("agent1")

	require.Nil(t, cmd)
}

func TestRosterOnlyTeamInfoPreservesCurrentAgent(t *testing.T) {
	t.Parallel()

	m, _ := newTestModel(t)
	m.activeTab.sessionState = service.NewSessionState(session.New())
	m.activeTab.sessionState.SetCurrentAgentName("specialist")

	_, _ = m.Update(runtime.TeamInfo([]runtime.AgentDetails{
		{Name: "root"},
		{Name: "specialist", Thinking: "high"},
	}, ""))

	require.Equal(t, "specialist", m.activeTab.sessionState.CurrentAgentName())
	require.Equal(t, "high", m.activeTab.sessionState.GetCurrentAgent().Thinking)
}

func TestOpenEffortPickerHarnessDiscoveryStates(t *testing.T) {
	t.Parallel()

	newHarnessModel := func(thinking string, levels []effort.Level, err error) *appModel {
		m, _ := newTestModel(t)
		m.application = app.New(t.Context(), harnessEffortTestRuntime{levels: levels, err: err}, session.New())
		m.activeTab.sessionState = service.NewSessionState(session.New())
		m.activeTab.sessionState.SetAvailableAgents([]runtime.AgentDetails{{
			Name:     "root",
			Thinking: thinking,
			ExecutionCapabilities: &inspection.ExecutionCapabilities{
				Mode: inspection.ExecutionModeHarness,
			},
		}})
		m.activeTab.sessionState.SetCurrentAgentName("root")
		return m
	}

	t.Run("pending discovery after turn invalidation shows loading notice", func(t *testing.T) {
		t.Parallel()
		m := newHarnessModel("high", nil, harness.ErrDiscoveryPending)

		_, cmd := m.handleSetThinkingLevel("")
		require.NotNil(t, cmd)
		msg, ok := cmd().(notification.ShowMsg)
		require.True(t, ok)
		assert.Equal(t, "Loading supported thinking levels, please try again shortly", msg.Text)
	})

	t.Run("pending discovery before first label shows loading notice", func(t *testing.T) {
		t.Parallel()
		m := newHarnessModel("", nil, harness.ErrDiscoveryPending)

		_, cmd := m.handleSetThinkingLevel("")
		require.NotNil(t, cmd)
		msg, ok := cmd().(notification.ShowMsg)
		require.True(t, ok)
		assert.Equal(t, "Loading supported thinking levels, please try again shortly", msg.Text)
	})

	t.Run("unsupported harness shows unsupported notice", func(t *testing.T) {
		t.Parallel()
		m := newHarnessModel("high", nil, runtime.ErrUnsupported)

		_, cmd := m.handleSetThinkingLevel("")
		require.NotNil(t, cmd)
		msg, ok := cmd().(notification.ShowMsg)
		require.True(t, ok)
		assert.Equal(t, "Current model does not support thinking levels", msg.Text)
	})

	t.Run("resolved levels open picker dialog", func(t *testing.T) {
		t.Parallel()
		m := newHarnessModel("high", []effort.Level{effort.Low, effort.Medium, effort.High}, nil)

		_, cmd := m.handleSetThinkingLevel("")
		require.NotNil(t, cmd)
		_, ok := cmd().(dialog.OpenDialogMsg)
		assert.True(t, ok)
	})
}
