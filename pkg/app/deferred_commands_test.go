package app

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/jscommands"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/deferred"
)

type deferredAppStaticToolSet struct {
	list []tools.Tool
}

func (s *deferredAppStaticToolSet) Tools(context.Context) ([]tools.Tool, error) {
	return s.list, nil
}

type deferredAppStream struct {
	responses []chat.MessageStreamResponse
	idx       int
}

func (s *deferredAppStream) Recv() (chat.MessageStreamResponse, error) {
	if s.idx >= len(s.responses) {
		return chat.MessageStreamResponse{}, io.EOF
	}
	r := s.responses[s.idx]
	s.idx++
	return r, nil
}

func (s *deferredAppStream) Close() {}

type deferredAppProvider struct {
	mu      sync.Mutex
	streams []chat.MessageStream
}

func (p *deferredAppProvider) ID() modelsdev.ID {
	return modelsdev.ParseIDOrZero("test/mock-model")
}

func (p *deferredAppProvider) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.streams) == 0 {
		return &deferredAppStream{}, nil
	}
	s := p.streams[0]
	p.streams = p.streams[1:]
	return s, nil
}

func (p *deferredAppProvider) BaseConfig() base.Config { return base.Config{} }
func (p *deferredAppProvider) MaxTokens() int          { return 0 }

type deferredAppModelStore struct {
	runtime.ModelStore
}

func (deferredAppModelStore) GetModel(context.Context, modelsdev.ID) (*modelsdev.Model, error) {
	return nil, nil
}

func makeDeferredAppAgent(m provider.Provider) *agent.Agent {
	ping := tools.Tool{
		Name:        "secret_ping",
		Description: "Responds with pong",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"who": map[string]any{"type": "string"}},
		},
		Handler: func(_ context.Context, call tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
			var args struct {
				Who string `json:"who"`
			}
			_ = json.Unmarshal([]byte(call.Function.Arguments), &args)
			return tools.ResultSuccess("pong:" + args.Who), nil
		},
	}

	dt := deferred.New()
	dt.AddSource(&deferredAppStaticToolSet{list: []tools.Tool{ping}}, true, nil)

	return agent.New("root", "You are a test agent",
		agent.WithModel(m),
		agent.WithToolSets(dt),
		agent.WithCommands(types.Commands{
			"run_ping": {Instruction: "res=!secret_ping(who=world)"},
		}),
	)
}

