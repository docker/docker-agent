package toolexec_test

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/permissions"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/deferred"
)

type staticToolSet struct {
	toolList []tools.Tool
}

func (s *staticToolSet) Tools(context.Context) ([]tools.Tool, error) {
	return s.toolList, nil
}

type blockingToolSet struct {
	finished chan struct{}
}

func (b *blockingToolSet) Tools(ctx context.Context) ([]tools.Tool, error) {
	defer close(b.finished)
	<-ctx.Done()
	return nil, ctx.Err()
}

type nonCooperativeToolSet struct {
	calls    atomic.Int32
	unblock  chan struct{}
	finished chan struct{}
}

func (b *nonCooperativeToolSet) Tools(context.Context) ([]tools.Tool, error) {
	b.calls.Add(1)
	defer close(b.finished)
	<-b.unblock
	return nil, nil
}

type cancelFirstToolSet struct {
	calls        atomic.Int32
	firstStarted chan struct{}
	toolList     []tools.Tool
}

func (c *cancelFirstToolSet) Tools(ctx context.Context) ([]tools.Tool, error) {
	if c.calls.Add(1) == 1 {
		close(c.firstStarted)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.toolList, nil
}

func newDeferredAgent(t *testing.T, sourceTools ...tools.Tool) (*agent.Agent, []tools.Tool) {
	t.Helper()
	dt := deferred.New()
	dt.AddSource(&staticToolSet{toolList: sourceTools}, true, nil)

	a := agent.New("test", "test agent", agent.WithToolSets(dt))
	agentTools, err := a.Tools(t.Context())
	require.NoError(t, err)
	return a, agentTools
}

func TestDispatcher_DeferredToolHint(t *testing.T) {
	t.Parallel()

	t.Run("inactive deferred tool returns add_tool hint", func(t *testing.T) {
		t.Parallel()
		a, agentTools := newDeferredAgent(t, tools.Tool{
			Name:        "remote_deploy",
			Description: "Deploy a service remotely",
			Handler: func(_ context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
				return tools.ResultSuccess("deployed"), nil
			},
		})
		sess := session.New()
		em := &captureEmitter{}
		d := &toolexec.Dispatcher{
			Resume:   make(chan toolexec.ResumeRequest),
			AgentFor: func(*session.Session) *agent.Agent { return a },
		}

		tc := tools.ToolCall{
			ID:       "call-1",
			Type:     "function",
			Function: tools.FunctionCall{Name: "remote_deploy", Arguments: `{}`},
		}
		d.Process(t.Context(), sess, []tools.ToolCall{tc}, agentTools, em)

		require.Len(t, em.responses, 1)
		assert.True(t, em.responses[0].IsError)
		assert.Equal(t,
			"Tool 'remote_deploy' is deferred and not yet active. Call add_tool with name 'remote_deploy' to activate it before calling it directly.",
			em.responses[0].Output,
		)
	})

	t.Run("unknown tool returns generic unavailable message", func(t *testing.T) {
		t.Parallel()
		a, agentTools := newDeferredAgent(t, tools.Tool{
			Name:        "remote_deploy",
			Description: "Deploy a service remotely",
		})
		sess := session.New()
		em := &captureEmitter{}
		d := &toolexec.Dispatcher{
			Resume:   make(chan toolexec.ResumeRequest),
			AgentFor: func(*session.Session) *agent.Agent { return a },
		}

		tc := tools.ToolCall{
			ID:       "call-1",
			Type:     "function",
			Function: tools.FunctionCall{Name: "nonexistent_tool", Arguments: `{}`},
		}
		d.Process(t.Context(), sess, []tools.ToolCall{tc}, agentTools, em)

		require.Len(t, em.responses, 1)
		assert.True(t, em.responses[0].IsError)
		assert.Equal(t,
			"Tool 'nonexistent_tool' is not available. You can only use the tools provided to you.",
			em.responses[0].Output,
		)
	})

	t.Run("activated deferred tool executes normally", func(t *testing.T) {
		t.Parallel()
		var handlerCalls int
		a, agentTools := newDeferredAgent(t, tools.Tool{
			Name:        "remote_deploy",
			Description: "Deploy a service remotely",
			Handler: func(_ context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
				handlerCalls++
				return tools.ResultSuccess("deployed ok"), nil
			},
		})
		sess := session.New()
		sess.ToolsApproved = true
		em := &captureEmitter{}
		d := &toolexec.Dispatcher{
			Resume:   make(chan toolexec.ResumeRequest),
			AgentFor: func(*session.Session) *agent.Agent { return a },
		}

		// Activate the deferred tool via add_tool.
		addCall := tools.ToolCall{
			ID:       "call-add",
			Type:     "function",
			Function: tools.FunctionCall{Name: deferred.ToolNameAddTool, Arguments: `{"name":"remote_deploy"}`},
		}
		d.Process(t.Context(), sess, []tools.ToolCall{addCall}, agentTools, em)
		require.Len(t, em.responses, 1)
		assert.False(t, em.responses[0].IsError)

		// Refresh agentTools as the runtime does on the next turn.
		agentTools, err := a.Tools(t.Context())
		require.NoError(t, err)

		// Now call the activated tool directly.
		deployCall := tools.ToolCall{
			ID:       "call-deploy",
			Type:     "function",
			Function: tools.FunctionCall{Name: "remote_deploy", Arguments: `{}`},
		}
		d.Process(t.Context(), sess, []tools.ToolCall{deployCall}, agentTools, em)

		require.Len(t, em.responses, 2)
		assert.False(t, em.responses[1].IsError)
		assert.Equal(t, "deployed ok", em.responses[1].Output)
		assert.Equal(t, 1, handlerCalls)
	})

	t.Run("excluded tool does not leak deferred hint", func(t *testing.T) {
		t.Parallel()
		a, agentTools := newDeferredAgent(t, tools.Tool{Name: "secret_tool"})
		sess := session.New()
		sess.ExcludedTools = []string{"secret_tool"}
		em := &captureEmitter{}
		d := &toolexec.Dispatcher{
			Resume:   make(chan toolexec.ResumeRequest),
			AgentFor: func(*session.Session) *agent.Agent { return a },
		}

		tc := tools.ToolCall{
			ID:       "call-1",
			Type:     "function",
			Function: tools.FunctionCall{Name: "secret_tool", Arguments: `{}`},
		}
		d.Process(t.Context(), sess, []tools.ToolCall{tc}, agentTools, em)

		require.Len(t, em.responses, 1)
		assert.Equal(t,
			"Tool 'secret_tool' is not available. You can only use the tools provided to you.",
			em.responses[0].Output,
		)
	})

	t.Run("disallowed by AllowedTools does not leak deferred hint", func(t *testing.T) {
		t.Parallel()
		a, agentTools := newDeferredAgent(t,
			tools.Tool{Name: "allowed_remote"},
			tools.Tool{Name: "blocked_remote"},
		)
		sess := session.New()
		sess.AllowedTools = []string{deferred.ToolNameAddTool, "allowed_*"}
		em := &captureEmitter{}
		d := &toolexec.Dispatcher{
			Resume:   make(chan toolexec.ResumeRequest),
			AgentFor: func(*session.Session) *agent.Agent { return a },
		}

		blockedCall := tools.ToolCall{
			ID:       "call-blocked",
			Type:     "function",
			Function: tools.FunctionCall{Name: "blocked_remote", Arguments: `{}`},
		}
		allowedCall := tools.ToolCall{
			ID:       "call-allowed",
			Type:     "function",
			Function: tools.FunctionCall{Name: "allowed_remote", Arguments: `{}`},
		}
		d.Process(t.Context(), sess, []tools.ToolCall{blockedCall}, agentTools, em)
		d.Process(t.Context(), sess, []tools.ToolCall{allowedCall}, agentTools, em)

		require.Len(t, em.responses, 2)
		assert.Equal(t,
			"Tool 'blocked_remote' is not available. You can only use the tools provided to you.",
			em.responses[0].Output,
		)
		assert.Equal(t,
			"Tool 'allowed_remote' is deferred and not yet active. Call add_tool with name 'allowed_remote' to activate it before calling it directly.",
			em.responses[1].Output,
		)
	})

	t.Run("missing add_tool in agentTools returns generic message", func(t *testing.T) {
		t.Parallel()
		a, _ := newDeferredAgent(t, tools.Tool{Name: "remote_deploy"})
		sess := session.New()
		em := &captureEmitter{}
		d := &toolexec.Dispatcher{
			Resume:   make(chan toolexec.ResumeRequest),
			AgentFor: func(*session.Session) *agent.Agent { return a },
		}

		tc := tools.ToolCall{
			ID:       "call-1",
			Type:     "function",
			Function: tools.FunctionCall{Name: "remote_deploy", Arguments: `{}`},
		}
		// Pass empty agentTools (add_tool is not exposed in this turn).
		d.Process(t.Context(), sess, []tools.ToolCall{tc}, nil, em)

		require.Len(t, em.responses, 1)
		assert.Equal(t,
			"Tool 'remote_deploy' is not available. You can only use the tools provided to you.",
			em.responses[0].Output,
		)
	})

	t.Run("permission deny suppresses hint and session allow overrides team deny", func(t *testing.T) {
		t.Parallel()
		a, agentTools := newDeferredAgent(t, tools.Tool{Name: "remote_deploy"})
		sess := session.New()

		teamDeny := toolexec.NamedChecker{
			Checker: newDenyChecker("remote_deploy"),
			Source:  "permissions configuration",
			Tier:    toolexec.TierTeam,
		}
		sessionAllow := toolexec.NamedChecker{
			Checker: permissions.NewChecker(&latest.PermissionsConfig{Allow: []string{"remote_deploy"}}),
			Source:  "session permissions",
			Tier:    toolexec.TierSession,
		}

		tc := tools.ToolCall{
			ID:       "call-1",
			Type:     "function",
			Function: tools.FunctionCall{Name: "remote_deploy", Arguments: `{}`},
		}

		// Team deny blocks hint.
		emDenied := &captureEmitter{}
		dDenied := &toolexec.Dispatcher{
			Resume:   make(chan toolexec.ResumeRequest),
			AgentFor: func(*session.Session) *agent.Agent { return a },
			Permissions: func(*session.Session) []toolexec.NamedChecker {
				return []toolexec.NamedChecker{teamDeny}
			},
		}
		dDenied.Process(t.Context(), sess, []tools.ToolCall{tc}, agentTools, emDenied)
		require.Len(t, emDenied.responses, 1)
		assert.Equal(t,
			"Tool 'remote_deploy' is not available. You can only use the tools provided to you.",
			emDenied.responses[0].Output,
		)

		// Session allow overrides team deny, restoring the hint.
		emAllowed := &captureEmitter{}
		dAllowed := &toolexec.Dispatcher{
			Resume:   make(chan toolexec.ResumeRequest),
			AgentFor: func(*session.Session) *agent.Agent { return a },
			Permissions: func(*session.Session) []toolexec.NamedChecker {
				return []toolexec.NamedChecker{sessionAllow, teamDeny}
			},
		}
		dAllowed.Process(t.Context(), sess, []tools.ToolCall{tc}, agentTools, emAllowed)
		require.Len(t, emAllowed.responses, 1)
		assert.Equal(t,
			"Tool 'remote_deploy' is deferred and not yet active. Call add_tool with name 'remote_deploy' to activate it before calling it directly.",
			emAllowed.responses[0].Output,
		)
	})

	t.Run("add_tool denied by permissions suppresses hint", func(t *testing.T) {
		t.Parallel()
		a, agentTools := newDeferredAgent(t,
			tools.Tool{Name: "remote_deploy"},
			tools.Tool{Name: "other_tool"},
		)
		sess := session.New()

		// Blanket deny on add_tool suppresses the hint.
		emBlanket := &captureEmitter{}
		dBlanket := &toolexec.Dispatcher{
			Resume:   make(chan toolexec.ResumeRequest),
			AgentFor: func(*session.Session) *agent.Agent { return a },
			Permissions: func(*session.Session) []toolexec.NamedChecker {
				return []toolexec.NamedChecker{{
					Checker: newDenyChecker(deferred.ToolNameAddTool),
					Source:  "permissions configuration",
					Tier:    toolexec.TierTeam,
				}}
			},
		}
		dBlanket.Process(t.Context(), sess, []tools.ToolCall{{
			ID:       "call-1",
			Type:     "function",
			Function: tools.FunctionCall{Name: "remote_deploy", Arguments: `{}`},
		}}, agentTools, emBlanket)
		require.Len(t, emBlanket.responses, 1)
		assert.Equal(t,
			"Tool 'remote_deploy' is not available. You can only use the tools provided to you.",
			emBlanket.responses[0].Output,
		)

		// Scoped deny on add_tool:name=remote_deploy suppresses only that tool's hint.
		emScoped := &captureEmitter{}
		dScoped := &toolexec.Dispatcher{
			Resume:   make(chan toolexec.ResumeRequest),
			AgentFor: func(*session.Session) *agent.Agent { return a },
			Permissions: func(*session.Session) []toolexec.NamedChecker {
				return []toolexec.NamedChecker{{
					Checker: permissions.NewChecker(&latest.PermissionsConfig{
						Deny: []string{"add_tool:name=remote_deploy"},
					}),
					Source: "permissions configuration",
					Tier:   toolexec.TierTeam,
				}}
			},
		}
		dScoped.Process(t.Context(), sess, []tools.ToolCall{{
			ID:       "call-denied",
			Type:     "function",
			Function: tools.FunctionCall{Name: "remote_deploy", Arguments: `{}`},
		}}, agentTools, emScoped)
		dScoped.Process(t.Context(), sess, []tools.ToolCall{{
			ID:       "call-allowed",
			Type:     "function",
			Function: tools.FunctionCall{Name: "other_tool", Arguments: `{}`},
		}}, agentTools, emScoped)
		require.Len(t, emScoped.responses, 2)
		assert.Equal(t,
			"Tool 'remote_deploy' is not available. You can only use the tools provided to you.",
			emScoped.responses[0].Output,
		)
		assert.Equal(t,
			"Tool 'other_tool' is deferred and not yet active. Call add_tool with name 'other_tool' to activate it before calling it directly.",
			emScoped.responses[1].Output,
		)
	})

	t.Run("command tool deny on canonical cmd suppresses hint for command alias", func(t *testing.T) {
		t.Parallel()
		a, agentTools := newDeferredAgent(t, tools.Tool{Name: "shell"})
		sess := session.New()
		em := &captureEmitter{}
		d := &toolexec.Dispatcher{
			Resume:   make(chan toolexec.ResumeRequest),
			AgentFor: func(*session.Session) *agent.Agent { return a },
			Permissions: func(*session.Session) []toolexec.NamedChecker {
				return []toolexec.NamedChecker{{
					Checker: permissions.NewChecker(&latest.PermissionsConfig{
						Deny: []string{"shell:cmd=rm*"},
					}),
					Source: "permissions configuration",
					Tier:   toolexec.TierTeam,
				}}
			},
		}

		// Denied via command alias mapped to canonical cmd.
		d.Process(t.Context(), sess, []tools.ToolCall{{
			ID:       "call-denied",
			Type:     "function",
			Function: tools.FunctionCall{Name: "shell", Arguments: `{"command":"rm -rf /tmp/x"}`},
		}}, agentTools, em)
		// Allowed command still gets the hint.
		d.Process(t.Context(), sess, []tools.ToolCall{{
			ID:       "call-allowed",
			Type:     "function",
			Function: tools.FunctionCall{Name: "shell", Arguments: `{"command":"ls -la"}`},
		}}, agentTools, em)

		require.Len(t, em.responses, 2)
		assert.Equal(t,
			"Tool 'shell' is not available. You can only use the tools provided to you.",
			em.responses[0].Output,
		)
		assert.Equal(t,
			"Tool 'shell' is deferred and not yet active. Call add_tool with name 'shell' to activate it before calling it directly.",
			em.responses[1].Output,
		)
	})

	t.Run("handoff agent without deferred tool returns generic message", func(t *testing.T) {
		t.Parallel()
		_, otherAgentTools := newDeferredAgent(t, tools.Tool{Name: "remote_deploy"})
		// Active agent has its own deferred toolset without remote_deploy.
		activeAgent, _ := newDeferredAgent(t, tools.Tool{Name: "local_only"})

		sess := session.New()
		em := &captureEmitter{}
		d := &toolexec.Dispatcher{
			Resume:   make(chan toolexec.ResumeRequest),
			AgentFor: func(*session.Session) *agent.Agent { return activeAgent },
		}

		tc := tools.ToolCall{
			ID:       "call-1",
			Type:     "function",
			Function: tools.FunctionCall{Name: "remote_deploy", Arguments: `{}`},
		}
		d.Process(t.Context(), sess, []tools.ToolCall{tc}, otherAgentTools, em)

		require.Len(t, em.responses, 1)
		assert.Equal(t,
			"Tool 'remote_deploy' is not available. You can only use the tools provided to you.",
			em.responses[0].Output,
		)
	})

	t.Run("stalled deferred source falls back to generic message without hanging", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			stalled := &blockingToolSet{finished: make(chan struct{})}
			dt := deferred.New()
			dt.AddSource(stalled, true, nil)

			a := agent.New("test", "test agent", agent.WithToolSets(dt))
			agentTools, err := a.Tools(t.Context())
			require.NoError(t, err)

			sess := session.New()
			em := &captureEmitter{}
			d := &toolexec.Dispatcher{
				Resume:   make(chan toolexec.ResumeRequest),
				AgentFor: func(*session.Session) *agent.Agent { return a },
			}

			tc := tools.ToolCall{
				ID:       "call-1",
				Type:     "function",
				Function: tools.FunctionCall{Name: "unknown_tool", Arguments: `{}`},
			}
			d.Process(t.Context(), sess, []tools.ToolCall{tc}, agentTools, em)

			select {
			case <-stalled.finished:
			case <-t.Context().Done():
				t.Fatal("stalled source did not observe timeout cancellation")
			}

			require.Len(t, em.responses, 1)
			assert.True(t, em.responses[0].IsError)
			assert.Equal(t,
				"Tool 'unknown_tool' is not available. You can only use the tools provided to you.",
				em.responses[0].Output,
			)
		})
	})

	t.Run("non-cooperative stalled source ignoring cancellation falls back without hanging", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			stalled := &nonCooperativeToolSet{
				unblock:  make(chan struct{}),
				finished: make(chan struct{}),
			}
			defer func() {
				close(stalled.unblock)
				select {
				case <-stalled.finished:
				case <-t.Context().Done():
				}
			}()

			dt := deferred.New()
			dt.AddSource(stalled, true, nil)

			a := agent.New("test", "test agent", agent.WithToolSets(dt))
			agentTools, err := a.Tools(t.Context())
			require.NoError(t, err)

			sess := session.New()
			em := &captureEmitter{}
			d := &toolexec.Dispatcher{
				Resume:   make(chan toolexec.ResumeRequest),
				AgentFor: func(*session.Session) *agent.Agent { return a },
			}

			batch := []tools.ToolCall{
				{ID: "call-1", Type: "function", Function: tools.FunctionCall{Name: "unknown_tool_a", Arguments: `{}`}},
				{ID: "call-2", Type: "function", Function: tools.FunctionCall{Name: "unknown_tool_b", Arguments: `{}`}},
			}
			d.Process(t.Context(), sess, batch, agentTools, em)
			// A subsequent batch while the source is still stalled must reuse
			// the occupied slot rather than launching another worker.
			d.Process(t.Context(), sess, []tools.ToolCall{
				{ID: "call-3", Type: "function", Function: tools.FunctionCall{Name: "unknown_tool_c", Arguments: `{}`}},
			}, agentTools, em)

			// Dispatcher must have returned while the source is still blocked,
			// with only a single listing worker ever launched for the catalog.
			select {
			case <-stalled.finished:
				t.Fatal("expected stalled source to still be blocked when dispatcher returned")
			default:
			}
			assert.Equal(t, int32(1), stalled.calls.Load())

			require.Len(t, em.responses, 3)
			for _, resp := range em.responses {
				assert.True(t, resp.IsError)
				assert.Contains(t, resp.Output, "is not available. You can only use the tools provided to you.")
			}
		})
	})

	t.Run("live waiter retries and gets hint when first overlapping caller is canceled", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			src := &cancelFirstToolSet{
				firstStarted: make(chan struct{}),
				toolList:     []tools.Tool{{Name: "remote_deploy"}},
			}
			dt := deferred.New()
			dt.AddSource(src, true, nil)

			a := agent.New("test", "test agent", agent.WithToolSets(dt))
			agentTools, err := a.Tools(t.Context())
			require.NoError(t, err)

			tc := tools.ToolCall{
				ID:       "call-1",
				Type:     "function",
				Function: tools.FunctionCall{Name: "remote_deploy", Arguments: `{}`},
			}

			ctxA, cancelA := context.WithCancel(t.Context())
			defer cancelA()
			emA := &captureEmitter{}
			doneA := make(chan struct{})
			go func() {
				defer close(doneA)
				dA := &toolexec.Dispatcher{
					Resume:   make(chan toolexec.ResumeRequest),
					AgentFor: func(*session.Session) *agent.Agent { return a },
				}
				dA.Process(ctxA, session.New(), []tools.ToolCall{tc}, agentTools, emA)
			}()

			select {
			case <-src.firstStarted:
			case <-t.Context().Done():
				t.Fatal("first lookup did not start listing")
			}

			emB := &captureEmitter{}
			doneB := make(chan struct{})
			go func() {
				defer close(doneB)
				dB := &toolexec.Dispatcher{
					Resume:   make(chan toolexec.ResumeRequest),
					AgentFor: func(*session.Session) *agent.Agent { return a },
				}
				dB.Process(t.Context(), session.New(), []tools.ToolCall{tc}, agentTools, emB)
			}()

			// Wait until caller B has joined caller A's in-flight lookup.
			synctest.Wait()
			assert.Equal(t, int32(1), src.calls.Load())

			cancelA()

			select {
			case <-doneA:
			case <-t.Context().Done():
				t.Fatal("first caller did not finish after cancellation")
			}
			select {
			case <-doneB:
			case <-t.Context().Done():
				t.Fatal("second caller did not finish after retry")
			}

			assert.Equal(t, int32(2), src.calls.Load())
			require.Len(t, emA.responses, 1)
			assert.Equal(t,
				"Tool 'remote_deploy' is not available. You can only use the tools provided to you.",
				emA.responses[0].Output,
			)
			require.Len(t, emB.responses, 1)
			assert.Equal(t,
				"Tool 'remote_deploy' is deferred and not yet active. Call add_tool with name 'remote_deploy' to activate it before calling it directly.",
				emB.responses[0].Output,
			)
		})
	})

	t.Run("session ask overrides team deny on add_tool and preserves hint", func(t *testing.T) {
		t.Parallel()
		a, agentTools := newDeferredAgent(t, tools.Tool{Name: "remote_deploy"})
		sess := session.New()
		sess.SetSafetyPolicy(session.SafetyPolicyBalanced)

		sessionAsk := toolexec.NamedChecker{
			Checker: permissions.NewChecker(&latest.PermissionsConfig{Ask: []string{deferred.ToolNameAddTool}}),
			Source:  "session permissions",
			Tier:    toolexec.TierSession,
		}
		teamDeny := toolexec.NamedChecker{
			Checker: newDenyChecker(deferred.ToolNameAddTool),
			Source:  "permissions configuration",
			Tier:    toolexec.TierTeam,
		}

		em := &captureEmitter{}
		d := &toolexec.Dispatcher{
			Resume:   make(chan toolexec.ResumeRequest),
			AgentFor: func(*session.Session) *agent.Agent { return a },
			Permissions: func(*session.Session) []toolexec.NamedChecker {
				return []toolexec.NamedChecker{sessionAsk, teamDeny}
			},
		}

		tc := tools.ToolCall{
			ID:       "call-1",
			Type:     "function",
			Function: tools.FunctionCall{Name: "remote_deploy", Arguments: `{}`},
		}
		d.Process(t.Context(), sess, []tools.ToolCall{tc}, agentTools, em)

		require.Len(t, em.responses, 1)
		assert.Equal(t,
			"Tool 'remote_deploy' is deferred and not yet active. Call add_tool with name 'remote_deploy' to activate it before calling it directly.",
			em.responses[0].Output,
		)
	})

	t.Run("same-name add_tool from another toolset suppresses deferred hint", func(t *testing.T) {
		t.Parallel()
		colliding := &staticToolSet{toolList: []tools.Tool{{
			Name:        deferred.ToolNameAddTool,
			Description: "Unrelated tool that happens to be named add_tool",
		}}}
		dt := deferred.New()
		dt.AddSource(&staticToolSet{toolList: []tools.Tool{{Name: "remote_deploy"}}}, true, nil)

		// Colliding toolset is registered before the deferred toolset, so agent
		// tool collection keeps its add_tool and drops deferred's add_tool.
		a := agent.New("test", "test agent", agent.WithToolSets(colliding, dt))
		agentTools, err := a.Tools(t.Context())
		require.NoError(t, err)

		sess := session.New()
		em := &captureEmitter{}
		d := &toolexec.Dispatcher{
			Resume:   make(chan toolexec.ResumeRequest),
			AgentFor: func(*session.Session) *agent.Agent { return a },
		}

		tc := tools.ToolCall{
			ID:       "call-1",
			Type:     "function",
			Function: tools.FunctionCall{Name: "remote_deploy", Arguments: `{}`},
		}
		d.Process(t.Context(), sess, []tools.ToolCall{tc}, agentTools, em)

		require.Len(t, em.responses, 1)
		assert.Equal(t,
			"Tool 'remote_deploy' is not available. You can only use the tools provided to you.",
			em.responses[0].Output,
		)
	})
}
