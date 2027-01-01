package runtime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/skills"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/scheduler"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
	"github.com/docker/docker-agent/pkg/tools/builtin/transfertask"
)

type extraRecallRuntime struct {
	tools.NopRuntime

	messages chan string
}

func (*extraRecallRuntime) Supports(c tools.Capability) bool { return c == tools.CapabilityRecall }
func (r *extraRecallRuntime) Recall(ctx context.Context, msg string) error {
	select {
	case r.messages <- msg:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestExtraSchedulerLifecycle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}))
		r, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStore{}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, r.Close()) })
		raw := scheduler.New()
		first := session.New(session.WithExtraToolSets([]tools.ToolSet{raw}))
		second := session.New(session.WithExtraToolSets([]tools.ToolSet{tools.WithName(raw, "schedule")}))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var listed []tools.Tool
		for range 3 {
			listed = r.toolsets.skillSubSessionTools(ctx, first, root, nil)
			require.Len(t, listed, 3)
			require.Len(t, r.toolsets.skillSubSessionTools(ctx, second, root, nil), 3)
		}
		assert.Len(t, r.toolsets.extraToolsetRuns.entries, 1, "decorated references share one run")
		host := &extraRecallRuntime{messages: make(chan string, 2)}
		result, err := listed[0].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{
			Name: scheduler.ToolNameCreateSchedule, Arguments: `{"prompt":"check","when":"every:1m"}`,
		}}, host)
		require.NoError(t, err)
		require.False(t, result.IsError)
		cancel()
		synctest.Sleep(time.Minute)
		assert.Len(t, host.messages, 1)
		<-host.messages
		require.NoError(t, r.Close())
		synctest.Sleep(time.Minute)
		assert.Empty(t, host.messages)
		assert.Empty(t, r.toolsets.skillSubSessionTools(t.Context(), first, root, nil), "closed runtime cannot restart raw workers")
	})
}

type extraWorker struct {
	run func(context.Context)
}

func (*extraWorker) Tools(context.Context) ([]tools.Tool, error) { return nil, nil }
func (w *extraWorker) Run(ctx context.Context)                   { w.run(ctx) }

func TestExtraRunnableBorrowedOwnership(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		started := make(chan context.Context, 1)
		inner := &extraWorker{run: func(ctx context.Context) { started <- ctx; <-ctx.Done() }}
		owner := tools.NewStartable(inner)
		t.Cleanup(func() { require.NoError(t, owner.Stop(t.Context())) })
		var runs extraToolsetRuns
		sess := session.New()
		require.NoError(t, runs.start(t.Context(), sess, 0, tools.WithName(owner, "worker")))
		runCtx := <-started
		require.NoError(t, runs.close(t.Context()))
		require.NoError(t, runCtx.Err(), "runtime must not stop team/embedder-owned workers")
		require.NoError(t, owner.Stop(t.Context()))
		require.ErrorIs(t, runCtx.Err(), context.Canceled)
	})
}

func TestExtraRunnableCloseRacesStarts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var active, launches atomic.Int32
		inner := &extraWorker{run: func(ctx context.Context) {
			active.Add(1)
			launches.Add(1)
			defer active.Add(-1)
			<-ctx.Done()
		}}
		var runs extraToolsetRuns
		sess := session.New()
		require.NoError(t, runs.start(t.Context(), sess, 0, inner))
		synctest.Wait()
		var callers sync.WaitGroup
		for range 20 {
			callers.Go(func() { _ = runs.start(t.Context(), sess, 0, inner) })
			callers.Go(func() { assert.NoError(t, runs.close(t.Context())) })
		}
		callers.Wait()
		assert.Zero(t, active.Load())
		assert.EqualValues(t, 1, launches.Load())
		require.ErrorContains(t, runs.start(t.Context(), sess, 0, inner), "closed")
	})
}

type noncomparableExtra struct {
	start []func(context.Context)
}

func (w noncomparableExtra) Tools(context.Context) ([]tools.Tool, error) { return nil, nil }
func (w noncomparableExtra) Run(ctx context.Context)                     { w.start[0](ctx) }

