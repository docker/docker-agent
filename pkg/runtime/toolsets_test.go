package runtime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/structuredoutput"
	"github.com/docker/docker-agent/pkg/tools/lifecycle"
)

type fakeMCPPromptToolSet struct {
	prompts    []tools.PromptInfo
	listErr    error
	getResults map[string]*mcp.GetPromptResult
	getErrors  map[string]error
	lastArgs   map[string]string
}

var (
	_ tools.ToolSet    = (*fakeMCPPromptToolSet)(nil)
	_ mcpPromptToolset = (*fakeMCPPromptToolSet)(nil)
)

func (*fakeMCPPromptToolSet) Tools(context.Context) ([]tools.Tool, error) { return nil, nil }

func (f *fakeMCPPromptToolSet) ListPrompts(context.Context) ([]tools.PromptInfo, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.prompts, nil
}

func (f *fakeMCPPromptToolSet) GetPrompt(_ context.Context, name string, arguments map[string]string) (*mcp.GetPromptResult, error) {
	f.lastArgs = arguments
	if err, ok := f.getErrors[name]; ok {
		return nil, err
	}
	if res, ok := f.getResults[name]; ok {
		return res, nil
	}
	return nil, errors.New("prompt not found")
}

func TestToolsetCoordinator_Statuses(t *testing.T) {
	t.Parallel()

	ready := &statefulToolset{desc: "ready-ts", info: lifecycle.StateInfo{State: lifecycle.StateReady}}
	root := agent.New("root", "", agent.WithToolSets(ready))
	tm := team.New(team.WithAgents(root))

	var c toolsetCoordinator
	assert.Nil(t, c.currentAgentStatuses())
	assert.Nil(t, c.agentStatuses("root"))

	c.init(toolsetDeps{
		team:         tm,
		currentAgent: func() *agent.Agent { return root },
	})

	got := c.currentAgentStatuses()
	require.Len(t, got, 1)
	assert.Equal(t, lifecycle.StateReady, got[0].State)

	byName := c.agentStatuses("root")
	require.Len(t, byName, 1)
	assert.Equal(t, lifecycle.StateReady, byName[0].State)
	assert.Nil(t, c.agentStatuses("missing"))
}

func TestToolsetCoordinator_RestartToolset(t *testing.T) {
	t.Parallel()

	t.Run("no active agent", func(t *testing.T) {
		t.Parallel()
		var c toolsetCoordinator
		require.ErrorContains(t, c.restartToolset(t.Context(), "any"), "no active agent")
	})

	t.Run("not found and non-restartable", func(t *testing.T) {
		t.Parallel()
		nonRestartable := tools.WithName(&toolListToolset{desc: "plain"}, "plain")
		root := agent.New("root", "", agent.WithToolSets(nonRestartable))
		var c toolsetCoordinator
		c.init(toolsetDeps{currentAgent: func() *agent.Agent { return root }})

		require.ErrorContains(t, c.restartToolset(t.Context(), "missing"), "not found")
		require.ErrorContains(t, c.restartToolset(t.Context(), "plain"), "does not support restart")
	})

	t.Run("shadowed display name skips non-restartable to restart first restartable", func(t *testing.T) {
		t.Parallel()
		nonRestartable := tools.WithName(&toolListToolset{desc: "builtin"}, "shared")
		restartable := &restartableToolset{
			desc:  "mcp",
			state: lifecycle.StateInfo{State: lifecycle.StateReady},
		}
		root := agent.New("root", "", agent.WithToolSets(nonRestartable, tools.WithName(restartable, "shared")))
		var c toolsetCoordinator
		c.init(toolsetDeps{currentAgent: func() *agent.Agent { return root }})

		require.NoError(t, c.restartToolset(t.Context(), "shared"))
		assert.Equal(t, 1, restartable.restartCall)
	})
}

func TestToolsetCoordinator_MCPPrompts(t *testing.T) {
	t.Parallel()

	t.Run("no active agent", func(t *testing.T) {
		t.Parallel()
		var c toolsetCoordinator
		assert.Empty(t, c.currentMCPPrompts(t.Context()))
		_, err := c.executeMCPPrompt(t.Context(), "greet", nil)
		require.ErrorContains(t, err, "no current agent")
	})

	t.Run("discovery aggregates across toolsets and tolerates errors", func(t *testing.T) {
		t.Parallel()
		failing := &fakeMCPPromptToolSet{listErr: errors.New("server down")}
		first := &fakeMCPPromptToolSet{
			prompts: []tools.PromptInfo{{
				Name:        "review",
				Description: "Review PR",
				Arguments:   []tools.PromptArgument{{Name: "pr", Description: "PR number", Required: true}},
			}},
		}
		second := &fakeMCPPromptToolSet{
			prompts: []tools.PromptInfo{{Name: "summarize", Description: "Summarize text"}},
		}
		root := agent.New("root", "", agent.WithToolSets(failing, first, second))
		var c toolsetCoordinator
		c.init(toolsetDeps{currentAgent: func() *agent.Agent { return root }})

		got := c.currentMCPPrompts(t.Context())
		require.Len(t, got, 2)
		assert.Equal(t, "Review PR", got["review"].Description)
		require.Len(t, got["review"].Arguments, 1)
		assert.Equal(t, "pr", got["review"].Arguments[0].Name)
		assert.True(t, got["review"].Arguments[0].Required)
		assert.Equal(t, "Summarize text", got["summarize"].Description)
	})

	t.Run("execute falls through on prompt not found and formats content", func(t *testing.T) {
		t.Parallel()
		first := &fakeMCPPromptToolSet{
			getErrors: map[string]error{"boom": errors.New("upstream error")},
		}
		second := &fakeMCPPromptToolSet{
			getResults: map[string]*mcp.GetPromptResult{
				"multi": {
					Messages: []*mcp.PromptMessage{
						{Content: &mcp.TextContent{Text: "hello"}},
						{Content: &mcp.ImageContent{MIMEType: "image/png"}},
					},
				},
				"empty": {},
			},
		}
		root := agent.New("root", "", agent.WithToolSets(first, second))
		var c toolsetCoordinator
		c.init(toolsetDeps{currentAgent: func() *agent.Agent { return root }})

		out, err := c.executeMCPPrompt(t.Context(), "multi", map[string]string{"k": "v"})
		require.NoError(t, err)
		assert.Equal(t, "hello\n\n[Non-text content: *mcp.ImageContent]", out)
		assert.Equal(t, map[string]string{"k": "v"}, second.lastArgs)

		emptyOut, err := c.executeMCPPrompt(t.Context(), "empty", nil)
		require.NoError(t, err)
		assert.Equal(t, "No content returned from MCP prompt", emptyOut)

		_, err = c.executeMCPPrompt(t.Context(), "boom", nil)
		require.ErrorContains(t, err, "upstream error")

		_, err = c.executeMCPPrompt(t.Context(), "missing", nil)
		require.ErrorContains(t, err, "not found in any active toolset")
	})
}