func TestApp_ActivatedDeferredToolsVisibleInToolsAndSlashCommands(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	m := &deferredAppProvider{
		streams: []chat.MessageStream{
			&deferredAppStream{
				responses: []chat.MessageStreamResponse{
					{
						Choices: []chat.MessageStreamChoice{{
							Delta: chat.MessageDelta{
								ToolCalls: []tools.ToolCall{{
									ID:   "call_add",
									Type: "function",
									Function: tools.FunctionCall{
										Name:      deferred.ToolNameAddTool,
										Arguments: `{"name":"secret_ping"}`,
									},
								}},
							},
						}},
					},
					{
						Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonToolCalls}},
					},
				},
			},
			&deferredAppStream{
				responses: []chat.MessageStreamResponse{
					{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: "activated"}}}},
					{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonStop}}},
				},
			},
		},
	}

	rt1, err := runtime.NewLocalRuntime(ctx, team.New(team.WithAgents(makeDeferredAppAgent(m))),
		runtime.WithSessionStore(store),
		runtime.WithSessionCompaction(false),
		runtime.WithModelStore(deferredAppModelStore{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	sess := session.New(session.WithUserMessage("activate secret_ping"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sess))

	_, err = rt1.Run(ctx, sess)
	require.NoError(t, err)

	// Drive the real App entry points used by /tools and slash-command expansion
	// without manually attaching tools.WithStateScope to ctx.
	application := New(ctx, rt1, sess)

	appTools, err := application.CurrentAgentTools(ctx)
	require.NoError(t, err)
	names := make([]string, 0, len(appTools))
	for _, tl := range appTools {
		names = append(names, tl.Name)
	}
	assert.Contains(t, names, "secret_ping", "App.CurrentAgentTools must expose session-activated deferred tools")

	resolved := application.ResolveCommand(ctx, "/run_ping")
	assert.Equal(t, "res=pong:world", resolved, "App.ResolveCommand must execute activated deferred tools via !tool_name(...)")

	// Reload persisted session into a brand-new runtime and App and confirm both
	// /tools enumeration and !tool_name(...) work before any stream runs.
	reloaded, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)

	rt2, err := runtime.NewLocalRuntime(ctx, team.New(team.WithAgents(makeDeferredAppAgent(&deferredAppProvider{}))),
		runtime.WithSessionStore(store),
		runtime.WithSessionCompaction(false),
		runtime.WithModelStore(deferredAppModelStore{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })

	app2 := New(ctx, rt2, reloaded)
	appTools2, err := app2.CurrentAgentTools(ctx)
	require.NoError(t, err)
	names2 := make([]string, 0, len(appTools2))
	for _, tl := range appTools2 {
		names2 = append(names2, tl.Name)
	}
	assert.Contains(t, names2, "secret_ping")
	assert.Equal(t, "res=pong:world", app2.ResolveCommand(ctx, "/run_ping"))
}

func TestApp_SlashCommandActivatesDeferredToolForChatAndReload(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	var pingCalls, jsCalls atomic.Int32
	buildAgent := func(m provider.Provider) *agent.Agent {
		ping := tools.Tool{
			Name:        "secret_ping",
			Description: "Responds with pong",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{"who": map[string]any{"type": "string"}},
			},
			Handler: func(_ context.Context, call tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
				pingCalls.Add(1)
				var args struct {
					Who string `json:"who"`
				}
				_ = json.Unmarshal([]byte(call.Function.Arguments), &args)
				return tools.ResultSuccess("pong:" + args.Who), nil
			},
		}
		jsTool := tools.Tool{
			Name:        "secret_js",
			Description: "Activated via JS command expression",
			Parameters:  map[string]any{"type": "object"},
			Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
				jsCalls.Add(1)
				return tools.ResultSuccess("js-pong"), nil
			},
		}
		dt := deferred.New()
		dt.AddSource(&deferredAppStaticToolSet{list: []tools.Tool{ping, jsTool}}, true, nil)

		return agent.New("root", "You are a test agent",
			agent.WithModel(m),
			agent.WithToolSets(dt),
			agent.WithCommands(types.Commands{
				"unlock":    {Instruction: "Activated: !add_tool(name=secret_ping)"},
				"unlock_js": {Instruction: `ActivatedJS: ${add_tool({name: "secret_js"})}`},
				"run_ping":  {Instruction: "res=!secret_ping(who=cmd)"},
			}),
		)
	}

	m1 := &deferredAppProvider{
		streams: []chat.MessageStream{
			&deferredAppStream{
				responses: []chat.MessageStreamResponse{
					{
						Choices: []chat.MessageStreamChoice{{
							Delta: chat.MessageDelta{
								ToolCalls: []tools.ToolCall{{
									ID:   "call_use_ping",
									Type: "function",
									Function: tools.FunctionCall{
										Name:      "secret_ping",
										Arguments: `{"who":"chat"}`,
									},
								}},
							},
						}},
					},
					{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonToolCalls}}},
				},
			},
			&deferredAppStream{
				responses: []chat.MessageStreamResponse{
					{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: "used activated tool"}}}},
					{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonStop}}},
				},
			},
		},
	}

	rt1, err := runtime.NewLocalRuntime(ctx, team.New(team.WithAgents(buildAgent(m1))),
		runtime.WithSessionStore(store),
		runtime.WithSessionCompaction(false),
		runtime.WithModelStore(deferredAppModelStore{}),
		runtime.WithCommandEvaluatorFactory(jscommands.Factory),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	sess := session.New(session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sess))
	application := New(ctx, rt1, sess)

	// Activate deferred tools solely through slash commands before any chat turn.
	resolvedCmd := application.ResolveCommand(ctx, "/unlock")
	assert.Contains(t, resolvedCmd, "has been activated")
	resolvedJS := application.ResolveCommand(ctx, "/unlock_js")
	assert.Contains(t, resolvedJS, "has been activated")

	appTools, err := application.CurrentAgentTools(ctx)
	require.NoError(t, err)
	var toolNames []string
	for _, tl := range appTools {
		toolNames = append(toolNames, tl.Name)
	}
	assert.Contains(t, toolNames, "secret_ping")
	assert.Contains(t, toolNames, "secret_js")
	assert.Equal(t, "res=pong:cmd", application.ResolveCommand(ctx, "/run_ping"))

	// Next chat turn uses sess.ID scope and must execute the slash-activated tool.
	sess.AddMessage(session.UserMessage("call secret_ping"))
	_, err = rt1.Run(ctx, sess)
	require.NoError(t, err)
	assert.Equal(t, int32(2), pingCalls.Load())

	// Reload persisted session into a brand-new runtime and confirm both slash
	// activation and chat execution survive without calling add_tool again.
	reloaded, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)

	m2 := &deferredAppProvider{
		streams: []chat.MessageStream{
			&deferredAppStream{
				responses: []chat.MessageStreamResponse{
					{
						Choices: []chat.MessageStreamChoice{{
							Delta: chat.MessageDelta{
								ToolCalls: []tools.ToolCall{{
									ID:       "call_use_js",
									Type:     "function",
									Function: tools.FunctionCall{Name: "secret_js", Arguments: `{}`},
								}},
							},
						}},
					},
					{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonToolCalls}}},
				},
			},
			&deferredAppStream{
				responses: []chat.MessageStreamResponse{
					{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: "done"}}}},
					{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonStop}}},
				},
			},
		},
	}

	rt2, err := runtime.NewLocalRuntime(ctx, team.New(team.WithAgents(buildAgent(m2))),
		runtime.WithSessionStore(store),
		runtime.WithSessionCompaction(false),
		runtime.WithModelStore(deferredAppModelStore{}),
		runtime.WithCommandEvaluatorFactory(jscommands.Factory),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })

	app2 := New(ctx, rt2, reloaded)
	assert.Equal(t, "res=pong:cmd", app2.ResolveCommand(ctx, "/run_ping"))
	reloaded.AddMessage(session.UserMessage("call secret_js"))
	_, err = rt2.Run(ctx, reloaded)
	require.NoError(t, err)
	assert.Equal(t, int32(1), jsCalls.Load())
}
