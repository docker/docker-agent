package app

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
)

type sessionCaptureRuntime struct {
	mockRuntime

	started chan *session.Session
	release chan struct{}
}

func (r *sessionCaptureRuntime) RunStream(_ context.Context, sess *session.Session) <-chan runtime.Event {
	ch := make(chan runtime.Event)
	go func() {
		defer close(ch)
		r.started <- sess
		<-r.release
	}()
	return ch
}

// backgroundSessionCaptureRuntime records the session handed to the runtime
// entry points App drives from background goroutines, and holds each call
// until release is closed so a concurrent ReplaceSession can be interleaved.
type backgroundSessionCaptureRuntime struct {
	mockRuntime

	started chan *session.Session
	release chan struct{}
}

func (r *backgroundSessionCaptureRuntime) EmitStartupInfo(_ context.Context, sess *session.Session, _ runtime.EventSink) {
	r.started <- sess
	<-r.release
}

func (r *backgroundSessionCaptureRuntime) CurrentAgentSkillsToolset() *skillstool.ToolSet {
	return nil
}

func (r *backgroundSessionCaptureRuntime) ReadSkillContent(context.Context, *session.Session, string) (string, error) {
	return "", nil
}

func (r *backgroundSessionCaptureRuntime) RunSkillFork(_ context.Context, sess *session.Session, _ skillstool.RunSkillArgs, _ runtime.EventSink) (*tools.ToolCallResult, error) {
	r.started <- sess
	<-r.release
	return nil, nil
}

// TestAppBackgroundWorkSnapshotsSessionBeforeReplace covers every App entry
// point that hands a.session to a background goroutine: the goroutine must
// receive the session that was current when it was spawned, and must not
// read the field itself, which races with ReplaceSession (#4229). Under
// -race a field read from the goroutine fails this test deterministically.
func TestAppBackgroundWorkSnapshotsSessionBeforeReplace(t *testing.T) {
	for _, entryPoint := range []struct {
		name string
		run  func(*App, context.Context, context.CancelFunc)
	}{
		{name: "Start", run: func(app *App, ctx context.Context, _ context.CancelFunc) {
			app.Start(ctx)
		}},
		{name: "reEmitStartupInfo", run: func(app *App, ctx context.Context, _ context.CancelFunc) {
			app.reEmitStartupInfo(ctx)
		}},
		{name: "RunSkillFork", run: func(app *App, ctx context.Context, cancel context.CancelFunc) {
			app.RunSkillFork(ctx, cancel, "skill", "task", nil)
		}},
	} {
		t.Run(entryPoint.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				oldSession := session.New()
				rt := &backgroundSessionCaptureRuntime{
					started: make(chan *session.Session, 4),
					release: make(chan struct{}),
				}
				app := &App{
					runtime: rt,
					session: oldSession,
					events:  eventHub{events: make(chan tea.Msg, 16)},
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				entryPoint.run(app, ctx, cancel)

				// Replace the session right away, before the background goroutine
				// has necessarily started running; ReplaceSession re-emits startup
				// info for the new session, so two sessions reach the runtime.
				newSession := session.New()
				app.ReplaceSession(t.Context(), newSession)
				first, second := <-rt.started, <-rt.started
				close(rt.release)

				assert.ElementsMatch(t, []*session.Session{oldSession, newSession}, []*session.Session{first, second},
					"background work must run against the session current when it was spawned")
			})
		})
	}
}

func TestAppRunKeepsWorkScopedToOriginalSession(t *testing.T) {
	for _, entryPoint := range []struct {
		name string
		run  func(*App, context.Context, context.CancelFunc)
	}{
		{name: "Run", run: func(app *App, ctx context.Context, cancel context.CancelFunc) {
			app.Run(ctx, cancel, "hello", nil)
		}},
		{name: "RunWithMessage", run: func(app *App, ctx context.Context, cancel context.CancelFunc) {
			app.RunWithMessage(ctx, cancel, session.UserMessage("hello"))
		}},
	} {
		t.Run(entryPoint.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				oldSession := session.New()
				rt := &sessionCaptureRuntime{
					started: make(chan *session.Session, 1),
					release: make(chan struct{}),
				}
				app := &App{
					runtime: rt,
					session: oldSession,
					events:  eventHub{events: make(chan tea.Msg, 4)},
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				entryPoint.run(app, ctx, cancel)

				require.Same(t, oldSession, <-rt.started)
				newSession := session.New()
				app.ReplaceSession(t.Context(), newSession)
				close(rt.release)

				event := unwrappedTestEvent(<-app.events.events)
				stop, ok := event.(*runtime.StreamStoppedEvent)
				require.True(t, ok)
				assert.Equal(t, oldSession.ID, stop.SessionID)
				assert.Equal(t, 1, oldSession.MessageCount())
				assert.Zero(t, newSession.MessageCount())
			})
		})
	}
}