func TestExtraRunnableNoncomparable(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var launches atomic.Int32
		inner := noncomparableExtra{start: []func(context.Context){func(ctx context.Context) {
			launches.Add(1)
			<-ctx.Done()
		}}}
		var runs extraToolsetRuns
		sess := session.New()
		for range 3 {
			require.NoError(t, runs.start(t.Context(), sess, 0, inner))
		}
		synctest.Wait()
		assert.EqualValues(t, 1, launches.Load())
		require.NoError(t, runs.close(t.Context()))
	})
}

func newExtraToolsRuntime(t *testing.T) (*LocalRuntime, *agent.Agent) {
	t.Helper()
	root := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}))
	r, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	return r, root
}

func TestSkillSubSessionToolsUniqueNames(t *testing.T) {
	t.Parallel()
	r, root := newExtraToolsRuntime(t)
	inherited := []tools.Tool{
		{Name: "kb", Description: "agent", InCatalog: true, SearchOnly: true},
		{Name: "shell", Description: "agent"},
	}
	sess := session.New(session.WithExtraToolSets([]tools.ToolSet{
		newStubToolSet(nil, []tools.Tool{{Name: "kb", Description: "first"}, {Name: "fetch", Description: "first"}}, nil),
		newStubToolSet(nil, []tools.Tool{{Name: "kb", Description: "second"}, {Name: "fetch", Description: "second"}}, nil),
	}))

	assert.Equal(t, []tools.Tool{
		{Name: "kb", Description: "first"},
		{Name: "shell", Description: "agent"},
		{Name: "fetch", Description: "first"},
	}, r.toolsets.skillSubSessionTools(t.Context(), sess, root, inherited))
	assert.Equal(t, "agent", inherited[0].Description, "the inherited list must not be modified")
}

// slowExtra ignores cancellation while starting, like RAG indexing.
type slowExtra struct {
	release chan struct{}
	starts  atomic.Int32
}

func (s *slowExtra) Start(context.Context) error {
	s.starts.Add(1)
	<-s.release
	return nil
}
func (*slowExtra) Stop(context.Context) error { return nil }
func (*slowExtra) Tools(context.Context) ([]tools.Tool, error) {
	return []tools.Tool{{Name: "kb"}}, nil
}

func TestExtraToolsetSlowStart(t *testing.T) {
	t.Parallel()
	for _, canceled := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			r, root := newExtraToolsRuntime(t)
			slow := &slowExtra{release: make(chan struct{})}
			sess := session.New(session.WithExtraToolSets([]tools.ToolSet{
				tools.WithName(tools.NewStartable(slow), "docs"),
				newStubToolSet(nil, []tools.Tool{{Name: "fetch"}}, nil),
			}))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			budget := tools.DefaultStartTimeout
			if canceled {
				budget = time.Second
				time.AfterFunc(budget, cancel)
			}
			// Without a bound the start still ends, so the test fails instead of hanging.
			time.AfterFunc(time.Hour, func() { close(slow.release) })

			begin := time.Now()
			assert.Equal(t, []string{"fetch"}, toolNames(r.toolsets.skillSubSessionTools(ctx, sess, root, nil)))
			assert.Equal(t, budget, time.Since(begin))

			begin = time.Now()
			assert.Equal(t, []string{"fetch"}, toolNames(r.toolsets.skillSubSessionTools(t.Context(), sess, root, nil)))
			assert.Equal(t, tools.DefaultStartTimeout-budget, time.Since(begin), "a start older than the budget must not be waited for again")
			warnings := root.DrainWarnings()
			require.Len(t, warnings, 1, "the skipped toolset is reported once")
			assert.Contains(t, warnings[0], "still starting")

			<-slow.release
			synctest.Wait()
			assert.Equal(t, []string{"kb", "fetch"}, toolNames(r.toolsets.skillSubSessionTools(t.Context(), sess, root, nil)))
			assert.EqualValues(t, 1, slow.starts.Load())
		})
	}
}

