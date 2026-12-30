// Package tuitest is a black-box end-to-end harness for the docker-agent TUI.
//
// It drives the real top-level Bubble Tea model through a real tea.Program so
// that the full event path — keyboard input, the chat page, the runtime event
// stream, and the session supervisor that routes events back via
// program.Send — is exercised exactly as in production. The only thing it
// fakes is the terminal: the renderer is disabled and frames are captured on
// the program's message-loop goroutine when the driver requests them. Debug
// output captures every update for frame-by-frame inspection.
//
// The result is a fluent, Selenium-like DSL without Selenium's flakiness:
//
//	tuitest.New(t, model, 120, 40).
//	    Type("What's 2+2?").
//	    Enter().
//	    WaitFor(tuitest.Contains("4")).
//	    AssertGolden("basic_math")
//
// WaitFor checks the latest capture and requests new frames until a Matcher
// passes or a deadline elapses. Runtime events arrive asynchronously, so tests
// wait for visible outcomes.
package tuitest

import (
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/internal/ansiline"
)

// defaultWaitTimeout bounds WaitFor polling. Generous because cassette replay
// still streams chunk-by-chunk through the runtime.
const defaultWaitTimeout = 10 * time.Second

// pollInterval is the default time between polls.
const pollInterval = 5 * time.Millisecond

// Leave time for the message loop to process updates between expensive draws.
const renderBackoff = 4

// programStarter is the subset of *tea.Program the driver relies on. It lets
// tests inject a fake in the harness's own unit tests.
type programStarter interface {
	Run() (tea.Model, error)
	Send(msg tea.Msg)
	Quit()
	Wait()
}

// Driver drives a TUI model and exposes a fluent assertion API. Every method
// that advances state returns the Driver so calls can be chained. Assertion
// failures are reported through testing.TB and stop the test.
type Driver struct {
	tb        testing.TB
	program   programStarter
	capture   *captureModel
	frames    *frameStore
	sink      frameSink
	clipboard *clipboardStore

	waitTimeout time.Duration
	runDone     chan struct{}
}

// frameStore shares the latest ANSI-stripped frame with the test goroutine.
type frameStore struct {
	mu      sync.Mutex
	frame   string
	ready   bool
	working bool
}

func (s *frameStore) push(frame string, working bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frame = frame
	s.ready = true
	s.working = working
}

func (s *frameStore) idle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ready && !s.working
}

// latest returns the most recently captured frame, or "" if none yet.
func (s *frameStore) latest() string {
	frame, _ := s.latestCapture()
	return frame
}

func (s *frameStore) latestCapture() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frame, s.ready
}

// Option configures a Driver.
type Option func(*Driver)

// WithTimeout overrides the default WaitFor deadline.
func WithTimeout(d time.Duration) Option {
	return func(dr *Driver) { dr.waitTimeout = d }
}

// programReady is the interface the inner TUI model implements so the
// supervisor can route events back through the running program. tui.New's
// model satisfies it via SetProgram.
type programReady interface {
	SetProgram(p *tea.Program)
}

// resourceOwner is implemented by models that hold resources outliving the
// tea.Program (tui.New's model: the tui_state.db store, theme watcher,
// session supervisor). Quit alone does not release them — the model relies on
// context cancellation, which in tests races t.Cleanup. The driver closes them
// synchronously after the program stops so files under t.TempDir can be
// deleted, which Windows refuses while a handle is open.
type resourceOwner interface {
	Shutdown()
}

// New starts model in a real, renderer-less tea.Program and returns a Driver.
// width and height seed the initial window size. The program is stopped and
// awaited automatically via t.Cleanup, and a model implementing Shutdown has
// its resources released right after.
//
// model is typically the value returned by tui.New. If it implements
// SetProgram (as the docker-agent TUI does) the running program is wired into
// it so the session supervisor can deliver routed runtime events.
func New(tb testing.TB, model tea.Model, width, height int, opts ...Option) *Driver {
	tb.Helper()

	sink := newDebugSink(tb)
	clipboard, restoreClipboard := newClipboardStore()
	store := &frameStore{}
	capture := &captureModel{inner: model, frames: store, sink: sink}

	// WithoutRenderer: we never want the framework to touch a terminal. Frames
	// are captured in captureModel.Update instead, which is deterministic.
	// WithoutSignals/WithoutCatchPanics keep test output clean and let panics
	// surface to the test runner.
	p := tea.NewProgram(capture,
		tea.WithoutRenderer(),
		tea.WithOutput(io.Discard),
		tea.WithoutSignals(),
		tea.WithoutCatchPanics(),
		tea.WithInput(nil),
		tea.WithWindowSize(width, height),
	)

	if pr, ok := model.(programReady); ok {
		pr.SetProgram(p)
	}

	d := &Driver{
		tb:          tb,
		program:     p,
		capture:     capture,
		frames:      store,
		sink:        sink,
		clipboard:   clipboard,
		waitTimeout: defaultWaitTimeout,
		runDone:     make(chan struct{}),
	}
	for _, opt := range opts {
		opt(d)
	}

	// tuitest.New intentionally returns a running driver and registers cleanup with testing.TB.
	go func() { //rubocop:disable Lint/ConstructorPurity
		defer close(d.runDone)
		_, _ = p.Run()
	}()

	// A blocking Send guarantees Run() has started before we return, so later
	// sends are never dropped. The window size also flips the model to its
	// ready state.
	p.Send(tea.WindowSizeMsg{Width: width, Height: height})

	tb.Cleanup(func() {
		d.stop()
		if ro, ok := model.(resourceOwner); ok {
			ro.Shutdown()
		}
		restoreClipboard()
	})
	return d
}

