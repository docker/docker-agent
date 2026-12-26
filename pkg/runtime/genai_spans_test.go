package runtime

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/skills"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/handoff"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
	"github.com/docker/docker-agent/pkg/tools/builtin/transfertask"
)

// recordedSpans is the trace of a run, read once its stream has closed.
type recordedSpans []sdktrace.ReadOnlySpan

func newSpanRecorder(t *testing.T) (trace.Tracer, func() recordedSpans) {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { _ = tp.Shutdown(context.WithoutCancel(t.Context())) })
	return tp.Tracer("test"), func() recordedSpans { return recorder.Ended() }
}

func spanAttr(span sdktrace.ReadOnlySpan, key string) (attribute.Value, bool) {
	for _, attr := range span.Attributes() {
		if string(attr.Key) == key {
			return attr.Value, true
		}
	}
	return attribute.Value{}, false
}

func spanString(span sdktrace.ReadOnlySpan, key string) string {
	v, _ := spanAttr(span, key)
	return v.AsString()
}

// operation returns the names of the spans a GenAI backend reads as op.
func (s recordedSpans) operation(op string) []string {
	var names []string
	for _, span := range s {
		if spanString(span, genai.AttrOperationName) == op {
			names = append(names, span.Name())
		}
	}
	slices.Sort(names)
	return names
}

func (s recordedSpans) named(t *testing.T, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	var found []sdktrace.ReadOnlySpan
	for _, span := range s {
		if span.Name() == name {
			found = append(found, span)
		}
	}
	require.Len(t, found, 1, "spans named %q", name)
	return found[0]
}

// text returns everything the spans export as text.
func (s recordedSpans) text() string {
	var b strings.Builder
	for _, span := range s {
		fmt.Fprintln(&b, span.Name(), span.Status().Description)
		for _, attr := range span.Attributes() {
			fmt.Fprintln(&b, attr.Key, attr.Value.String())
		}
		for _, event := range span.Events() {
			fmt.Fprintln(&b, event.Name)
			for _, attr := range event.Attributes {
				fmt.Fprintln(&b, attr.Key, attr.Value.String())
			}
		}
	}
	return b.String()
}

func (s recordedSpans) names() []string {
	names := make([]string, len(s))
	for i, span := range s {
		names[i] = span.Name()
	}
	return names
}

// under says span is below ancestor in the trace.
func (s recordedSpans) under(span, ancestor sdktrace.ReadOnlySpan) bool {
	parents := make(map[trace.SpanID]trace.SpanID, len(s))
	for _, sp := range s {
		parents[sp.SpanContext().SpanID()] = sp.Parent().SpanID()
	}
	for id := span.Parent().SpanID(); id.IsValid(); id = parents[id] {
		if id == ancestor.SpanContext().SpanID() {
			return true
		}
	}
	return false
}

// parentName returns the name of the span that span is directly under.
func (s recordedSpans) parentName(span sdktrace.ReadOnlySpan) string {
	for _, sp := range s {
		if sp.SpanContext().SpanID() == span.Parent().SpanID() {
			return sp.Name()
		}
	}
	return ""
}

func runToEnd(events <-chan Event) {
	for range events {
	}
}

