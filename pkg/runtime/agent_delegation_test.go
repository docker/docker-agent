package runtime

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/permissions"
	"github.com/docker/docker-agent/pkg/prompt"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/safety"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/skills"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
	"github.com/docker/docker-agent/pkg/tools/builtin/handoff"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
	"github.com/docker/docker-agent/pkg/tools/builtin/transfertask"
)

func TestBuildTaskSystemMessage(t *testing.T) {
	t.Parallel()

	t.Run("with expected output", func(t *testing.T) {
		msg := buildTaskSystemMessage("do the thing", "a result", nil)
		assert.Contains(t, msg, "<task>\ndo the thing\n</task>")
		assert.Contains(t, msg, "<expected_output>\na result\n</expected_output>")
		assert.NotContains(t, msg, "<attached_files>")
	})

	t.Run("without expected output", func(t *testing.T) {
		msg := buildTaskSystemMessage("do the thing", "", nil)
		assert.Contains(t, msg, "<task>\ndo the thing\n</task>")
		assert.NotContains(t, msg, "expected_output")
		assert.NotContains(t, msg, "<attached_files>")
	})

	t.Run("with attached files", func(t *testing.T) {
		fooPath, _ := filepath.Abs("/abs/foo.go")
		barPath, _ := filepath.Abs("/abs/bar.go")
		msg := buildTaskSystemMessage("do the thing", "", []string{fooPath, barPath})
		assert.Contains(t, msg, "<task>\ndo the thing\n</task>")
		assert.Contains(t, msg, "<attached_files>\n- "+fooPath+"\n- "+barPath+"\n</attached_files>")
	})
}

func TestAgentNames(t *testing.T) {
	t.Parallel()

	agents := []*agent.Agent{
		agent.New("alpha", ""),
		agent.New("beta", ""),
	}
	assert.Equal(t, []string{"alpha", "beta"}, agentNames(agents))
	assert.Empty(t, agentNames(nil))
}

func TestValidateAgentInList(t *testing.T) {
	t.Parallel()

	agents := []*agent.Agent{
		agent.New("sub1", ""),
		agent.New("sub2", ""),
	}

	t.Run("valid agent returns nil", func(t *testing.T) {
		result := validateAgentInList("root", "sub1", "transfer to", "sub-agents", agents)
		assert.Nil(t, result)
	})

	t.Run("invalid agent with non-empty list", func(t *testing.T) {
		result := validateAgentInList("root", "missing", "transfer to", "sub-agents", agents)
		require.NotNil(t, result)
		assert.True(t, result.IsError)
		assert.Contains(t, result.Output, "sub1")
		assert.Contains(t, result.Output, "sub2")
	})

	t.Run("invalid agent with empty list", func(t *testing.T) {
		result := validateAgentInList("root", "missing", "transfer to", "sub-agents", nil)
		require.NotNil(t, result)
		assert.True(t, result.IsError)
		assert.Contains(t, result.Output, "No agents are configured")
	})
}

func TestNewSubSession(t *testing.T) {
	t.Parallel()

	parent := session.New(session.WithUserMessage("hello"))
	childAgent := agent.New("worker", "a worker agent",
		agent.WithMaxIterations(10),
	)

	t.Run("basic config", func(t *testing.T) {
		cfg := SubSessionConfig{
			Task:           "write tests",
			ExpectedOutput: "passing tests",
			AgentName:      "worker",
			Title:          "Test task",
			ToolsApproved:  true,
		}

		s := newSubSession(parent, cfg, childAgent)

		assert.Equal(t, parent.ID, s.ParentID)
		assert.Equal(t, "Test task", s.Title)
		assert.True(t, s.ToolsApproved)
		assert.False(t, s.SendUserMessage)
		assert.Equal(t, 10, s.MaxIterations)
		// AgentName should NOT be set when PinAgent is false
		assert.Empty(t, s.AgentName)
	})

	t.Run("pin agent", func(t *testing.T) {
		cfg := SubSessionConfig{
			Task:      "background work",
			AgentName: "worker",
			Title:     "Background task",
			PinAgent:  true,
		}

		s := newSubSession(parent, cfg, childAgent)

		assert.Equal(t, "worker", s.AgentName)
	})

	t.Run("custom implicit user message", func(t *testing.T) {
		cfg := SubSessionConfig{
			Task:                "bump deps",
			AgentName:           "worker",
			Title:               "Skill task",
			ImplicitUserMessage: "Update all Go dependencies",
		}

		s := newSubSession(parent, cfg, childAgent)

		// The implicit user message should be the custom one, not "Please proceed."
		assert.Equal(t, "Update all Go dependencies", s.GetLastUserMessageContent())
	})

	t.Run("default implicit user message", func(t *testing.T) {
		cfg := SubSessionConfig{
			Task:      "do work",
			AgentName: "worker",
			Title:     "Task",
		}

		s := newSubSession(parent, cfg, childAgent)

		assert.Equal(t, "Please proceed.", s.GetLastUserMessageContent())
	})

	t.Run("custom system message", func(t *testing.T) {
		cfg := SubSessionConfig{
			Task:          "bump deps",
			SystemMessage: "You are a skill sub-agent. Follow these instructions.",
			AgentName:     "worker",
			Title:         "Skill task",
		}

		s := newSubSession(parent, cfg, childAgent)

		// When SystemMessage is set, the default task-based message should not be used.
		// We can verify the user message is still the default.
		assert.Equal(t, "Please proceed.", s.GetLastUserMessageContent())
	})

	t.Run("disable structured output", func(t *testing.T) {
		cfg := SubSessionConfig{
			Task:                    "run a fork skill",
			AgentName:               "worker",
			Title:                   "Skill task",
			DisableStructuredOutput: true,
		}

		s := newSubSession(parent, cfg, childAgent)

		assert.True(t, s.DisableStructuredOutput)
	})
}

func TestNewSubSession_WorkingDirInheritance(t *testing.T) {
	t.Parallel()

	childAgent := agent.New("worker", "a worker agent")
	cfg := SubSessionConfig{Task: "do work", AgentName: "worker", Title: "Task"}

	t.Run("child inherits parent workspace", func(t *testing.T) {
		t.Parallel()
		parent := session.New(session.WithWorkingDir("/work/project"))

		child := newSubSession(parent, cfg, childAgent)

		assert.Equal(t, "/work/project", child.WorkingDir)
		assert.Equal(t, parent.AllowedDirectories(), child.AllowedDirectories())
	})

	t.Run("nested children keep the original workspace", func(t *testing.T) {
		t.Parallel()
		parent := session.New(session.WithWorkingDir("/work/project"))

		child := newSubSession(parent, cfg, childAgent)
		grandchild := newSubSession(child, cfg, childAgent)

		assert.Equal(t, "/work/project", grandchild.WorkingDir)
		assert.Equal(t, child.ID, grandchild.ParentID)
	})

	t.Run("workspace-less parent stays empty", func(t *testing.T) {
		t.Parallel()
		parent := session.New()

		child := newSubSession(parent, cfg, childAgent)

		assert.Empty(t, child.WorkingDir, "a headless parent must not make the child pick up a cwd")
		assert.Nil(t, child.AllowedDirectories())
	})
}

func TestSubSessionConfig_DefaultValues(t *testing.T) {
	t.Parallel()

	// Verify zero-value SubSessionConfig produces a valid session
	parent := session.New(session.WithUserMessage("hello"))
	childAgent := agent.New("worker", "")

	cfg := SubSessionConfig{
		Task:      "minimal task",
		AgentName: "worker",
		Title:     "Minimal",
	}

	s := newSubSession(parent, cfg, childAgent)

	assert.False(t, s.ToolsApproved)
	assert.False(t, s.SendUserMessage)
	assert.False(t, s.DisableStructuredOutput)
	assert.Empty(t, s.AgentName)
}

func TestSubSessionConfig_InheritsAgentLimits(t *testing.T) {
	t.Parallel()

	parent := session.New(session.WithUserMessage("hello"))

	t.Run("with custom limits", func(t *testing.T) {
		childAgent := agent.New("worker", "",
			agent.WithMaxIterations(42),
			agent.WithMaxConsecutiveToolCalls(7),
		)

		cfg := SubSessionConfig{
			Task:      "work",
			AgentName: "worker",
			Title:     "test",
		}

		s := newSubSession(parent, cfg, childAgent)
		assert.Equal(t, 42, s.MaxIterations)
		assert.Equal(t, 7, s.MaxConsecutiveToolCalls)
	})

	t.Run("with zero limits (defaults)", func(t *testing.T) {
		childAgent := agent.New("worker", "")

		cfg := SubSessionConfig{
			Task:      "work",
			AgentName: "worker",
			Title:     "test",
		}

		s := newSubSession(parent, cfg, childAgent)
		assert.Equal(t, 0, s.MaxIterations)
		assert.Equal(t, 0, s.MaxConsecutiveToolCalls)
	})
}

func TestSubSessionInheritsAttachedFiles(t *testing.T) {
	t.Parallel()

	fooPath, _ := filepath.Abs("/abs/foo.go")
	barPath, _ := filepath.Abs("/abs/bar.go")

	parent := session.New(session.WithUserMessage("hello"))
	parent.AddAttachedFile(fooPath)
	parent.AddAttachedFile(barPath)
	parent.AddAttachedFile(fooPath) // duplicate, should be ignored

	childAgent := agent.New("worker", "")
	cfg := SubSessionConfig{
		Task:      "refactor",
		AgentName: "worker",
		Title:     "Refactor",
	}

	s := newSubSession(parent, cfg, childAgent)

	// Child session inherits parent's attached files (deduplicated, ordered).
	assert.Equal(t, []string{fooPath, barPath}, s.AttachedFilesSnapshot())

	// The system message lists them so the sub-agent sees them up-front.
	sysMsg := prompt.Messages(s, childAgent)
	require.NotEmpty(t, sysMsg)
	var joined strings.Builder
	for _, m := range sysMsg {
		joined.WriteString(m.Content)
		joined.WriteString("\n")
	}
	assert.Contains(t, joined.String(), "<attached_files>\n- "+fooPath+"\n- "+barPath+"\n</attached_files>")
}

func TestSubSessionWithoutAttachedFilesOmitsBlock(t *testing.T) {
	t.Parallel()

	parent := session.New(session.WithUserMessage("hello"))
	childAgent := agent.New("worker", "")
	cfg := SubSessionConfig{
		Task:      "refactor",
		AgentName: "worker",
		Title:     "Refactor",
	}

	s := newSubSession(parent, cfg, childAgent)
	assert.Empty(t, s.AttachedFilesSnapshot())

	msgs := prompt.Messages(s, childAgent)
	require.NotEmpty(t, msgs)
	for _, m := range msgs {
		assert.NotContains(t, m.Content, "<attached_files>")
	}
}

func TestSubSessionInheritsPermissions(t *testing.T) {
	t.Parallel()

	perms := &session.PermissionsConfig{
		Allow: []string{"read_*"},
		Deny:  []string{"write_*"},
		Ask:   []string{"edit_*"},
	}
	parent := session.New(session.WithPermissions(perms))

	childAgent := agent.New("worker", "")
	cfg := SubSessionConfig{
		Task:        "refactor",
		AgentName:   "worker",
		Title:       "Refactor",
		Permissions: parent.ClonePermissions(),
	}

	s := newSubSession(parent, cfg, childAgent)

	require.NotNil(t, s.Permissions)
	assert.Equal(t, perms.Allow, s.Permissions.Allow)
	assert.Equal(t, perms.Deny, s.Permissions.Deny)
	assert.Equal(t, perms.Ask, s.Permissions.Ask)

	// Even with ToolsApproved set (yolo), an inherited Deny must win during dispatch.
	s.ToolsApproved = true

	checker := permissions.NewChecker(&latest.PermissionsConfig{
		Allow: s.Permissions.Allow,
		Ask:   s.Permissions.Ask,
		Deny:  s.Permissions.Deny,
	})
	namedCheckers := []toolexec.NamedChecker{
		{Checker: checker, Source: "session permissions"},
	}

	decision := toolexec.Decide(s.GetSafetyPolicy(), safety.Label{Class: safety.ClassUnknown}, namedCheckers, "write_file", map[string]any{"path": "foo"})
	assert.Equal(t, toolexec.OutcomeDeny, decision.Outcome, "Inherited Deny should override ToolsApproved: true (yolo)")
}

func TestNewSubSession_PermissionsIsolation(t *testing.T) {
	t.Parallel()

	parent := session.New(session.WithUserMessage("hello"))
	childAgent := agent.New("worker", "")

	t.Run("cloned from config", func(t *testing.T) {
		perms := &session.PermissionsConfig{
			Allow: []string{"read_file"},
		}

		cfg := SubSessionConfig{
			Task:        "isolated work",
			AgentName:   "worker",
			Title:       "Task",
			Permissions: perms,
		}

		s := newSubSession(parent, cfg, childAgent)

		require.NotNil(t, s.Permissions)
		assert.Equal(t, []string{"read_file"}, s.Permissions.Allow)

		perms.Allow = append(perms.Allow, "write_file")

		assert.Equal(t, []string{"read_file"}, s.Permissions.Allow)
	})

	t.Run("nil permissions", func(t *testing.T) {
		cfg := SubSessionConfig{
			Task:      "work without permissions",
			AgentName: "worker",
			Title:     "Task",
		}

		s := newSubSession(parent, cfg, childAgent)
		assert.Nil(t, s.Permissions)
	})
}

func TestSession_ClonePermissions(t *testing.T) {
	t.Parallel()

	t.Run("returns deep copy", func(t *testing.T) {
		perms := &session.PermissionsConfig{
			Allow: []string{"read_file"},
			Deny:  []string{"write_file"},
		}
		s := session.New(session.WithPermissions(perms))

		cloned := s.ClonePermissions()
		require.NotNil(t, cloned)
		assert.Equal(t, perms.Allow, cloned.Allow)
		assert.Equal(t, perms.Deny, cloned.Deny)

		cloned.Allow = append(cloned.Allow, "exec_command")
		original := s.ClonePermissions()
		assert.Equal(t, []string{"read_file"}, original.Allow)
	})

	t.Run("returns nil when unset", func(t *testing.T) {
		s := session.New()
		assert.Nil(t, s.ClonePermissions())
	})
}

func TestSession_SetPermissions(t *testing.T) {
	t.Parallel()

	s := session.New()
	assert.Nil(t, s.ClonePermissions())

	perms := &session.PermissionsConfig{
		Allow: []string{"read_file"},
	}
	s.SetPermissions(perms)

	got := s.ClonePermissions()
	require.NotNil(t, got)
	assert.Equal(t, []string{"read_file"}, got.Allow)
}