// stop quits the program and waits for the run loop to return so background
// goroutines (supervisor subscriptions, streaming) are torn down before the
// test ends.
func (d *Driver) stop() {
	d.program.Quit()
	select {
	case <-d.runDone:
	case <-time.After(5 * time.Second):
		d.tb.Error("tuitest: program did not shut down within 5s")
	}
	if d.sink != nil {
		if err := d.sink.err(); err != nil {
			d.tb.Errorf("tuitest: debug frame output failed: %v", err)
		}
	}
}

// sendSync delivers a message and blocks until the program has processed it,
// so a following Assert observes the post-message frame rather than racing
// the program's goroutine. It relies on the message loop being FIFO: a
// barrier sent right after msg captures a frame after msg's Update. Separate
// messages let Bubble Tea handle window sizes and other special messages.
// Commands returned by msg complete asynchronously; use WaitFor for their effects.
func (d *Driver) sendSync(msg tea.Msg) {
	d.tb.Helper()

	d.program.Send(msg)
	if d.refresh(d.waitTimeout) {
		return
	}
	select {
	case <-d.runDone:
		// A message can quit the program before the barrier is processed.
	default:
		d.tb.Fatalf("tuitest: timed out after %s waiting for %T to be processed", d.waitTimeout, msg)
	}
}

func (d *Driver) refresh(timeout time.Duration) bool {
	if timeout <= 0 {
		return false
	}
	done := make(chan struct{})
	// Send can block behind an update or a render, so include it in the wait.
	go d.program.Send(syncMsg{done: done})
	select {
	case <-done:
		return true
	case <-d.runDone:
	case <-time.After(timeout):
	}
	return false
}

// Resize sends a new terminal size.
func (d *Driver) Resize(width, height int) *Driver {
	d.sendSync(tea.WindowSizeMsg{Width: width, Height: height})
	return d
}

