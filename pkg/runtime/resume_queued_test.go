package runtime

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

// queuedInputHarness is a runtime whose user_prompt_submit,
// user_followup_submit and user_steering_messages_submit hooks record their
// calls and block the run when veto is set to the hook's event.
type queuedInputHarness struct {
	rt   *LocalRuntime
	prov *messageRecordingProvider

	mu    sync.Mutex
	fired []hooks.EventType
	veto  hooks.EventType
}

func newQueuedInputHarness(t *testing.T) *queuedInputHarness {
	t.Helper()
	h := &queuedInputHarness{prov: &messageRecordingProvider{
		id:      "test/mock-model",
		streams: []*mockStream{newStreamBuilder().AddContent("ok").AddStopWithUsage(3, 2).Build()},
	}}
	hook := []latest.HookDefinition{{Type: "builtin", Command: "queued-input-hook"}}
	root := agent.New("root", "test agent",
		agent.WithModel(h.prov),
		agent.WithHooks(&latest.HooksConfig{
			UserPromptSubmit:           hook,
			UserFollowupSubmit:         hook,
			UserSteeringMessagesSubmit: hook,
		}),
	)
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)
	require.NoError(t, rt.hooksRegistry.RegisterBuiltin("queued-input-hook",
		func(_ context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.fired = append(h.fired, in.HookEventName)
			if in.HookEventName == h.veto {
				stop := false
				return &hooks.Output{Continue: &stop, StopReason: "vetoed"}, nil
			}
			return nil, nil
		}))
	h.rt = rt
	return h
}

func (h *queuedInputHarness) run(t *testing.T, sess *session.Session, opts ...RunOption) {
	t.Helper()
	for range h.rt.RunStreamWithOptions(t.Context(), sess, opts...) {
	}
}

func (h *queuedInputHarness) firedHooks() []hooks.EventType {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fired
}

func answeredSession(extra ...*session.Message) *session.Session {
	sess := session.New()
	sess.AddMessage(session.UserMessage("hi"))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, Content: "hello"}))
	for _, m := range extra {
		sess.AddMessage(m)
	}
	return sess
}

func lastMessageContent(msgs []chat.Message) string {
	if len(msgs) == 0 {
		return ""
	}
	return msgs[len(msgs)-1].Content
}

// A run without new input takes a queued follow-up, with its own hook,
// before its first model call instead of at the end of a turn.
func TestRunStream_PromptlessRunTakesFollowUpBeforeModelCall(t *testing.T) {
	t.Parallel()
	h := newQueuedInputHarness(t)
	require.NoError(t, h.rt.FollowUp(t.Context(), QueuedMessage{Content: "and the docs"}))

	h.run(t, answeredSession())

	assert.Equal(t, []hooks.EventType{hooks.EventUserFollowupSubmit}, h.firedHooks())
	require.Len(t, h.prov.recordedMessages, 1)
	assert.Equal(t, "and the docs", lastMessageContent(h.prov.recordedMessages[0]))
}

func TestRunStreamWithOptions_ResumeQueuedOnly(t *testing.T) {
	t.Parallel()

	t.Run("nothing queued stops before the model", func(t *testing.T) {
		t.Parallel()
		h := newQueuedInputHarness(t)
		h.run(t, answeredSession(), ResumeQueuedOnly())
		assert.Empty(t, h.prov.recordedMessages)
	})

	t.Run("vetoed follow-up stops before the model", func(t *testing.T) {
		t.Parallel()
		h := newQueuedInputHarness(t)
		h.veto = hooks.EventUserFollowupSubmit
		require.NoError(t, h.rt.FollowUp(t.Context(), QueuedMessage{Content: "f"}))
		h.run(t, answeredSession(), ResumeQueuedOnly())
		assert.Equal(t, []hooks.EventType{hooks.EventUserFollowupSubmit}, h.firedHooks())
		assert.Empty(t, h.prov.recordedMessages)
	})

	t.Run("vetoed steer stops before the model", func(t *testing.T) {
		t.Parallel()
		h := newQueuedInputHarness(t)
		h.veto = hooks.EventUserSteeringMessagesSubmit
		require.NoError(t, h.rt.Steer(t.Context(), QueuedMessage{Content: "s"}))
		h.run(t, answeredSession(), ResumeQueuedOnly())
		assert.Equal(t, []hooks.EventType{hooks.EventUserSteeringMessagesSubmit}, h.firedHooks())
		assert.Empty(t, h.prov.recordedMessages)
	})

	// A transcript that ends on a user message (e.g. a turn that failed
	// before answering, then a skipped compaction) is not the run's prompt:
	// user_prompt_submit does not fire again, and the model answers that
	// message together with the queued input.
	t.Run("trailing user message is not the prompt", func(t *testing.T) {
		t.Parallel()
		h := newQueuedInputHarness(t)
		require.NoError(t, h.rt.FollowUp(t.Context(), QueuedMessage{Content: "f"}))
		h.run(t, answeredSession(session.UserMessage("unanswered")), ResumeQueuedOnly())
		assert.Equal(t, []hooks.EventType{hooks.EventUserFollowupSubmit}, h.firedHooks())
		require.Len(t, h.prov.recordedMessages, 1)
		msgs := h.prov.recordedMessages[0]
		require.GreaterOrEqual(t, len(msgs), 2)
		assert.Equal(t, "unanswered", msgs[len(msgs)-2].Content)
		assert.Equal(t, "f", lastMessageContent(msgs))
	})

	// Routed sessions take queued input only at an invocation boundary, never
	// ahead of the routing decision: the run leaves it queued.
	t.Run("routed session leaves the input queued", func(t *testing.T) {
		t.Parallel()
		h := newQueuedInputHarness(t)
		require.NoError(t, h.rt.FollowUp(t.Context(), QueuedMessage{Content: "f"}))
		sess := answeredSession()
		sess.SetRouted()
		h.run(t, sess, ResumeQueuedOnly())
		assert.Empty(t, h.firedHooks())
		assert.Empty(t, h.prov.recordedMessages)
		assert.Equal(t, 1, h.rt.QueueStatus().FollowupDepth)
	})
}
