package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

type writeDeadliner interface {
	SetWriteDeadline(t time.Time) error
}

type readDeadliner interface {
	SetReadDeadline(t time.Time) error
}

type writeResult struct {
	n   int
	err error
}

type readResult struct {
	data []byte
	err  error
}

type writeGuard struct {
	done     <-chan struct{}
	deadline time.Time
	active   bool
}

// abortableReader wraps an io.Reader so a fatal outbound write failure can
// terminate the SDK's read loop (closing conn.Done()) even while stdin stays open.
type abortableReader struct {
	input io.Reader
	done  chan struct{}
	once  sync.Once

	mu  sync.Mutex
	err error
}

func newAbortableReader(input io.Reader) *abortableReader {
	return &abortableReader{
		input: input,
		done:  make(chan struct{}),
	}
}

func (r *abortableReader) abortErr() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

func (r *abortableReader) prepareDeadlineRead(dr readDeadliner) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return false, r.err
	}
	return dr.SetReadDeadline(time.Time{}) == nil, nil
}

func (r *abortableReader) abort(err error) {
	if err == nil {
		err = io.ErrClosedPipe
	}
	r.once.Do(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.err = err
		close(r.done)
		if dr, ok := r.input.(readDeadliner); ok {
			_ = dr.SetReadDeadline(time.Now())
		}
	})
}

func (r *abortableReader) Read(p []byte) (int, error) {
	if err := r.abortErr(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if dr, ok := r.input.(readDeadliner); ok {
		useDeadline, abortErr := r.prepareDeadlineRead(dr)
		if abortErr != nil {
			return 0, abortErr
		}
		if useDeadline {
			n, err := r.input.Read(p)
			if abortErr := r.abortErr(); abortErr != nil {
				return 0, abortErr
			}
			return n, err
		}
	}
	buf := make([]byte, len(p))
	resCh := make(chan readResult, 1)
	go func() {
		n, err := r.input.Read(buf)
		resCh <- readResult{data: buf[:n], err: err}
	}()
	select {
	case res := <-resCh:
		n := copy(p, res.data)
		return n, res.err
	case <-r.done:
		return 0, r.abortErr()
	}
}

// boundedWriter enforces context cancellation and write deadlines on outbound
// compaction markers — including when an earlier non-marker frame is stalled
// holding the SDK's connection write mutex — so a stalled client cannot hold
// a session turn token or the connection write mutex indefinitely.
type boundedWriter struct {
	output   io.Writer
	slot     chan struct{}
	failedCh chan struct{}
	onFail   func(error)

	mu        sync.Mutex
	busy      bool
	slotCh    chan struct{} // closed and replaced under mu whenever a write enters slot
	guards    map[string]writeGuard
	failedErr error
}

func newBoundedWriter(output io.Writer, onFail func(error)) *boundedWriter {
	return &boundedWriter{
		output:   output,
		slot:     make(chan struct{}, 1),
		failedCh: make(chan struct{}),
		onFail:   onFail,
		slotCh:   make(chan struct{}),
	}
}

func (w *boundedWriter) enterSlot() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.busy = true
	close(w.slotCh)
	w.slotCh = make(chan struct{})
}

func (w *boundedWriter) releaseSlot() {
	w.mu.Lock()
	w.busy = false
	w.mu.Unlock()
	<-w.slot
}

func (w *boundedWriter) busyOrSubscribe() (bool, <-chan struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.busy {
		return true, nil
	}
	return false, w.slotCh
}

func (w *boundedWriter) hasGuards() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.guards) > 0
}

func (w *boundedWriter) failed() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failedErr
}

func (w *boundedWriter) recordFailure(err error) func(error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failedErr != nil {
		return nil
	}
	w.failedErr = err
	close(w.failedCh)
	return w.onFail
}

func (w *boundedWriter) markFailed(err error) {
	if err == nil {
		err = io.ErrClosedPipe
	}
	if onFail := w.recordFailure(err); onFail != nil {
		onFail(err)
	}
}

func (w *boundedWriter) registerGuard(compactionID string, done <-chan struct{}, deadline time.Time) func() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.guards == nil {
		w.guards = make(map[string]writeGuard)
	}
	w.guards[compactionID] = writeGuard{done: done, deadline: deadline}
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.guards, compactionID)
	}
}

func (w *boundedWriter) isGuardActive(compactionID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	g, ok := w.guards[compactionID]
	return ok && g.active
}