func TestGenAISpans_ToolCallAndTransferTask(t *testing.T) {
	t.Parallel()

	tracer, spans := newSpanRecorder(t)
	lookup := newStubToolSet(nil, []tools.Tool{{
		Name:       "lookup",
		Parameters: map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			return tools.ResultSuccess("found"), nil
		},
	}}, nil)
	child := agent.New("child", "child agent", agent.WithModel(&queueProvider{id: "test/child", streams: []chat.MessageStream{
		newStreamBuilder().AddContent("child done").AddStopWithUsage(7, 3).Build(),
	}}))
	root := agent.New("root", "root agent",
		agent.WithDescription("Answers and delegates"),
		agent.WithModel(&queueProvider{id: "test/root", streams: []chat.MessageStream{
			newStreamBuilder().AddToolCallName("tc_lookup", "lookup").AddToolCallArguments("tc_lookup", `{}`).AddToolCallStopWithUsage(10, 5).Build(),
			newStreamBuilder().AddToolCallName("tc_transfer", transfertask.ToolNameTransferTask).
				AddToolCallArguments("tc_transfer", `{"agent":"child","task":"inspect"}`).AddToolCallStopWithUsage(20, 5).Build(),
			newStreamBuilder().AddContent("root done").AddStopWithUsage(30, 5).Build(),
		}}),
		agent.WithSubAgents(child),
		agent.WithToolSets(lookup, transfertask.New()),
	)
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, child)),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithTracer(tracer))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))
	runToEnd(rt.RunStream(t.Context(), sess))
	got := spans()

	// One invoke_agent span per run of an agent, and nothing else claims one.
	assert.Equal(t, []string{"invoke_agent child", "invoke_agent root"}, got.operation(genai.OperationInvokeAgent))
	rootRun := got.named(t, "invoke_agent root")
	assert.Equal(t, trace.SpanKindInternal, rootRun.SpanKind())
	assert.Equal(t, "root", spanString(rootRun, genai.AttrAgentName))
	assert.Equal(t, "Answers and delegates", spanString(rootRun, genai.AttrAgentDescription))
	assert.Equal(t, sess.ID, spanString(rootRun, genai.AttrConversationID))
	assert.Equal(t, codes.Unset, rootRun.Status().Code)
	assert.Equal(t, "runtime.session", got.parentName(rootRun))
	input, _ := spanAttr(rootRun, genai.AttrUsageInputTokens)
	output, _ := spanAttr(rootRun, genai.AttrUsageOutputTokens)
	assert.Equal(t, int64(60), input.AsInt64(), "the run's own model calls, not the child's")
	assert.Equal(t, int64(15), output.AsInt64())
	finish, _ := spanAttr(rootRun, genai.AttrResponseFinishReasons)
	assert.Equal(t, []string{"stop"}, finish.AsStringSlice())

	// One execute_tool span per call, named after its tool.
	assert.Equal(t, []string{"execute_tool lookup", "execute_tool transfer_task"}, got.operation(genai.OperationExecuteTool))
	lookupCall := got.named(t, "execute_tool lookup")
	assert.Equal(t, trace.SpanKindInternal, lookupCall.SpanKind())
	assert.Equal(t, "root", spanString(lookupCall, genai.AttrAgentName))
	assert.Equal(t, "tc_lookup", spanString(lookupCall, genai.AttrToolCallID))
	assert.True(t, got.under(lookupCall, rootRun))
	_, isTransfer := spanAttr(lookupCall, genai.AttrTransferMode)
	assert.False(t, isTransfer)

	// The transfer is its tool call; the target's run is under it.
	transfer := got.named(t, "execute_tool transfer_task")
	assert.Equal(t, genai.TransferModeReturnToCaller, spanString(transfer, genai.AttrTransferMode))
	assert.Equal(t, "child", spanString(transfer, genai.AttrTransferTargetName))
	assert.Equal(t, "root", spanString(transfer, genai.AttrAgentName), "the agent executing the tool, not the target")
	assert.True(t, got.under(transfer, rootRun))
	childRun := got.named(t, "invoke_agent child")
	assert.True(t, got.under(childRun, transfer))
	assert.Equal(t, "child", spanString(childRun, genai.AttrAgentName))
	childInput, _ := spanAttr(childRun, genai.AttrUsageInputTokens)
	assert.Equal(t, int64(7), childInput.AsInt64())
	assert.NotContains(t, got.names(), "runtime.task_transfer")
}

