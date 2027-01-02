package server

import (
	"context"
	"sync"

	"github.com/docker/docker-agent/pkg/concurrent"
)

// pumpedEventLog couples an [eventLog] with the goroutine (the pump) that
// feeds it from a registered [EventSource]. cancel stops the pump; the log
// keeps buffering events for the session's lifetime so reconnecting clients
// can replay.
type pumpedEventLog struct {
	log    *eventLog
	cancel context.CancelFunc

	// lazy marks a log created on demand by ensure: ring buffer only, no pump
	// goroutine. register adopts such a log instead of clobbering it.
	lazy bool
}

// eventLogRegistry owns the per-session [pumpedEventLog] lifecycle: on-demand
// creation, [EventSource] attachment and pumping, detach with sequence
// continuity, and tombstoned teardown on session deletion.
//
// Lock ordering: mu is a leaf lock. [SessionManager.mux] may be held when
// calling into eventLogRegistry (e.g. drop during finishSessionDeletion or
// detach during attachment teardown), never the reverse — ensure runs on
// runtime goroutines via elicitation-sink callbacks and must never acquire
// SessionManager.mux. Reads of logs stay lock-free.
type eventLogRegistry struct {
	logs *concurrent.Map[string, *pumpedEventLog]

	// mu serialises event-log lifecycle transitions (ensure, register, detach,
	// drop) together with lastSeqs. The deletion fact has its own leaf lock
	// so POST ownership can read it without ever taking a log lock.
	mu sync.Mutex

	// deleted tombstones the IDs of deleted sessions so a stale callback or
	// racing register cannot resurrect a log after deletion. Entries are
	// permanent: session IDs are never reused.
	deleted *concurrent.Map[string, struct{}]

	// lastSeqs remembers the last sequence number each session's detached
	// event log reached so a same-ID reattachment continues numbering instead
	// of restarting at zero. Guarded by mu; cleared on drop.
	lastSeqs map[string]uint64
}

func newEventLogRegistry() *eventLogRegistry {
	return &eventLogRegistry{
		logs:     concurrent.NewMap[string, *pumpedEventLog](),
		deleted:  concurrent.NewMap[string, struct{}](),
		lastSeqs: make(map[string]uint64),
	}
}

// register attaches src for sessionID and starts pumping its events into a
// per-session [eventLog]. A lazily-created log is adopted rather than replaced
// so buffered events, sequence numbers, and live subscribers survive.
// Registering for a tombstoned session is a no-op and never invokes src.
func (r *eventLogRegistry) register(sessionID string, src EventSource) bool {
	log, pumpCtx := r.attachLog(sessionID)
	if log == nil {
		return false
	}

	go func() {
		defer log.close("session ended")
		src(pumpCtx, log.append)
	}()
	return true
}

func (r *eventLogRegistry) attachLog(sessionID string) (*eventLog, context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, deleted := r.deleted.Load(sessionID); deleted {
		return nil, nil
	}
	var log *eventLog
	// Continue the sequence of the session's previous log so a reconnecting
	// client's cursor stays valid across same-ID reattachment.
	startSeq := r.lastSeqs[sessionID]
	if pe, ok := r.logs.Load(sessionID); ok {
		if pe.lazy {
			log = pe.log
		} else if seq := pe.log.lastSeq(); seq > startSeq {
			startSeq = seq
		}
	}
	if log == nil {
		log = newEventLogAt(defaultEventLogCapacity, startSeq)
	}
	pumpCtx, cancel := context.WithCancel(context.Background())
	r.logs.Store(sessionID, &pumpedEventLog{log: log, cancel: cancel})
	return log, pumpCtx
}

func (r *eventLogRegistry) has(sessionID string) bool {
	_, ok := r.logs.Load(sessionID)
	return ok
}

// ensure returns sessionID's [pumpedEventLog], lazily creating a bare ring
// buffer if none exists yet. Returns nil once sessionID has been dropped.
func (r *eventLogRegistry) ensure(sessionID string) *pumpedEventLog {
	if pe, ok := r.logs.Load(sessionID); ok {
		return pe
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, deleted := r.deleted.Load(sessionID); deleted {
		return nil
	}
	if pe, ok := r.logs.Load(sessionID); ok {
		return pe
	}
	log := newEventLogAt(defaultEventLogCapacity, r.lastSeqs[sessionID])
	pe := &pumpedEventLog{log: log, cancel: func() { log.close("session ended") }, lazy: true}
	r.logs.Store(sessionID, pe)
	return pe
}

// drop tombstones sessionID, clears its saved sequence number, and tears down
// any active log.
func (r *eventLogRegistry) drop(sessionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deleted.Store(sessionID, struct{}{})
	delete(r.lastSeqs, sessionID)
	if pe, ok := r.logs.Load(sessionID); ok {
		pe.cancel()
		r.logs.Delete(sessionID)
	}
}

// detach removes sessionID's event log without tombstoning and records its
// last sequence number so a later same-ID reattach continues numbering.
func (r *eventLogRegistry) detach(sessionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if pe, ok := r.logs.Load(sessionID); ok {
		r.lastSeqs[sessionID] = pe.log.lastSeq()
		pe.cancel()
		r.logs.Delete(sessionID)
	}
}

func (r *eventLogRegistry) append(sessionID string, event any) {
	if pe := r.ensure(sessionID); pe != nil {
		pe.log.append(event)
	}
}

func (r *eventLogRegistry) appendIfExists(sessionID string, event any) {
	if pe, ok := r.logs.Load(sessionID); ok {
		pe.log.append(event)
	}
}

func (r *eventLogRegistry) lastSeq(sessionID string) (uint64, bool) {
	pe, ok := r.logs.Load(sessionID)
	if !ok {
		return 0, false
	}
	return pe.log.lastSeq(), true
}

func (r *eventLogRegistry) stream(ctx context.Context, sessionID string, since *uint64, send func(seq uint64, event any)) bool {
	pe, ok := r.logs.Load(sessionID)
	if !ok {
		return false
	}
	pe.log.stream(ctx, since, send)
	return true
}
