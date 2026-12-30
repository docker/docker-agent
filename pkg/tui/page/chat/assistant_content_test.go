package chat

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	chatapi "github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/markdowntransform"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/types"
)

func newContentTestPage(t *testing.T) (*chatPage, *session.Session) {
	t.Helper()
	ar := animation.NewRuntime()
	t.Cleanup(ar.Stop)
	sess := session.New()
	p := New(ar, t.Context(), app.New(t.Context(), queueTestRuntime{}, sess), service.NewSessionState(sess)).(*chatPage)
	t.Cleanup(func() { Cleanup(p) })
	p.messages.SetSize(100, 40)
	return p, sess
}

func TestCanonicalAssistantContentAppearsWithoutReload(t *testing.T) {
	t.Parallel()
	p, sess := newContentTestPage(t)
	msg := session.NewAgentMessage("root", &chatapi.Message{Role: chatapi.MessageRoleAssistant, MessageID: "answer", Content: "CANONICAL-FINAL-ANSWER"})
	for _, event := range []runtime.Event{runtime.StreamStarted(sess.ID, "root"), runtime.MessageAdded(sess.ID, msg, "root"), runtime.StreamStopped(sess.ID, "root", "normal")} {
		_, _ = p.handleRuntimeEvent(event)
	}
	require.Contains(t, ansi.Strip(p.messages.View()), "CANONICAL-FINAL-ANSWER")
	require.True(t, p.hasReceivedAssistantContent)
}

func TestCanonicalAssistantRepairsMissingContentWithoutDuplicates(t *testing.T) {
	t.Parallel()
	for _, partial := range []string{"FINAL-", "ANSWER", "FINAL-ANSWER"} {
		t.Run(partial, func(t *testing.T) {
			p, sess := newContentTestPage(t)
			_, _ = p.handleRuntimeEvent(runtime.StreamStarted(sess.ID, "root"))
			_, _ = p.handleRuntimeEvent(runtime.AgentChoice("root", sess.ID, partial, "answer"))
			msg := session.NewAgentMessage("root", &chatapi.Message{Role: chatapi.MessageRoleAssistant, MessageID: "answer", Content: "FINAL-ANSWER"})
			for range 2 {
				_, _ = p.handleRuntimeEvent(runtime.MessageAdded(sess.ID, msg, "root"))
			}
			_, _ = p.handleRuntimeEvent(runtime.StreamStopped(sess.ID, "root", "normal"))
			frame := ansi.Strip(p.messages.View())
			require.Equal(t, 1, strings.Count(frame, "FINAL-ANSWER"))
			require.Equal(t, 1, p.messages.MessageTypeCount(types.MessageTypeAssistant))
		})
	}
}

func TestDifferentMessageIDsKeepRetryAnswerVisible(t *testing.T) {
	t.Parallel()
	p, sess := newContentTestPage(t)
	for _, event := range []runtime.Event{
		runtime.StreamStarted(sess.ID, "root"),
		runtime.AgentChoice("root", sess.ID, "[diagnostic](", "attempt-one"),
		runtime.AgentChoice("root", sess.ID, "FINAL-ANSWER)", "attempt-two"),
		runtime.StreamStopped(sess.ID, "root", "normal"),
	} {
		_, _ = p.handleRuntimeEvent(event)
	}
	require.Contains(t, ansi.Strip(p.messages.View()), "FINAL-ANSWER")
	require.Equal(t, 2, p.messages.MessageTypeCount(types.MessageTypeAssistant))
}

func TestCanonicalAssistantDoesNotMergeWithPreviousTurn(t *testing.T) {
	t.Parallel()
	p, sess := newContentTestPage(t)
	for _, event := range []runtime.Event{
		runtime.StreamStarted(sess.ID, "root"), runtime.AgentChoice("root", sess.ID, "first"), runtime.StreamStopped(sess.ID, "root", "normal"),
		runtime.StreamStarted(sess.ID, "root"), runtime.MessageAdded(sess.ID, session.NewAgentMessage("root", &chatapi.Message{Role: chatapi.MessageRoleAssistant, Content: "second"}), "root"), runtime.StreamStopped(sess.ID, "root", "normal"),
	} {
		_, _ = p.handleRuntimeEvent(event)
	}
	require.Equal(t, 2, p.messages.MessageTypeCount(types.MessageTypeAssistant))
	require.Contains(t, ansi.Strip(p.messages.View()), "second")
}

func TestPendingSpinnerDoesNotMergeDistinctMessageIDs(t *testing.T) {
	t.Parallel()
	p, sess := newContentTestPage(t)
	_, _ = p.handleRuntimeEvent(runtime.AgentChoice("root", sess.ID, "[diagnostic](", "first"))
	p.setPendingResponse(true)
	_, _ = p.handleRuntimeEvent(runtime.AgentChoice("root", sess.ID, "FINAL-ANSWER)", "second"))
	require.Contains(t, ansi.Strip(p.messages.View()), "FINAL-ANSWER")
	require.Equal(t, 2, p.messages.MessageTypeCount(types.MessageTypeAssistant))
}