func TestGenAISpans_HandoffOpensTheTargetRun(t *testing.T) {
	t.Parallel()

	tracer, spans := newSpanRecorder(t)
	reviewer := agent.New("reviewer", "reviewer agent", agent.WithModel(&queueProvider{id: "test/reviewer", streams: []chat.MessageStream{
		newStreamBuilder().AddContent("reviewed").AddStopWithUsage(8, 2).Build(),
	}}))
	root := agent.New("root", "root agent",
		agent.WithModel(&queueProvider{id: "test/root", streams: []chat.MessageStream{
			newStreamBuilder().AddToolCallName("tc_handoff", handoff.ToolNameHandoff).
				AddToolCallArguments("tc_handoff", `{"agent":"reviewer"}`).AddToolCallStopWithUsage(10, 5).Build(),
		}}),
		agent.WithHandoffs(reviewer),
		agent.WithToolSets(handoff.New()),
	)
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, reviewer)),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithTracer(tracer))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	runToEnd(rt.RunStream(t.Context(), session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))))
	got := spans()

	assert.Equal(t, []string{"invoke_agent reviewer", "invoke_agent root"}, got.operation(genai.OperationInvokeAgent))
	rootRun, reviewerRun := got.named(t, "invoke_agent root"), got.named(t, "invoke_agent reviewer")
	stream := got.named(t, "runtime.session")
	assert.Equal(t, stream.SpanContext().SpanID(), rootRun.Parent().SpanID())
	assert.Equal(t, stream.SpanContext().SpanID(), reviewerRun.Parent().SpanID(), "control passed: the target is not under the caller")
	assert.False(t, rootRun.EndTime().After(reviewerRun.StartTime()), "the caller's run ends where the target's starts")

	transfer := got.named(t, "execute_tool handoff")
	assert.Equal(t, genai.TransferModePassControl, spanString(transfer, genai.AttrTransferMode))
	assert.Equal(t, "reviewer", spanString(transfer, genai.AttrTransferTargetName))
	assert.Equal(t, "root", spanString(transfer, genai.AttrAgentName))
	assert.True(t, got.under(transfer, rootRun))
	assert.NotContains(t, got.names(), "runtime.handoff")

	// Each run reports its own usage.
	rootInput, _ := spanAttr(rootRun, genai.AttrUsageInputTokens)
	reviewerInput, _ := spanAttr(reviewerRun, genai.AttrUsageInputTokens)
	assert.Equal(t, int64(10), rootInput.AsInt64())
	assert.Equal(t, int64(8), reviewerInput.AsInt64())
}

func TestGenAISpans_FailedRunIsAnError(t *testing.T) {
	t.Parallel()

	tracer, spans := newSpanRecorder(t)
	root := agent.New("root", "root agent", agent.WithModel(&mockProviderWithError{id: "test/root"}))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithTracer(tracer))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	runToEnd(rt.RunStream(t.Context(), session.New(session.WithUserMessage("go"))))

	run := spans().named(t, "invoke_agent root")
	assert.Equal(t, codes.Error, run.Status().Code)
	assert.Equal(t, ErrorCodeModelError, spanString(run, "error.type"))
}

