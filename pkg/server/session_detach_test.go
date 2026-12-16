package server

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
)

// recallRuntime records the recall handler installed by AttachRuntime, so a
// detach can assert the handler was unregistered.
type recallRuntime struct {
	*fakeRuntime

	handler runtime.RecallHandler
}

func (r *recallRuntime) SetRecallHandler(handler runtime.RecallHandler) { r.handler = handler }

// waitForHandoff blocks until the attachment's same-ID handoff, if any, has
// completed.
func waitForHandoff(a *RuntimeAttachment) {
	if a.rs.handoffDone != nil {
		<-a.rs.handoffDone
	}
}

// runStreamRecordingRuntime records RunStream invocations and mimics
// PersistenceObserver.OnRunStart by upserting the session when a turn starts.
type runStreamRecordingRuntime struct {
	*fakeRuntime

	store session.Store
	calls atomic.Int32
}

func (r *runStreamRecordingRuntime) RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event {
	r.calls.Add(1)
	if r.store != nil {
		_ = r.store.UpdateSession(ctx, sess)
	}
	ch := make(chan runtime.Event)
	close(ch)
	return ch
}

// UpdateSessionTitle mimics LocalRuntime.UpdateSessionTitle, which upserts.
func (r *runStreamRecordingRuntime) UpdateSessionTitle(ctx context.Context, sess *session.Session, title string) error {
	sess.SetTitle(title)
	return r.store.UpdateSession(ctx, sess)
}

// gatedTitleGenerator counts Generate calls and, when release is set, blocks
// until it is closed.
type gatedTitleGenerator struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (g *gatedTitleGenerator) Generate(context.Context, string, []string) (string, error) {
	g.calls.Add(1)
	if g.release != nil {
		close(g.entered)
		<-g.release
	}
	return "generated", nil
}

// TestDetachRuntime_TitleFinishingAfterDeleteIsNotPersisted checks that a title
// generated for a direct run is dropped when DELETE completes before it does.
func TestDetachRuntime_TitleFinishingAfterDeleteIsNotPersisted(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := session.NewInMemorySessionStore()
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	rt := &runStreamRecordingRuntime{fakeRuntime: &fakeRuntime{}, store: store}
	attachment := sm.AttachRuntime(ctx, sess.ID, rt, sess)

	gen := &gatedTitleGenerator{entered: make(chan struct{}), release: make(chan struct{})}
	directApp := app.New(ctx, rt, sess, app.WithStreamGuard(attachment), app.WithTitleGenerator(gen))
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	directApp.Run(runCtx, runCancel, "hello", nil)
	<-gen.entered

	require.NoError(t, sm.DeleteSession(ctx, sess.ID))
	close(gen.release)

	assert.Never(t, func() bool {
		_, err := store.GetSession(ctx, sess.ID)
		return err == nil
	}, 200*time.Millisecond, 10*time.Millisecond, "a late title must not recreate the deleted session")
}

// gatedStreamTitleRuntime keeps its stream open until release is closed, and
// persists titles like LocalRuntime.UpdateSessionTitle: the session is mutated
// before the store write.
type gatedStreamTitleRuntime struct {
	*fakeRuntime

	store   session.Store
	release chan struct{}
}

func (r *gatedStreamTitleRuntime) RunStream(context.Context, *session.Session) <-chan runtime.Event {
	ch := make(chan runtime.Event)
	go func() {
		defer close(ch)
		<-r.release
	}()
	return ch
}

func (r *gatedStreamTitleRuntime) UpdateSessionTitle(ctx context.Context, sess *session.Session, title string) error {
	sess.SetTitle(title)
	return r.store.UpdateSession(ctx, sess)
}

// TestDetachRuntime_ReattachDropsFailedGeneratedTitle checks that a generated
// title whose store write fails while a same-ID replacement is waiting for it
// stays neither on the live session, nor on the replacement, nor in the store
// after the replacement's next write.
func TestDetachRuntime_ReattachDropsFailedGeneratedTitle(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := &gatedFailingStore{
		Store:   session.NewInMemorySessionStore(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess.Clone()))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	rt := &gatedStreamTitleRuntime{fakeRuntime: &fakeRuntime{}, store: store, release: make(chan struct{})}
	attachment := sm.AttachRuntime(ctx, sess.ID, rt, sess)

	directApp := app.New(ctx, rt, sess, app.WithStreamGuard(attachment), app.WithTitleGenerator(&gatedTitleGenerator{}))
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	directApp.Run(runCtx, runCancel, "hello", nil)
	<-store.entered

	attachment.Detach()
	clone := sess.Clone()
	replacement := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, clone)
	close(store.release)
	close(rt.release)

	waitForHandoff(replacement)
	require.Eventually(t, func() bool { return !directApp.IsTitleGenerating() }, 5*time.Second, 10*time.Millisecond)

	assert.Empty(t, sess.TitleSnapshot(), "live session must not keep the unpersisted title")
	assert.Empty(t, clone.TitleSnapshot(), "replacement must not inherit the unpersisted title")

	require.NoError(t, sm.UpdateSessionPermissions(ctx, sess.ID, &session.PermissionsConfig{Allow: []string{"shell"}}))
	stored, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Empty(t, stored.TitleSnapshot(), "a later write must not persist the failed title")

	replacement.Detach()
}