type signalingLocker struct {
	locked   chan struct{}
	release  chan struct{}
	unlocked chan struct{}
}

func (l *signalingLocker) Lock() {
	close(l.locked)
	<-l.release
}

func (l *signalingLocker) Unlock() {
	close(l.unlocked)
}

func TestAppRunDropsCanceledWorkWaitingForStreamGuard(t *testing.T) {
	for _, entryPoint := range []struct {
		name string
		run  func(*App, context.Context, context.CancelFunc)
	}{
		{name: "Run", run: func(app *App, ctx context.Context, cancel context.CancelFunc) {
			app.Run(ctx, cancel, "hello", nil)
		}},
		{name: "RunWithMessage", run: func(app *App, ctx context.Context, cancel context.CancelFunc) {
			app.RunWithMessage(ctx, cancel, session.UserMessage("hello"))
		}},
	} {
		t.Run(entryPoint.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				oldSession := session.New()
				guard := &signalingLocker{
					locked:   make(chan struct{}),
					release:  make(chan struct{}),
					unlocked: make(chan struct{}),
				}
				rt := &sessionCaptureRuntime{
					started: make(chan *session.Session, 1),
					release: make(chan struct{}),
				}
				app := &App{
					ctx:     func() context.Context { return t.Context() },
					runtime: rt,
					session: oldSession,
					events:  eventHub{events: make(chan tea.Msg, 4)},
					streams: streamController{streamGuard: guard},
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				entryPoint.run(app, ctx, cancel)
				<-guard.locked
				app.NewSession()
				close(guard.release)
				<-guard.unlocked

				assert.Zero(t, oldSession.MessageCount())
				assert.Zero(t, app.Session().MessageCount())
				assert.Empty(t, rt.started)
			})
		})
	}
}

type blockingTitleGenerator struct {
	started chan struct{}
	release chan struct{}
}

func (g *blockingTitleGenerator) Generate(context.Context, string, []string) (string, error) {
	close(g.started)
	<-g.release
	return "Original title", nil
}

func TestGenerateTitleKeepsOriginalSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		generator := &blockingTitleGenerator{
			started: make(chan struct{}),
			release: make(chan struct{}),
		}
		oldSession := session.New()
		app := &App{
			runtime:  &mockRuntime{},
			session:  oldSession,
			events:   eventHub{events: make(chan tea.Msg, 1)},
			titleGen: generator,
		}

		oldSession.AddMessage(session.UserMessage("hello"))
		app.maybeStartAutoTitle(t.Context(), oldSession)
		<-generator.started
		newSession := session.New()
		app.ReplaceSession(t.Context(), newSession)
		close(generator.release)
		synctest.Wait()

		assert.Equal(t, "Original title", oldSession.TitleSnapshot())
		assert.Empty(t, newSession.TitleSnapshot())
		titleEvent, ok := unwrappedTestEvent(<-app.events.events).(*runtime.SessionTitleEvent)
		require.True(t, ok)
		assert.Equal(t, oldSession.ID, titleEvent.SessionID)
	})
}

// delegatingRuntime is still in a subagent of the selected agent.
type delegatingRuntime struct {
	mockRuntime

	selected, subagent *agent.Agent
}

func (r *delegatingRuntime) CurrentAgent() *agent.Agent  { return r.subagent }
func (r *delegatingRuntime) SelectedAgent() *agent.Agent { return r.selected }

func TestReplaceSessionUsesSelectedAgentLimits(t *testing.T) {
	t.Parallel()
	rt := &delegatingRuntime{
		selected: agent.New("root", "", agent.WithMaxIterations(3), agent.WithMaxToolResultTokens(200)),
		subagent: agent.New("child", "", agent.WithMaxIterations(7), agent.WithMaxToolResultTokens(700)),
	}
	app := &App{ctx: t.Context, runtime: rt, session: session.New(), events: eventHub{events: make(chan tea.Msg, 1)}}
	notified := 0
	WithOnSessionChange(func(_ context.Context, _ *App, sess *session.Session) {
		notified++
		assert.Equal(t, 3, sess.MaxIterations)
		assert.Equal(t, 200, sess.MaxToolResultTokens)
	})(app)

	app.ReplaceSession(t.Context(), session.New(session.WithMaxIterations(50)))
	app.NewSession()
	assert.Equal(t, 2, notified)
}