func TestGenAISpans_SkillRefinesItsToolCall(t *testing.T) {
	t.Parallel()

	skill := skills.Skill{Name: "review", Description: "Read-only review", Context: "fork", InlineContent: "Review the code."}
	newRuntime := func(t *testing.T, streams ...chat.MessageStream) (*LocalRuntime, func() recordedSpans) {
		t.Helper()
		tracer, spans := newSpanRecorder(t)
		root := agent.New("root", "root agent",
			agent.WithModel(&queueProvider{id: "test/root", streams: streams}),
			agent.WithToolSets(skillstool.New([]skills.Skill{skill}, t.TempDir())),
		)
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
			WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithTracer(tracer))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })
		return rt, spans
	}
	assertNoWorkflow := func(t *testing.T, got recordedSpans) {
		t.Helper()
		assert.Empty(t, got.operation(genai.OperationInvokeWorkflow))
		for _, span := range got {
			_, ok := spanAttr(span, "gen_ai.workflow.name")
			assert.False(t, ok, "gen_ai.workflow.name on %q", span.Name())
		}
	}

	t.Run("run_skill", func(t *testing.T) {
		t.Parallel()
		rt, spans := newRuntime(t,
			newStreamBuilder().AddToolCallWithStop("tc_skill", skillstool.ToolNameRunSkill, `{"name":"review","task":"review"}`).Build(),
			newStreamBuilder().AddContent("skill done").AddStopWithUsage(1, 1).Build(),
			newStreamBuilder().AddContent("root done").AddStopWithUsage(1, 1).Build(),
		)
		runToEnd(rt.RunStream(t.Context(), session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))))
		got := spans()

		assert.Equal(t, []string{"execute_tool run_skill review"}, got.operation(genai.OperationExecuteTool))
		call := got.named(t, "execute_tool run_skill review")
		assert.Equal(t, "review", spanString(call, genai.AttrSkillName))
		assert.Equal(t, skillstool.ToolNameRunSkill, spanString(call, genai.AttrToolName))
		assertNoWorkflow(t, got)
		assert.NotContains(t, got.names(), "runtime.skill")
	})

	t.Run("slash command", func(t *testing.T) {
		t.Parallel()
		rt, spans := newRuntime(t, newStreamBuilder().AddContent("skill done").AddStopWithUsage(1, 1).Build())
		_, err := rt.RunSkillFork(t.Context(), session.New(session.WithUserMessage("go")),
			skillstool.RunSkillArgs{Name: "review"}, NewChannelSink(make(chan Event, 128)))
		require.NoError(t, err)
		got := spans()

		// No tool call to refine: the skill has a span of its own.
		assert.Equal(t, "review", spanString(got.named(t, "runtime.skill"), genai.AttrSkillName))
		assert.Empty(t, got.operation(genai.OperationExecuteTool))
		assert.Equal(t, []string{"invoke_agent root"}, got.operation(genai.OperationInvokeAgent))
		assertNoWorkflow(t, got)
	})
}

// A runtime without a tracer must not describe a transfer on its caller's span.
func TestGenAISpans_NoTracerLeavesTheCallerSpanAlone(t *testing.T) {
	t.Parallel()

	tracer, spans := newSpanRecorder(t)
	reviewer := agent.New("reviewer", "reviewer agent", agent.WithModel(&queueProvider{id: "test/reviewer", streams: []chat.MessageStream{
		newStreamBuilder().AddContent("reviewed").AddStopWithUsage(1, 1).Build(),
	}}))
	root := agent.New("root", "root agent",
		agent.WithModel(&queueProvider{id: "test/root", streams: []chat.MessageStream{
			newStreamBuilder().AddToolCallName("tc_handoff", handoff.ToolNameHandoff).
				AddToolCallArguments("tc_handoff", `{"agent":"reviewer"}`).AddToolCallStopWithUsage(1, 1).Build(),
		}}),
		agent.WithHandoffs(reviewer),
		agent.WithToolSets(handoff.New()),
	)
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, reviewer)),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	ctx, caller := tracer.Start(t.Context(), "caller")
	runToEnd(rt.RunStream(ctx, session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))))
	caller.End()

	got := spans()
	require.Equal(t, []string{"caller"}, got.names())
	for _, attr := range got[0].Attributes() {
		assert.NotContains(t, string(attr.Key), "gen_ai.transfer.")
		assert.NotContains(t, string(attr.Key), "cagent.delegation.")
	}
}