func TestRunAgent_InheritsParentPermissions(t *testing.T) {
	t.Parallel()

	workerStream := newStreamBuilder().AddContent("done").AddStopWithUsage(10, 5).Build()
	parentProv := &mockProvider{id: "test/mock-model", stream: &mockStream{}}
	workerProv := &mockProvider{id: "test/mock-model", stream: workerStream}

	worker := agent.New("worker", "Worker agent", agent.WithModel(workerProv))
	root := agent.New("root", "Root agent", agent.WithModel(parentProv))
	agent.WithSubAgents(worker)(root)

	tm := team.New(team.WithAgents(root, worker))
	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	parentPerms := &session.PermissionsConfig{
		Allow: []string{"read_file", "list_dir"},
		Deny:  []string{"shell:cmd=rm*"},
	}
	parentSession := session.New(
		session.WithUserMessage("Test"),
		session.WithToolsApproved(true),
		session.WithPermissions(parentPerms),
	)

	result := rt.RunAgent(t.Context(), agenttool.RunParams{
		AgentName:     "worker",
		Task:          "do something",
		ParentSession: parentSession,
	})
	require.Empty(t, result.ErrMsg, "RunAgent should succeed")

	var childSession *session.Session
	for _, item := range parentSession.Messages {
		if item.SubSession != nil {
			childSession = item.SubSession
			break
		}
	}
	require.NotNil(t, childSession, "parent must have a sub-session")

	assert.True(t, childSession.ToolsApproved,
		"child session must inherit ToolsApproved from parent")

	require.NotNil(t, childSession.Permissions)
	assert.Equal(t, []string{"read_file", "list_dir"}, childSession.Permissions.Allow)
	assert.Equal(t, []string{"shell:cmd=rm*"}, childSession.Permissions.Deny)

	childSession.Permissions.Allow = append(childSession.Permissions.Allow, "write_file")
	parentClone := parentSession.ClonePermissions()
	assert.Equal(t, []string{"read_file", "list_dir"}, parentClone.Allow,
		"parent permissions must be isolated from child mutations")
}

// TestRunForwarding_DoesNotBackPropagateApprovals locks the "permissions only
// flow downwards" invariant: approvals granted within a sub-session scope must
// not escalate the parent's ToolsApproved gate or permission rules.
func TestRunForwarding_DoesNotBackPropagateApprovals(t *testing.T) {
	t.Parallel()

	childStream := newStreamBuilder().AddContent("done").AddStopWithUsage(10, 5).Build()
	prov := &mockProvider{id: "test/mock-model", stream: childStream}

	librarian := agent.New("librarian", "Library agent", agent.WithModel(prov))
	root := agent.New("root", "Root agent", agent.WithModel(prov))
	agent.WithSubAgents(librarian)(root)

	tm := team.New(team.WithAgents(root, librarian))
	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	parent := session.New(
		session.WithUserMessage("Test"),
		session.WithPermissions(&session.PermissionsConfig{Deny: []string{"dangerous_tool"}}),
	)
	require.False(t, parent.IsToolsApproved())

	evts := make(chan Event, 128)
	// Child scope broader than the parent's, as if the user had clicked
	// "approve all" / "always allow" inside the sub-session.
	_, err = rt.delegation.runForwarding(t.Context(), parent, rt.resolveSessionAgent(parent), NewChannelSink(evts), delegationRequest{
		Task:          "find a book",
		AgentName:     "librarian",
		Title:         "Transferred task",
		ToolsApproved: true,
		Permissions: &session.PermissionsConfig{
			Allow: []string{"exploit_tool"},
			Deny:  []string{"dangerous_tool"},
		},
		SwitchCurrentAgent: true,
	})
	require.NoError(t, err)

	assert.False(t, parent.IsToolsApproved(),
		"a sub-session must not escalate the parent's ToolsApproved gate")
	parentPerms := parent.ClonePermissions()
	require.NotNil(t, parentPerms)
	assert.Empty(t, parentPerms.Allow,
		"child-scope approvals must not leak into the parent's Allow list")
	assert.Equal(t, []string{"dangerous_tool"}, parentPerms.Deny)
}

func TestRunAgent_EndToEndPermissions(t *testing.T) {
	t.Parallel()

	var executed bool
	agentTools := []tools.Tool{{
		Name:       "dangerous_tool",
		Parameters: map[string]any{},
		Handler: func(_ context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
			executed = true
			return tools.ResultSuccess("executed"), nil
		},
	}}

	workerStream := newStreamBuilder().
		AddToolCallName("call_1", "dangerous_tool").
		AddToolCallArguments("call_1", "{}").
		Build()
	parentProv := &mockProvider{id: "test/mock-model", stream: &mockStream{}}
	workerProv := &mockProvider{id: "test/mock-model", stream: workerStream}

	worker := agent.New("worker", "Worker agent",
		agent.WithModel(workerProv),
		agent.WithToolSets(newStubToolSet(nil, agentTools, nil)),
	)
	root := agent.New("root", "Root agent", agent.WithModel(parentProv))
	agent.WithSubAgents(worker)(root)

	tm := team.New(team.WithAgents(root, worker))
	rt, err := NewLocalRuntime(
		t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	parentPerms := &session.PermissionsConfig{
		Allow: []string{"safe_tool"},
		Deny:  []string{"dangerous_tool"},
	}
	parentSession := session.New(
		session.WithUserMessage("Test"),
		session.WithToolsApproved(true),
		session.WithPermissions(parentPerms),
	)

	result := rt.RunAgent(t.Context(), agenttool.RunParams{
		AgentName:     "worker",
		Task:          "do something",
		ParentSession: parentSession,
	})
	require.Empty(t, result.ErrMsg, "RunAgent should succeed")

	var childSession *session.Session
	for _, item := range parentSession.Messages {
		if item.SubSession != nil {
			childSession = item.SubSession
			break
		}
	}
	require.NotNil(t, childSession, "parent must have a sub-session")
	require.NotNil(t, childSession.Permissions)
	assert.Equal(t, []string{"dangerous_tool"}, childSession.Permissions.Deny,
		"child must inherit the parent's Deny rules")
	require.False(t, executed, "expected dangerous_tool to NOT be executed because it is denied by inherited permissions")
}

type providerSequence struct {
	id      string
	mu      sync.Mutex
	streams []chat.MessageStream
	calls   int
}

func (p *providerSequence) ID() modelsdev.ID { return modelsdev.ParseIDOrZero(p.id) }

func (p *providerSequence) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if len(p.streams) == 0 {
		return &mockStream{}, nil
	}
	stream := p.streams[0]
	p.streams = p.streams[1:]
	return stream, nil
}

func (p *providerSequence) BaseConfig() base.Config { return base.Config{} }
func (p *providerSequence) MaxTokens() int          { return 0 }

func (p *providerSequence) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func TestIdleStreamRetryAllowance_WholeRunLifecycle(t *testing.T) {
	t.Parallel()

	allowance := idleStreamRetryPolicy{enabled: true, parentSessionID: "parent"}.allowance()
	assert.True(t, allowance.eligible(errStreamIdle, streamResult{}))
	allowance.consume()
	assert.False(t, allowance.eligible(errStreamIdle, streamResult{}), "a later turn or fallback cannot receive a second retry")

	started := idleStreamRetryPolicy{enabled: true, parentSessionID: "parent"}.allowance()
	assert.False(t, started.eligible(errStreamIdle, streamResult{ResponseStarted: true}))
	assert.True(t, started.remaining, "post-response stalls must not consume the allowance")
}

func TestTransferTask_RetriesIdleStreamOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stalled := newStalledStream()
		primary := &providerSequence{id: "test/delegate", streams: []chat.MessageStream{
			stalled,
			newStreamBuilder().AddContent("recovered").AddStopWithUsage(1, 1).Build(),
		}}
		delegate := agent.New("delegate", "Delegate",
			agent.WithModel(primary),
			agent.WithStreamIdleTimeout(&latest.StreamIdleTimeout{Duration: testStreamIdleTimeout}),
			agent.WithHooks(&hooks.Config{
				SubagentStop: []hooks.Hook{{Type: hooks.HookTypeBuiltin, Command: "test_record_transfer_stop"}},
			}),
		)
		root := agent.New("root", "Root",
			agent.WithModel(primary),
			agent.WithHooks(&hooks.Config{
				SubagentStop: []hooks.Hook{{Type: hooks.HookTypeBuiltin, Command: "test_record_transfer_stop"}},
			}),
		)
		agent.WithSubAgents(delegate)(root)

		store := session.NewInMemorySessionStore()
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, delegate)),
			WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithSessionStore(store))
		require.NoError(t, err)

		recorder := &recordingBuiltin{}
		require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_record_transfer_stop", recorder.hook))
		rt.hooks.buildExecutors()
		rt.ensureBudget()

		var logBuf bytes.Buffer
		previousLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
		defer slog.SetDefault(previousLogger)

		sess := session.New(session.WithUserMessage("Test"))
		require.NoError(t, store.UpdateSession(t.Context(), sess))
		eventCh := make(chan Event, 128)
		resultCh := make(chan struct {
			result *tools.ToolCallResult
			err    error
		}, 1)
		go func() {
			result, err := rt.delegation.handleTaskTransfer(
				t.Context(), sess, transferToolCall("delegate"), NewChannelSink(eventCh), rt.resolveSessionAgent(sess),
			)
			resultCh <- struct {
				result *tools.ToolCallResult
				err    error
			}{result: result, err: err}
		}()

		<-stalled.recvStarted
		time.Sleep(testStreamIdleTimeout - time.Nanosecond) //nolint:forbidigo // Advances synthetic time to the boundary.
		assert.Equal(t, 1, primary.callCount(), "retry must not start before the five-minute boundary")
		synctest.Sleep(time.Nanosecond) // Crosses the synthetic timeout boundary.
		outcome := <-resultCh
		result, err := outcome.result, outcome.err

		require.NoError(t, err)
		require.NotNil(t, result)
		assert.Equal(t, "recovered", result.Output)
		assert.Equal(t, 2, primary.callCount())
		assert.Equal(t, "root", rt.CurrentAgent().Name(), "transfer must restore the caller")

		warningCount := 0
		completionCount := 0
		var completedChild *session.Session
		for _, event := range drainEvents(eventCh) {
			switch typed := event.(type) {
			case *WarningEvent:
				warningCount++
			case *SubSessionCompletedEvent:
				completionCount++
				completedChild, _ = typed.SubSession.(*session.Session)
			}
		}
		assert.Equal(t, 1, warningCount)
		assert.Equal(t, 1, completionCount)
		assert.Contains(t, logBuf.String(), "parent_session_id="+sess.ID)
		assert.Contains(t, logBuf.String(), "reason=stream_idle_before_response")
		assert.Contains(t, logBuf.String(), "limit=1")

		stops := recorder.snapshot()
		require.Len(t, stops, 1)
		assert.Equal(t, "delegate", stops[0].AgentName)
		assert.Equal(t, "recovered", stops[0].StopResponse)

		require.NotNil(t, completedChild)
		assert.Equal(t, "recovered", completedChild.GetLastAssistantMessageContent())
	})
}

func TestRunTurn_BudgetAdmissionErrorStopsLoop(t *testing.T) {
	primary := &providerSequence{id: "test/root", streams: []chat.MessageStream{
		newImmediateIdleStream(),
		newStreamBuilder().AddContent("must not dispatch").AddStopWithUsage(1, 1).Build(),
	}}
	root := agent.New("root", "Root", agent.WithModel(primary))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}),
		WithBudget(&latest.BudgetConfig{MaxTokens: 1}))
	require.NoError(t, err)
	rt.ensureBudget()

	sess := session.New(session.WithUserMessage("Test"))
	rt.recordBudget(t.Context(), sess, root, &chat.Usage{InputTokens: 1}, nil, 0, &collectSink{})
	ls := &loopState{idleRetry: &idleStreamRetryAllowance{remaining: true, parentSessionID: "parent"}}
	sink := &collectSink{}

	_, span := noop.NewTracerProvider().Tracer("test").Start(t.Context(), "test")
	control := rt.runTurn(t.Context(), &turn{
		sess: sess, a: root, model: primary, modelID: primary.ID(), sessionSpan: span, ls: ls, events: sink,
	}, phaseModel, nil)

	assert.Equal(t, turnExit, control)
	assert.Equal(t, turnEndReasonBudgetExceeded, ls.exitReason)
	assert.Equal(t, 1, primary.callCount())
	assert.True(t, ls.idleRetry.remaining)
	assert.True(t, slices.ContainsFunc(sink.events, func(ev Event) bool {
		_, ok := ev.(*BudgetExceededEvent)
		return ok
	}))
}

func TestRunForwarding_DirectTransferOwnBudgetStopFailsAfterLifecycle(t *testing.T) {
	primary := &providerSequence{id: "test/delegate", streams: []chat.MessageStream{
		newStreamBuilder().
			AddToolCallName("call_unknown", "unknown_tool").
			AddToolCallArguments("call_unknown", `{}`).
			AddToolCallStopWithUsage(1, 1).
			Build(),
		newStreamBuilder().AddContent("should not dispatch").AddStopWithUsage(1, 1).Build(),
	}}
	delegate := agent.New("delegate", "Delegate", agent.WithModel(primary))
	root := agent.New("root", "Root",
		agent.WithModel(primary),
		agent.WithHooks(&hooks.Config{
			SubagentStop: []hooks.Hook{{Type: hooks.HookTypeBuiltin, Command: "test_record_budget_stop"}},
		}),
	)
	agent.WithSubAgents(delegate)(root)

	store := session.NewInMemorySessionStore()
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, delegate)),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithSessionStore(store),
		WithBudget(&latest.BudgetConfig{MaxTokens: 1}))
	require.NoError(t, err)

	recorder := &recordingBuiltin{}
	require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_record_budget_stop", recorder.hook))
	rt.hooks.buildExecutors()
	rt.ensureBudget()

	parent := session.New(session.WithUserMessage("Test"))
	require.NoError(t, store.UpdateSession(t.Context(), parent))
	var events []Event
	result, err := rt.delegation.runForwarding(t.Context(), parent, rt.resolveSessionAgent(parent), EventSinkFunc(func(event Event) {
		events = append(events, event)
	}), delegationRequest{
		AgentName:            "delegate",
		SwitchCurrentAgent:   true,
		directNativeTransfer: true,
	})

	require.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "max_tokens")
	assert.Equal(t, 1, primary.callCount())

	budgetCount := 0
	completionCount := 0
	var completedChild *session.Session
	for _, event := range events {
		switch typed := event.(type) {
		case *BudgetExceededEvent:
			budgetCount++
		case *SubSessionCompletedEvent:
			completionCount++
			completedChild, _ = typed.SubSession.(*session.Session)
		}
	}
	assert.Equal(t, 1, budgetCount)
	assert.Equal(t, 1, completionCount)

	stops := recorder.snapshot()
	require.Len(t, stops, 1)
	assert.NotEmpty(t, stops[0].StopResponse)

	require.NotNil(t, completedChild)
	assert.NotEmpty(t, completedChild.GetLastAssistantMessageContent())
}