// interruptWaiting breaks a stall when a guarded compaction marker's context
// expires before it can acquire the SDK's connection write mutex (for example
// because an earlier ordinary frame is stalled in output.Write or between two
// writes under writeMu). Keeps monitoring slot acquisition via broadcast until
// the send completes, enters Write, or a blocking write is interrupted; an idle
// writer is never failed.
func (w *boundedWriter) interruptWaiting(compactionID string, stop <-chan struct{}, finished *atomic.Bool, err error) {
	for {
		if finished.Load() || w.isGuardActive(compactionID) {
			return
		}
		busy, wait := w.busyOrSubscribe()
		if busy {
			w.markFailed(err)
			return
		}
		select {
		case <-stop:
			return
		case <-wait:
		}
	}
}

// interruptUntilDone breaks a stall when teardown cleanup (such as toolCalls.interrupt
// ahead of pending compaction markers) exceeds its deadline while another write
// holds or subsequently acquires the transport slot.
func (w *boundedWriter) interruptUntilDone(stop <-chan struct{}, finished *atomic.Bool, err error) {
	for {
		if finished.Load() {
			return
		}
		busy, wait := w.busyOrSubscribe()
		if busy {
			w.markFailed(err)
			return
		}
		select {
		case <-stop:
			return
		case <-wait:
		}
	}
}

func (w *boundedWriter) activateGuard(p []byte) (writeGuard, bool) {
	if !w.hasGuards() || !bytes.Contains(p, []byte(`"compaction_update"`)) {
		return writeGuard{}, false
	}
	var msg struct {
		Method string `json:"method"`
		Params struct {
			Update struct {
				Kind         string `json:"sessionUpdate"`
				CompactionID string `json:"compactionId"`
			} `json:"update"`
		} `json:"params"`
	}
	if json.Unmarshal(p, &msg) != nil || msg.Method != "session/update" || msg.Params.Update.Kind != "compaction_update" || msg.Params.Update.CompactionID == "" {
		return writeGuard{}, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	g, ok := w.guards[msg.Params.Update.CompactionID]
	if !ok {
		return writeGuard{}, false
	}
	g.active = true
	w.guards[msg.Params.Update.CompactionID] = g
	return g, true
}

func (w *boundedWriter) failIfPartial(n, want int, err error) error {
	if n > 0 && n < want {
		if err == nil {
			err = io.ErrShortWrite
		}
		w.markFailed(err)
	}
	return err
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	if err := w.failed(); err != nil {
		return 0, err
	}

	guard, guarded := w.activateGuard(p)
	if !guarded {
		return w.writeInterruptible(p, time.Time{}, nil, nil, false)
	}

	guardErr := func() error {
		if !guard.deadline.IsZero() && time.Until(guard.deadline) <= 0 {
			return context.DeadlineExceeded
		}
		return context.Canceled
	}
	return w.writeInterruptible(p, guard.deadline, guard.done, guardErr, true)
}

func (w *boundedWriter) writeInterruptible(p []byte, deadline time.Time, stop <-chan struct{}, stopErr func() error, failOnStop bool) (int, error) {
	if stop != nil {
		select {
		case <-stop:
			return 0, stopErr()
		default:
		}
	}

	select {
	case w.slot <- struct{}{}:
		w.enterSlot()
	case <-w.failedCh:
		return 0, w.failed()
	case <-stop:
		return 0, stopErr()
	}

	if err := w.failed(); err != nil {
		w.releaseSlot()
		return 0, err
	}

	if dw, ok := w.output.(writeDeadliner); ok {
		if err := dw.SetWriteDeadline(deadline); err == nil {
			defer w.releaseSlot()
			stopWatch := make(chan struct{})
			watchDone := make(chan struct{})
			go func() {
				defer close(watchDone)
				select {
				case <-stop:
					_ = dw.SetWriteDeadline(time.Now())
				case <-w.failedCh:
					_ = dw.SetWriteDeadline(time.Now())
				case <-stopWatch:
				}
			}()
			n, err := w.output.Write(p)
			close(stopWatch)
			<-watchDone
			_ = dw.SetWriteDeadline(time.Time{})
			return n, w.failIfPartial(n, len(p), err)
		}
	}

	payload := bytes.Clone(p)
	done := make(chan writeResult, 1)
	go func() {
		defer w.releaseSlot()
		n, err := w.output.Write(payload)
		done <- writeResult{n: n, err: err}
	}()

	select {
	case res := <-done:
		return res.n, w.failIfPartial(res.n, len(p), res.err)
	case <-w.failedCh:
		return 0, w.failed()
	case <-stop:
		err := stopErr()
		if failOnStop {
			// The underlying writer cannot be interrupted and still holds slot.
			// Fail the connection writer and abort the reader so the peer observes
			// termination and subsequent writes return promptly without blocking under writeMu.
			w.markFailed(err)
		}
		return 0, err
	}
}