// A refused transfer or handoff names its target only when it is an agent of
// the team, and starts no run: an unknown target is model input.
func TestGenAISpans_RefusedTransferKeepsItsTarget(t *testing.T) {
	t.Setenv(genai.EnvCaptureMessageContent, "false")

	const unknown = "the customer's card number is 4111"
	unknownArgs := `{"agent":"` + unknown + `","task":"inspect"}`
	pinned := func() *session.Session {
		return session.New(session.WithUserMessage("go"), session.WithToolsApproved(true), session.WithAgentName("root"))
	}
	inCycle := func() *session.Session {
		return session.New(session.WithUserMessage("go"), session.WithToolsApproved(true), session.WithDelegationLineage([]string{"child"}))
	}
	for _, tc := range []struct {
		name, tool, args, mode, target string
		sess                           func() *session.Session
	}{
		{"transfer to an unknown agent", transfertask.ToolNameTransferTask, unknownArgs, genai.TransferModeReturnToCaller, "", nil},
		{"transfer back into the chain", transfertask.ToolNameTransferTask, `{"agent":"child","task":"inspect"}`, genai.TransferModeReturnToCaller, "child", inCycle},
		{"handoff to an unknown agent", handoff.ToolNameHandoff, unknownArgs, genai.TransferModePassControl, "", nil},
		{"handoff from a pinned session", handoff.ToolNameHandoff, `{"agent":"child"}`, genai.TransferModePassControl, "child", pinned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer, spans := newSpanRecorder(t)
			child := agent.New("child", "child agent", agent.WithModel(&queueProvider{id: "test/child"}))
			root := agent.New("root", "root agent",
				agent.WithModel(&queueProvider{id: "test/root", streams: []chat.MessageStream{
					newStreamBuilder().AddToolCallName("tc", tc.tool).AddToolCallArguments("tc", tc.args).AddToolCallStopWithUsage(1, 1).Build(),
					newStreamBuilder().AddContent("root done").AddStopWithUsage(1, 1).Build(),
				}}),
				agent.WithSubAgents(child),
				agent.WithHandoffs(child),
				agent.WithToolSets(transfertask.New(), handoff.New()),
			)
			rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, child)),
				WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithTracer(tracer))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, rt.Close()) })

			sess := session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))
			if tc.sess != nil {
				sess = tc.sess()
			}
			runToEnd(rt.RunStream(t.Context(), sess))
			got := spans()

			call := got.named(t, "execute_tool "+tc.tool)
			assert.Equal(t, tc.mode, spanString(call, genai.AttrTransferMode))
			target, named := spanAttr(call, genai.AttrTransferTargetName)
			assert.Equal(t, tc.target != "", named)
			assert.Equal(t, tc.target, target.AsString())
			for _, attr := range call.Attributes() {
				assert.NotContains(t, string(attr.Key), "cagent.delegation.", "the delegation did not happen")
			}
			assert.Equal(t, []string{"invoke_agent root"}, got.operation(genai.OperationInvokeAgent), "no target run starts")
			assert.NotContains(t, got.text(), unknown, "model input is exported with content capture off")
		})
	}
}

type panickingProvider struct{ mockProviderWithError }

func (*panickingProvider) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	panic("provider crashed")
}

func TestGenAISpans_CrashedRunIsAnError(t *testing.T) {
	t.Parallel()

	tracer, spans := newSpanRecorder(t)
	root := agent.New("root", "root agent", agent.WithModel(&panickingProvider{mockProviderWithError{id: "test/root"}}))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithTracer(tracer))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("go"))
	events := make(chan Event, defaultEventChannelCapacity)
	markIdle := rt.trackRootStream(sess)
	entry := rt.registerLiveSessionWithIdleRetry(sess, defaultIdleStreamRetryPolicy())
	crashed := make(chan any, 1)
	go func() {
		defer func() { crashed <- recover() }()
		rt.runStreamLoop(t.Context(), sess, entry, nil, markIdle, events)
	}()
	runToEnd(events)
	assert.Equal(t, "provider crashed", <-crashed, "the panic goes on")
	assert.Zero(t, rt.activeRootStreams.Load(), "a crashed run is idle too")

	run := spans().named(t, "invoke_agent root")
	assert.Equal(t, codes.Error, run.Status().Code)
	assert.Equal(t, genai.ErrorTypeOther, spanString(run, "error.type"))
}

