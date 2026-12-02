package agui

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dagent "github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
)

// dispatchingProvider starts the background agent "worker", then answers once
// ready is closed.
type dispatchingProvider struct {
	*scriptedProvider

	ready <-chan struct{}
	calls atomic.Int32
}

func (p *dispatchingProvider) CreateChatCompletionStream(ctx context.Context, messages []chat.Message, tt []tools.Tool) (chat.MessageStream, error) {
	if p.calls.Add(1) > 1 {
		select {
		case <-p.ready:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return p.scriptedProvider.CreateChatCompletionStream(ctx, messages, tt)
}

// backgroundTeam has a root agent that hands off to a background worker
// calling tool, and answers "dispatched" once ready is closed.
func backgroundTeam(ready <-chan struct{}, tool tools.Tool) *team.Team {
	worker := dagent.New("worker", "You work",
		dagent.WithModel(script(toolCall(tool.Name, "{}"))),
		dagent.WithTools(tool),
	)
	root := dagent.New("root", "You delegate",
		dagent.WithModel(&dispatchingProvider{
			scriptedProvider: script(toolCall(agenttool.ToolNameRunBackgroundAgent, `{"agent":"worker","task":"wait"}`), text("dispatched")),
			ready:            ready,
		}),
		dagent.WithSubAgents(worker),
		dagent.WithToolSets(agenttool.New()),
	)
	return team.New(team.WithAgents(root, worker))
}

// Background agents ignore the request's cancellation on purpose: only
// closing the runtime stops them once the run has ended.
func TestRun_StopsBackgroundAgentsWhenTheRunEnds(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	var canceled atomic.Bool
	server := startServer(t, backgroundTeam(started, blockingTool(started, &canceled)), session.NewInMemorySessionStore(), RunOptions{})

	lines := server.run(t, userInput("thread-1", "run-1", "u1:Dispatch"))
	require.Equal(t, "RUN_FINISHED runId=run-1 threadId=thread-1", lines[len(lines)-1])

	assert.Eventually(t, canceled.Load, 5*time.Second, 10*time.Millisecond,
		"the background agent must be stopped once the run ends")
}

// A background agent's cleanup can outlast its cancellation. The response
// must still end as soon as the answer is ready, while shutdown waits for it.
func TestServe_ShutdownWaitsForBackgroundAgentCleanup(t *testing.T) {
	t.Parallel()

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCleanup := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseCleanup)
	hold := tools.Tool{
		Name:        "hold",
		Description: "test tool",
		Parameters:  map[string]any{},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			close(entered)
			<-release
			return tools.ResultSuccess("released"), nil
		},
	}
	srv := newServer(backgroundTeam(entered, hold), "root", session.NewInMemorySessionStore(), autonomous, testWorkspaceRoot)
	ln := listen(t)
	handler, err := srv.handler(RunOptions{}, ln.Addr())
	require.NoError(t, err)

	ctx, shutdown := context.WithCancel(t.Context())
	defer shutdown()
	served := make(chan error, 1)
	go func() { served <- srv.serve(ctx, &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}, ln) }()

	reqCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	target := &testServer{url: "http://" + ln.Addr().String() + Path}
	got, err := target.exchange(reqCtx, request{body: userInput("thread-1", "run-1", "u1:Dispatch")})
	require.NoError(t, err, "the response must not wait for the background agent's cleanup")
	lines := render(got.events)
	require.Equal(t, "RUN_FINISHED runId=run-1 threadId=thread-1", lines[len(lines)-1])

	shutdown()
	select {
	case err := <-served:
		t.Fatalf("shutdown must wait for the background agent's cleanup (err: %v)", err)
	case <-time.After(100 * time.Millisecond):
	}
	releaseCleanup()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not return once the cleanup finished")
	}
}