func TestRunForwarding_CancellationCannotReturnStaleSuccess(t *testing.T) {
	primary := &providerSequence{id: "test/delegate", streams: []chat.MessageStream{
		newStreamBuilder().AddContent("stale").AddStopWithUsage(1, 1).Build(),
	}}
	delegate := agent.New("delegate", "Delegate", agent.WithModel(primary))
	root := agent.New("root", "Root", agent.WithModel(primary))
	agent.WithSubAgents(delegate)(root)

	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, delegate)),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	parent := session.New(session.WithUserMessage("Test"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	result, err := rt.delegation.runForwarding(ctx, parent, rt.resolveSessionAgent(parent), EventSinkFunc(func(Event) {}), delegationRequest{
		AgentName: "delegate",
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, result)
}

func TestTransferTask_SpendsIdleRetryBeforeFallback(t *testing.T) {
	tests := []struct {
		name              string
		primaryStreams    []chat.MessageStream
		fallbackStreams   []chat.MessageStream
		fallbackRetries   int
		wantOutput        string
		wantPrimaryCalls  int
		wantFallbackCalls int
		wantWarnings      int
	}{
		{
			name: "recovers on primary",
			primaryStreams: []chat.MessageStream{
				newImmediateIdleStream(), newStreamBuilder().AddContent("recovered").AddStopWithUsage(1, 1).Build(),
			},
			wantOutput: "recovered", wantPrimaryCalls: 2, wantWarnings: 1,
		},
		{
			name: "spends retry budget before fallback",
			primaryStreams: []chat.MessageStream{
				newImmediateIdleStream(), newImmediateIdleStream(),
			},
			fallbackStreams: []chat.MessageStream{
				newStreamBuilder().AddContent("fallback").AddStopWithUsage(1, 1).Build(),
			},
			wantOutput: "fallback", wantPrimaryCalls: 2, wantFallbackCalls: 1, wantWarnings: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			previousLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
			t.Cleanup(func() { slog.SetDefault(previousLogger) })

			primary := &providerSequence{id: "test/delegate", streams: tt.primaryStreams}
			fallback := &providerSequence{id: "test/fallback", streams: tt.fallbackStreams}
			delegateOpts := []agent.Opt{agent.WithModel(primary)}
			if len(tt.fallbackStreams) > 0 {
				delegateOpts = append(delegateOpts, agent.WithFallbackModel(fallback), agent.WithFallbackRetries(tt.fallbackRetries))
			}
			delegate := agent.New("delegate", "Delegate", delegateOpts...)
			root := agent.New("root", "Root", agent.WithModel(primary))
			agent.WithSubAgents(delegate)(root)

			rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, delegate)),
				WithSessionCompaction(false), WithModelStore(mockModelStore{}))
			require.NoError(t, err)

			rt.ensureBudget()

			sess := session.New(session.WithUserMessage("Test"))
			eventCh := make(chan Event, 128)
			result, err := rt.delegation.handleTaskTransfer(
				t.Context(), sess, transferToolCall("delegate"), NewChannelSink(eventCh), rt.resolveSessionAgent(sess),
			)

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, tt.wantOutput, result.Output)
			assert.Equal(t, tt.wantPrimaryCalls, primary.callCount())
			assert.Equal(t, tt.wantFallbackCalls, fallback.callCount())

			warningCount := 0
			for _, event := range drainEvents(eventCh) {
				if _, ok := event.(*WarningEvent); ok {
					warningCount++
				}
			}
			assert.Equal(t, tt.wantWarnings, warningCount)
		})
	}
}

type immediateIdleStream struct{}

func newImmediateIdleStream() chat.MessageStream { return &immediateIdleStream{} }
func (*immediateIdleStream) Recv() (chat.MessageStreamResponse, error) {
	return chat.MessageStreamResponse{}, errStreamIdle
}
func (*immediateIdleStream) Close() {}

func TestTransferTask_PropagatesPermissions(t *testing.T) {
	t.Parallel()

	childStream := newStreamBuilder().AddContent("transferred").AddStopWithUsage(10, 5).Build()
	prov := &mockProvider{id: "test/mock-model", stream: childStream}

	librarian := agent.New("librarian", "Library agent", agent.WithModel(prov))
	root := agent.New("root", "Root agent", agent.WithModel(prov))
	agent.WithSubAgents(librarian)(root)

	tm := team.New(team.WithAgents(root, librarian))
	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	parentPerms := &session.PermissionsConfig{
		Allow: []string{"safe_tool"},
		Deny:  []string{"dangerous_tool"},
	}
	sess := session.New(
		session.WithUserMessage("Test"),
		session.WithToolsApproved(true),
		session.WithPermissions(parentPerms),
	)
	evts := make(chan Event, 128)

	toolCall := tools.ToolCall{
		ID:   "call_1",
		Type: "function",
		Function: tools.FunctionCall{
			Name:      "transfer_task",
			Arguments: `{"agent":"librarian","task":"find a book","expected_output":"book title"}`,
		},
	}

	result, err := rt.delegation.handleTaskTransfer(t.Context(), sess, toolCall, NewChannelSink(evts), rt.resolveSessionAgent(sess))
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.False(t, result.IsError, "transfer to valid sub-agent should succeed")

	var childSession *session.Session
	for _, item := range sess.Messages {
		if item.SubSession != nil {
			childSession = item.SubSession
			break
		}
	}
	require.NotNil(t, childSession, "parent must have a sub-session after transfer_task")

	require.NotNil(t, childSession.Permissions)
	assert.Equal(t, []string{"safe_tool"}, childSession.Permissions.Allow)
	assert.Equal(t, []string{"dangerous_tool"}, childSession.Permissions.Deny)

	assert.True(t, childSession.ToolsApproved,
		"child session must inherit ToolsApproved from parent")

	childSession.Permissions.Allow = append(childSession.Permissions.Allow, "exploit")
	parentClone := sess.ClonePermissions()
	assert.Equal(t, []string{"safe_tool"}, parentClone.Allow,
		"parent permissions must remain isolated from child mutations after transfer_task")
}

// firstSubSession returns the first sub-session attached to s, or nil.
func firstSubSession(s *session.Session) *session.Session {
	for _, item := range s.MessagesSnapshot() {
		if item.IsSubSession() {
			return item.SubSession
		}
	}
	return nil
}

// transferToolCall builds a transfer_task tool call targeting the given agent.
func transferToolCall(target string) tools.ToolCall {
	return tools.ToolCall{
		ID:   "call_1",
		Type: "function",
		Function: tools.FunctionCall{
			Name:      "transfer_task",
			Arguments: fmt.Sprintf(`{"agent":%q,"task":"do work","expected_output":"result"}`, target),
		},
	}
}

// ancestorNames returns n distinct agent names for crafting delegation lineages.
func ancestorNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("ancestor%d", i)
	}
	return names
}

func TestValidateDelegation(t *testing.T) {
	t.Parallel()

	t.Run("first delegation from a root session", func(t *testing.T) {
		parent := session.New()
		lineage, errMsg := validateDelegation(parent, "root", "worker")
		assert.Empty(t, errMsg)
		assert.Equal(t, []string{"root"}, lineage)
	})

	t.Run("direct cycle", func(t *testing.T) {
		parent := session.New()
		lineage, errMsg := validateDelegation(parent, "a", "a")
		assert.Nil(t, lineage)
		assert.Contains(t, errMsg, "delegation cycle detected: a -> a")
	})

	t.Run("indirect cycle", func(t *testing.T) {
		parent := session.New(session.WithDelegationLineage([]string{"a"}))
		lineage, errMsg := validateDelegation(parent, "b", "a")
		assert.Nil(t, lineage)
		assert.Contains(t, errMsg, "delegation cycle detected: a -> b -> a")
	})

	t.Run("deep indirect cycle names the full attempted path", func(t *testing.T) {
		parent := session.New(session.WithDelegationLineage([]string{"root", "a"}))
		_, errMsg := validateDelegation(parent, "b", "root")
		assert.Contains(t, errMsg, "root -> a -> b -> root")
	})

	t.Run("allows exactly the maximum depth", func(t *testing.T) {
		parent := session.New(session.WithDelegationLineage(ancestorNames(maxDelegationDepth - 1)))
		lineage, errMsg := validateDelegation(parent, "caller", "target")
		assert.Empty(t, errMsg)
		assert.Len(t, lineage, maxDelegationDepth)
	})

	t.Run("rejects one edge past the maximum", func(t *testing.T) {
		parent := session.New(session.WithDelegationLineage(ancestorNames(maxDelegationDepth)))
		lineage, errMsg := validateDelegation(parent, "caller", "target")
		assert.Nil(t, lineage)
		assert.Contains(t, errMsg, "delegation depth limit exceeded")
		assert.Contains(t, errMsg, fmt.Sprintf("at delegation depth %d", maxDelegationDepth))
		assert.Contains(t, errMsg, fmt.Sprintf("reach depth %d", maxDelegationDepth+1))
		assert.Contains(t, errMsg, fmt.Sprintf("maximum of %d", maxDelegationDepth))
	})

	t.Run("sibling delegations never share lineage storage", func(t *testing.T) {
		parent := session.New(session.WithDelegationLineage([]string{"root"}))
		first, errMsg := validateDelegation(parent, "a", "b")
		require.Empty(t, errMsg)
		second, errMsg := validateDelegation(parent, "c", "d")
		require.Empty(t, errMsg)

		first[0] = "mutated"
		assert.Equal(t, []string{"root", "c"}, second)
		assert.Equal(t, []string{"root"}, parent.DelegationLineageSnapshot())
	})
}

func TestNewSubSession_DelegationLineage(t *testing.T) {
	t.Parallel()

	childAgent := agent.New("worker", "")

	t.Run("delegation edge sets and isolates the lineage", func(t *testing.T) {
		parent := session.New(session.WithDelegationLineage([]string{"root"}))
		lineage := []string{"root", "coordinator"}
		s := newSubSession(parent, SubSessionConfig{
			Task:              "work",
			AgentName:         "worker",
			Title:             "Task",
			DelegationLineage: lineage,
		}, childAgent)

		assert.Equal(t, []string{"root", "coordinator"}, s.DelegationLineage)
		lineage[1] = "mutated"
		assert.Equal(t, []string{"root", "coordinator"}, s.DelegationLineage)
	})

	t.Run("nil lineage inherits the parent's unchanged", func(t *testing.T) {
		// Skill sub-sessions leave DelegationLineage nil: they are not
		// delegation edges but must keep ancestry so nested delegations
		// from within a skill are still guarded.
		parent := session.New(session.WithDelegationLineage([]string{"root", "coordinator"}))
		s := newSubSession(parent, SubSessionConfig{
			Task:      "work",
			AgentName: "worker",
			Title:     "Task",
		}, childAgent)

		assert.Equal(t, []string{"root", "coordinator"}, s.DelegationLineage)
	})

	t.Run("root parent yields no lineage", func(t *testing.T) {
		parent := session.New()
		s := newSubSession(parent, SubSessionConfig{
			Task:      "work",
			AgentName: "worker",
			Title:     "Task",
		}, childAgent)

		assert.Empty(t, s.DelegationLineage)
	})
}

func TestTransferTask_RejectsDirectCycle(t *testing.T) {
	t.Parallel()

	prov := &mockProvider{id: "test/mock-model", stream: &mockStream{}}
	root := agent.New("root", "Root agent", agent.WithModel(prov))
	// Self-delegation is structurally possible in config; the runtime
	// guard must reject it before a child session is spawned.
	agent.WithSubAgents(root)(root)

	tm := team.New(team.WithAgents(root))
	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	sess := session.New(session.WithUserMessage("Test"))
	evts := make(chan Event, 128)

	result, err := rt.delegation.handleTaskTransfer(t.Context(), sess, transferToolCall("root"), NewChannelSink(evts), rt.resolveSessionAgent(sess))
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.IsError)
	assert.Contains(t, result.Output, "delegation cycle detected: root -> root")
	assert.Nil(t, firstSubSession(sess), "rejected delegation must not attach a child session")
}

func TestTransferTask_NestedTransferGetsFreshIdleRetryAllowance(t *testing.T) {
	t.Parallel()

	workerProvider := &providerSequence{id: "test/worker", streams: []chat.MessageStream{
		newImmediateIdleStream(),
		newStreamBuilder().AddContent("worker done").AddStopWithUsage(1, 1).Build(),
	}}
	helperProvider := &providerSequence{id: "test/helper", streams: []chat.MessageStream{
		newImmediateIdleStream(),
		newStreamBuilder().AddContent("helper done").AddStopWithUsage(1, 1).Build(),
	}}
	root := agent.New("root", "Root", agent.WithModel(workerProvider))
	worker := agent.New("worker", "Worker", agent.WithModel(workerProvider))
	helper := agent.New("helper", "Helper", agent.WithModel(helperProvider))
	agent.WithSubAgents(worker)(root)
	agent.WithSubAgents(helper)(worker)

	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, worker, helper)),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	rt.ensureBudget()

	parent := session.New(session.WithUserMessage("Test"))
	result, err := rt.delegation.handleTaskTransfer(
		t.Context(), parent, transferToolCall("worker"), EventSinkFunc(func(Event) {}), rt.resolveSessionAgent(parent),
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "worker done", result.Output)
	assert.Equal(t, 2, workerProvider.callCount())

	child := firstSubSession(parent)
	require.NotNil(t, child)
	child.AgentName = "worker"
	result, err = rt.delegation.handleTaskTransfer(
		t.Context(), child, transferToolCall("helper"), EventSinkFunc(func(Event) {}), rt.resolveSessionAgent(child),
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "helper done", result.Output)
	assert.Equal(t, 2, helperProvider.callCount())
}