// Stopping a run while its model streams is not a failure of the run.
func TestGenAISpans_CanceledModelCallIsNotAnError(t *testing.T) {
	t.Parallel()

	tracer, spans := newSpanRecorder(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lookup := newStubToolSet(nil, []tools.Tool{{
		Name:       "lookup",
		Parameters: map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			return tools.ResultSuccess("found"), nil
		},
	}}, nil)
	calls := 0
	provider := &transcriptProvider{answer: func(ctx context.Context) chat.MessageStream {
		calls++
		if calls == 1 {
			return newStreamBuilder().AddToolCallName("tc_lookup", "lookup").AddToolCallArguments("tc_lookup", `{}`).AddToolCallStopWithUsage(1, 1).Build()
		}
		return &cutOffStream{cancelled: ctx.Done()}
	}}
	root := agent.New("root", "root agent", agent.WithModel(provider), agent.WithToolSets(lookup))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithTracer(tracer))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	events := rt.RunStream(ctx, session.New(session.WithUserMessage("go"), session.WithToolsApproved(true)))
	deadline := time.After(30 * time.Second)
	for open := true; open; {
		select {
		case event, ok := <-events:
			open = ok
			if choice, isChoice := event.(*AgentChoiceEvent); isChoice && choice.Content == "The answer is" {
				cancel()
			}
		case <-deadline:
			require.FailNow(t, "the canceled run did not stop")
		}
	}

	run := spans().named(t, "invoke_agent root")
	assert.Equal(t, codes.Unset, run.Status().Code)
	_, failed := spanAttr(run, "error.type")
	assert.False(t, failed)
	_, finished := spanAttr(run, genai.AttrResponseFinishReasons)
	assert.False(t, finished, "the tool turn's finish reason is not the canceled call's")
}

// A run ended by a switch to another agent keeps its own finish reason.
func TestGenAISpans_EachRunHasItsOwnFinishReason(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		first chat.MessageStream
		opts  func(reviewer *agent.Agent) []agent.Opt
		want  string
	}{
		{
			name:  "force_handoff",
			first: newStreamBuilder().AddContent("drafted").AddStopWithUsage(1, 1).Build(),
			opts:  func(reviewer *agent.Agent) []agent.Opt { return []agent.Opt{agent.WithForceHandoff(reviewer)} },
			want:  "stop",
		},
		{
			name: "handoff",
			first: newStreamBuilder().AddToolCallName("tc_handoff", handoff.ToolNameHandoff).
				AddToolCallArguments("tc_handoff", `{"agent":"reviewer"}`).AddToolCallStopWithUsage(1, 1).Build(),
			opts: func(reviewer *agent.Agent) []agent.Opt {
				return []agent.Opt{agent.WithHandoffs(reviewer), agent.WithToolSets(handoff.New())}
			},
			want: "tool_calls",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tracer, spans := newSpanRecorder(t)
			reviewer := agent.New("reviewer", "reviewer agent", agent.WithModel(&queueProvider{id: "test/reviewer", streams: []chat.MessageStream{
				newStreamBuilder().AddContent("cut").AddLengthWithUsage(1, 1).Build(),
			}}))
			root := agent.New("root", "root agent", append(tc.opts(reviewer),
				agent.WithModel(&queueProvider{id: "test/root", streams: []chat.MessageStream{tc.first}}))...)
			rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, reviewer)),
				WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithTracer(tracer))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, rt.Close()) })

			runToEnd(rt.RunStream(t.Context(), session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))))
			got := spans()

			rootFinish, _ := spanAttr(got.named(t, "invoke_agent root"), genai.AttrResponseFinishReasons)
			reviewerFinish, _ := spanAttr(got.named(t, "invoke_agent reviewer"), genai.AttrResponseFinishReasons)
			assert.Equal(t, []string{tc.want}, rootFinish.AsStringSlice())
			assert.Equal(t, []string{"length"}, reviewerFinish.AsStringSlice())
		})
	}
}