type countingLocker struct {
	mu    sync.Mutex
	locks atomic.Int32
}

func (l *countingLocker) Lock() {
	l.locks.Add(1)
	l.mu.Lock()
}

func (l *countingLocker) Unlock() {
	l.mu.Unlock()
}

type onValueContext struct {
	context.Context //nolint:containedctx // test wrapper implementing context.Context

	targetKey any
	once      sync.Once
	onLookup  func()
}

func (c *onValueContext) Value(key any) any {
	if key == c.targetKey {
		c.once.Do(c.onLookup)
	}
	return c.Context.Value(key)
}

func TestAppRunAbortsWhenSessionReplacedDuringPreparation(t *testing.T) {
	t.Parallel()

	for _, entryPoint := range []struct {
		name string
		run  func(*App, context.Context, context.CancelFunc)
	}{
		{name: "Run", run: func(app *App, ctx context.Context, cancel context.CancelFunc) {
			app.Run(ctx, cancel, "hello", nil)
		}},
		{name: "Retry", run: func(app *App, ctx context.Context, cancel context.CancelFunc) {
			app.Retry(ctx, cancel)
		}},
		{name: "RunWithMessage", run: func(app *App, ctx context.Context, cancel context.CancelFunc) {
			app.RunWithMessage(ctx, cancel, session.UserMessage("hello"))
		}},
	} {
		t.Run(entryPoint.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				oldSession := session.New()
				newSession := session.New()
				oldGuard := &countingLocker{}
				newGuard := &countingLocker{}

				rt := &sessionCaptureRuntime{
					started: make(chan *session.Session, 1),
					release: make(chan struct{}),
				}
				defer close(rt.release)

				app := New(t.Context(), rt, oldSession,
					WithStreamGuard(oldGuard),
					WithOnSessionChange(func(_ context.Context, a *App, sess *session.Session) {
						if sess == newSession {
							a.SetStreamGuard(newGuard)
						}
					}),
				)

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var cancelCalled atomic.Bool
				wrappedCancel := func() {
					cancelCalled.Store(true)
					cancel()
				}

				// Replace the session during prepareRun's operationKey lookup,
				// before the run snapshots the guard or starts its goroutine.
				interceptCtx := &onValueContext{
					Context:   ctx,
					targetKey: operationKey{},
					onLookup: func() {
						app.ReplaceSession(t.Context(), newSession)
					},
				}

				entryPoint.run(app, interceptCtx, wrappedCancel)
				synctest.Wait()

				assert.Zero(t, oldSession.MessageCount(), "retired session must not be mutated")
				assert.Zero(t, newSession.MessageCount(), "replacement session must not be mutated")
				assert.Zero(t, newGuard.locks.Load(), "replacement session's guard must not be acquired by retired run")
				assert.Empty(t, rt.started, "RunStream must not start for a run retired during preparation")

				// The retired run's cancel must not remain registered as the active run.
				app.streams.cancelActive()
				assert.False(t, cancelCalled.Load(), "retired run's cancel must not remain registered")
			})
		})
	}
}

