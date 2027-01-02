package messages

import (
	"fmt"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/message"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/types"
)

func TestVisibleStreamRetainsStableLinesWithoutTranscriptCopies(t *testing.T) {
	t.Parallel()
	m := NewScrollableView(animation.NewRuntime(), 80, 12, &service.SessionState{}).(*model)
	m.SetSize(80, 12)
	msg := types.Agent(types.MessageTypeAssistant, "root", "start ")
	m.messages = append(m.messages, msg)
	m.views = append(m.views, m.createMessageView(msg))
	_ = m.View()

	for i := range 200 {
		chunk := fmt.Sprintf("chunk-%03d **bold** ", i)
		if i%8 == 7 {
			chunk += "\n\n"
		}
		m.AppendToLastMessage("root", chunk)
		_ = m.View()
	}
	require.NotNil(t, m.activeSegments)
	require.Greater(t, len(m.activeSegments.stable), 20)

	stableLen := len(m.activeSegments.stable)
	for i := range 100 {
		chunk := fmt.Sprintf("late-%03d `code` ", i)
		if i%8 == 7 {
			chunk += "\n\n"
		}
		m.AppendToLastMessage("root", chunk)
		_ = m.View()
	}
	require.NotNil(t, m.activeSegments)
	require.GreaterOrEqual(t, len(m.activeSegments.stable), stableLen)
	require.LessOrEqual(t, len(m.activeSegments.tail), 32, "mutable suffix remains structurally bounded")
}

func TestFinalizedTranscriptReplyDoesNotRepopulateLiveRenderState(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sess.AddMessage(session.UserMessage("first question"))
	sess.AddMessage(&session.Message{
		AgentName: "root",
		Message: chat.Message{
			Role:    chat.MessageRoleAssistant,
			Content: "# Earlier reply\n\n```go\nfmt.Println(\"hi\")\n```\n\nDone.",
		},
	})
	sess.AddMessage(session.UserMessage("second question"))
	sess.AddMessage(&session.Message{
		AgentName: "root",
		Message: chat.Message{
			Role:    chat.MessageRoleAssistant,
			Content: "latest reply",
		},
	})

	m := NewScrollableView(animation.NewRuntime(), 80, 40, &service.SessionState{}).(*model)
	m.SetSize(80, 40)
	_ = m.LoadFromSession(sess, nil)

	view := m.View()
	assert.Contains(t, ansi.Strip(view), "Earlier reply")

	var historicalAssistant message.Model
	for i := range len(m.views) - 1 {
		if m.messages[i].Type == types.MessageTypeAssistant {
			mv, ok := m.views[i].(message.Model)
			require.True(t, ok)
			historicalAssistant = mv
			break
		}
	}
	require.NotNil(t, historicalAssistant)
	assert.False(t, historicalAssistant.HasLiveRenderState(), "rendering a finalized transcript reply must not repopulate live render state")
	assert.NotEmpty(t, historicalAssistant.CodeBlocks(), "finalized reply must still expose code-block metadata after render")
}

func TestResumedReplyAfterToolCallRetractionUsesSegmentedRendering(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sess.AddMessage(session.UserMessage("earlier question"))
	sess.AddMessage(&session.Message{
		AgentName: "root",
		Message: chat.Message{
			Role:    chat.MessageRoleAssistant,
			Content: "# Historical reply\n\nStill finalized.",
		},
	})
	sess.AddMessage(session.UserMessage("current question"))

	m := NewScrollableView(animation.NewRuntime(), 80, 40, &service.SessionState{}).(*model)
	m.SetSize(80, 40)
	_ = m.LoadFromSession(sess, nil)

	var historicalAssistant message.Model
	for i := range len(m.views) - 1 {
		if m.messages[i].Type == types.MessageTypeAssistant {
			mv, ok := m.views[i].(message.Model)
			require.True(t, ok)
			historicalAssistant = mv
			break
		}
	}
	require.NotNil(t, historicalAssistant)

	// Start a live reply, then add and retract a standalone pending tool call.
	m.AppendToLastMessage("root", "# Live reply\n\nFirst paragraph.\n\n")
	_ = m.View()
	require.NotNil(t, m.activeSegments)

	call := tools.ToolCall{ID: "tc-retract", Function: tools.FunctionCall{Name: "shell"}}
	m.AddOrUpdateToolCall("root", call, tools.Tool{Name: "shell"}, types.ToolStatusPending)
	m.RemoveToolCalls([]string{"tc-retract"})

	// Resuming the reply must un-finalize it so segmented streaming resumes.
	m.AppendToLastMessage("root", "Second paragraph.\n\nTail")
	view := m.View()
	assert.Contains(t, ansi.Strip(view), "Second paragraph.")
	require.NotNil(t, m.activeSegments, "resumed reply after tool-call retraction must use segmented rendering")
	assert.NotEmpty(t, m.activeSegments.stable)

	lastView, ok := m.views[len(m.views)-1].(message.Model)
	require.True(t, ok)
	assert.True(t, lastView.HasLiveRenderState())
	assert.False(t, historicalAssistant.HasLiveRenderState(), "untouched historical reply must remain cache-free")
}
