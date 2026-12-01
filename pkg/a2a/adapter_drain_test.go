package a2a

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dagent "github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/servesafety"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
)

// stallingStream yields its chunks and then parks until the model call is
// cancelled, standing in for a provider that only stops on cancellation.
type stallingStream struct {
	ctx    context.Context //nolint:containedctx // the model-call context, inspected after the adapter returns
	chunks []string
	closed atomic.Bool
}

func (s *stallingStream) Recv() (chat.MessageStreamResponse, error) {
	if len(s.chunks) > 0 {
		chunk := s.chunks[0]
		s.chunks = s.chunks[1:]
		return chat.MessageStreamResponse{
			Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: chunk}}},
		}, nil
	}
	<-s.ctx.Done()
	return chat.MessageStreamResponse{}, s.ctx.Err()
}

func (s *stallingStream) Close() { s.closed.Store(true) }

type stallingProvider struct {
	chunks []string

	mu     sync.Mutex
	stream *stallingStream
}

func (p *stallingProvider) ID() modelsdev.ID { return modelsdev.NewID("test", "mock-model") }

func (p *stallingProvider) CreateChatCompletionStream(ctx context.Context, _ []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stream = &stallingStream{ctx: ctx, chunks: p.chunks}
	return p.stream, nil
}

func (p *stallingProvider) BaseConfig() base.Config { return base.Config{} }

func (p *stallingProvider) MaxTokens() int { return 0 }

func (p *stallingProvider) current() *stallingStream {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stream
}

// When the ADK consumer stops early, the adapter must cancel the runtime it
// started and wait for the stream to close before returning, rather than
// leaving the model call running in the background.
func TestRunDockerAgent_EarlyStopCancelsAndDrainsRuntime(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		chunks []string
		stop   func(ctx *fakeInvocationContext) bool
	}{
		{
			name:   "consumer breaks",
			chunks: []string{"first"},
			stop:   func(*fakeInvocationContext) bool { return true },
		},
		{
			name:   "invocation ended",
			chunks: []string{"first", "second"},
			stop:   func(ctx *fakeInvocationContext) bool { ctx.EndInvocation(); return false },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			prov := &stallingProvider{chunks: tc.chunks}
			tm, root := newTeamWithProvider(prov)
			store := session.NewInMemorySessionStore()
			ctx := newFakeInvocationContext(t.Context(), "a2a-ctx-drain-"+tc.name, "Hi")

			var yielded int
			for _, err := range runDockerAgent(ctx, tm, root.Name(), root, store, servesafety.Resolved{Policy: session.SafetyPolicyRestricted}, testWorkspaceRoot, testApprovals(ctx)) {
				require.NoError(t, err)
				yielded++
				if tc.stop(ctx) {
					break
				}
			}
			assert.Equal(t, 1, yielded)

			stream := prov.current()
			require.NotNil(t, stream, "the model must have been called")
			require.ErrorIs(t, stream.ctx.Err(), context.Canceled, "the adapter must cancel the runtime it abandons")
			assert.True(t, stream.closed.Load(), "the adapter must drain the runtime stream before returning")
		})
	}
}

// blockingWorker is a model that never answers until its call is cancelled.
type blockingWorker struct {
	started chan struct{}
	once    sync.Once
	ctx     atomic.Pointer[context.Context]
}

func (w *blockingWorker) ID() modelsdev.ID { return modelsdev.NewID("test", "worker") }

func (w *blockingWorker) CreateChatCompletionStream(ctx context.Context, _ []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
	w.ctx.Store(&ctx)
	w.once.Do(func() { close(w.started) })
	return &stallingStream{ctx: ctx}, nil
}

func (w *blockingWorker) BaseConfig() base.Config { return base.Config{} }

func (w *blockingWorker) MaxTokens() int { return 0 }

// dispatchingProvider starts a background agent, then answers once ready is closed.
type dispatchingProvider struct {
	ready <-chan struct{}
	calls atomic.Int32
}

func (p *dispatchingProvider) ID() modelsdev.ID { return modelsdev.NewID("test", "mock-model") }

func (p *dispatchingProvider) CreateChatCompletionStream(ctx context.Context, _ []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
	if p.calls.Add(1) == 1 {
		return &mockStream{responses: []chat.MessageStreamResponse{
			{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{ToolCalls: []tools.ToolCall{{
				ID: "call-1", Type: "function",
				Function: tools.FunctionCall{Name: agenttool.ToolNameRunBackgroundAgent, Arguments: `{"agent":"worker","task":"wait"}`},
			}}}}}},
			{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonToolCalls}}},
		}}, nil
	}
	select {
	case <-p.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &mockStream{responses: []chat.MessageStreamResponse{
		{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: "dispatched"}}}},
		{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonStop}}},
	}}, nil
}

func (p *dispatchingProvider) BaseConfig() base.Config { return base.Config{} }

func (p *dispatchingProvider) MaxTokens() int { return 0 }

// Background agents ignore the request's cancellation on purpose, and a new
// runtime serves every A2A request: one left running when its invocation ends
// can no longer be reached, so the runtime must be closed to stop it.
func TestRunDockerAgent_StopsBackgroundAgentsWhenTheRunEnds(t *testing.T) {
	t.Parallel()

	worker := &blockingWorker{started: make(chan struct{})}
	child := dagent.New("worker", "You work", dagent.WithModel(worker))
	root := dagent.New("root", "You delegate",
		dagent.WithModel(&dispatchingProvider{ready: worker.started}),
		dagent.WithSubAgents(child),
		dagent.WithToolSets(agenttool.New()),
	)
	tm := team.New(team.WithAgents(root, child))
	ctx := newFakeInvocationContext(t.Context(), "a2a-ctx-background", "Go")

	var final string
	for ev, err := range runDockerAgent(ctx, tm, root.Name(), root, session.NewInMemorySessionStore(), servesafety.Resolved{Policy: session.SafetyPolicyAutonomous}, testWorkspaceRoot, testApprovals(ctx)) {
		require.NoError(t, err)
		if ev.TurnComplete {
			final = eventText(t, ev)
		}
	}
	require.Equal(t, "dispatched", final)

	workerCtx := worker.ctx.Load()
	require.NotNil(t, workerCtx, "the background agent must have called its model")
	// The runtime is closed off the response path.
	assert.Eventually(t, func() bool { return errors.Is((*workerCtx).Err(), context.Canceled) }, 5*time.Second, 10*time.Millisecond,
		"the background agent must be stopped once the run ends")
}