func TestToolsetCoordinator_ToolsChangedAndClose(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ts := &subscribableToolSet{}
		root := agent.New("root", "", agent.WithToolSets(ts))
		tm := team.New(team.WithAgents(root))

		var c toolsetCoordinator
		c.init(toolsetDeps{
			team:         tm,
			ctx:          t.Context,
			currentAgent: func() *agent.Agent { return root },
		})
		t.Cleanup(func() {
			require.NoError(t, c.close(t.Context()))
		})

		var firstCalls, secondCalls atomic.Int32
		c.setOnToolsChanged(func(Event) { firstCalls.Add(1) })
		c.setOnToolsChanged(func(Event) { secondCalls.Add(1) })
		assert.Equal(t, int32(1), ts.live.Load(), "re-registering replaces previous subscription")

		ts.fire()
		assert.Zero(t, firstCalls.Load())
		assert.Equal(t, int32(1), secondCalls.Load())

		started := make(chan context.Context, 1)
		worker := &extraWorker{run: func(ctx context.Context) { started <- ctx; <-ctx.Done() }}
		sess := session.New(session.WithExtraToolSets([]tools.ToolSet{worker}))
		c.skillSubSessionTools(t.Context(), sess, root, nil)
		synctest.Wait()

		var runCtx context.Context
		select {
		case runCtx = <-started:
		default:
			t.Fatal("extra toolset worker did not start")
		}

		require.NoError(t, c.close(t.Context()))
		assert.Zero(t, ts.live.Load(), "close must unsubscribe tools-changed listeners")
		require.ErrorIs(t, runCtx.Err(), context.Canceled, "close must stop owned extra toolsets")

		ts.fire()
		assert.Equal(t, int32(1), secondCalls.Load())
	})
}

func TestNewLocalRuntime_CustomOptOnToolsChanged(t *testing.T) {
	t.Parallel()

	ts := &subscribableToolSet{}
	root := agent.New("root", "",
		agent.WithModel(&mockProvider{id: "test/m"}),
		agent.WithToolSets(ts),
	)
	tm := team.New(team.WithAgents(root))

	var calls atomic.Int32
	customOpt := func(r *LocalRuntime) {
		r.OnToolsChanged(func(Event) {
			calls.Add(1)
		})
	}

	rt, err := NewLocalRuntime(t.Context(), tm, WithModelStore(mockModelStore{}), customOpt)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	assert.Equal(t, int32(1), ts.live.Load(), "custom Opt calling OnToolsChanged must subscribe immediately")
	ts.fire()
	assert.Equal(t, int32(1), calls.Load(), "toolset change after construction must invoke handler registered in Opt")
}

func TestToolsetCoordinator_GetToolsLifecycleAndTelemetry(t *testing.T) {
	t.Parallel()

	t.Run("lifecycle events toggle", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "",
			agent.WithModel(&mockProvider{id: "test/m"}),
			agent.WithToolSets(&toolListToolset{desc: "ts", names: []string{"t1"}}),
		)
		var c toolsetCoordinator

		var withLifecycle []Event
		got, err := c.getTools(t.Context(), session.New(), root, nil, EventSinkFunc(func(e Event) {
			withLifecycle = append(withLifecycle, e)
		}), true)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Len(t, withLifecycle, 2)
		assert.IsType(t, &MCPInitStartedEvent{}, withLifecycle[0])
		assert.IsType(t, &MCPInitFinishedEvent{}, withLifecycle[1])

		var withoutLifecycle []Event
		_, err = c.getTools(t.Context(), session.New(), root, nil, EventSinkFunc(func(e Event) {
			withoutLifecycle = append(withoutLifecycle, e)
		}), false)
		require.NoError(t, err)
		assert.Empty(t, withoutLifecycle)
	})

	t.Run("records telemetry error on failure", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "",
			agent.WithModel(&mockProvider{id: "test/m"}),
			agent.WithStructuredOutput(toolModeStructuredOutput()),
			agent.WithToolSets(&toolListToolset{desc: "ts", names: []string{structuredoutput.ToolName}}),
		)

		tel := &recordingTelemetry{}
		var c toolsetCoordinator
		c.init(toolsetDeps{telemetry: tel})

		_, err := c.getTools(t.Context(), session.New(), root, nil, EventSinkFunc(func(Event) {}), false)
		require.Error(t, err)
		tel.mu.Lock()
		defer tel.mu.Unlock()
		require.Len(t, tel.errors, 1)
		assert.Equal(t, err.Error(), tel.errors[0])
	})
}