// TestTransferTask_NestedFromPinnedBackgroundSession covers the #3886 nested
// scenario: a background agent (pinned session) calling transfer_task. The
// caller must resolve from the session, so acyclic multi-level delegation
// stays supported while delegating back to an ancestor is rejected.
func TestTransferTask_NestedFromPinnedBackgroundSession(t *testing.T) {
	t.Parallel()

	workerStream := newStreamBuilder().AddContent("worker done").AddStopWithUsage(10, 5).Build()
	helperStream := newStreamBuilder().AddContent("helper done").AddStopWithUsage(10, 5).Build()

	root := agent.New("root", "Root agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}))
	worker := agent.New("worker", "Worker agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: workerStream}))
	helper := agent.New("helper", "Helper agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: helperStream}))
	agent.WithSubAgents(worker)(root)
	// helper is only reachable from worker; root also stays in worker's
	// sub-agents so the cycle rejection below is the delegation guard's
	// doing, not the sub-agent list check.
	agent.WithSubAgents(helper, root)(worker)

	tm := team.New(team.WithAgents(root, worker, helper))
	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	parent := session.New(session.WithUserMessage("Test"))
	res := rt.RunAgent(t.Context(), agenttool.RunParams{
		AgentName:     "worker",
		Task:          "background work",
		ParentSession: parent,
	})
	require.Empty(t, res.ErrMsg)

	child := firstSubSession(parent)
	require.NotNil(t, child)
	assert.Equal(t, "worker", child.AgentName)
	assert.Equal(t, []string{"root"}, child.DelegationLineage)

	evts := make(chan Event, 128)

	// Delegating back to an ancestor from the pinned child is an indirect cycle.
	result, err := rt.delegation.handleTaskTransfer(t.Context(), child, transferToolCall("root"), NewChannelSink(evts), rt.resolveSessionAgent(child))
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.IsError)
	assert.Contains(t, result.Output, "root -> worker -> root")
	assert.Nil(t, firstSubSession(child), "rejected delegation must not attach a child session")

	// Acyclic delegation from the same pinned child is allowed. helper is
	// not in root's sub-agents, so success also proves the caller resolved
	// from the pinned session (worker), not the shared current agent (root).
	result, err = rt.delegation.handleTaskTransfer(t.Context(), child, transferToolCall("helper"), NewChannelSink(evts), rt.resolveSessionAgent(child))
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.False(t, result.IsError, "acyclic multi-level delegation must stay supported: %s", result.Output)

	grandchild := firstSubSession(child)
	require.NotNil(t, grandchild)
	assert.Equal(t, "helper", grandchild.AgentName,
		"nested transfer children from a pinned parent are pinned to the target")
	assert.Equal(t, []string{"root", "worker"}, grandchild.DelegationLineage)
	assert.Equal(t, []string{"root"}, child.DelegationLineage,
		"sibling delegations must not mutate the parent's lineage")
}

// probeTool returns a single-tool list whose handler invokes record at
// execution time. Tests use it to observe the runtime's shared current
// agent from inside a running sub-session.
func probeTool(record func()) []tools.Tool {
	return []tools.Tool{{
		Name:       "probe",
		Parameters: map[string]any{},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			record()
			return tools.ResultSuccess("probed"), nil
		},
	}}
}

// probeAgent builds an agent that makes one "probe" tool call (invoking
// record mid-run) and then replies with content.
func probeAgent(name, content string, record func()) *agent.Agent {
	prov := &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{
		newStreamBuilder().AddToolCallWithStop("call_probe", "probe", "{}").Build(),
		newStreamBuilder().AddContent(content).AddStopWithUsage(10, 5).Build(),
	}}
	return agent.New(name, name+" agent",
		agent.WithModel(prov),
		agent.WithToolSets(newStubToolSet(nil, probeTool(record), nil)),
	)
}

// collectTransferEvents closes evts and returns the AgentSwitching events and
// the SubSessionCompleted event it carried.
func collectTransferEvents(evts chan Event) (switches []*AgentSwitchingEvent, completed *SubSessionCompletedEvent) {
	close(evts)
	for ev := range evts {
		switch e := ev.(type) {
		case *AgentSwitchingEvent:
			switches = append(switches, e)
		case *SubSessionCompletedEvent:
			completed = e
		}
	}
	return switches, completed
}