// TestDetachRuntime_TitleFinishingAfterReattachAndDeleteIsNotPersisted checks
// that a title generated for a detached attachment is dropped once a same-ID
// replacement has been attached and deleted.
func TestDetachRuntime_TitleFinishingAfterReattachAndDeleteIsNotPersisted(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := session.NewInMemorySessionStore()
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	rt := &runStreamRecordingRuntime{fakeRuntime: &fakeRuntime{}, store: store}
	attachment := sm.AttachRuntime(ctx, sess.ID, rt, sess)

	gen := &gatedTitleGenerator{entered: make(chan struct{}), release: make(chan struct{})}
	directApp := app.New(ctx, rt, sess, app.WithStreamGuard(attachment), app.WithTitleGenerator(gen))
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	directApp.Run(runCtx, runCancel, "hello", nil)
	<-gen.entered
	require.Eventually(t, func() bool { return rt.calls.Load() == 1 }, 5*time.Second, 10*time.Millisecond)

	attachment.Detach()
	sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess.Clone())
	require.NoError(t, sm.DeleteSession(ctx, sess.ID))
	close(gen.release)

	require.Eventually(t, func() bool { return !directApp.IsTitleGenerating() }, 5*time.Second, 10*time.Millisecond)
	_, err := store.GetSession(ctx, sess.ID)
	require.Error(t, err, "a late title must not recreate the deleted session")
}

func newDetachTestManager(t *testing.T) (*SessionManager, *session.Session) {
	t.Helper()

	ctx := t.Context()
	store := session.NewInMemorySessionStore()
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	return NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{}), sess
}

func blockUntilCancelled(ctx context.Context, send func(any)) {
	<-ctx.Done()
}

func TestAttachRuntime_DetachCleansUpAttachedState(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	sm, sess := newDetachTestManager(t)
	rt := &recallRuntime{fakeRuntime: &fakeRuntime{}}

	attachment := sm.AttachRuntime(ctx, sess.ID, rt, sess)
	require.NotNil(t, rt.handler, "attach must install the recall handler")
	sm.RegisterFollowUpInjector(sess.ID, func(context.Context, string) {})
	sm.RegisterEventSource(sess.ID, blockUntilCancelled)

	attached, ok := sm.runtimeSessions.Load(sess.ID)
	require.True(t, ok)
	_, ok = sm.eventLogs.Load(sess.ID)
	require.True(t, ok)

	attachment.Detach()

	_, ok = sm.runtimeSessions.Load(sess.ID)
	assert.False(t, ok, "detach must remove the attached runtime")
	assert.Nil(t, rt.handler, "detach must unregister the recall handler")
	_, ok = sm.followUpInjectors.Load(sess.ID)
	assert.False(t, ok, "detach must drop the follow-up injector")
	_, ok = sm.eventLogs.Load(sess.ID)
	assert.False(t, ok, "detach must drop the event log")
	select {
	case <-attached.done:
	default:
		t.Fatal("detach must cancel the attach context")
	}

	// The session itself survives the detach.
	_, err := sm.sessionStore.GetSession(ctx, sess.ID)
	require.NoError(t, err, "detach must not delete the session")

	// Attaching again works: unlike session deletion, detach does not mark the
	// event log permanently gone.
	replacement := sm.AttachRuntime(ctx, sess.ID, rt, sess)
	sm.RegisterEventSource(sess.ID, blockUntilCancelled)
	_, ok = sm.eventLogs.Load(sess.ID)
	assert.True(t, ok, "a detached session must be attachable again")
	replacement.Detach()

	// Detaching twice is a no-op.
	assert.NotPanics(t, attachment.Detach)
}

// TestDetachRuntime_KeepsBusyGuardUntilStreamStops is the regression test for
// the #3590 busy guard: closing a tab schedules cleanup without waiting for the
// tab's stream to drain, but AddMessage/UpdateMessage must keep rejecting edits
// until that stream has actually stopped.
func TestDetachRuntime_KeepsBusyGuardUntilStreamStops(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	sm, sess := newDetachTestManager(t)
	rt := &recallRuntime{fakeRuntime: &fakeRuntime{}}
	attachment := sm.AttachRuntime(ctx, sess.ID, rt, sess)
	sm.RegisterFollowUpInjector(sess.ID, func(context.Context, string) {})
	sm.RegisterEventSource(sess.ID, blockUntilCancelled)

	// Hold the guard exactly like pkg/app's WithStreamGuard does around the
	// TUI's direct RunStream call. An HTTP-started stream would hold the same
	// lock while its request context keeps it alive, which is why closing the
	// tab must not drop the guard on its own.
	attachment.Lock()
	attachment.Detach()

	// The per-attachment state is gone, but the old stream still owns the busy
	// guard, so edits must keep failing.
	assert.Nil(t, rt.handler)
	assert.False(t, sm.HasEventSource(sess.ID))
	assert.Len(t, sm.GetActiveSessions(), 1, "the closing attachment stays registered while its stream drains")
	require.ErrorIs(t, sm.AddMessage(ctx, sess.ID, session.UserMessage("edit mid-stream")), ErrSessionBusy)
	require.ErrorIs(t, sm.UpdateMessage(ctx, sess.ID, "0", session.UserMessage("edit mid-stream")), ErrSessionBusy)

	// Releasing the guard ends the stream: the attachment is finally removed and
	// the stored session can be edited again.
	attachment.Unlock()

	assert.Empty(t, sm.GetActiveSessions(), "stream teardown must finish the detach")
	require.NoError(t, sm.AddMessage(ctx, sess.ID, session.UserMessage("edit after close")))
}