func TestCanonicalContentCannotRevealSuppressedToolXML(t *testing.T) {
	t.Parallel()
	p, sess := newContentTestPage(t)
	msg := session.NewAgentMessage("root", &chatapi.Message{Role: chatapi.MessageRoleAssistant, MessageID: "answer", Content: `safe prefix<tool_call>{"arguments":"PRIVATE-TOOL-ARGUMENT`})
	_, _ = p.handleRuntimeEvent(runtime.AgentChoice("root", sess.ID, "safe prefix", "answer"))
	_, _ = p.handleRuntimeEvent(runtime.MessageAdded(sess.ID, msg, "root"))
	require.Contains(t, ansi.Strip(p.messages.View()), "safe prefix")
	require.NotContains(t, ansi.Strip(p.messages.View()), "PRIVATE-TOOL-ARGUMENT")
	sess.AddMessage(msg)
	p.messages.LoadFromSession(sess, nil)
	require.NotContains(t, ansi.Strip(p.messages.View()), "PRIVATE-TOOL-ARGUMENT")
}

func TestRecoveredSessionClearsNestedBusyWithoutStartingQueuedRun(t *testing.T) {
	t.Parallel()
	p, sess := newContentTestPage(t)
	for _, id := range []string{sess.ID, "child", "nested"} {
		_, _ = p.handleRuntimeEvent(runtime.StreamStarted(id, "root"))
	}
	p.queue.queued = []queuedMessage{{content: "must not run"}}
	_, _ = p.handleRuntimeEvent(runtime.SessionRecovered(sess.ID))
	require.Zero(t, p.stream.depth)
	require.Empty(t, p.stream.agentStack)
	require.False(t, p.run.working)
	require.Len(t, p.queue.queued, 1)
}

func TestReasoningResetRuntimeEventReachesMessageList(t *testing.T) {
	t.Parallel()
	p, sess := newContentTestPage(t)
	for _, e := range []runtime.Event{
		runtime.AgentChoiceReasoning("root", sess.ID, "DECLINED", "answer"),
		runtime.AgentChoiceReasoningReset("root", sess.ID, "answer"),
		runtime.AgentChoiceReasoning("root", sess.ID, "FALLBACK", "answer"),
		runtime.StreamStopped(sess.ID, "root", "normal"),
	} {
		handled, _ := p.handleRuntimeEvent(e)
		require.True(t, handled)
	}
	require.Equal(t, 1, p.messages.MessageTypeCount(types.MessageTypeAssistantReasoningBlock))
	require.NotContains(t, ansi.Strip(p.messages.View()), "DECLINED")
}

func TestNestedStreamWithSameSessionAndAgentCompletesOnlyItsReplies(t *testing.T) {
	t.Parallel()
	p, sess := newContentTestPage(t)
	inputs := make(chan markdowntransform.Input, 20)
	display := markdowntransform.NewDisplay(func(_ context.Context, in markdowntransform.Input) (string, error) {
		inputs <- in
		return in.Markdown, nil
	})
	display.Start(t.Context())
	p.messages.SetMarkdownDisplay(display)

	for _, event := range []runtime.Event{
		&runtime.StreamStartedEvent{SessionID: sess.ID, StreamID: "parent", AgentContext: runtime.AgentContext{AgentName: "root"}},
		&runtime.AgentChoiceEvent{SessionID: sess.ID, StreamID: "parent", MessageID: "p", AgentContext: runtime.AgentContext{AgentName: "root"}, Content: "parent reply"},
		&runtime.StreamStartedEvent{SessionID: sess.ID, StreamID: "child", AgentContext: runtime.AgentContext{AgentName: "root"}},
		&runtime.AgentChoiceEvent{SessionID: sess.ID, StreamID: "child", MessageID: "c", AgentContext: runtime.AgentContext{AgentName: "root"}, Content: "child reply"},
	} {
		handled, _ := p.handleRuntimeEvent(event)
		require.True(t, handled)
	}
	snapshots := map[string]markdowntransform.Input{}
	expect := func(reply string, want bool, widerThan int) int {
		t.Helper()
		require.Eventually(t, func() bool {
			_ = p.messages.View()
			for {
				select {
				case in := <-inputs:
					snapshots[in.Markdown] = in
				default:
					got := snapshots[reply]
					return got.AvailableWidth > widerThan && got.IsStreaming == want
				}
			}
		}, 5*time.Second, time.Millisecond, "%q streaming: %t at width > %d", reply, want, widerThan)
		return snapshots[reply].AvailableWidth
	}
	expect("child reply", true, 0)
	parentWidth := expect("parent reply", true, 0)

	_, _ = p.handleRuntimeEvent(&runtime.StreamStoppedEvent{SessionID: sess.ID, StreamID: "child", AgentContext: runtime.AgentContext{AgentName: "root"}})
	expect("child reply", false, 0)
	// A new render width requires a post-stop snapshot of the existing reply.
	p.messages.SetSize(120, 40)
	expect("parent reply", true, parentWidth)
	require.Equal(t, 1, p.stream.depth)

	_, _ = p.handleRuntimeEvent(&runtime.StreamStoppedEvent{SessionID: sess.ID, StreamID: "parent", AgentContext: runtime.AgentContext{AgentName: "root"}})
	expect("parent reply", false, parentWidth)
}