// Two forks of one skill share its toolsets: the second joins the first's start.
func TestExtraToolsetSharedStartIsJoined(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, root := newExtraToolsRuntime(t)
		slow := &slowExtra{release: make(chan struct{})}
		shared := []tools.ToolSet{tools.NewStartable(slow)}
		time.AfterFunc(500*time.Millisecond, func() { close(slow.release) })

		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				sess := session.New(session.WithExtraToolSets(shared))
				assert.Equal(t, []string{"kb"}, toolNames(r.toolsets.skillSubSessionTools(t.Context(), sess, root, nil)))
			})
		}
		wg.Wait()
		assert.EqualValues(t, 1, slow.starts.Load())
		assert.Empty(t, root.DrainWarnings())
	})
}

// A fork arriving late waits only for what is left of the start's budget.
func TestExtraToolsetSharedStartBudget(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, root := newExtraToolsRuntime(t)
		slow := &slowExtra{release: make(chan struct{})}
		shared := []tools.ToolSet{tools.NewStartable(slow)}
		time.AfterFunc(time.Hour, func() { close(slow.release) })

		var wg sync.WaitGroup
		wg.Go(func() {
			r.toolsets.skillSubSessionTools(t.Context(), session.New(session.WithExtraToolSets(shared)), root, nil)
		})
		late := 20 * time.Second
		time.Sleep(late) //nolint:forbidigo // fake time in a synctest bubble

		begin := time.Now()
		assert.Empty(t, r.toolsets.skillSubSessionTools(t.Context(), session.New(session.WithExtraToolSets(shared)), root, nil))
		assert.Equal(t, tools.DefaultStartTimeout-late, time.Since(begin))
		wg.Wait()
		<-slow.release
	})
}

// A context derived from a finished batch must still read as canceled.
func TestBatchDoneCauseIsCancellation(t *testing.T) {
	t.Parallel()
	var cause func() error
	probe := newStubToolSet(nil, []tools.Tool{{
		Name:       "probe",
		Parameters: map[string]any{},
		Handler: func(ctx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
			cause = func() error { return context.Cause(ctx) }
			return tools.ResultSuccess("probed"), nil
		},
	}}, nil)
	root := agent.New("root", "", agent.WithToolSets(probe), agent.WithModel(&queueProvider{id: "test/root", streams: []chat.MessageStream{
		newStreamBuilder().AddToolCallWithStop("probe", "probe", "{}").Build(),
		newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
	}}))
	r, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStore{}), WithSessionCompaction(false))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })

	for range r.RunStream(t.Context(), session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))) {
	}

	require.NotNil(t, cause)
	require.ErrorIs(t, cause(), context.Canceled)
}

// signInExtra waits for the user like an MCP server's unmanaged OAuth flow: it
// gives up as soon as the context passed to Start ends.
type signInExtra struct {
	authorized chan struct{}
	starts     atomic.Int32
}

func (s *signInExtra) Start(ctx context.Context) error {
	s.starts.Add(1)
	select {
	case <-s.authorized:
		tools.NotifyScopedOAuthSuccess(ctx)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (*signInExtra) Stop(context.Context) error { return nil }
func (*signInExtra) Tools(context.Context) ([]tools.Tool, error) {
	return []tools.Tool{{Name: "issues"}}, nil
}

func TestExtraToolsetSignInOutlivesStartBudget(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, root := newExtraToolsRuntime(t)
		signIn := &signInExtra{authorized: make(chan struct{})}
		sess := session.New(session.WithExtraToolSets([]tools.ToolSet{tools.NewStartable(signIn)}))
		time.AfterFunc(tools.DefaultStartTimeout+time.Minute, func() { close(signIn.authorized) })

		begin := time.Now()
		assert.Empty(t, r.toolsets.skillSubSessionTools(t.Context(), sess, root, nil))
		assert.Equal(t, tools.DefaultStartTimeout, time.Since(begin))

		<-signIn.authorized
		synctest.Wait()
		assert.Equal(t, []string{"issues"}, toolNames(r.toolsets.skillSubSessionTools(t.Context(), sess, root, nil)))
		assert.EqualValues(t, 1, signIn.starts.Load(), "the pending sign-in must complete, not restart")
	})
}

