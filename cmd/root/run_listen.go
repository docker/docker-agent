package root

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/httpsec"
	"github.com/docker/docker-agent/pkg/runregistry"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/server"
	"github.com/docker/docker-agent/pkg/session"
)

// recallCoordinatorOpt wires the session manager's recall handler to this
// in-process runtime even when the HTTP control plane is disabled. That lets a
// background tool wake an idle local TUI by routing through the same injector
// used by control-plane follow-ups.
//
// It also wires app.WithStreamGuard so the App's own direct RunStream calls
// (Run/Retry/RunWithMessage) hold the same lock RunSession/AddMessage/
// UpdateMessage use to detect an active stream, closing the gap where a
// concurrent REST mutation could slip in during an attached/TUI stream (#3590).
//
// When the run serves a control plane (--listen), the session attaches to the
// serving manager (f.listenSM) instead of a private one, and its events are
// registered as a source. Sessions spawned after startup — TUI tabs — thereby
// become first-class control-plane sessions: clients can snapshot them, tail
// their events and send follow-ups, exactly like the initial session. Without
// this, a board watching the run sees a green card while a tab is mid-turn.
func (f *runExecFlags) recallCoordinatorOpt(ctx context.Context, rt runtime.Runtime, sess *session.Session) (app.Opt, func()) {
	sm := f.listenSM
	exposed := sm != nil
	if !exposed {
		sm = server.NewSessionManager(ctx, nil, rt.SessionStore(), 0, &f.runConfig, server.WithSessionWorkingDirRoot(f.sessionWorkingDirRoot))
	}
	return bindCoordinator(ctx, sm, rt, sess, exposed)
}

func bindCoordinator(ctx context.Context, sm *server.SessionManager, rt runtime.Runtime, sess *session.Session, exposed bool) (app.Opt, func()) {
	var mu sync.Mutex
	if exposed {
		// The HTTP listener can be ready before App.Start installs the
		// warning callback. Its independent feeds belong to the runtime
		// from the moment it is exposed, not from callback registration.
		if mirror, ok := rt.(interface{ SetBackgroundBudgetWarningMirroring(enabled bool) }); ok {
			mirror.SetBackgroundBudgetWarningMirroring(true)
		}
	}
	current := sm.AttachRuntime(ctx, sess.ID, rt, sess)

	wire := func(attachment *server.RuntimeAttachment, a *app.App) {
		a.SetStreamGuard(attachment)
		if exposed {
			registerAppEventSource(attachment, a)
		}
		attachment.RegisterFollowUpInjector(a.InjectUserMessage)
		attachment.RegisterRecallInjector(a.InjectRecall)
	}

	opt := func(a *app.App) {
		mu.Lock()
		att := current
		mu.Unlock()
		if att != nil {
			wire(att, a)
		}
		app.WithOnSessionChange(func(changeCtx context.Context, a *app.App, newSess *session.Session) {
			if newSess == nil {
				return
			}
			mu.Lock()
			prev := current
			current = nil
			mu.Unlock()
			if prev != nil {
				prev.Detach()
			}
			// The cancelled turn may still be unwinding on this runtime.
			next := sm.AttachRuntimeAfter(changeCtx, newSess.ID, rt, newSess, prev)
			mu.Lock()
			current = next
			mu.Unlock()
			wire(next, a)
		})(a)
	}

	detach := func() {
		mu.Lock()
		att := current
		current = nil
		mu.Unlock()
		if att != nil {
			att.Detach()
		}
	}

	return opt, detach
}

// registerAppEventSource exposes an App's runtime events on the control
// plane's per-session event log (GET /api/sessions/:id/events).
func registerAppEventSource(attachment *server.RuntimeAttachment, a *app.App) {
	ready := make(chan struct{})
	attachment.RegisterEventSourceAndWait(func(ctx context.Context, send func(any)) {
		a.SubscribeReliable(ctx, func(msg tea.Msg) {
			if ev, ok := msg.(runtime.Event); ok {
				send(ev)
			}
		}, app.WithEventLogBudgetWarningAck(), app.WithSubscriptionReady(func() { close(ready) }))
	}, ready)
}

// startSessionCoordinator wires local recall delivery for the in-process
// runtime and, when --listen is set, exposes that runtime over HTTP so
// external processes can drive the running TUI (steer, followup, resume, ...).
// It returns an app.Opt that registers the App as the attached session owner
// (see recallCoordinatorOpt for the stream-guard wiring shared by both paths).
func (f *runExecFlags) startSessionCoordinator(ctx context.Context, out *cli.Printer, rt runtime.Runtime, sess *session.Session) (app.Opt, func(), error) {
	if f.listenAddr == "" {
		opt, detach := f.recallCoordinatorOpt(ctx, rt, sess)
		return opt, detach, nil
	}

	sm := server.NewSessionManager(ctx, nil, rt.SessionStore(), 0, &f.runConfig, server.WithSessionWorkingDirRoot(f.sessionWorkingDirRoot))
	// Publish the serving manager so sessions spawned later (TUI tabs) attach
	// to it too (see recallCoordinatorOpt). Set before the TUI starts, so no
	// spawn can race it.
	f.listenSM = sm
	opt, detach := bindCoordinator(ctx, sm, rt, sess, true)

	ln, err := server.Listen(ctx, f.listenAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen %s: %w", f.listenAddr, err)
	}
	if err := httpsec.ValidateListenerAuth(ln.Addr(), ""); err != nil {
		_ = ln.Close()
		return nil, nil, err
	}
	context.AfterFunc(ctx, func() { _ = ln.Close() })

	cleanup, err := f.discoveryRegistry().Write(runregistry.Record{
		PID:       os.Getpid(),
		Addr:      "http://" + ln.Addr().String(),
		SessionID: sess.ID,
		Agent:     f.agentName,
		StartedAt: time.Now(),
	})
	if err != nil {
		slog.WarnContext(ctx, "Could not write run registry record", "error", err)
	} else {
		context.AfterFunc(ctx, cleanup)
	}

	out.Println("Control plane listening on", ln.Addr().String())

	srv := server.NewWithManager(sm, "")
	go func() {
		if err := srv.Serve(ctx, ln); err != nil {
			slog.ErrorContext(ctx, "Control plane server stopped", "error", err)
		}
	}()

	return opt, detach, nil
}

// detachOnClose runs detach before cleanup, once, so a closed tab stops being
// an attached control-plane session before its runtime is torn down. Both the
// initial tab and the tabs the spawner creates use it (see run.go and
// createSessionSpawner).
func detachOnClose(cleanup, detach func()) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			detach()
			cleanup()
		})
	}
}