// TestDetachRuntime_IdleSnapshotOverlapFinishesTeardown is the regression test
// for an idle tab close that overlaps a snapshot: GetSessionSnapshot takes the
// same streaming guard for a moment on an idle attachment and releases it with
// the guard's new owner-aware release. A plain Unlock there would lose the
// teardown: finishDetach's TryLock fails during the snapshot but no stream
// goroutine ever comes back to finish it, so the closed tab would stay in
// GET /api/sessions?active=true forever (#4909 review).
func TestDetachRuntime_IdleSnapshotOverlapFinishesTeardown(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	sm, sess := newDetachTestManager(t)
	rt := &recallRuntime{fakeRuntime: &fakeRuntime{}}
	attachment := sm.AttachRuntime(ctx, sess.ID, rt, sess)
	sm.RegisterFollowUpInjector(sess.ID, func(context.Context, string) {})
	sm.RegisterEventSource(sess.ID, blockUntilCancelled)

	attached, ok := sm.runtimeSessions.Load(sess.ID)
	require.True(t, ok)

	// Park the snapshot on its modelSwitch lock after it has taken the idle
	// streaming guard, so the detach below deterministically overlaps it.
	attached.modelSwitch.Lock()
	var releaseOnce sync.Once
	releaseSnapshot := func() { releaseOnce.Do(attached.modelSwitch.Unlock) }
	t.Cleanup(releaseSnapshot)

	snapshotErr := make(chan error, 1)
	go func() {
		_, err := sm.GetSessionSnapshot(ctx, sess.ID)
		snapshotErr <- err
	}()

	// Wait until the snapshot owns the guard. A failed TryLock means someone
	// holds it, and the parked snapshot is the only holder here.
	require.Eventually(t, func() bool {
		if attached.streaming.TryLock() {
			attached.streaming.Unlock()
			return false
		}
		return true
	}, 10*time.Second, time.Millisecond, "the idle snapshot must take the streaming guard")

	// Closing the tab now cannot finish: the guard is held by the snapshot, not
	// by a stream that would release it and retry the teardown.
	attachment.Detach()
	_, stillAttached := sm.runtimeSessions.Load(sess.ID)
	require.True(t, stillAttached, "teardown must wait for the snapshot's guard")
	require.Len(t, sm.GetActiveSessions(), 1, "the closing attachment stays registered while the snapshot holds its guard")

	// Releasing the snapshot guard completes the pending teardown.
	releaseSnapshot()
	require.NoError(t, <-snapshotErr)
	require.Eventually(t, func() bool {
		_, attached := sm.runtimeSessions.Load(sess.ID)
		return !attached
	}, 10*time.Second, time.Millisecond, "the snapshot's release must finish the pending detach")
	assert.Empty(t, sm.GetActiveSessions(), "a closed idle tab must not stay in /api/sessions?active=true")
}

// TestDetachRuntime_StaleCleanupLeavesReplacementUsable covers the cleanup that
// races a same-ID reattach: a detach for the old attachment must not remove the
// replacement or clear its injector, key cache, event log or recall handler.
func TestDetachRuntime_StaleCleanupLeavesReplacementUsable(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	sm, sess := newDetachTestManager(t)
	oldRT := &recallRuntime{fakeRuntime: &fakeRuntime{}}
	oldAttachment := sm.AttachRuntime(ctx, sess.ID, oldRT, sess)

	// The same session ID is attached again, replacing the first attachment.
	// Reuse the same runtime instance on purpose: a stale detach used to clear
	// whatever recall handler the runtime has installed, including the
	// replacement's one.
	newAttachment := sm.AttachRuntime(ctx, sess.ID, oldRT, sess)
	sm.RegisterFollowUpInjector(sess.ID, func(context.Context, string) {})
	sm.RegisterEventSource(sess.ID, blockUntilCancelled)
	require.NotNil(t, oldRT.handler)

	// Late cleanup for the replaced attachment.
	oldAttachment.Detach()

	assert.NotNil(t, oldRT.handler, "stale cleanup must not clear the replacement's recall handler")
	assert.True(t, sm.HasEventSource(sess.ID), "stale cleanup must not drop the replacement's event log")
	_, ok := sm.followUpInjectors.Load(sess.ID)
	assert.True(t, ok, "stale cleanup must not drop the replacement's follow-up injector")
	require.Len(t, sm.GetActiveSessions(), 1)

	// The replacement is still usable and is the one that detach removes.
	require.NoError(t, sm.AddMessage(ctx, sess.ID, session.UserMessage("still editable")))
	newAttachment.Detach()
	assert.Empty(t, sm.GetActiveSessions())
}

// TestDetachRuntime_PendingTeardownDoesNotTearDownReplacement covers the other
// interleaving: the old attachment detaches while its stream is still running,
// a replacement is attached for the same ID, and only then does the old stream
// stop. Finishing the old detach must leave the replacement untouched.
func TestDetachRuntime_PendingTeardownDoesNotTearDownReplacement(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	sm, sess := newDetachTestManager(t)
	oldRT := &recallRuntime{fakeRuntime: &fakeRuntime{}}
	oldAttachment := sm.AttachRuntime(ctx, sess.ID, oldRT, sess)

	oldAttachment.Lock()   // old stream is running
	oldAttachment.Detach() // cleanup arrives while the stream drains

	// A reopened tab reattaches the same session ID before the old stream ends.
	newRT := &recallRuntime{fakeRuntime: &fakeRuntime{}}
	newAttachment := sm.AttachRuntime(ctx, sess.ID, newRT, sess)
	sm.RegisterFollowUpInjector(sess.ID, func(context.Context, string) {})
	sm.RegisterEventSource(sess.ID, blockUntilCancelled)
	require.NotNil(t, newRT.handler)

	oldAttachment.Unlock() // old stream ends, finishing the pending detach

	assert.NotNil(t, newRT.handler, "finishing a stale detach must not clear the replacement's recall handler")
	assert.True(t, sm.HasEventSource(sess.ID))
	_, ok := sm.followUpInjectors.Load(sess.ID)
	assert.True(t, ok)
	require.Len(t, sm.GetActiveSessions(), 1)
	require.NoError(t, sm.AddMessage(ctx, sess.ID, session.UserMessage("still editable")))

	newAttachment.Detach()
	assert.Empty(t, sm.GetActiveSessions())
}