func TestExtraToolsetSignInEndsWithCanceledRun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, root := newExtraToolsRuntime(t)
		signIn := &signInExtra{authorized: make(chan struct{})}
		managed := tools.NewStartable(signIn)
		sess := session.New(session.WithExtraToolSets([]tools.ToolSet{managed}))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		assert.Empty(t, r.toolsets.skillSubSessionTools(ctx, sess, root, nil))
		_, inFlight := managed.TryState()
		assert.True(t, inFlight, "the sign-in must still be pending after the budget")

		cancel()
		synctest.Wait()
		_, inFlight = managed.TryState()
		assert.False(t, inFlight, "canceling the run must end the sign-in")
	})
}

// The fork answers before the user signs in, so its tool batch ends first.
func TestRunSkillSignInOutlivesToolBatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		nested, cancel bool
	}{
		{name: "authorized after the batch"},
		{name: "authorized after nested batches", nested: true},
		{name: "run canceled after the batch", cancel: true},
		{name: "run canceled after nested batches", nested: true, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				signIn := &signInExtra{authorized: make(chan struct{})}
				managed := tools.NewStartable(signIn)
				st := skillstool.New([]skills.Skill{{Name: "triage", Context: "fork", InlineContent: "Triage."}}, "")
				st.SetForkToolSets(map[string][]tools.ToolSet{"triage": {managed}})

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var pending, started, inFlight bool
				probe := newStubToolSet(nil, probeTool(func() {
					_, pending = managed.TryState()
					if tc.cancel {
						cancel()
					} else {
						close(signIn.authorized)
					}
					time.Sleep(time.Second) //nolint:forbidigo // fake time in a synctest bubble
					started, inFlight = managed.TryState()
				}), nil)

				answer := func(content string) chat.MessageStream {
					return newStreamBuilder().AddContent(content).AddStopWithUsage(1, 1).Build()
				}
				runSkill := newStreamBuilder().AddToolCallWithStop("skill", "run_skill", `{"name":"triage","task":"go"}`).Build()
				callProbe := newStreamBuilder().AddToolCallWithStop("probe", "probe", "{}").Build()

				var root *agent.Agent
				agents := make([]*agent.Agent, 0, 2)
				if tc.nested {
					worker := agent.New("worker", "", agent.WithToolSets(st), agent.WithModel(&queueProvider{id: "test/worker", streams: []chat.MessageStream{
						runSkill, answer("fork done"), answer("worker done"),
					}}))
					root = agent.New("root", "", agent.WithSubAgents(worker), agent.WithToolSets(transfertask.New(), probe), agent.WithModel(&queueProvider{id: "test/root", streams: []chat.MessageStream{
						newStreamBuilder().AddToolCallWithStop("transfer", "transfer_task", `{"agent":"worker","task":"go"}`).Build(), callProbe, answer("done"),
					}}))
					agents = append(agents, root, worker)
				} else {
					root = agent.New("root", "", agent.WithToolSets(st, probe), agent.WithModel(&queueProvider{id: "test/root", streams: []chat.MessageStream{
						runSkill, answer("fork done"), callProbe, answer("done"),
					}}))
					agents = append(agents, root)
				}
				r, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(agents...)), WithModelStore(mockModelStore{}), WithSessionCompaction(false))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, r.Close()) })

				var background []Event
				r.OnBackgroundEvent(func(ev Event) { background = append(background, ev) })
				authorized := 0
				for ev := range r.RunStream(ctx, session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))) {
					if _, ok := ev.(*AuthorizationEvent); ok {
						authorized++
					}
				}

				wantAuthorized := 1
				if tc.cancel {
					wantAuthorized = 0
				}
				assert.Equal(t, wantAuthorized, authorized, "the open parent stream must report the sign-in")
				assert.Empty(t, background)
				assert.True(t, pending, "the end of the batch must not abort the sign-in")
				assert.Equal(t, !tc.cancel, started)
				assert.False(t, inFlight, "the sign-in must end once authorized or canceled")
				assert.EqualValues(t, 1, signIn.starts.Load())
			})
		})
	}
}