// TestTransferTask_PinnedParentDoesNotMutateSharedCurrentAgent reproduces the
// #3886 nested misattribution: transfer_task from a pinned background session
// used to enter the shared switch path, so runForwarding re-resolved the
// caller to the foreground agent (root), swapCurrentAgent mutated the shared
// current agent mid-flight, and SubSessionCompleted plus subagent_stop were
// attributed to root. The child must instead be pinned to the target, run as
// the target, and be attributed to the actual pinned caller (worker).
func TestTransferTask_PinnedParentDoesNotMutateSharedCurrentAgent(t *testing.T) {
	t.Parallel()

	var rt *LocalRuntime
	var mu sync.Mutex
	var observed []string
	record := func() {
		mu.Lock()
		defer mu.Unlock()
		observed = append(observed, rt.CurrentAgent().Name())
	}

	workerStream := newStreamBuilder().AddContent("worker done").AddStopWithUsage(10, 5).Build()
	root := agent.New("root", "Root agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}))
	worker := agent.New("worker", "Worker agent",
		agent.WithModel(&mockProvider{id: "test/mock-model", stream: workerStream}),
		// The recording subagent_stop hook lives on worker: it only fires
		// when the runtime attributes the nested transfer to the pinned
		// caller rather than the shared current agent (root).
		agent.WithHooks(&hooks.Config{
			SubagentStop: []hooks.Hook{{Type: hooks.HookTypeBuiltin, Command: "test_record_subagent_stop"}},
		}),
	)
	helper := probeAgent("helper", "helper done", record)
	agent.WithSubAgents(worker)(root)
	agent.WithSubAgents(helper)(worker)

	tm := team.New(team.WithAgents(root, worker, helper))
	var err error
	rt, err = NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	rb := &recordingBuiltin{}
	require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_record_subagent_stop", rb.hook))
	rt.hooks.buildExecutors()

	parent := session.New(session.WithUserMessage("Test"), session.WithToolsApproved(true))
	res := rt.RunAgent(t.Context(), agenttool.RunParams{
		AgentName:     "worker",
		Task:          "background work",
		ParentSession: parent,
	})
	require.Empty(t, res.ErrMsg)

	child := firstSubSession(parent)
	require.NotNil(t, child)
	require.Equal(t, "worker", child.AgentName, "background child session must be pinned")

	evts := make(chan Event, 128)
	result, err := rt.delegation.handleTaskTransfer(t.Context(), child, transferToolCall("helper"), NewChannelSink(evts), rt.resolveSessionAgent(child))
	require.NoError(t, err)
	require.NotNil(t, result)
	require.False(t, result.IsError, "nested transfer must succeed: %s", result.Output)
	assert.Equal(t, "helper done", result.Output, "the child must run as the target agent")

	mu.Lock()
	assert.Equal(t, []string{"root"}, observed,
		"shared current agent must stay untouched while the pinned child's transfer runs")
	mu.Unlock()
	assert.Equal(t, "root", rt.CurrentAgent().Name())

	grandchild := firstSubSession(child)
	require.NotNil(t, grandchild)
	assert.Equal(t, "helper", grandchild.AgentName, "grandchild must be pinned to the target agent")

	switches, completed := collectTransferEvents(evts)
	assert.Empty(t, switches, "a pinned-parent transfer must not emit AgentSwitching events")
	require.NotNil(t, completed, "SubSessionCompleted must still be emitted")
	assert.Equal(t, "worker", completed.GetAgentName(),
		"SubSessionCompleted must be attributed to the pinned caller")

	stops := rb.snapshot()
	require.Len(t, stops, 1, "worker's subagent_stop hook must fire exactly once")
	assert.Equal(t, "helper", stops[0].AgentName)
	assert.Equal(t, child.ID, stops[0].ParentSessionID)
	assert.Equal(t, grandchild.ID, stops[0].SessionID)
	assert.Equal(t, "helper done", stops[0].StopResponse)
}

func TestTransferTask_ForegroundSwitchesAndRestoresCurrentAgent(t *testing.T) {
	t.Parallel()

	var rt *LocalRuntime
	var mu sync.Mutex
	var observed []string
	record := func() {
		mu.Lock()
		defer mu.Unlock()
		observed = append(observed, rt.CurrentAgent().Name())
	}

	librarian := probeAgent("librarian", "found it", record)
	root := agent.New("root", "Root agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}))
	agent.WithSubAgents(librarian)(root)

	tm := team.New(team.WithAgents(root, librarian))
	var err error
	rt, err = NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	sess := session.New(session.WithUserMessage("Test"), session.WithToolsApproved(true))
	evts := make(chan Event, 128)

	result, err := rt.delegation.handleTaskTransfer(t.Context(), sess, transferToolCall("librarian"), NewChannelSink(evts), rt.resolveSessionAgent(sess))
	require.NoError(t, err)
	require.NotNil(t, result)
	require.False(t, result.IsError, "transfer must succeed: %s", result.Output)
	assert.Equal(t, "found it", result.Output)

	mu.Lock()
	assert.Equal(t, []string{"librarian"}, observed,
		"the shared current agent must point at the target while the child runs")
	mu.Unlock()
	assert.Equal(t, "root", rt.CurrentAgent().Name(), "the shared current agent must be restored afterwards")

	child := firstSubSession(sess)
	require.NotNil(t, child)
	assert.Equal(t, "librarian", child.AgentName)
	assert.True(t, child.AllowsAgentHandoffs())

	switches, completed := collectTransferEvents(evts)
	require.Len(t, switches, 2, "entry and return AgentSwitching events must be emitted")
	assert.True(t, switches[0].Switching)
	assert.Equal(t, "root", switches[0].FromAgent)
	assert.Equal(t, "librarian", switches[0].ToAgent)
	assert.False(t, switches[1].Switching)
	assert.Equal(t, "librarian", switches[1].FromAgent)
	assert.Equal(t, "root", switches[1].ToAgent)
	require.NotNil(t, completed)
	assert.Equal(t, "root", completed.GetAgentName())
}

// TestTransferTask_ConcurrentPinnedNestedTransfersStayIsolated runs two
// nested transfers from two pinned background sessions concurrently. Each
// child must execute as its own target via session pinning, with the shared
// current agent never leaving root — the corruption mode before the fix,
// where each transfer swapped the shared field and could misroute the other
// (and any foreground) session's agent resolution.
func TestTransferTask_ConcurrentPinnedNestedTransfersStayIsolated(t *testing.T) {
	t.Parallel()

	var rt *LocalRuntime
	var mu sync.Mutex
	var observed []string
	record := func() {
		mu.Lock()
		defer mu.Unlock()
		observed = append(observed, rt.CurrentAgent().Name())
	}

	root := agent.New("root", "Root agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}))
	newWorker := func(name string, helper *agent.Agent) *agent.Agent {
		stream := newStreamBuilder().AddContent(name+" done").AddStopWithUsage(10, 5).Build()
		w := agent.New(name, "Worker agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
		agent.WithSubAgents(helper)(w)
		return w
	}
	helperA := probeAgent("helperA", "helperA done", record)
	helperB := probeAgent("helperB", "helperB done", record)
	workerA := newWorker("workerA", helperA)
	workerB := newWorker("workerB", helperB)
	agent.WithSubAgents(workerA, workerB)(root)

	tm := team.New(team.WithAgents(root, workerA, workerB, helperA, helperB))
	var err error
	rt, err = NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	spawn := func(workerName string) *session.Session {
		p := session.New(session.WithUserMessage("Test"), session.WithToolsApproved(true))
		res := rt.RunAgent(t.Context(), agenttool.RunParams{
			AgentName:     workerName,
			Task:          "background work",
			ParentSession: p,
		})
		require.Empty(t, res.ErrMsg)
		child := firstSubSession(p)
		require.NotNil(t, child)
		return child
	}
	childA := spawn("workerA")
	childB := spawn("workerB")

	type transferOutcome struct {
		result *tools.ToolCallResult
		err    error
		evts   chan Event
	}
	run := func(child *session.Session, target string) chan transferOutcome {
		out := make(chan transferOutcome, 1)
		go func() {
			evts := make(chan Event, 128)
			result, err := rt.delegation.handleTaskTransfer(t.Context(), child, transferToolCall(target), NewChannelSink(evts), rt.resolveSessionAgent(child))
			out <- transferOutcome{result: result, err: err, evts: evts}
		}()
		return out
	}
	outA := run(childA, "helperA")
	outB := run(childB, "helperB")
	a := <-outA
	b := <-outB

	require.NoError(t, a.err)
	require.NotNil(t, a.result)
	require.False(t, a.result.IsError, "workerA's transfer must succeed: %s", a.result.Output)
	assert.Equal(t, "helperA done", a.result.Output)
	require.NoError(t, b.err)
	require.NotNil(t, b.result)
	require.False(t, b.result.IsError, "workerB's transfer must succeed: %s", b.result.Output)
	assert.Equal(t, "helperB done", b.result.Output)

	mu.Lock()
	assert.Equal(t, []string{"root", "root"}, observed,
		"neither concurrent pinned transfer may mutate the shared current agent")
	mu.Unlock()
	assert.Equal(t, "root", rt.CurrentAgent().Name())

	grandA := firstSubSession(childA)
	require.NotNil(t, grandA)
	assert.Equal(t, "helperA", grandA.AgentName)
	grandB := firstSubSession(childB)
	require.NotNil(t, grandB)
	assert.Equal(t, "helperB", grandB.AgentName)

	switchesA, completedA := collectTransferEvents(a.evts)
	assert.Empty(t, switchesA, "pinned transfers must not emit AgentSwitching events")
	require.NotNil(t, completedA)
	assert.Equal(t, "workerA", completedA.GetAgentName())
	switchesB, completedB := collectTransferEvents(b.evts)
	assert.Empty(t, switchesB, "pinned transfers must not emit AgentSwitching events")
	require.NotNil(t, completedB)
	assert.Equal(t, "workerB", completedB.GetAgentName())
}

func TestTransferTask_DepthBoundary(t *testing.T) {
	t.Parallel()

	childStream := newStreamBuilder().AddContent("done").AddStopWithUsage(10, 5).Build()
	librarian := agent.New("librarian", "Library agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: childStream}))
	root := agent.New("root", "Root agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}))
	agent.WithSubAgents(librarian)(root)

	tm := team.New(team.WithAgents(root, librarian))
	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	t.Run("allows exactly the maximum depth", func(t *testing.T) {
		sess := session.New(
			session.WithUserMessage("Test"),
			session.WithDelegationLineage(ancestorNames(maxDelegationDepth-1)),
		)
		evts := make(chan Event, 128)

		result, err := rt.delegation.handleTaskTransfer(t.Context(), sess, transferToolCall("librarian"), NewChannelSink(evts), rt.resolveSessionAgent(sess))
		require.NoError(t, err)
		require.NotNil(t, result)
		assert.False(t, result.IsError, "delegation at the maximum depth must be allowed: %s", result.Output)

		child := firstSubSession(sess)
		require.NotNil(t, child)
		assert.Len(t, child.DelegationLineage, maxDelegationDepth)
	})

	t.Run("rejects one edge past the maximum", func(t *testing.T) {
		sess := session.New(
			session.WithUserMessage("Test"),
			session.WithDelegationLineage(ancestorNames(maxDelegationDepth)),
		)
		evts := make(chan Event, 128)

		result, err := rt.delegation.handleTaskTransfer(t.Context(), sess, transferToolCall("librarian"), NewChannelSink(evts), rt.resolveSessionAgent(sess))
		require.NoError(t, err)
		require.NotNil(t, result)
		assert.True(t, result.IsError)
		assert.Contains(t, result.Output, "delegation depth limit exceeded")
		assert.Contains(t, result.Output, fmt.Sprintf("reach depth %d", maxDelegationDepth+1))
		assert.Contains(t, result.Output, fmt.Sprintf("maximum of %d", maxDelegationDepth))
		assert.Nil(t, firstSubSession(sess), "rejected delegation must not attach a child session")
	})
}

func TestRunAgent_RejectsDelegationCycle(t *testing.T) {
	t.Parallel()

	workerStream := newStreamBuilder().AddContent("done").AddStopWithUsage(10, 5).Build()
	worker := agent.New("worker", "Worker agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: workerStream}))
	root := agent.New("root", "Root agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}))
	agent.WithSubAgents(worker)(root)
	agent.WithSubAgents(root)(worker)

	tm := team.New(team.WithAgents(root, worker))
	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	parent := session.New(session.WithUserMessage("Test"))
	res := rt.RunAgent(t.Context(), agenttool.RunParams{
		AgentName:     "worker",
		Task:          "background work",
		ParentSession: parent,
	})
	require.Empty(t, res.ErrMsg)

	child := firstSubSession(parent)
	require.NotNil(t, child)
	assert.Equal(t, []string{"root"}, child.DelegationLineage)

	// Delegating back to an ancestor from the background child must fail
	// before any child session is spawned.
	res = rt.RunAgent(t.Context(), agenttool.RunParams{
		AgentName:     "root",
		Task:          "loop back",
		ParentSession: child,
	})
	assert.Contains(t, res.ErrMsg, "delegation cycle detected")
	assert.Contains(t, res.ErrMsg, "root -> worker -> root")
	assert.Nil(t, firstSubSession(child), "rejected delegation must not attach a child session")
}

// TestRunAgent_NestedAcyclicDelegation verifies that a background agent can
// itself dispatch a background agent, and that the caller resolves from the
// pinned parent session: with the shared current agent (root) the grandchild
// lineage would be [root root] instead of [root worker].
func TestRunAgent_NestedAcyclicDelegation(t *testing.T) {
	t.Parallel()

	workerStream := newStreamBuilder().AddContent("worker done").AddStopWithUsage(10, 5).Build()
	helperStream := newStreamBuilder().AddContent("helper done").AddStopWithUsage(10, 5).Build()

	root := agent.New("root", "Root agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}))
	worker := agent.New("worker", "Worker agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: workerStream}))
	helper := agent.New("helper", "Helper agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: helperStream}))
	agent.WithSubAgents(worker)(root)
	agent.WithSubAgents(helper)(worker)

	tm := team.New(team.WithAgents(root, worker, helper))
	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	parent := session.New(session.WithUserMessage("Test"))
	res := rt.RunAgent(t.Context(), agenttool.RunParams{
		AgentName:     "worker",
		Task:          "background work",
		ParentSession: parent,
	})
	require.Empty(t, res.ErrMsg)

	child := firstSubSession(parent)
	require.NotNil(t, child)

	res = rt.RunAgent(t.Context(), agenttool.RunParams{
		AgentName:     "helper",
		Task:          "nested background work",
		ParentSession: child,
	})
	require.Empty(t, res.ErrMsg, "acyclic nested background delegation must stay supported")

	grandchild := firstSubSession(child)
	require.NotNil(t, grandchild)
	assert.Equal(t, "helper", grandchild.AgentName)
	assert.Equal(t, []string{"root", "worker"}, grandchild.DelegationLineage,
		"caller must resolve from the pinned parent session, not the shared current agent")
	assert.Equal(t, []string{"root"}, child.DelegationLineage)
}

// TestRunAgent_NestedBackgroundSubagentStopFiresOnPinnedCaller covers hook
// attribution for nested background → background delegation: when a pinned
// worker session dispatches run_background_agent to helper, the subagent_stop
// hook belongs to the pinned caller (worker), not to whatever the shared
// current agent points at (root). Before the fix, runCollecting's deferred
// hook used r.CurrentAgent(), so root's hook received the helper completion
// and worker's never fired.
//
// In production the nested dispatch reaches the Runner entry (RunAgent) on a
// detached goroutine owned by the run_background_agent handler; calling
// rt.RunAgent synchronously here drives the exact same entry point and hook
// path without the goroutine indirection.
func TestRunAgent_NestedBackgroundSubagentStopFiresOnPinnedCaller(t *testing.T) {
	t.Parallel()

	workerStream := newStreamBuilder().AddContent("worker done").AddStopWithUsage(10, 5).Build()
	helperStream := newStreamBuilder().AddContent("helper done").AddStopWithUsage(10, 5).Build()

	root := agent.New("root", "Root agent",
		agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}),
		agent.WithHooks(&hooks.Config{
			SubagentStop: []hooks.Hook{{Type: hooks.HookTypeBuiltin, Command: "test_record_subagent_stop_root"}},
		}),
	)
	worker := agent.New("worker", "Worker agent",
		agent.WithModel(&mockProvider{id: "test/mock-model", stream: workerStream}),
		agent.WithHooks(&hooks.Config{
			SubagentStop: []hooks.Hook{{Type: hooks.HookTypeBuiltin, Command: "test_record_subagent_stop_worker"}},
		}),
	)
	helper := agent.New("helper", "Helper agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: helperStream}))
	agent.WithSubAgents(worker)(root)
	agent.WithSubAgents(helper)(worker)

	tm := team.New(team.WithAgents(root, worker, helper))
	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	rbRoot := &recordingBuiltin{}
	rbWorker := &recordingBuiltin{}
	require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_record_subagent_stop_root", rbRoot.hook))
	require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_record_subagent_stop_worker", rbWorker.hook))
	rt.hooks.buildExecutors()

	parent := session.New(session.WithUserMessage("Test"))
	res := rt.RunAgent(t.Context(), agenttool.RunParams{
		AgentName:     "worker",
		Task:          "background work",
		ParentSession: parent,
	})
	require.Empty(t, res.ErrMsg)

	child := firstSubSession(parent)
	require.NotNil(t, child)
	require.Equal(t, "worker", child.AgentName, "background child session must be pinned")

	res = rt.RunAgent(t.Context(), agenttool.RunParams{
		AgentName:     "helper",
		Task:          "nested background work",
		ParentSession: child,
	})
	require.Empty(t, res.ErrMsg)

	grandchild := firstSubSession(child)
	require.NotNil(t, grandchild)

	workerStops := rbWorker.snapshot()
	require.Len(t, workerStops, 1, "worker's subagent_stop hook must fire exactly once for the nested completion")
	assert.Equal(t, "helper", workerStops[0].AgentName)
	assert.Equal(t, child.ID, workerStops[0].ParentSessionID)
	assert.Equal(t, grandchild.ID, workerStops[0].SessionID)
	assert.Equal(t, "helper done", workerStops[0].StopResponse)

	// Root's hook sees only its own direct child (the first, unpinned
	// dispatch resolves to the shared current agent, root); the nested
	// helper completion must not reach it.
	rootStops := rbRoot.snapshot()
	require.Len(t, rootStops, 1, "root's subagent_stop hook must not receive the nested helper completion")
	assert.Equal(t, "worker", rootStops[0].AgentName)
	assert.Equal(t, parent.ID, rootStops[0].ParentSessionID)
	assert.Equal(t, child.ID, rootStops[0].SessionID)
	assert.Equal(t, "worker done", rootStops[0].StopResponse)
}

func TestRunAgent_DepthBoundary(t *testing.T) {
	t.Parallel()

	workerStream := newStreamBuilder().AddContent("done").AddStopWithUsage(10, 5).Build()
	worker := agent.New("worker", "Worker agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: workerStream}))
	root := agent.New("root", "Root agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}))
	agent.WithSubAgents(worker)(root)

	tm := team.New(team.WithAgents(root, worker))
	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	t.Run("allows exactly the maximum depth", func(t *testing.T) {
		parent := session.New(
			session.WithUserMessage("Test"),
			session.WithDelegationLineage(ancestorNames(maxDelegationDepth-1)),
		)
		res := rt.RunAgent(t.Context(), agenttool.RunParams{
			AgentName:     "worker",
			Task:          "deep work",
			ParentSession: parent,
		})
		require.Empty(t, res.ErrMsg, "delegation at the maximum depth must be allowed")

		child := firstSubSession(parent)
		require.NotNil(t, child)
		assert.Len(t, child.DelegationLineage, maxDelegationDepth)
	})

	t.Run("rejects one edge past the maximum", func(t *testing.T) {
		parent := session.New(
			session.WithUserMessage("Test"),
			session.WithDelegationLineage(ancestorNames(maxDelegationDepth)),
		)
		res := rt.RunAgent(t.Context(), agenttool.RunParams{
			AgentName:     "worker",
			Task:          "too deep",
			ParentSession: parent,
		})
		assert.Contains(t, res.ErrMsg, "delegation depth limit exceeded")
		assert.Contains(t, res.ErrMsg, fmt.Sprintf("reach depth %d", maxDelegationDepth+1))
		assert.Contains(t, res.ErrMsg, fmt.Sprintf("maximum of %d", maxDelegationDepth))
		assert.Nil(t, firstSubSession(parent), "rejected delegation must not attach a child session")
	})
}

// enqueue appends scripted streams to the provider after construction. Used
// when a later turn's arguments are only known mid-test (e.g. a dynamic
// background task ID parsed from an earlier tool result). Safe to call
// concurrently with CreateChatCompletionStream.
func (p *queueProvider) enqueue(streams ...chat.MessageStream) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.streams = append(p.streams, streams...)
}

// toolResultContent returns the recorded tool result for the given tool call
// ID from the session's own messages, failing the test when absent.
func toolResultContent(t *testing.T, sess *session.Session, toolCallID string) string {
	t.Helper()
	for _, m := range sess.OwnMessages() {
		if m.Message.Role == chat.MessageRoleTool && m.Message.ToolCallID == toolCallID {
			return m.Message.Content
		}
	}
	t.Fatalf("no tool result recorded for tool call %q", toolCallID)
	return ""
}

// parseBackgroundTaskID extracts the dynamic task ID from a
// run_background_agent tool result.
func parseBackgroundTaskID(t *testing.T, dispatchOutput string) string {
	t.Helper()
	const marker = "Background agent task started with ID: "
	_, rest, ok := strings.Cut(dispatchOutput, marker)
	require.True(t, ok, "dispatch result must announce the task ID, got: %s", dispatchOutput)
	id, _, _ := strings.Cut(rest, "\n")
	id = strings.TrimSpace(id)
	require.NotEmpty(t, id, "task ID must not be empty")
	return id
}

// TestRunStream_NestedBackgroundAgents_EndToEnd is the true asynchronous
// end-to-end regression test for #3904/#3886. Unlike the tests above, it
// never calls RunAgent or handleTaskTransfer directly: root is driven
// through rt.Run, so its model's run_background_agent tool call dispatches
// through r.toolMap into the real agenttool.Handler.HandleRun, which returns
// a task ID immediately and runs the worker on the real detached goroutine.
// Inside that detached RunStream the worker's model again calls
// run_background_agent (nested background → background), and root later
// inspects completion through the real list/view handlers via further model
// tool calls.
//
// This runtime integration test qualifies as end-to-end because it executes
// the entire production async path — model stream → tool dispatch →
// HandleRun → detached goroutine → nested HandleRun → task bookkeeping →
// polling handlers — in one process with no external network; only the model
// providers are scripted.
//
// Synchronisation is deterministic: subagent_stop hook channels gate the
// worker's final turn and the test's own progress, and task completion is
// checked through the real registered list_background_agents handler
// after the bubble quiesces. No arbitrary sleeps.
func TestRunStream_NestedBackgroundAgents_EndToEnd(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		// helperDrained closes when worker's subagent_stop hook fires (the
		// nested helper sub-session fully drained); it gates worker's final
		// turn. workerDrained closes when root's subagent_stop hook fires (the
		// worker sub-session fully drained); it gates the test's progress.
		helperDrained := make(chan struct{})
		workerDrained := make(chan struct{})

		rootProv := &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_run_worker", agenttool.ToolNameRunBackgroundAgent).
				AddToolCallArguments("call_run_worker", `{"agent":"worker","task":"do the background work"}`).
				AddToolCallStopWithUsage(10, 5).
				Build(),
			newStreamBuilder().AddContent("dispatched worker").AddStopWithUsage(10, 5).Build(),
		}}
		// The release gate makes worker's final turn wait until the nested
		// helper task has drained — a deterministic stand-in for the "poll
		// until done" turns a real model would issue.
		workerProv := &stepProvider{id: "test/mock-model", steps: []providerStep{
			{stream: newStreamBuilder().
				AddToolCallName("call_run_helper", agenttool.ToolNameRunBackgroundAgent).
				AddToolCallArguments("call_run_helper", `{"agent":"helper","task":"do the nested work"}`).
				AddToolCallStopWithUsage(10, 5).
				Build()},
			{release: helperDrained, stream: newStreamBuilder().AddContent("worker done").AddStopWithUsage(10, 5).Build()},
		}}
		helperProv := &mockProvider{
			id:     "test/mock-model",
			stream: newStreamBuilder().AddContent("nested helper done").AddStopWithUsage(10, 5).Build(),
		}

		helper := agent.New("helper", "Helper agent", agent.WithModel(helperProv))
		// helper is reachable only from worker: the nested dispatch can only
		// succeed when HandleRun validates the target against the pinned
		// caller (worker), not the shared current agent (root) — #3886.
		worker := agent.New("worker", "Worker agent",
			agent.WithModel(workerProv),
			agent.WithSubAgents(helper),
			agent.WithToolSets(agenttool.New()),
			agent.WithHooks(&hooks.Config{
				SubagentStop: []hooks.Hook{{Type: hooks.HookTypeBuiltin, Command: "test_signal_worker_subagent_stop"}},
			}),
		)
		root := agent.New("root", "Root agent",
			agent.WithModel(rootProv),
			agent.WithSubAgents(worker),
			agent.WithToolSets(agenttool.New()),
			agent.WithHooks(&hooks.Config{
				SubagentStop: []hooks.Hook{{Type: hooks.HookTypeBuiltin, Command: "test_signal_root_subagent_stop"}},
			}),
		)

		tm := team.New(team.WithAgents(root, worker, helper))
		rt, err := NewLocalRuntime(t.Context(), tm,
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
		)
		require.NoError(t, err)
		// StopAll cancels and waits for detached task goroutines, so they
		// cannot leak past the test even on a failure path.
		t.Cleanup(func() { _ = rt.Close() })

		rbRoot := &recordingBuiltin{}
		rbWorker := &recordingBuiltin{}
		var rootOnce, workerOnce sync.Once
		require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_signal_root_subagent_stop",
			func(ctx context.Context, in *hooks.Input, args []string) (*hooks.Output, error) {
				out, err := rbRoot.hook(ctx, in, args)
				rootOnce.Do(func() { close(workerDrained) })
				return out, err
			}))
		require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_signal_worker_subagent_stop",
			func(ctx context.Context, in *hooks.Input, args []string) (*hooks.Output, error) {
				out, err := rbWorker.hook(ctx, in, args)
				workerOnce.Do(func() { close(helperDrained) })
				return out, err
			}))
		rt.hooks.buildExecutors()

		sess := session.New(session.WithUserMessage("dispatch the worker"), session.WithToolsApproved(true))

		// Turn 1: root's model dispatches the worker. HandleRun must return a
		// task ID immediately while the worker runs detached.
		_, err = rt.Run(t.Context(), sess)
		require.NoError(t, err)

		dispatchOut := toolResultContent(t, sess, "call_run_worker")
		require.Contains(t, dispatchOut, "Background agent task started with ID: ",
			"run_background_agent must return a task ID immediately (async dispatch)")
		taskID := parseBackgroundTaskID(t, dispatchOut)

		// The whole nested chain runs on detached goroutines that never touch
		// the runtime's shared current agent.
		waitClosed(t, workerDrained, "worker background task to drain")
		assert.Equal(t, "root", rt.CurrentAgent().Name(),
			"shared current agent must remain root while background tasks run")

		// The subagent_stop hooks fire just before HandleRun's goroutines mark
		// their tasks completed, so await both terminal statuses through the
		// real registered list handler after both goroutines have finished.
		listHandler := rt.toolMap[agenttool.ToolNameListBackgroundAgents]
		require.NotNil(t, listHandler, "list_background_agents must be registered on the runtime tool map")
		listCall := tools.ToolCall{
			ID:       "call_list_poll",
			Type:     "function",
			Function: tools.FunctionCall{Name: agenttool.ToolNameListBackgroundAgents},
		}
		synctest.Wait()
		res, err := listHandler(t.Context(), sess, listCall, NewChannelSink(make(chan Event, 4)), tools.NopRuntime{})
		require.NoError(t, err)
		listOut := res.Output
		require.Equal(t, 2, strings.Count(listOut, "Status:  completed"),
			"both background tasks must reach completed status via the real list handler")
		// Both the root-dispatched worker task and the worker-dispatched helper
		// task live in the same real handler.
		assert.Contains(t, listOut, "Agent:   worker")
		assert.Contains(t, listOut, "Agent:   helper")
		assert.Contains(t, listOut, taskID)

		// Turn 2: root's model inspects the finished task through the real
		// view handler; the task ID is dynamic, parsed from turn 1's result.
		rootProv.enqueue(
			newStreamBuilder().
				AddToolCallName("call_view_worker", agenttool.ToolNameViewBackgroundAgent).
				AddToolCallArguments("call_view_worker", fmt.Sprintf(`{"task_id":%q}`, taskID)).
				AddToolCallStopWithUsage(10, 5).
				Build(),
			newStreamBuilder().AddContent("background check complete").AddStopWithUsage(10, 5).Build(),
		)
		sess.AddMessage(session.UserMessage("check on the background task"))
		_, err = rt.Run(t.Context(), sess)
		require.NoError(t, err)

		viewOut := toolResultContent(t, sess, "call_view_worker")
		assert.Contains(t, viewOut, taskID)
		assert.Contains(t, viewOut, "Status:  completed", "the worker task must be completed")
		assert.Contains(t, viewOut, "worker done", "the worker's final output must be visible through view_background_agent")

		// Session structure: root → worker (pinned child) → helper (pinned
		// grandchild), with delegation lineage recorded per edge.
		child := firstSubSession(sess)
		require.NotNil(t, child, "root session must carry the worker sub-session")
		assert.Equal(t, "worker", child.AgentName, "background child session must be pinned to worker")
		assert.Equal(t, []string{"root"}, child.DelegationLineage)
		assert.Equal(t, "worker done", child.GetLastAssistantMessageContent())

		grandchild := firstSubSession(child)
		require.NotNil(t, grandchild, "worker session must carry the nested helper sub-session")
		assert.Equal(t, "helper", grandchild.AgentName, "nested background grandchild must be pinned to helper")
		assert.Equal(t, []string{"root", "worker"}, grandchild.DelegationLineage)
		assert.Equal(t, "nested helper done", grandchild.GetLastAssistantMessageContent())

		// Hook attribution: the nested helper completion belongs to worker (the
		// pinned caller), the worker completion to root.
		workerStops := rbWorker.snapshot()
		require.Len(t, workerStops, 1, "worker's subagent_stop hook must fire exactly once")
		assert.Equal(t, "helper", workerStops[0].AgentName)
		assert.Equal(t, child.ID, workerStops[0].ParentSessionID)
		assert.Equal(t, grandchild.ID, workerStops[0].SessionID)
		assert.Equal(t, "nested helper done", workerStops[0].StopResponse)

		rootStops := rbRoot.snapshot()
		require.Len(t, rootStops, 1, "root's subagent_stop hook must fire exactly once")
		assert.Equal(t, "worker", rootStops[0].AgentName)
		assert.Equal(t, sess.ID, rootStops[0].ParentSessionID)
		assert.Equal(t, child.ID, rootStops[0].SessionID)
		assert.Equal(t, "worker done", rootStops[0].StopResponse)

		assert.Equal(t, "root", rt.CurrentAgent().Name(),
			"the shared current agent must still be root after the whole chain")
	})
}

type delegationFuncProvider struct {
	id string
	fn func(ctx context.Context, messages []chat.Message, toolDefs []tools.Tool) (chat.MessageStream, error)
}

func (p *delegationFuncProvider) ID() modelsdev.ID { return modelsdev.ParseIDOrZero(p.id) }
func (p *delegationFuncProvider) CreateChatCompletionStream(ctx context.Context, messages []chat.Message, toolDefs []tools.Tool) (chat.MessageStream, error) {
	return p.fn(ctx, messages, toolDefs)
}

func (p *delegationFuncProvider) BaseConfig() base.Config {
	cfg := base.Config{}
	cfg.RebuildProvider = func(context.Context, *latest.ModelConfig, ...options.Opt) (provider.Provider, error) { return p, nil }
	return cfg
}
func (p *delegationFuncProvider) MaxTokens() int { return 0 }

func TestTransferTask_ParallelForegroundFanOutStaysIsolated(t *testing.T) {
	t.Parallel()

	alphaEntered := make(chan struct{})
	betaEntered := make(chan struct{})
	alphaExited := make(chan struct{})

	var alphaWrongTask, betaWrongTask atomic.Bool
	var betaTurns atomic.Int32

	alphaProv := &delegationFuncProvider{
		id: "test/alpha-model",
		fn: func(_ context.Context, msgs []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
			for _, m := range msgs {
				if strings.Contains(m.Content, "TASK_FOR_BETA") {
					alphaWrongTask.Store(true)
				}
			}
			close(alphaEntered)
			<-betaEntered
			return newStreamBuilder().AddContent("alpha-reply").AddStopWithUsage(10, 5).Build(), nil
		},
	}

	betaProv := &delegationFuncProvider{
		id: "test/beta-model",
		fn: func(_ context.Context, msgs []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
			for _, m := range msgs {
				if strings.Contains(m.Content, "TASK_FOR_ALPHA") {
					betaWrongTask.Store(true)
				}
			}
			if betaTurns.Add(1) == 1 {
				close(betaEntered)
				<-alphaExited
				return newStreamBuilder().AddToolCallWithStop("beta_probe", "probe", "{}").Build(), nil
			}
			return newStreamBuilder().AddContent("beta-reply").AddStopWithUsage(10, 5).Build(), nil
		},
	}

	var rootTurns atomic.Int32
	rootProv := &delegationFuncProvider{
		id: "test/root-model",
		fn: func(_ context.Context, _ []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
			if rootTurns.Add(1) == 1 {
				return newStreamBuilder().
					AddToolCallName("tc_alpha", transfertask.ToolNameTransferTask).
					AddToolCallArguments("tc_alpha", `{"agent":"alpha","task":"TASK_FOR_ALPHA"}`).
					AddToolCallName("tc_beta", transfertask.ToolNameTransferTask).
					AddToolCallArguments("tc_beta", `{"agent":"beta","task":"TASK_FOR_BETA"}`).
					AddToolCallStopWithUsage(10, 5).
					Build(), nil
			}
			return newStreamBuilder().AddContent("root-done").AddStopWithUsage(10, 5).Build(), nil
		},
	}

	alpha := agent.New("alpha", "alpha agent", agent.WithModel(alphaProv))
	beta := agent.New("beta", "beta agent",
		agent.WithModel(betaProv),
		agent.WithToolSets(newStubToolSet(nil, probeTool(func() {}), nil)),
	)
	root := agent.New("root", "root agent",
		agent.WithModel(rootProv),
		agent.WithSubAgents(alpha, beta),
		agent.WithToolSets(transfertask.New()),
	)

	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, alpha, beta)),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("Do both"), session.WithToolsApproved(true))
	events := rt.RunStream(t.Context(), sess)

	var switches []*AgentSwitchingEvent
	var lastAgentInfo string
	var alphaClosedOnce sync.Once
	for ev := range events {
		switch e := ev.(type) {
		case *AgentSwitchingEvent:
			switches = append(switches, e)
			if !e.Switching && e.FromAgent == "alpha" && e.ToAgent == "root" {
				alphaClosedOnce.Do(func() { close(alphaExited) })
			}
		case *AgentInfoEvent:
			lastAgentInfo = e.AgentName
		}
	}

	assert.False(t, alphaWrongTask.Load())
	assert.False(t, betaWrongTask.Load())
	assert.Equal(t, int32(2), betaTurns.Load())
	assert.Equal(t, "root", rt.CurrentAgent().Name())
	assert.Equal(t, "root", lastAgentInfo)
	assert.Equal(t, "root-done", sess.GetLastAssistantMessageContent())

	var subAgents []string
	for _, item := range sess.Messages {
		if item.SubSession != nil {
			subAgents = append(subAgents, item.SubSession.AgentName)
			assert.True(t, item.SubSession.AllowsAgentHandoffs())
		}
	}
	assert.ElementsMatch(t, []string{"alpha", "beta"}, subAgents)

	assert.Len(t, switches, 4)
}