func TestAppRunWaitsForSessionRebindAfterRetirement(t *testing.T) {
	t.Parallel()

	for _, entryPoint := range []struct {
		name string
		run  func(*App, context.Context, context.CancelFunc)
	}{
		{name: "Run", run: func(app *App, ctx context.Context, cancel context.CancelFunc) {
			app.Run(ctx, cancel, "hello", nil)
		}},
		{name: "Retry", run: func(app *App, ctx context.Context, cancel context.CancelFunc) {
			app.Retry(ctx, cancel)
		}},
		{name: "RunWithMessage", run: func(app *App, ctx context.Context, cancel context.CancelFunc) {
			app.RunWithMessage(ctx, cancel, session.UserMessage("hello"))
		}},
	} {
		t.Run(entryPoint.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				oldSession := session.New()
				newSession := session.New()
				oldGuard := &countingLocker{}
				newGuard := &countingLocker{}

				rt := &sessionCaptureRuntime{
					started: make(chan *session.Session, 1),
					release: make(chan struct{}),
				}
				defer close(rt.release)

				inRebind := make(chan struct{})
				releaseRebind := make(chan struct{})
				app := New(t.Context(), rt, oldSession,
					WithStreamGuard(oldGuard),
					WithOnSessionChange(func(_ context.Context, a *App, sess *session.Session) {
						if sess == newSession {
							close(inRebind)
							<-releaseRebind
							a.SetStreamGuard(newGuard)
						}
					}),
				)

				replaceDone := make(chan struct{})
				go func() {
					defer close(replaceDone)
					app.ReplaceSession(t.Context(), newSession)
				}()
				<-inRebind

				// ReplaceSession has retired the old generation and switched a.session,
				// but has not finished rebinding the stream guard yet. A run entering
				// now must wait for rebinding rather than pairing with the old guard.
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go entryPoint.run(app, ctx, cancel)
				synctest.Wait()

				assert.Zero(t, oldGuard.locks.Load(), "run must not acquire the old guard during rebind")
				assert.Zero(t, newGuard.locks.Load(), "run must not acquire the new guard before rebind completes")
				assert.Empty(t, rt.started, "RunStream must not start while session rebind is in progress")

				close(releaseRebind)
				<-replaceDone

				startedSess := <-rt.started
				assert.Same(t, newSession, startedSess, "admitted run must target the replacement session")
				assert.Zero(t, oldSession.MessageCount(), "retired session must not be mutated")
				assert.Zero(t, oldGuard.locks.Load(), "old guard must never be acquired")
				assert.Equal(t, int32(1), newGuard.locks.Load(), "replacement session must run under its own guard")
			})
		})
	}
}

func TestAppRunFromOnSessionChangeHookDoesNotDeadlock(t *testing.T) {
	t.Parallel()

	for _, entryPoint := range []struct {
		name string
		run  func(*App, context.Context, context.CancelFunc)
	}{
		{name: "Run", run: func(app *App, ctx context.Context, cancel context.CancelFunc) {
			app.Run(ctx, cancel, "hello", nil)
		}},
		{name: "Retry", run: func(app *App, ctx context.Context, cancel context.CancelFunc) {
			app.Retry(ctx, cancel)
		}},
		{name: "RunWithMessage", run: func(app *App, ctx context.Context, cancel context.CancelFunc) {
			app.RunWithMessage(ctx, cancel, session.UserMessage("hello"))
		}},
	} {
		t.Run(entryPoint.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				oldSession := session.New()
				newSession := session.New()
				oldGuard := &countingLocker{}
				newGuard := &countingLocker{}

				rt := &sessionCaptureRuntime{
					started: make(chan *session.Session, 1),
					release: make(chan struct{}),
				}
				defer close(rt.release)

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				app := New(t.Context(), rt, oldSession,
					WithStreamGuard(oldGuard),
					WithOnSessionChange(func(_ context.Context, a *App, sess *session.Session) {
						if sess == newSession {
							a.SetStreamGuard(newGuard)
							entryPoint.run(a, ctx, cancel)
						}
					}),
				)

				app.ReplaceSession(t.Context(), newSession)

				startedSess := <-rt.started
				assert.Same(t, newSession, startedSess, "reentrant run from hook must target the replacement session")
				assert.Zero(t, oldSession.MessageCount(), "retired session must not be mutated")
				assert.Zero(t, oldGuard.locks.Load(), "old guard must never be acquired")
				assert.Equal(t, int32(1), newGuard.locks.Load(), "replacement session must run under its own guard")
			})
		})
	}
}

type modelTrackingCaptureRuntime struct {
	sessionCaptureRuntime

	mu        sync.Mutex
	models    []string
	lastModel string
}

var _ runtime.ModelSwitcher = (*modelTrackingCaptureRuntime)(nil)

func (*modelTrackingCaptureRuntime) SupportsModelSwitching() bool { return true }

func (*modelTrackingCaptureRuntime) AvailableModels(context.Context) []modelcatalog.ModelChoice {
	return nil
}

func (r *modelTrackingCaptureRuntime) SetAgentModel(_ context.Context, _, modelRef string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.models = append(r.models, modelRef)
	r.lastModel = modelRef
	return nil
}