// TestDetachRuntime_ReattachContinuesSSECursor is the should-fix regression for
// stale SSE cursors: a subscriber that disconnects before session_exited and
// reconnects after the same session ID was reattached must keep a valid cursor,
// so it sees the replacement's startup events instead of silently filtering
// them out (and must not need a reset because of the reattach).
func TestDetachRuntime_ReattachContinuesSSECursor(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	sm, sess := newDetachTestManager(t)
	rt := &recallRuntime{fakeRuntime: &fakeRuntime{}}

	first := sm.AttachRuntime(ctx, sess.ID, rt, sess)
	sm.RegisterEventSource(sess.ID, func(ctx context.Context, send func(any)) {
		send("startup-1")
		<-ctx.Done()
	})

	var cursor uint64
	require.Eventually(t, func() bool {
		seq, ok := sm.LastEventSeq(sess.ID)
		cursor = seq
		return ok && seq > 0
	}, time.Second, 5*time.Millisecond)

	first.Detach()
	require.False(t, sm.HasEventSource(sess.ID))

	second := sm.AttachRuntime(ctx, sess.ID, rt, sess)
	sm.RegisterEventSource(sess.ID, func(ctx context.Context, send func(any)) {
		send("startup-2")
		<-ctx.Done()
	})
	require.Eventually(t, func() bool {
		seq, ok := sm.LastEventSeq(sess.ID)
		return ok && seq == cursor+1
	}, time.Second, 5*time.Millisecond, "a reattached session must continue the event sequence")

	// The cursor from the old log replays the replacement's event without a gap.
	streamCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	var seqs []uint64
	require.True(t, sm.StreamEvents(streamCtx, sess.ID, &cursor, func(seq uint64, _ any) {
		seqs = append(seqs, seq)
	}))
	require.Equal(t, []uint64{cursor + 1}, seqs)
	second.Detach()
}