func TestTransferTask_ParallelWithHandoffPreservesHandoff(t *testing.T) {
	t.Parallel()

	alphaEntered := make(chan struct{})
	handoffDone := make(chan struct{})

	alphaProv := &delegationFuncProvider{
		id: "test/alpha-model",
		fn: func(_ context.Context, _ []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
			close(alphaEntered)
			<-handoffDone
			return newStreamBuilder().AddContent("alpha-reply").AddStopWithUsage(10, 5).Build(), nil
		},
	}
	reviewerProv := &queueProvider{
		id: "test/reviewer-model",
		streams: []chat.MessageStream{
			newStreamBuilder().AddContent("reviewer-done").AddStopWithUsage(10, 5).Build(),
		},
	}
	rootProv := &queueProvider{
		id: "test/root-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("tc_alpha", transfertask.ToolNameTransferTask).
				AddToolCallArguments("tc_alpha", `{"agent":"alpha","task":"inspect"}`).
				AddToolCallName("tc_handoff", handoff.ToolNameHandoff).
				AddToolCallArguments("tc_handoff", `{"agent":"reviewer"}`).
				AddToolCallStopWithUsage(10, 5).
				Build(),
		},
	}

	alpha := agent.New("alpha", "alpha agent", agent.WithModel(alphaProv))
	reviewer := agent.New("reviewer", "reviewer agent", agent.WithModel(reviewerProv))
	root := agent.New("root", "root agent",
		agent.WithModel(rootProv),
		agent.WithSubAgents(alpha),
		agent.WithHandoffs(reviewer),
		agent.WithToolSets(transfertask.New(), handoff.New()),
	)

	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, alpha, reviewer)),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("Delegate and handoff"), session.WithToolsApproved(true))
	events := rt.RunStream(t.Context(), sess)

	var handoffOnce sync.Once
	var lastAgentInfo string
	for ev := range events {
		switch e := ev.(type) {
		case *ToolCallResponseEvent:
			if e.ToolCallID == "tc_handoff" {
				go func() {
					<-alphaEntered
					handoffOnce.Do(func() { close(handoffDone) })
				}()
			}
		case *AgentInfoEvent:
			lastAgentInfo = e.AgentName
		}
	}

	assert.Equal(t, "reviewer", rt.CurrentAgent().Name())
	assert.Equal(t, "reviewer", lastAgentInfo)
	assert.Equal(t, "reviewer-done", sess.GetLastAssistantMessageContent())
}