func TestOverlappingReplaceSessionPreservesFinalSessionAndGuard(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		initialSession := session.New()
		sessionA := session.New()
		sessionA.SetAgentModelOverride("root", "model-a")
		sessionB := session.New()
		sessionB.SetAgentModelOverride("root", "model-b")
		initialGuard := &countingLocker{}
		guardA := &countingLocker{}
		guardB := &countingLocker{}

		rt := &modelTrackingCaptureRuntime{
			sessionCaptureRuntime: sessionCaptureRuntime{
				started: make(chan *session.Session, 1),
				release: make(chan struct{}),
			},
		}
		defer close(rt.release)

		hookACtx := make(chan context.Context, 1)
		releaseHookA := make(chan struct{})
		var hookOrder []string
		var orderMu sync.Mutex
		recordHook := func(name string) {
			orderMu.Lock()
			defer orderMu.Unlock()
			hookOrder = append(hookOrder, name)
		}

		app := New(t.Context(), rt, initialSession,
			WithStreamGuard(initialGuard),
			WithOnSessionChange(func(ctx context.Context, a *App, sess *session.Session) {
				switch sess {
				case sessionA:
					hookACtx <- ctx
					<-releaseHookA
					a.SetStreamGuard(guardA)
					recordHook("A")
				case sessionB:
					a.SetStreamGuard(guardB)
					recordHook("B")
				}
			}),
		)

		aDone := make(chan struct{})
		go func() {
			defer close(aDone)
			app.ReplaceSession(t.Context(), sessionA)
		}()
		sharedCtx := <-hookACtx

		// Overlap B from another goroutine sharing A's callback context.
		bDone := make(chan struct{})
		go func() {
			defer close(bDone)
			app.ReplaceSession(sharedCtx, sessionB)
		}()

		// Wait until B is durably blocked waiting for A's transition to finish.
		synctest.Wait()
		select {
		case <-bDone:
			t.Fatal("replacement B must not return before publishing its session while A is still in its hook")
		default:
		}
		assert.Same(t, sessionA, app.Session(), "replacement B must not publish its session while A is still in its hook")
		assert.Empty(t, hookOrder, "replacement B's hook must not run while A is still in its hook")

		close(releaseHookA)
		<-aDone
		<-bDone

		assert.Equal(t, []string{"A", "B"}, hookOrder, "overlapping replacements must complete in serialized order")
		assert.Equal(t, []string{"model-a", "model-b"}, rt.models, "model overrides must be applied in serialized transition order")
		assert.Equal(t, "model-b", rt.lastModel, "final runtime model must belong to replacement session B")
		require.Same(t, sessionB, app.Session())

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		app.RunWithMessage(ctx, cancel, session.UserMessage("hello"))

		startedSess := <-rt.started
		assert.Same(t, sessionB, startedSess, "direct run must target the final replacement session B")
		assert.Zero(t, sessionA.MessageCount(), "superseded session A must not be mutated")
		assert.Equal(t, 1, sessionB.MessageCount(), "final session B must receive the message")
		assert.Zero(t, guardA.locks.Load(), "superseded hook A must not leave its guard active")
		assert.Equal(t, int32(1), guardB.locks.Load(), "final session B must run under its own guard B")
	})
}

type sessionReleasingToolSet struct {
	mu       sync.Mutex
	released []string
}

func (s *sessionReleasingToolSet) Tools(context.Context) ([]tools.Tool, error) { return nil, nil }

func (s *sessionReleasingToolSet) ReleaseSession(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = append(s.released, sessionID)
}

type stubLifecycleProvider struct{}

func (stubLifecycleProvider) ID() modelsdev.ID { return modelsdev.ParseIDOrZero("test/mock") }

func (stubLifecycleProvider) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	return nil, nil
}

func (stubLifecycleProvider) BaseConfig() base.Config { return base.Config{} }

func TestNewSessionReleasesRetiredSessionInRuntime(t *testing.T) {
	t.Parallel()

	ts := &sessionReleasingToolSet{}
	root := agent.New("root", "test agent", agent.WithModel(stubLifecycleProvider{}), agent.WithToolSets(ts))
	rt, err := runtime.NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), runtime.WithSessionCompaction(false))
	require.NoError(t, err)

	oldSess := session.New()
	app := New(t.Context(), rt, oldSess)

	app.NewSession()
	newSess := app.Session()
	require.NotEqual(t, oldSess.ID, newSess.ID)

	ts.mu.Lock()
	released := slices.Clone(ts.released)
	ts.mu.Unlock()
	assert.Equal(t, []string{oldSess.ID}, released)
}