// gatedUpdateStore holds the first UpdateSession open until release is closed;
// later writes go straight through.
type gatedUpdateStore struct {
	session.Store

	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (s *gatedUpdateStore) UpdateSession(ctx context.Context, sess *session.Session) error {
	gated := false
	s.once.Do(func() { gated = true })
	if gated {
		close(s.entered)
		<-s.release
	}
	return s.Store.UpdateSession(ctx, sess)
}

// TestDetachRuntime_WaitsForInFlightMetadataWrite checks that a detach does not
// make the session look inactive while a metadata write that started before it
// is still persisting: a later update would then take the stored-session path
// and be overwritten by the in-flight one.
func TestDetachRuntime_WaitsForInFlightMetadataWrite(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := &gatedUpdateStore{
		Store:   session.NewInMemorySessionStore(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	attachment := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess)

	updated := make(chan error, 1)
	go func() { updated <- sm.UpdateSessionTitle(ctx, sess.ID, "old") }()
	<-store.entered

	detached := make(chan struct{})
	go func() {
		attachment.Detach()
		close(detached)
	}()

	assert.Never(t, func() bool {
		_, ok := sm.runtimeSessions.Load(sess.ID)
		return !ok
	}, 100*time.Millisecond, 10*time.Millisecond, "the session must stay registered until the write is persisted")

	close(store.release)
	require.NoError(t, <-updated)
	<-detached
	require.Eventually(t, func() bool {
		_, ok := sm.runtimeSessions.Load(sess.ID)
		return !ok
	}, 10*time.Second, time.Millisecond, "the teardown must finish once the write is persisted")
}

// TestDetachRuntime_ReattachWaitsForInFlightMetadataWrite checks that a same-ID
// reattachment does not let a newer write persist before a write that started
// on the detached attachment: the older write would then overwrite it.
func TestDetachRuntime_ReattachWaitsForInFlightMetadataWrite(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := &gatedUpdateStore{
		Store:   session.NewInMemorySessionStore(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	attachment := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess)

	oldWrite := make(chan error, 1)
	go func() { oldWrite <- sm.UpdateSessionTitle(ctx, sess.ID, "old") }()
	<-store.entered

	attachment.Detach()
	replacement := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess.Clone())

	newWrite := make(chan error, 1)
	go func() { newWrite <- sm.UpdateSessionTitle(ctx, sess.ID, "new") }()
	assert.Never(t, func() bool { return len(newWrite) > 0 }, 100*time.Millisecond, 10*time.Millisecond,
		"a write on the replacement must wait for the detached attachment's write")

	// Other session IDs are not held behind the drain.
	other := session.New()
	require.NoError(t, store.AddSession(ctx, other))
	otherAttachment := sm.AttachRuntime(ctx, other.ID, &fakeRuntime{}, other)
	require.NoError(t, sm.UpdateSessionTitle(ctx, other.ID, "other"))
	otherAttachment.Detach()

	close(store.release)
	require.NoError(t, <-oldWrite)
	require.NoError(t, <-newWrite)

	stored, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Equal(t, "new", stored.Title, "the newer title must survive")

	replacement.Detach()
}

// TestDetachRuntime_ReattachPreservesDrainedMetadataFields checks that a
// replacement whose session was cloned while an in-flight write on the old
// attachment was still persisting inherits the drained write's committed
// fields before persisting its own update on a different field.
func TestDetachRuntime_ReattachPreservesDrainedMetadataFields(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := &gatedUpdateStore{
		Store:   session.NewInMemorySessionStore(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	sess := session.New()
	sess.Title = "initial"
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	oldRT := newModelSwitchingRuntime(nil)
	attachment := sm.AttachRuntime(ctx, sess.ID, oldRT, sess)

	modelWrite := make(chan error, 1)
	go func() {
		_, _, err := sm.SetSessionAgentModel(ctx, sess.ID, "openai/gpt-5")
		modelWrite <- err
	}()
	<-store.entered

	attachment.Detach()
	replacementSess := sess.Clone()
	replacement := sm.AttachRuntime(ctx, sess.ID, newModelSwitchingRuntime(nil), replacementSess)

	titleWrite := make(chan error, 1)
	go func() { titleWrite <- sm.UpdateSessionTitle(ctx, sess.ID, "renamed") }()
	assert.Never(t, func() bool { return len(titleWrite) > 0 }, 100*time.Millisecond, 10*time.Millisecond,
		"the replacement write must wait for the drained model write")

	close(store.release)
	require.NoError(t, <-modelWrite)
	require.NoError(t, <-titleWrite)

	stored, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Equal(t, "renamed", stored.Title, "the replacement's title update must survive")
	override, ok := stored.AgentModelOverride("root")
	assert.True(t, ok, "the drained model override must survive in the store")
	assert.Equal(t, "openai/gpt-5", override)
	liveOverride, liveOK := replacementSess.AgentModelOverride("root")
	assert.True(t, liveOK, "the replacement's live session must also carry the drained override")
	assert.Equal(t, "openai/gpt-5", liveOverride)

	replacement.Detach()
}

// gatedDeleteStore holds the first DeleteSession open until release is closed.
type gatedDeleteStore struct {
	session.Store

	once    sync.Once
	entered chan struct{}
	release chan struct{}
	err     error
}

func (s *gatedDeleteStore) DeleteSession(ctx context.Context, id string) error {
	gated := false
	s.once.Do(func() { gated = true })
	if gated {
		close(s.entered)
		<-s.release
		if s.err != nil {
			return s.err
		}
	}
	return s.Store.DeleteSession(ctx, id)
}

// TestDetachRuntime_ReattachDuringDeleteRejectsQueuedUpdate checks that a
// same-ID reattach racing an in-flight DeleteSession carries the deletion
// result through the handoff: once DELETE removes the row, queued updates on
// the replacement are rejected and the row stays deleted.
func TestDetachRuntime_ReattachDuringDeleteRejectsQueuedUpdate(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := &gatedDeleteStore{
		Store:   session.NewInMemorySessionStore(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	// Untitled, so the queued direct turn would also start title generation.
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess)

	deleted := make(chan error, 1)
	go func() { deleted <- sm.DeleteSession(ctx, sess.ID) }()
	<-store.entered

	replacementSess := sess.Clone()
	replacementRT := &runStreamRecordingRuntime{fakeRuntime: &fakeRuntime{}, store: store}
	replacement := sm.AttachRuntime(ctx, sess.ID, replacementRT, replacementSess)
	titleGen := &gatedTitleGenerator{}
	directApp := app.New(ctx, replacementRT, replacementSess, app.WithStreamGuard(replacement), app.WithTitleGenerator(titleGen))
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	directApp.Run(runCtx, runCancel, "should not resurrect", nil)

	titleWrite := make(chan error, 1)
	go func() { titleWrite <- sm.UpdateSessionTitle(ctx, sess.ID, "resurrected") }()
	assert.Never(t, func() bool { return len(titleWrite) > 0 }, 100*time.Millisecond, 10*time.Millisecond,
		"a write on the replacement must wait for the in-flight delete")

	close(store.release)
	require.NoError(t, <-deleted)
	require.ErrorIs(t, <-titleWrite, ErrSessionNotRunning, "a successful delete must reject queued updates on the replacement")

	// Wait for the handoff to finish and verify the queued direct turn never
	// added a message, never started RunStream, and never resurrected the row.
	waitForHandoff(replacement)
	assert.Never(t, func() bool { return replacementRT.calls.Load() > 0 }, 100*time.Millisecond, 10*time.Millisecond,
		"a queued direct turn must not start after DELETE succeeds")
	assert.Empty(t, replacementSess.Messages, "a queued direct turn must not add messages to a deleted attachment")
	assert.Zero(t, titleGen.calls.Load(), "a queued direct turn must not generate a title for a deleted session")

	_, stillRegistered := sm.runtimeSessions.Load(sess.ID)
	assert.False(t, stillRegistered, "a deleted session's replacement must not stay registered")
	_, err := store.GetSession(ctx, sess.ID)
	require.Error(t, err, "the deleted session row must stay deleted")

	replacement.Detach()
}

// TestDetachRuntime_ReattachDuringFailedDeleteAllowsQueuedUpdate checks that
// when a racing DeleteSession fails to delete the store row, a same-ID
// replacement still becomes writable and commits queued updates.
func TestDetachRuntime_ReattachDuringFailedDeleteAllowsQueuedUpdate(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	deleteErr := errors.New("store delete failed")
	store := &gatedDeleteStore{
		Store:   session.NewInMemorySessionStore(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
		err:     deleteErr,
	}
	sess := session.New()
	sess.Title = "original"
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess)

	deleted := make(chan error, 1)
	go func() { deleted <- sm.DeleteSession(ctx, sess.ID) }()
	<-store.entered

	replacement := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess.Clone())

	titleWrite := make(chan error, 1)
	go func() { titleWrite <- sm.UpdateSessionTitle(ctx, sess.ID, "kept") }()
	assert.Never(t, func() bool { return len(titleWrite) > 0 }, 100*time.Millisecond, 10*time.Millisecond)

	close(store.release)
	require.ErrorIs(t, <-deleted, deleteErr)
	require.NoError(t, <-titleWrite)

	stored, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Equal(t, "kept", stored.Title)

	replacement.Detach()
}

// TestRuntimeAttachment_RegistrationsAreScopedToTheAttachment checks that a late
// registration from a detached view is dropped, and that a stale attachment
// cannot overwrite the registrations of a same-ID replacement.
func TestRuntimeAttachment_RegistrationsAreScopedToTheAttachment(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	sm, sess := newDetachTestManager(t)

	old := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess)
	old.Detach()
	old.RegisterEventSource(blockUntilCancelled)
	old.RegisterFollowUpInjector(func(context.Context, string) {})
	assert.False(t, sm.HasEventSource(sess.ID), "a detached attachment must not register an event source")
	_, ok := sm.followUpInjectors.Load(sess.ID)
	assert.False(t, ok, "a detached attachment must not register a follow-up injector")

	replacement := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess)
	var delivered []string
	replacement.RegisterEventSource(blockUntilCancelled)
	replacement.RegisterFollowUpInjector(func(context.Context, string) { delivered = append(delivered, "replacement") })
	want, ok := sm.eventLogs.Load(sess.ID)
	require.True(t, ok)

	old.RegisterEventSource(blockUntilCancelled)
	old.RegisterFollowUpInjector(func(context.Context, string) { delivered = append(delivered, "old") })

	got, ok := sm.eventLogs.Load(sess.ID)
	require.True(t, ok)
	assert.Same(t, want, got, "a stale attachment must not replace the event source")
	inject, ok := sm.followUpInjectors.Load(sess.ID)
	require.True(t, ok)
	inject(ctx, "hi")
	assert.Equal(t, []string{"replacement"}, delivered)
	replacement.Detach()
}

// hookRecallRuntime runs onAttach while AttachRuntime is publishing it.
type hookRecallRuntime struct {
	*modelSwitchingRuntime

	onAttach func()
}

func (r *hookRecallRuntime) SetRecallHandler(handler runtime.RecallHandler) {
	if handler != nil {
		r.onAttach()
	}
}

// TestDetachRuntime_ReattachKeepsWriteFinishingDuringAttach checks that a write
// on the detached attachment which finishes after the replacement is published,
// but before AttachRuntime returns, is not dropped from the handoff.
func TestDetachRuntime_ReattachKeepsWriteFinishingDuringAttach(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := &gatedUpdateStore{
		Store:   session.NewInMemorySessionStore(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	attachment := sm.AttachRuntime(ctx, sess.ID, newModelSwitchingRuntime(nil), sess)

	modelWrite := make(chan error, 1)
	go func() {
		_, _, err := sm.SetSessionAgentModel(ctx, sess.ID, "openai/gpt-5")
		modelWrite <- err
	}()
	<-store.entered
	attachment.Detach()

	rt := &hookRecallRuntime{modelSwitchingRuntime: newModelSwitchingRuntime(nil)}
	rt.onAttach = func() {
		close(store.release)
		assert.NoError(t, <-modelWrite)
	}
	replacement := sm.AttachRuntime(ctx, sess.ID, rt, sess.Clone())
	require.NoError(t, sm.UpdateSessionTitle(ctx, sess.ID, "renamed"))

	stored, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	override, ok := stored.AgentModelOverride("root")
	assert.True(t, ok, "the committed model override must survive the handoff")
	assert.Equal(t, "openai/gpt-5", override)

	replacement.Detach()
}

// TestDetachRuntime_ReattachAfterStoreDeleteIsDeleted checks the DELETE, detach,
// reattach order inside the gap between the store delete and the teardown.
func TestDetachRuntime_ReattachAfterStoreDeleteIsDeleted(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := session.NewInMemorySessionStore()
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	attachment := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess)

	sm.afterStoreDelete = func() {
		attachment.Detach()
		replacement := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess.Clone())
		require.ErrorIs(t, sm.UpdateSessionTitle(ctx, sess.ID, "resurrected"), ErrSessionNotRunning)
		replacement.Detach()
	}
	require.NoError(t, sm.DeleteSession(ctx, sess.ID))

	_, stillRegistered := sm.runtimeSessions.Load(sess.ID)
	assert.False(t, stillRegistered)
	_, err := store.GetSession(ctx, sess.ID)
	require.Error(t, err, "the deleted session row must stay deleted")
}

// switchingAgentRuntime reports a different current agent after the first read,
// like a selection change in the attached TUI during run setup.
type switchingAgentRuntime struct {
	*modelSwitchingRuntime

	reads atomic.Int32
}

func (r *switchingAgentRuntime) CurrentAgentName(context.Context) string {
	if r.reads.Add(1) == 1 {
		return "root"
	}
	return "other"
}

// TestRunSession_ModelOverrideUsesOneAgent checks that the agent a run applies
// its model override to is the one a same-ID handoff replays it onto.
func TestRunSession_ModelOverrideUsesOneAgent(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := session.NewInMemorySessionStore()
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	rt := &switchingAgentRuntime{modelSwitchingRuntime: newModelSwitchingRuntime(nil)}
	attachment := sm.AttachRuntime(ctx, sess.ID, rt, sess)

	events, err := sm.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: "hi"}}, "openai/new")
	require.NoError(t, err)
	for range events {
	}

	override, ok := sess.AgentModelOverride("root")
	assert.True(t, ok, "the override must be applied to the agent captured for the run")
	assert.Equal(t, "openai/new", override)
	_, ok = sess.AgentModelOverride("other")
	assert.False(t, ok)

	attachment.Detach()
}