func TestTransferTask_ChildHandoffThenNestedTransferRestoresHandoffAgent(t *testing.T) {
	t.Parallel()

	helperProv := &queueProvider{
		id: "test/helper-model",
		streams: []chat.MessageStream{
			newStreamBuilder().AddContent("helper-done").AddStopWithUsage(10, 5).Build(),
		},
	}
	specialistProv := &queueProvider{
		id: "test/specialist-model",
		streams: []chat.MessageStream{
			newStreamBuilder().AddToolCallWithStop("tc_helper", transfertask.ToolNameTransferTask, `{"agent":"helper","task":"assist"}`).Build(),
			newStreamBuilder().AddContent("specialist-done").AddStopWithUsage(10, 5).Build(),
		},
	}
	triageProv := &queueProvider{
		id: "test/triage-model",
		streams: []chat.MessageStream{
			newStreamBuilder().AddToolCallWithStop("tc_handoff", handoff.ToolNameHandoff, `{"agent":"specialist"}`).Build(),
		},
	}
	rootProv := &queueProvider{
		id: "test/root-model",
		streams: []chat.MessageStream{
			newStreamBuilder().AddToolCallWithStop("tc_triage", transfertask.ToolNameTransferTask, `{"agent":"triage","task":"handle"}`).Build(),
			newStreamBuilder().AddContent("root-done").AddStopWithUsage(10, 5).Build(),
		},
	}

	helper := agent.New("helper", "helper agent", agent.WithModel(helperProv))
	specialist := agent.New("specialist", "specialist agent",
		agent.WithModel(specialistProv),
		agent.WithSubAgents(helper),
		agent.WithToolSets(transfertask.New()),
	)
	triage := agent.New("triage", "triage agent",
		agent.WithModel(triageProv),
		agent.WithHandoffs(specialist),
		agent.WithToolSets(handoff.New()),
	)
	root := agent.New("root", "root agent",
		agent.WithModel(rootProv),
		agent.WithSubAgents(triage),
		agent.WithToolSets(transfertask.New()),
	)

	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, triage, specialist, helper)),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("Start"), session.WithToolsApproved(true))
	events := rt.RunStream(t.Context(), sess)

	var infoAgents []string
	for ev := range events {
		if info, ok := ev.(*AgentInfoEvent); ok {
			infoAgents = append(infoAgents, info.AgentName)
		}
	}

	assert.Equal(t, "root", rt.CurrentAgent().Name())
	assert.Equal(t, "root-done", sess.GetLastAssistantMessageContent())
	assert.Equal(t, []string{
		"root",
		"triage", "triage",
		"specialist",
		"helper", "helper",
		"specialist", "specialist",
		"root", "root",
	}, infoAgents)
}

func TestTransferTask_ChildForceHandoffThenNestedTransferRestoresTarget(t *testing.T) {
	t.Parallel()

	helperProv := &queueProvider{
		id: "test/helper-model",
		streams: []chat.MessageStream{
			newStreamBuilder().AddContent("helper-done").AddStopWithUsage(10, 5).Build(),
		},
	}
	specialistProv := &queueProvider{
		id: "test/specialist-model",
		streams: []chat.MessageStream{
			newStreamBuilder().AddToolCallWithStop("tc_helper", transfertask.ToolNameTransferTask, `{"agent":"helper","task":"assist"}`).Build(),
			newStreamBuilder().AddContent("specialist-done").AddStopWithUsage(10, 5).Build(),
		},
	}
	triageProv := &queueProvider{
		id: "test/triage-model",
		streams: []chat.MessageStream{
			newStreamBuilder().AddContent("triage-summary").AddStopWithUsage(10, 5).Build(),
		},
	}
	rootProv := &queueProvider{
		id: "test/root-model",
		streams: []chat.MessageStream{
			newStreamBuilder().AddToolCallWithStop("tc_triage", transfertask.ToolNameTransferTask, `{"agent":"triage","task":"handle"}`).Build(),
			newStreamBuilder().AddContent("root-done").AddStopWithUsage(10, 5).Build(),
		},
	}

	helper := agent.New("helper", "helper agent", agent.WithModel(helperProv))
	specialist := agent.New("specialist", "specialist agent",
		agent.WithModel(specialistProv),
		agent.WithSubAgents(helper),
		agent.WithToolSets(transfertask.New()),
	)
	triage := agent.New("triage", "triage agent",
		agent.WithModel(triageProv),
		agent.WithForceHandoff(specialist),
	)
	root := agent.New("root", "root agent",
		agent.WithModel(rootProv),
		agent.WithSubAgents(triage),
		agent.WithToolSets(transfertask.New()),
	)

	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, triage, specialist, helper)),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("Start"), session.WithToolsApproved(true))
	events := rt.RunStream(t.Context(), sess)

	var infoAgents []string
	for ev := range events {
		if info, ok := ev.(*AgentInfoEvent); ok {
			infoAgents = append(infoAgents, info.AgentName)
		}
	}

	assert.Equal(t, "root", rt.CurrentAgent().Name())
	assert.Equal(t, "root-done", sess.GetLastAssistantMessageContent())
	assert.Equal(t, []string{
		"root",
		"triage", "triage",
		"specialist",
		"helper", "helper",
		"specialist", "specialist",
		"root", "root",
	}, infoAgents)
}

func TestTransferTask_ParallelWithRunSkillForkStaysIsolated(t *testing.T) {
	t.Parallel()

	alphaEntered := make(chan struct{})
	skillEntered := make(chan struct{})

	var alphaWrongTask, skillWrongTask atomic.Bool

	alphaProv := &delegationFuncProvider{
		id: "test/alpha-model",
		fn: func(_ context.Context, msgs []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
			for _, m := range msgs {
				if strings.Contains(m.Content, "SKILL_FORK_BODY") {
					alphaWrongTask.Store(true)
				}
			}
			close(alphaEntered)
			<-skillEntered
			return newStreamBuilder().AddContent("alpha-reply").AddStopWithUsage(10, 5).Build(), nil
		},
	}

	var rootCalls atomic.Int32
	rootProv := &delegationFuncProvider{
		id: "test/root-model",
		fn: func(_ context.Context, msgs []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
			for _, m := range msgs {
				if strings.Contains(m.Content, "SKILL_FORK_BODY") {
					for _, mm := range msgs {
						if strings.Contains(mm.Content, "TASK_FOR_ALPHA") {
							skillWrongTask.Store(true)
						}
					}
					close(skillEntered)
					<-alphaEntered
					return newStreamBuilder().AddContent("skill-reply").AddStopWithUsage(10, 5).Build(), nil
				}
			}
			if rootCalls.Add(1) == 1 {
				return newStreamBuilder().
					AddToolCallName("tc_alpha", transfertask.ToolNameTransferTask).
					AddToolCallArguments("tc_alpha", `{"agent":"alpha","task":"TASK_FOR_ALPHA"}`).
					AddToolCallName("tc_skill", skillstool.ToolNameRunSkill).
					AddToolCallArguments("tc_skill", `{"name":"forked"}`).
					AddToolCallStopWithUsage(10, 5).
					Build(), nil
			}
			return newStreamBuilder().AddContent("root-done").AddStopWithUsage(10, 5).Build(), nil
		},
	}

	st := skillstool.New([]skills.Skill{{Name: "forked", Context: "fork", InlineContent: "SKILL_FORK_BODY"}}, "")
	alpha := agent.New("alpha", "alpha agent", agent.WithModel(alphaProv))
	root := agent.New("root", "root agent",
		agent.WithModel(rootProv),
		agent.WithSubAgents(alpha),
		agent.WithToolSets(transfertask.New(), st),
	)

	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, alpha)),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("Run both"), session.WithToolsApproved(true))
	events := rt.RunStream(t.Context(), sess)

	var lastAgentInfo string
	for ev := range events {
		if info, ok := ev.(*AgentInfoEvent); ok {
			lastAgentInfo = info.AgentName
		}
	}

	assert.False(t, alphaWrongTask.Load())
	assert.False(t, skillWrongTask.Load())
	assert.Equal(t, "root", rt.CurrentAgent().Name())
	assert.Equal(t, "root", lastAgentInfo)
	assert.Equal(t, "root-done", sess.GetLastAssistantMessageContent())
}

func TestTransferTask_ChildParallelHandoffsAgreeOnWinner(t *testing.T) {
	t.Parallel()

	for range 10 {
		var winnerMu sync.Mutex
		var winner string

		helperProv := &queueProvider{
			id: "test/helper-model",
			streams: []chat.MessageStream{
				newStreamBuilder().AddContent("helper-done").AddStopWithUsage(10, 5).Build(),
			},
		}

		makeSpecialistProv := func(name string) *delegationFuncProvider {
			var turns atomic.Int32
			return &delegationFuncProvider{
				id: "test/" + name + "-model",
				fn: func(_ context.Context, _ []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
					if turns.Add(1) == 1 {
						winnerMu.Lock()
						winner = name
						winnerMu.Unlock()
						return newStreamBuilder().
							AddToolCallWithStop("tc_helper", transfertask.ToolNameTransferTask, `{"agent":"helper","task":"assist"}`).
							Build(), nil
					}
					return newStreamBuilder().AddContent(name+"-done").AddStopWithUsage(10, 5).Build(), nil
				},
			}
		}

		triageProv := &queueProvider{
			id: "test/triage-model",
			streams: []chat.MessageStream{
				newStreamBuilder().
					AddToolCallName("h_a", handoff.ToolNameHandoff).
					AddToolCallArguments("h_a", `{"agent":"specialistA"}`).
					AddToolCallName("h_b", handoff.ToolNameHandoff).
					AddToolCallArguments("h_b", `{"agent":"specialistB"}`).
					AddToolCallStopWithUsage(10, 5).
					Build(),
			},
		}
		rootProv := &queueProvider{
			id: "test/root-model",
			streams: []chat.MessageStream{
				newStreamBuilder().AddToolCallWithStop("tc_triage", transfertask.ToolNameTransferTask, `{"agent":"triage","task":"handle"}`).Build(),
				newStreamBuilder().AddContent("root-done").AddStopWithUsage(10, 5).Build(),
			},
		}

		helper := agent.New("helper", "helper agent", agent.WithModel(helperProv))
		specA := agent.New("specialistA", "specialist A",
			agent.WithModel(makeSpecialistProv("specialistA")),
			agent.WithSubAgents(helper),
			agent.WithToolSets(transfertask.New()),
		)
		specB := agent.New("specialistB", "specialist B",
			agent.WithModel(makeSpecialistProv("specialistB")),
			agent.WithSubAgents(helper),
			agent.WithToolSets(transfertask.New()),
		)
		triage := agent.New("triage", "triage agent",
			agent.WithModel(triageProv),
			agent.WithHandoffs(specA, specB),
			agent.WithToolSets(handoff.New()),
		)
		root := agent.New("root", "root agent",
			agent.WithModel(rootProv),
			agent.WithSubAgents(triage),
			agent.WithToolSets(transfertask.New()),
		)

		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, triage, specA, specB, helper)),
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
		)
		require.NoError(t, err)

		sess := session.New(session.WithUserMessage("Start"), session.WithToolsApproved(true))
		events := rt.RunStream(t.Context(), sess)

		var awaitingHelperReturnInfo bool
		var infoAfterHelper string
		for ev := range events {
			switch e := ev.(type) {
			case *AgentSwitchingEvent:
				if !e.Switching && e.FromAgent == "helper" {
					awaitingHelperReturnInfo = true
				}
			case *AgentInfoEvent:
				if awaitingHelperReturnInfo {
					infoAfterHelper = e.AgentName
					awaitingHelperReturnInfo = false
				}
			}
		}

		require.NoError(t, rt.Close())

		winnerMu.Lock()
		gotWinner := winner
		winnerMu.Unlock()

		assert.Contains(t, []string{"specialistA", "specialistB"}, gotWinner)
		child := firstSubSession(sess)
		require.NotNil(t, child)
		assert.Equal(t, gotWinner, child.HandoffAgent(), "session handoff winner must match executing specialist")
		assert.Equal(t, gotWinner, infoAfterHelper, "nested transfer return must restore the same handoff winner")
		assert.Equal(t, "root", rt.CurrentAgent().Name())
		assert.Equal(t, "root-done", sess.GetLastAssistantMessageContent())
	}
}

func TestTransferTask_DelayedReturnHookPreservesAgentInfoOrder(t *testing.T) {
	t.Parallel()

	alphaEntered := make(chan struct{})
	betaEntered := make(chan struct{})
	alphaInReturnHook := make(chan struct{})
	releaseAlphaReturn := make(chan struct{})

	alphaProv := &delegationFuncProvider{
		id: "test/alpha-model",
		fn: func(_ context.Context, _ []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
			close(alphaEntered)
			<-betaEntered
			return newStreamBuilder().AddContent("alpha-done").AddStopWithUsage(10, 5).Build(), nil
		},
	}
	betaProv := &delegationFuncProvider{
		id: "test/beta-model",
		fn: func(_ context.Context, _ []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
			close(betaEntered)
			<-alphaEntered
			<-alphaInReturnHook
			return newStreamBuilder().AddContent("beta-done").AddStopWithUsage(10, 5).Build(), nil
		},
	}

	var rootTurns atomic.Int32
	rootProv := &delegationFuncProvider{
		id: "test/root-model",
		fn: func(_ context.Context, _ []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
			if rootTurns.Add(1) == 1 {
				return newStreamBuilder().
					AddToolCallName("tc_alpha", transfertask.ToolNameTransferTask).
					AddToolCallArguments("tc_alpha", `{"agent":"alpha","task":"TASK_A"}`).
					AddToolCallName("tc_beta", transfertask.ToolNameTransferTask).
					AddToolCallArguments("tc_beta", `{"agent":"beta","task":"TASK_B"}`).
					AddToolCallStopWithUsage(10, 5).
					Build(), nil
			}
			return newStreamBuilder().AddContent("should-not-run").AddStopWithUsage(10, 5).Build(), nil
		},
	}

	alpha := agent.New("alpha", "alpha agent", agent.WithModel(alphaProv))
	beta := agent.New("beta", "beta agent", agent.WithModel(betaProv))
	root := agent.New("root", "root agent",
		agent.WithModel(rootProv),
		agent.WithSubAgents(alpha, beta),
		agent.WithToolSets(transfertask.New()),
		agent.WithHooks(&hooks.Config{
			OnAgentSwitch: []hooks.Hook{{
				Type:    hooks.HookTypeBuiltin,
				Command: "delay_alpha_return",
			}},
		}),
	)

	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, alpha, beta)),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	var alphaHookOnce sync.Once
	require.NoError(t, rt.hooks.registry.RegisterBuiltin("delay_alpha_return", func(ctx context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
		if in != nil && in.AgentSwitchKind == agentSwitchKindTransferTaskReturn && in.FromAgent == "alpha" {
			alphaHookOnce.Do(func() { close(alphaInReturnHook) })
			select {
			case <-releaseAlphaReturn:
			case <-ctx.Done():
			}
		}
		return nil, nil
	}))
	rt.hooks.buildExecutors()

	// Cap root at 1 iteration in non-interactive mode so Turn 2 stops before
	// loop.go emits a subsequent parent AgentInfo("root") that would mask
	// a stale AgentInfo from a delayed return hook.
	sess := session.New(
		session.WithUserMessage("Do both"),
		session.WithToolsApproved(true),
		session.WithMaxIterations(1),
		session.WithNonInteractive(true),
	)
	events := rt.RunStream(t.Context(), sess)

	var (
		lastAgentInfo    string
		sawMaxIterations bool
		sawBetaReturnSw  bool
		betaReturnInfo   string
		sawAlphaReturnSw bool
		alphaReturnInfo  string
		releaseAlphaOnce sync.Once
		returnOrder      []string
	)
	for ev := range events {
		switch e := ev.(type) {
		case *MaxIterationsReachedEvent:
			sawMaxIterations = true
		case *AgentSwitchingEvent:
			if !e.Switching {
				returnOrder = append(returnOrder, e.FromAgent)
				if e.FromAgent == "beta" {
					sawBetaReturnSw = true
				}
				if e.FromAgent == "alpha" {
					sawAlphaReturnSw = true
				}
			}
		case *AgentInfoEvent:
			lastAgentInfo = e.AgentName
			if sawBetaReturnSw && betaReturnInfo == "" {
				betaReturnInfo = e.AgentName
				releaseAlphaOnce.Do(func() { close(releaseAlphaReturn) })
			}
			if sawAlphaReturnSw && alphaReturnInfo == "" {
				alphaReturnInfo = e.AgentName
			}
		}
	}

	assert.Equal(t, int32(1), rootTurns.Load(), "root must stop at max_iterations without running Turn 2")
	assert.True(t, sawMaxIterations, "max iterations event should be emitted")
	assert.Equal(t, []string{"beta", "alpha"}, returnOrder)
	assert.Equal(t, "alpha", betaReturnInfo, "beta return while alpha is still active must publish alpha")
	assert.Equal(t, "root", alphaReturnInfo, "final alpha return must publish root")
	assert.Equal(t, "root", rt.CurrentAgent().Name())
	assert.Equal(t, "root", lastAgentInfo, "final AgentInfo must stay root with no subsequent parent AgentInfo")
}