// The user signs in while a session_end hook runs, after StreamStopped.
func TestRunSkillSignInDuringSessionEndHook(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                       string
		fork                       bool
		wantStream, wantBackground int
	}{
		{name: "hook of the fork", fork: true, wantStream: 1},
		{name: "hook of the root run", wantBackground: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				signIn := &signInExtra{authorized: make(chan struct{})}
				managed := tools.NewStartable(signIn)
				st := skillstool.New([]skills.Skill{{Name: "triage", Context: "fork", InlineContent: "Triage."}}, "")
				st.SetForkToolSets(map[string][]tools.ToolSet{"triage": {managed}})

				sess := session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))
				var pending, started bool
				reg := hooks.NewRegistry()
				require.NoError(t, reg.RegisterBuiltin("sign_in", func(_ context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
					if (in.SessionID != sess.ID) == tc.fork {
						_, pending = managed.TryState()
						close(signIn.authorized)
						time.Sleep(time.Second) //nolint:forbidigo // fake time in a synctest bubble
						started, _ = managed.TryState()
					}
					return &hooks.Output{}, nil
				}))

				answer := func(content string) chat.MessageStream {
					return newStreamBuilder().AddContent(content).AddStopWithUsage(1, 1).Build()
				}
				root := agent.New("root", "", agent.WithToolSets(st),
					agent.WithHooks(&latest.HooksConfig{SessionEnd: []latest.HookDefinition{{Type: "builtin", Command: "sign_in"}}}),
					agent.WithModel(&queueProvider{id: "test/root", streams: []chat.MessageStream{
						newStreamBuilder().AddToolCallWithStop("skill", "run_skill", `{"name":"triage","task":"go"}`).Build(),
						answer("fork done"), answer("done"),
					}}))
				r, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStore{}),
					WithSessionCompaction(false), WithHooksRegistry(reg))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, r.Close()) })

				countAuthorized := func(events []Event) (n int) {
					for _, ev := range events {
						if _, ok := ev.(*AuthorizationEvent); ok {
							n++
						}
					}
					return n
				}
				var background, streamed []Event
				r.OnBackgroundEvent(func(ev Event) { background = append(background, ev) })
				for ev := range r.RunStream(t.Context(), sess) {
					streamed = append(streamed, ev)
				}

				assert.True(t, pending, "the sign-in must still be pending when the hook runs")
				assert.True(t, started)
				assert.Equal(t, tc.wantStream, countAuthorized(streamed))
				assert.Equal(t, tc.wantBackground, countAuthorized(background))
				require.NotEmpty(t, streamed)
				assert.IsType(t, &StreamStoppedEvent{}, streamed[len(streamed)-1], "nothing may follow the terminal event")
			})
		})
	}
}

// A batch that is cut short, unlike one that ends, aborts the sign-in.
func TestOutliveRunFollowsRealCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cause := errors.New("stopped")
		ctx, cancel := context.WithCancelCause(t.Context())
		out, _, release := outliveRun(ctx)
		defer release()
		synctest.Wait()
		require.NoError(t, out.Err())
		cancel(cause)
		synctest.Wait()
		require.ErrorIs(t, context.Cause(out), cause)
	})
}

// Closing the runtime is what ends a sign-in whose run is over.
func TestExtraToolsetSignInAfterRunEndsWithRuntime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, root := newExtraToolsRuntime(t)
		managed := tools.NewStartable(&signInExtra{authorized: make(chan struct{})})
		sess := session.New(session.WithExtraToolSets([]tools.ToolSet{managed}))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx, run := withRunLifetime(ctx, r, sess)

		assert.Empty(t, r.toolsets.skillSubSessionTools(ctx, sess, root, nil))
		run.end(ctx)
		cancel()
		synctest.Wait()
		_, inFlight := managed.TryState()
		assert.True(t, inFlight, "the cleanup of an ended run must not abort the sign-in")

		require.NoError(t, r.Close())
		synctest.Wait()
		_, inFlight = managed.TryState()
		assert.False(t, inFlight, "closing the runtime must end the sign-in")
		require.ErrorIs(t, r.toolsets.extraToolsetRuns.start(t.Context(), sess, 0, managed), errRuntimeClosed)
	})
}

func TestLateEventsReleasesPendingSendOnClose(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		events := make(chan Event)
		late := newLateEvents(events)
		sent := make(chan bool, 1)
		go func() { sent <- late.send(Warning("late", "root")) }()
		synctest.Wait()

		late.close()
		close(events)
		assert.False(t, <-sent, "nobody read the event")
		assert.False(t, late.send(Warning("later", "root")))
	})
}