// Type sends s to the model one key press at a time, mirroring real typing,
// and captures a single frame once all runes have been processed.
func (d *Driver) Type(s string) *Driver {
	d.tb.Helper()
	if s == "" {
		return d
	}

	done := make(chan struct{})
	cancel := make(chan struct{})
	// Send all runes and the final barrier from one goroutine so FIFO order is
	// preserved while the whole batch stays bounded by waitTimeout even if an
	// intermediate Update stalls.
	go func() {
		for _, r := range s {
			select {
			case <-d.runDone:
				return
			case <-cancel:
				return
			default:
			}
			d.program.Send(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
		select {
		case <-d.runDone:
			return
		case <-cancel:
			return
		default:
		}
		d.program.Send(syncMsg{done: done})
	}()

	timer := time.NewTimer(d.waitTimeout)
	defer timer.Stop()
	select {
	case <-done:
		return d
	case <-d.runDone:
		return d
	case <-timer.C:
		close(cancel)
		select {
		case <-d.runDone:
			// A key press can quit the program before the barrier is processed.
		default:
			d.tb.Fatalf("tuitest: timed out after %s waiting for Type(%q) to be processed", d.waitTimeout, s)
		}
	}
	return d
}

// Press sends a single key by its code (e.g. tea.KeyEnter, tea.KeyEsc) with
// optional modifiers.
func (d *Driver) Press(code rune, mods ...tea.KeyMod) *Driver {
	var mod tea.KeyMod
	for _, m := range mods {
		mod |= m
	}
	d.sendSync(tea.KeyPressMsg{Code: code, Mod: mod})
	return d
}

// Enter is shorthand for Press(tea.KeyEnter).
func (d *Driver) Enter() *Driver { return d.Press(tea.KeyEnter) }

// Send delivers an arbitrary message to the model. Useful for injecting
// runtime events or custom messages a scenario can't reach through the
// keyboard alone.
func (d *Driver) Send(msg tea.Msg) *Driver {
	d.sendSync(msg)
	return d
}

// Frame captures and returns the current ANSI-stripped frame.
func (d *Driver) Frame() string {
	d.tb.Helper()
	if !d.refresh(d.waitTimeout) {
		d.tb.Fatalf("tuitest: could not capture a frame within %s\n--- last frame ---\n%s", d.waitTimeout, d.frames.latest())
	}
	return d.frames.latest()
}

// WaitFor checks the latest captured frame before requesting new ones. On
// failure it prints the last frame.
func (d *Driver) WaitFor(m Matcher) *Driver {
	d.tb.Helper()
	return d.waitFor(m.describe(), func() bool {
		frame, captured := d.frames.latestCapture()
		return captured && m.match(frame)
	})
}

// WaitForIdle waits for the terminal progress indicator to clear. Wait for
// visible output first so the initial idle frame cannot satisfy the wait.
func (d *Driver) WaitForIdle() *Driver {
	d.tb.Helper()
	return d.waitFor("the terminal progress indicator to clear", d.frames.idle)
}

func (d *Driver) waitFor(description string, ready func() bool) *Driver {
	d.tb.Helper()

	deadline := time.Now().Add(d.waitTimeout)
	for {
		if ready() {
			return d
		}
		start := time.Now()
		refreshed := d.refresh(deadline.Sub(start))
		if ready() {
			return d
		}
		remaining := time.Until(deadline)
		if !refreshed || remaining <= 0 {
			break
		}
		// Reserve time for another observation near the deadline.
		time.Sleep(min(max(pollInterval, renderBackoff*time.Since(start)), remaining/2))
	}
	select {
	case <-d.runDone:
		d.tb.Fatalf("tuitest: program exited while waiting for %s\n--- last frame ---\n%s", description, d.frames.latest())
	default:
		d.tb.Fatalf("tuitest: timed out after %s waiting for %s\n--- last frame ---\n%s",
			d.waitTimeout, description, d.frames.latest())
	}
	return d
}

// WaitForStable blocks until the model has received no updates for quiet, then
// returns. Use it before AssertGolden so the snapshot is taken once streaming
// has settled. It still respects the overall wait timeout.
func (d *Driver) WaitForStable(quiet time.Duration) *Driver {
	d.tb.Helper()

	deadline := time.Now().Add(d.waitTimeout)
	last := d.capture.updates.Load()
	stableSince := time.Now()

	for time.Now().Before(deadline) {
		time.Sleep(pollInterval)
		if n := d.capture.updates.Load(); n != last {
			last = n
			stableSince = time.Now()
			continue
		}
		if time.Since(stableSince) >= quiet {
			return d
		}
	}
	return d
}

// Assert checks m against the current frame without polling for a match.
func (d *Driver) Assert(m Matcher) *Driver {
	d.tb.Helper()
	frame := d.Frame()
	if !m.match(frame) {
		d.tb.Fatalf("tuitest: assertion failed: %s\n--- frame ---\n%s",
			m.describe(), frame)
	}
	return d
}

// captureModel renders on the message-loop goroutine, where reading the inner
// model is safe. Only the update count and captured frame cross goroutines.
type captureModel struct {
	inner   tea.Model
	frames  *frameStore
	sink    frameSink
	dirty   bool
	updates atomic.Int64
}

func (c *captureModel) recordFrame() {
	view := c.inner.View()
	frame := ansiline.PlainFrame(view.Content)
	// Publish the frame after any debug output is available to the test.
	if c.sink != nil {
		c.sink.frame(frame)
	}
	c.frames.push(frame, view.ProgressBar != nil)
	c.dirty = false
}

func (c *captureModel) Init() tea.Cmd {
	cmd := c.inner.Init()
	c.dirty = true
	if c.sink != nil {
		c.recordFrame()
	}
	return cmd
}

// syncMsg requests a frame after any in-progress update has completed.
type syncMsg struct{ done chan struct{} }

func (c *captureModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if s, ok := msg.(syncMsg); ok {
		if c.dirty {
			c.recordFrame()
		}
		close(s.done)
		return c, nil
	}
	inner, cmd := c.inner.Update(msg)
	c.inner = inner
	c.updates.Add(1)
	c.dirty = true
	if c.sink != nil {
		c.recordFrame()
	}
	return c, cmd
}

func (c *captureModel) View() tea.View {
	// Bubble Tea calls View after each update even with a disabled renderer.
	return tea.View{}
}