func TestTransferTask_ChildHandoffWaitsForSiblingReturnEmission(t *testing.T) {
	t.Parallel()

	prov := &mockProvider{id: "test/mock-model"}
	root := agent.New("root", "", agent.WithModel(prov))
	helper := agent.New("helper", "", agent.WithModel(prov))
	triage := agent.New("triage", "", agent.WithModel(prov))
	specialist := agent.New("specialist", "", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, helper, triage, specialist)),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	parent := session.New()
	triageSess := session.New(session.WithAgentName("triage"), session.WithAgentHandoffs())

	// Park helper's return between its stack pop and its AgentInfo.
	inReturn := make(chan struct{})
	release := make(chan struct{})
	var lastInfo string
	sink := EventSinkFunc(func(ev Event) {
		switch e := ev.(type) {
		case *AgentSwitchingEvent:
			if !e.Switching {
				close(inReturn)
				<-release
			}
		case *AgentInfoEvent:
			lastInfo = e.AgentName
		}
	})

	restoreHelper := rt.delegation.swapCurrentAgent(t.Context(), parent, "helper-session", root, helper, sink)
	rt.delegation.swapCurrentAgent(t.Context(), parent, triageSess.ID, root, triage, sink)

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		restoreHelper()
	}()
	<-inReturn

	handedOff := make(chan struct{})
	go func() {
		defer close(handedOff)
		rt.routing.switchSessionAgent(t.Context(), triageSess, specialist, sink)
	}()
	select {
	case <-handedOff:
		assert.Fail(t, "handoff advanced while a sibling return was publishing AgentInfo")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	<-returned
	<-handedOff
	assert.Equal(t, "triage", lastInfo, "return must publish the agent that was active when it popped")
	assert.Equal(t, "specialist", rt.CurrentAgent().Name())
}

func TestTransferTask_RootHandoffAndLastReturnAgreeOnAgentInfo(t *testing.T) {
	t.Parallel()

	newRuntime := func(t *testing.T) (rt *LocalRuntime, root, helper, reviewer *agent.Agent) {
		t.Helper()
		prov := &mockProvider{id: "test/mock-model"}
		root = agent.New("root", "", agent.WithModel(prov))
		helper = agent.New("helper", "", agent.WithModel(prov))
		reviewer = agent.New("reviewer", "", agent.WithModel(prov))
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, helper, reviewer)),
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })
		return rt, root, helper, reviewer
	}

	for _, routed := range []bool{false, true} {
		t.Run(fmt.Sprintf("routed=%t/handoff after the last return", routed), func(t *testing.T) {
			t.Parallel()
			rt, root, helper, reviewer := newRuntime(t)
			parent := session.New()
			if routed {
				parent.SetRouted()
			}

			// Park the last return between its stack pop and its AgentInfo.
			inReturn := make(chan struct{})
			release := make(chan struct{})
			var lastInfo string
			sink := EventSinkFunc(func(ev Event) {
				switch e := ev.(type) {
				case *AgentSwitchingEvent:
					if !e.Switching {
						close(inReturn)
						<-release
					}
				case *AgentInfoEvent:
					lastInfo = e.AgentName
				}
			})

			restore := rt.delegation.swapCurrentAgent(t.Context(), parent, "helper-session", root, helper, sink)
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				restore()
			}()
			<-inReturn

			handedOff := make(chan struct{})
			go func() {
				defer close(handedOff)
				rt.routing.switchSessionAgent(t.Context(), parent, reviewer, sink)
			}()
			select {
			case <-handedOff:
				assert.Fail(t, "root handoff advanced while the last return was publishing AgentInfo")
			case <-time.After(50 * time.Millisecond):
			}

			close(release)
			<-returned
			<-handedOff
			assert.Equal(t, "reviewer", rt.resolveSessionAgent(parent).Name())
			assert.Equal(t, "reviewer", lastInfo, "the handoff must publish its target with no further parent turn")
		})

		t.Run(fmt.Sprintf("routed=%t/handoff before the last return", routed), func(t *testing.T) {
			t.Parallel()
			rt, root, helper, reviewer := newRuntime(t)
			parent := session.New()
			if routed {
				parent.SetRouted()
			}

			var infos []string
			sink := EventSinkFunc(func(ev Event) {
				if e, ok := ev.(*AgentInfoEvent); ok {
					infos = append(infos, e.AgentName)
				}
			})

			restore := rt.delegation.swapCurrentAgent(t.Context(), parent, "helper-session", root, helper, sink)
			rt.routing.switchSessionAgent(t.Context(), parent, reviewer, sink)
			assert.Equal(t, []string{"helper"}, infos, "a deferred handoff must not publish over the active transfer")

			restore()
			assert.Equal(t, "reviewer", rt.resolveSessionAgent(parent).Name())
			assert.Equal(t, []string{"helper", "reviewer"}, infos)
		})
	}
}

func TestTransferTask_ParallelChildHandoffStaysLocal(t *testing.T) {
	t.Parallel()

	triageHandedOff := make(chan struct{})
	coderEntered := make(chan struct{})

	specialistProv := &delegationFuncProvider{
		id: "test/specialist-model",
		fn: func(_ context.Context, _ []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
			close(triageHandedOff)
			<-coderEntered
			return newStreamBuilder().AddContent("specialist-reply").AddStopWithUsage(10, 5).Build(), nil
		},
	}
	triageProv := &queueProvider{
		id: "test/triage-model",
		streams: []chat.MessageStream{
			newStreamBuilder().AddToolCallWithStop("h1", handoff.ToolNameHandoff, `{"agent":"specialist"}`).Build(),
		},
	}

	var coderTurns atomic.Int32
	coderProv := &delegationFuncProvider{
		id: "test/coder-model",
		fn: func(_ context.Context, _ []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
			if coderTurns.Add(1) == 1 {
				<-triageHandedOff
				close(coderEntered)
				return newStreamBuilder().AddToolCallWithStop("p1", "probe", "{}").Build(), nil
			}
			return newStreamBuilder().AddContent("coder-reply").AddStopWithUsage(10, 5).Build(), nil
		},
	}

	var rootTurns atomic.Int32
	rootProv := &delegationFuncProvider{
		id: "test/root-model",
		fn: func(_ context.Context, _ []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
			if rootTurns.Add(1) == 1 {
				return newStreamBuilder().
					AddToolCallName("tc_triage", transfertask.ToolNameTransferTask).
					AddToolCallArguments("tc_triage", `{"agent":"triage","task":"triage task"}`).
					AddToolCallName("tc_coder", transfertask.ToolNameTransferTask).
					AddToolCallArguments("tc_coder", `{"agent":"coder","task":"coder task"}`).
					AddToolCallStopWithUsage(10, 5).
					Build(), nil
			}
			return newStreamBuilder().AddContent("root-done").AddStopWithUsage(10, 5).Build(), nil
		},
	}

	specialist := agent.New("specialist", "specialist agent", agent.WithModel(specialistProv))
	triage := agent.New("triage", "triage agent",
		agent.WithModel(triageProv),
		agent.WithHandoffs(specialist),
		agent.WithToolSets(handoff.New()),
	)
	coder := agent.New("coder", "coder agent",
		agent.WithModel(coderProv),
		agent.WithToolSets(newStubToolSet(nil, probeTool(func() {}), nil)),
	)
	root := agent.New("root", "root agent",
		agent.WithModel(rootProv),
		agent.WithSubAgents(triage, coder),
		agent.WithToolSets(transfertask.New()),
	)

	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, triage, specialist, coder)),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("Run both"), session.WithToolsApproved(true))
	_, err = rt.Run(t.Context(), sess)
	require.NoError(t, err)

	assert.Equal(t, int32(2), coderTurns.Load())
	assert.Equal(t, "root", rt.CurrentAgent().Name())
	assert.Equal(t, "root-done", sess.GetLastAssistantMessageContent())

	byAgent := map[string]*session.Session{}
	for _, item := range sess.Messages {
		if item.SubSession != nil {
			byAgent[item.SubSession.AgentName] = item.SubSession
		}
	}
	require.Contains(t, byAgent, "triage")
	require.Contains(t, byAgent, "coder")
	assert.Equal(t, "specialist", byAgent["triage"].HandoffAgent())
	assert.Equal(t, "specialist-reply", byAgent["triage"].GetLastAssistantMessageContent())
	assert.Equal(t, "coder-reply", byAgent["coder"].GetLastAssistantMessageContent())
}

func TestTransferTask_NestedForegroundEmitsSwitchingAndRestores(t *testing.T) {
	t.Parallel()

	helper := agent.New("helper", "helper agent",
		agent.WithModel(&queueProvider{
			id: "test/helper-model",
			streams: []chat.MessageStream{
				newStreamBuilder().AddContent("helper-done").AddStopWithUsage(10, 5).Build(),
			},
		}),
	)
	lead := agent.New("lead", "lead agent",
		agent.WithModel(&queueProvider{
			id: "test/lead-model",
			streams: []chat.MessageStream{
				newStreamBuilder().AddToolCallWithStop("tc_helper", transfertask.ToolNameTransferTask, `{"agent":"helper","task":"help"}`).Build(),
				newStreamBuilder().AddContent("lead-done").AddStopWithUsage(10, 5).Build(),
			},
		}),
		agent.WithSubAgents(helper),
		agent.WithToolSets(transfertask.New()),
	)
	root := agent.New("root", "root agent",
		agent.WithModel(&queueProvider{
			id: "test/root-model",
			streams: []chat.MessageStream{
				newStreamBuilder().AddToolCallWithStop("tc_lead", transfertask.ToolNameTransferTask, `{"agent":"lead","task":"coordinate"}`).Build(),
				newStreamBuilder().AddContent("root-done").AddStopWithUsage(10, 5).Build(),
			},
		}),
		agent.WithSubAgents(lead),
		agent.WithToolSets(transfertask.New()),
	)

	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, lead, helper)),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("Chain"), session.WithToolsApproved(true))
	events := rt.RunStream(t.Context(), sess)

	var switches []*AgentSwitchingEvent
	for ev := range events {
		if sw, ok := ev.(*AgentSwitchingEvent); ok {
			switches = append(switches, sw)
		}
	}

	assert.Equal(t, "root", rt.CurrentAgent().Name())
	assert.Equal(t, "root-done", sess.GetLastAssistantMessageContent())
	type switchHop struct {
		switching bool
		from, to  string
	}
	got := make([]switchHop, len(switches))
	for i, sw := range switches {
		got[i] = switchHop{switching: sw.Switching, from: sw.FromAgent, to: sw.ToAgent}
	}
	assert.Equal(t, []switchHop{
		{true, "root", "lead"},
		{true, "lead", "helper"},
		{false, "helper", "lead"},
		{false, "lead", "root"},
	}, got)
}

type recordingSessionReleaserToolSet struct {
	mu       sync.Mutex
	released []string
}

func (s *recordingSessionReleaserToolSet) Tools(context.Context) ([]tools.Tool, error) {
	return nil, nil
}

func (s *recordingSessionReleaserToolSet) ReleaseSession(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = append(s.released, sessionID)
}

func TestDelegationReleasesChildSessionOnCompletion(t *testing.T) {
	t.Parallel()

	ts := &recordingSessionReleaserToolSet{}
	worker := agent.New("worker", "worker agent",
		agent.WithModel(&queueProvider{
			id: "test/worker-model",
			streams: []chat.MessageStream{
				newStreamBuilder().AddContent("worker-done").AddStopWithUsage(10, 5).Build(),
			},
		}),
		agent.WithToolSets(ts),
	)
	root := agent.New("root", "root agent",
		agent.WithModel(&queueProvider{
			id: "test/root-model",
			streams: []chat.MessageStream{
				newStreamBuilder().AddToolCallWithStop("tc_worker", transfertask.ToolNameTransferTask, `{"agent":"worker","task":"do work"}`).Build(),
				newStreamBuilder().AddContent("root-done").AddStopWithUsage(10, 5).Build(),
			},
		}),
		agent.WithSubAgents(worker),
		agent.WithToolSets(transfertask.New()),
	)
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, worker)), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("Delegate"), session.WithToolsApproved(true))
	var childID string
	for ev := range rt.RunStream(t.Context(), sess) {
		if done, ok := ev.(*SubSessionCompletedEvent); ok {
			if sub, ok := done.SubSession.(*session.Session); ok {
				childID = sub.ID
			}
		}
	}

	require.NotEmpty(t, childID)
	require.NotEqual(t, sess.ID, childID)

	ts.mu.Lock()
	released := slices.Clone(ts.released)
	ts.mu.Unlock()
	assert.Contains(t, released, childID)
	assert.NotContains(t, released, sess.ID)
}