// TestDetachRuntime_FailedDeleteRetryRemovesAttachment checks that a failed
// DELETE's finishDetach still removes the closed attachment when it runs
// while the detach drain holds streaming across the deleteInFlight gap.
func TestDetachRuntime_FailedDeleteRetryRemovesAttachment(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := session.NewInMemorySessionStore()
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	attachment := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess)
	rs := attachment.rs

	sm.mux.Lock()
	rs.closing.Store(true)
	rs.deleteInFlight = 1
	sm.mux.Unlock()

	retried := false
	sm.onDetachDeleteSkip = func() {
		retried = true
		sm.mux.Lock()
		rs.deleteInFlight = 0
		sm.mux.Unlock()
		// The failed delete's callback: it runs once, so it must be able to
		// finish the teardown on its own.
		sm.finishDetach(sess.ID, rs)
		_, stillRegistered := sm.runtimeSessions.Load(sess.ID)
		assert.False(t, stillRegistered, "a failed delete must not leave the closed attachment registered")
	}
	sm.finishDetach(sess.ID, rs)
	assert.True(t, retried)
}

// TestDetachRuntime_ReattachKeepsWriteFinishedBeforeAttach checks that a model
// write which commits after the replacement is cloned, but before AttachRuntime
// sets handoffWaiting, is still on the session the next rename persists.
func TestDetachRuntime_ReattachKeepsWriteFinishedBeforeAttach(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := &gatedUpdateStore{
		Store:   session.NewInMemorySessionStore(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	oldRT := newModelSwitchingRuntime(nil)
	attachment := sm.AttachRuntime(ctx, sess.ID, oldRT, sess)
	// Hold the stream guard so Detach cannot drop the entry before reattach.
	attachment.Lock()

	modelWrite := make(chan error, 1)
	go func() {
		_, _, err := sm.SetSessionAgentModel(ctx, sess.ID, "openai/gpt-5")
		modelWrite <- err
	}()
	<-store.entered

	attachment.Detach()
	clone := sess.Clone()
	close(store.release)
	require.NoError(t, <-modelWrite)

	newRT := newModelSwitchingRuntime(nil)
	replacement := sm.AttachRuntime(ctx, sess.ID, newRT, clone)
	attachment.Unlock()
	require.NoError(t, sm.UpdateSessionTitle(ctx, sess.ID, "renamed"))

	stored, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	override, ok := stored.AgentModelOverride("root")
	assert.True(t, ok, "a model write that finished before attach must survive the rename")
	assert.Equal(t, "openai/gpt-5", override)
	got, has := newRT.agentModel("root")
	assert.True(t, has, "the replacement runtime must run with the inherited override")
	assert.Equal(t, "openai/gpt-5", got)

	replacement.Detach()
}

// TestDetachRuntime_ReattachClearsInheritedRuntimeModel checks that a clear
// committed before attach is applied to the replacement runtime, not only the
// session clone.
func TestDetachRuntime_ReattachClearsInheritedRuntimeModel(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := &gatedUpdateStore{
		Store:   session.NewInMemorySessionStore(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	sess := session.New()
	sess.SetAgentModelOverride("root", "openai/gpt-5")
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	oldRT := newModelSwitchingRuntime(nil)
	require.NoError(t, oldRT.SetAgentModel(ctx, "root", "openai/gpt-5"))
	attachment := sm.AttachRuntime(ctx, sess.ID, oldRT, sess)
	attachment.Lock()

	clearWrite := make(chan error, 1)
	go func() {
		_, _, err := sm.SetSessionAgentModel(ctx, sess.ID, "")
		clearWrite <- err
	}()
	<-store.entered

	attachment.Detach()
	clone := sess.Clone()
	newRT := newModelSwitchingRuntime(nil)
	require.NoError(t, newRT.SetAgentModel(ctx, "root", "openai/gpt-5"))
	close(store.release)
	require.NoError(t, <-clearWrite)

	replacement := sm.AttachRuntime(ctx, sess.ID, newRT, clone)
	attachment.Unlock()
	require.NoError(t, sm.UpdateSessionTitle(ctx, sess.ID, "renamed"))

	_, ok := clone.AgentModelOverride("root")
	assert.False(t, ok, "the cleared override must not stay on the replacement session")
	_, has := newRT.agentModel("root")
	assert.False(t, has, "the replacement runtime must not keep the cleared model")

	replacement.Detach()
}

// TestDetachRuntime_ReattachKeepsUsageAcrossRename checks that token counts and
// cost committed by an end-of-turn save survive a replacement that was loaded
// from the store while that save was still in flight.
func TestDetachRuntime_ReattachKeepsUsageAcrossRename(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := &gatedUpdateStore{
		Store:   session.NewInMemorySessionStore(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	sess := session.New()
	sess.SetTokensAndCost(1, 1, 0.1)
	require.NoError(t, store.AddSession(ctx, sess))
	require.NoError(t, store.Store.UpdateSession(ctx, sess))
	sess.SetTokensAndCost(10, 20, 0.5)

	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	attachment := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess)

	persisted := make(chan error, 1)
	go func() {
		persisted <- sm.persistActiveSession(ctx, sess.ID, attachment.rs, sess)
	}()
	<-store.entered

	attachment.Detach()
	loaded, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), loaded.InputTokens)

	replacement := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, loaded)
	close(store.release)
	require.NoError(t, <-persisted)
	require.NoError(t, sm.UpdateSessionTitle(ctx, sess.ID, "renamed"))

	stored, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Equal(t, "renamed", stored.Title)
	assert.Equal(t, int64(10), stored.InputTokens, "the rename must not restore the pre-save token count")
	assert.Equal(t, int64(20), stored.OutputTokens)
	assert.InDelta(t, 0.5, stored.Cost, 1e-9)

	replacement.Detach()
}

// TestFinishDetach_CoalescesModelSwitchDrains checks that probes taken while a
// metadata write holds modelSwitch share one drain goroutine.
func TestFinishDetach_CoalescesModelSwitchDrains(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := &gatedUpdateStore{
		Store:   session.NewInMemorySessionStore(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	attachment := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess)

	var drains atomic.Int32
	sm.onDetachDrain = func() { drains.Add(1) }

	updated := make(chan error, 1)
	go func() { updated <- sm.UpdateSessionTitle(ctx, sess.ID, "held") }()
	<-store.entered

	attachment.Detach()
	for range 20 {
		sm.finishDetach(sess.ID, attachment.rs)
	}
	assert.Equal(t, int32(1), drains.Load(), "idle probes must not queue one drain goroutine each")

	close(store.release)
	require.NoError(t, <-updated)
	require.Eventually(t, func() bool {
		_, ok := sm.runtimeSessions.Load(sess.ID)
		return !ok
	}, 10*time.Second, time.Millisecond, "the single drain must still remove the attachment")
}

// TestDetachRuntime_ReattachLockWaitsForHandoff checks that a direct run, which
// only takes the attachment's stream guard, cannot start its first turn before
// the replacement runtime has the inherited model.
func TestDetachRuntime_ReattachLockWaitsForHandoff(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := &gatedUpdateStore{
		Store:   session.NewInMemorySessionStore(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	attachment := sm.AttachRuntime(ctx, sess.ID, newModelSwitchingRuntime(nil), sess)
	attachment.Lock()

	modelWrite := make(chan error, 1)
	go func() {
		_, _, err := sm.SetSessionAgentModel(ctx, sess.ID, "openai/gpt-5")
		modelWrite <- err
	}()
	<-store.entered

	attachment.Detach()
	newRT := newModelSwitchingRuntime(nil)
	replacement := sm.AttachRuntime(ctx, sess.ID, newRT, sess.Clone())

	firstTurnModel := make(chan string, 1)
	go func() {
		replacement.Lock()
		defer replacement.Unlock()
		model, _ := newRT.agentModel("root")
		firstTurnModel <- model
	}()
	select {
	case model := <-firstTurnModel:
		t.Fatalf("the run started before the handoff finished, with model %q", model)
	case <-time.After(100 * time.Millisecond):
	}

	close(store.release)
	require.NoError(t, <-modelWrite)
	assert.Equal(t, "openai/gpt-5", <-firstTurnModel)

	attachment.Unlock()
	replacement.Detach()
}

// gatedFailingStore holds the first UpdateSession open until release is closed
// and then fails it; later writes go straight through.
type gatedFailingStore struct {
	session.Store

	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (s *gatedFailingStore) UpdateSession(ctx context.Context, sess *session.Session) error {
	gated := false
	s.once.Do(func() { gated = true })
	if gated {
		close(s.entered)
		<-s.release
		return errors.New("synthetic store failure")
	}
	return s.Store.UpdateSession(ctx, sess)
}

// TestDetachRuntime_ReattachDropsRejectedMutations checks that a metadata write
// which fails while a same-ID replacement is waiting for it is not carried over,
// neither to the replacement's session nor to the store by its next write.
func TestDetachRuntime_ReattachDropsRejectedMutations(t *testing.T) {
	t.Parallel()

	for name, mutate := range map[string]func(context.Context, *SessionManager, string) error{
		"permissions": func(ctx context.Context, sm *SessionManager, id string) error {
			return sm.UpdateSessionPermissions(ctx, id, &session.PermissionsConfig{Allow: []string{"shell"}})
		},
		"safety policy": func(ctx context.Context, sm *SessionManager, id string) error {
			return sm.SetSessionSafetyPolicy(ctx, id, session.SafetyPolicyAutonomous)
		},
		"title": func(ctx context.Context, sm *SessionManager, id string) error {
			return sm.UpdateSessionTitle(ctx, id, "rejected")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			store := &gatedFailingStore{
				Store:   session.NewInMemorySessionStore(),
				entered: make(chan struct{}),
				release: make(chan struct{}),
			}
			sess := session.New()
			require.NoError(t, store.AddSession(ctx, sess))
			sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
			attachment := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess)
			attachment.Lock()

			write := make(chan error, 1)
			go func() { write <- mutate(ctx, sm, sess.ID) }()
			<-store.entered

			attachment.Detach()
			clone := sess.Clone()
			replacement := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, clone)
			close(store.release)
			require.Error(t, <-write)

			// Lock returns once the handoff has finished.
			waitForHandoff(replacement)
			attachment.Unlock()

			assertUntouched := func(s *session.Session) {
				assert.Nil(t, s.Permissions)
				assert.Empty(t, s.GetSafetyPolicy())
				assert.False(t, s.ToolsApproved)
			}
			assertUntouched(clone)
			assert.NotEqual(t, "rejected", clone.TitleSnapshot())

			require.NoError(t, sm.UpdateSessionTitle(ctx, sess.ID, "renamed"))
			stored, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assertUntouched(stored)

			replacement.Detach()
		})
	}
}

// approvingResumeRuntime applies to sess the session-wide side effects that
// the tool dispatcher applies when it receives an approving resume.
type approvingResumeRuntime struct {
	*fakeRuntime

	sess    *session.Session
	resumed []runtime.ResumeType
}

func (r *approvingResumeRuntime) Resume(_ context.Context, req runtime.ResumeRequest) {
	r.resumed = append(r.resumed, req.Type)
	switch req.Type {
	case runtime.ResumeTypeApproveBalanced:
		r.sess.SetSafetyPolicy(session.SafetyPolicyBalanced)
	case runtime.ResumeTypeApproveAutonomous:
		r.sess.SetSafetyPolicy(session.SafetyPolicyAutonomous)
	case runtime.ResumeTypeApproveTool:
		r.sess.AppendPermissionAllow(req.ToolName)
	}
}

// TestDetachRuntime_ReattachIgnoresFailedResumeApproval checks that when
// ResumeSession's store persistence fails for approve-autonomous or
// approve-tool, the current tool decision still resumes without leaking the
// unpersisted approval onto a same-ID replacement or a later rename.
func TestDetachRuntime_ReattachIgnoresFailedResumeApproval(t *testing.T) {
	t.Parallel()

	for name, resume := range map[string]func(context.Context, *SessionManager, string) error{
		"approve-autonomous": func(ctx context.Context, sm *SessionManager, id string) error {
			return sm.ResumeSession(ctx, id, string(runtime.ResumeTypeApproveAutonomous), "", "")
		},
		"approve-tool": func(ctx context.Context, sm *SessionManager, id string) error {
			return sm.ResumeSession(ctx, id, string(runtime.ResumeTypeApproveTool), "", "shell")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			store := &gatedFailingStore{
				Store:   session.NewInMemorySessionStore(),
				entered: make(chan struct{}),
				release: make(chan struct{}),
			}
			sess := session.New()
			require.NoError(t, store.AddSession(ctx, sess))
			sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
			rt := &approvingResumeRuntime{fakeRuntime: &fakeRuntime{}, sess: sess}
			attachment := sm.AttachRuntime(ctx, sess.ID, rt, sess)
			attachment.Lock()

			resumed := make(chan error, 1)
			go func() { resumed <- resume(ctx, sm, sess.ID) }()
			<-store.entered

			attachment.Detach()
			clone := sess.Clone()
			replacement := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, clone)
			close(store.release)
			require.NoError(t, <-resumed)
			assert.Equal(t, []runtime.ResumeType{runtime.ResumeTypeApprove}, rt.resumed, "the pending call must still be approved")

			waitForHandoff(replacement)
			attachment.Unlock()

			assertUntouched := func(s *session.Session) {
				assert.Nil(t, s.Permissions)
				assert.Empty(t, s.GetSafetyPolicy())
				assert.False(t, s.ToolsApproved)
			}
			assertUntouched(clone)

			require.NoError(t, sm.UpdateSessionTitle(ctx, sess.ID, "renamed"))
			stored, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assertUntouched(stored)

			replacement.Detach()
		})
	}
}
