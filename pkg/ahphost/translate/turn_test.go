package translate

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tools"
)

func newTestTurn() *Turn {
	clock := time.Unix(0, 0)
	return NewTurn("t1", clock, func() time.Time {
		clock = clock.Add(time.Second)
		return clock
	}, false)
}

func actionTypes(actions []ahptypes.StateAction) []string {
	var types []string
	for _, a := range actions {
		raw, _ := a.MarshalJSON()
		var probe struct{ Type string }
		_ = json.Unmarshal(raw, &probe)
		types = append(types, probe.Type)
	}
	return types
}

func translateAll(tr *Turn, events ...runtime.Event) []ahptypes.StateAction {
	var actions []ahptypes.StateAction
	for _, e := range events {
		actions = append(actions, tr.Translate(e)...)
	}
	return actions
}

func TestTranslatorSplitsPartsBySource(t *testing.T) {
	tr := newTestTurn()

	actions := translateAll(tr,
		runtime.AgentChoice("root", "s1", "a"),
		runtime.AgentChoice("root", "s1", "b"),
		runtime.AgentChoice("helper", "s2", "c"),
		runtime.AgentChoice("root", "s1", ""),
	)

	assert.Equal(t, []string{"chat/responsePart", "chat/delta", "chat/responsePart"}, actionTypes(actions))
}

func TestTranslatorTimesReasoningRuns(t *testing.T) {
	tr := newTestTurn()

	actions := translateAll(tr,
		runtime.AgentChoiceReasoning("root", "s", "hmm"),
		runtime.AgentChoiceReasoning("root", "s", "..."),
		runtime.AgentChoice("root", "s", "answer"),
	)

	require.Equal(t, []string{"chat/responsePart", "chat/reasoning", "chat/reasoning", "chat/responsePart"}, actionTypes(actions))
	closing := actions[2].Value.(*ahptypes.ChatReasoningAction)
	assert.Empty(t, closing.Content)
	require.NotNil(t, closing.Duration)
	assert.Positive(t, *closing.Duration)
}

func TestTranslatorReadiesCallsThatCompleteWhileStreaming(t *testing.T) {
	tr := newTestTurn()
	call := tools.ToolCall{ID: "c1", Function: tools.FunctionCall{Name: "shell"}}
	def := tools.Tool{Name: "shell"}

	actions := translateAll(tr,
		runtime.PartialToolCall(call, def, "root"),
		runtime.ToolCallResponse("c1", def, &tools.ToolCallResult{Output: "blocked", IsError: true}, "blocked", "root"),
		runtime.ToolCallResponse("c1", def, &tools.ToolCallResult{Output: "again"}, "again", "root"),
	)

	require.Equal(t, []string{"chat/toolCallStart", "chat/toolCallReady", "chat/toolCallComplete"}, actionTypes(actions))
	assert.False(t, actions[2].Value.(*ahptypes.ChatToolCallCompleteAction).Result.Success)
}

func TestTranslatorLeavesConfirmedCallsToTheClient(t *testing.T) {
	tr := newTestTurn()
	call := tools.ToolCall{ID: "c1", Function: tools.FunctionCall{Name: "shell"}}
	def := tools.Tool{Name: "shell"}

	actions := translateAll(tr,
		runtime.ToolCallConfirmation(call, def, "root", nil),
		runtime.ToolCall(call, def, "root"),
	)

	require.Equal(t, []string{"chat/toolCallStart", "chat/activityChanged", "chat/toolCallReady", "chat/activityChanged"}, actionTypes(actions))
	ready := actions[2].Value.(*ahptypes.ChatToolCallReadyAction)
	assert.Nil(t, ready.Confirmed)
	assert.Len(t, ready.Options, 3)
}

func TestTranslatorFinish(t *testing.T) {
	t.Run("complete", func(t *testing.T) {
		assert.Equal(t, []string{"chat/turnComplete"}, actionTypes(newTestTurn().Finish(false)))
	})
	t.Run("cancelled wins over errors", func(t *testing.T) {
		tr := newTestTurn()
		tr.Translate(runtime.Error("boom"))
		assert.Equal(t, []string{"chat/turnCancelled"}, actionTypes(tr.Finish(true)))
	})
	t.Run("error", func(t *testing.T) {
		tr := newTestTurn()
		tr.Translate(runtime.ErrorWithCode(runtime.ErrorCodeRateLimited, "slow down"))
		actions := tr.Finish(false)
		require.Equal(t, []string{"chat/error"}, actionTypes(actions))
		info := actions[0].Value.(*ahptypes.ChatErrorAction).Part.Error
		assert.Equal(t, runtime.ErrorCodeRateLimited, info.ErrorType)
		assert.Equal(t, "slow down", info.Message)
	})
}
