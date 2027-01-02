package runtime

import (
	"log/slog"
	"time"
)

// EventSink is the write side of the runtime's event stream. Methods
// that produce events accept an EventSink instead of a raw chan Event,
// decoupling event producers from the channel implementation.
//
// Implementations must be safe for concurrent use: multiple goroutines
// may call Emit simultaneously (e.g. tool-call handlers running in
// parallel).
type EventSink interface {
	// Emit delivers an event to the sink. The default implementation
	// preserves back-pressure: if the consumer is slow, Emit blocks
	// until the event can be delivered. Implementations must still be
	// panic-safe so a closed channel does not crash the caller.
	Emit(event Event)
}

// channelSink adapts a chan Event into an [EventSink]. Sends are
// blocking so back-pressure is preserved between producers and the
// consumer. Send-on-closed-channel panics are recovered and the event
// is dropped, since a closed channel signals that the consumer has
// gone away.
type channelSink struct {
	ch chan<- Event
}

// NewChannelSink returns an [EventSink] that writes to ch. This is the
// standard bridge between the runtime's EventSink-based internals and
// external callers that create raw event channels (e.g. app.go,
// tests).
func NewChannelSink(ch chan<- Event) EventSink {
	return &channelSink{ch: ch}
}

func (s *channelSink) Emit(e Event) {
	defer func() { recover() }() //nolint:errcheck // swallow send-on-closed-channel panic
	s.ch <- e
}

// nonBlockingChannelSink wraps an event channel with non-blocking
// semantics: if the buffer is full, the event is dropped instead of
// blocking the producer. Use this only from long-lived goroutines
// that may outlive the event channel (e.g. the RAG file watcher);
// regular runtime code should use the blocking [channelSink] so
// back-pressure is preserved.
type nonBlockingChannelSink struct {
	ch chan<- Event
}

// nonBlocking returns a non-blocking sink for sink. If sink wraps a
// channel directly, the result writes to that channel with a
// select-default; otherwise, sink is returned unchanged because
// non-channel sinks (notably [EventSinkFunc] used in tests) do not
// have an underlying buffer that can fill up.
func nonBlocking(sink EventSink) EventSink {
	if cs, ok := sink.(*channelSink); ok {
		return nonBlockingChannelSink{ch: cs.ch}
	}
	return sink
}

func (s nonBlockingChannelSink) Emit(e Event) {
	defer func() { recover() }() //nolint:errcheck // swallow send-on-closed-channel panic
	select {
	case s.ch <- e:
	default:
	}
}

// boundedChannelSink wraps an event channel with a bounded-blocking send:
// it waits up to wait for the consumer to accept the event, then drops it.
// Use this for turn-boundary events that a live, still-draining consumer
// must reliably receive, but that must not hang teardown indefinitely when
// the consumer has genuinely gone away (#3070, #4136). Regular runtime code
// should use the unbounded blocking [channelSink] instead, so ordinary
// back-pressure is preserved.
type boundedChannelSink struct {
	ch   chan<- Event
	wait time.Duration
}

// bounded returns a bounded-blocking sink for sink with the given deadline.
// If sink wraps a channel directly, the result writes to that channel with a
// timeout; otherwise, sink is returned unchanged because non-channel sinks
// (notably [EventSinkFunc] used in tests) do not have an underlying buffer
// that can fill up.
func bounded(sink EventSink, wait time.Duration) EventSink {
	if cs, ok := sink.(*channelSink); ok {
		return boundedChannelSink{ch: cs.ch, wait: wait}
	}
	return sink
}

func (s boundedChannelSink) Emit(e Event) {
	defer func() { recover() }() //nolint:errcheck // swallow send-on-closed-channel panic
	t := time.NewTimer(s.wait)
	defer t.Stop()
	select {
	case s.ch <- e:
	case <-t.C:
		slog.Warn("dropping event: consumer did not drain within the delivery deadline", "wait", s.wait)
	}
}

// EventSinkFunc adapts a plain function into an [EventSink], following
// the same adapter pattern as http.HandlerFunc. This is convenient for
// tests and one-off callbacks that don't need a full struct.
type EventSinkFunc func(Event)

func (f EventSinkFunc) Emit(e Event) { f(e) }

// streamDisplaySink stamps events produced by this run without changing
// the identity of replies forwarded from nested runs.
type streamDisplaySink struct {
	next EventSink
	id   string
}

func (s streamDisplaySink) Emit(e Event) {
	switch event := e.(type) {
	case *StreamStartedEvent:
		if event.StreamID == "" {
			stamped := *event
			stamped.StreamID = s.id
			e = &stamped
		}
	case *AgentChoiceEvent:
		if event.StreamID == "" {
			stamped := *event
			stamped.StreamID = s.id
			e = &stamped
		}
	case *AgentChoiceReasoningEvent:
		if event.StreamID == "" {
			stamped := *event
			stamped.StreamID = s.id
			e = &stamped
		}
	case *AgentChoiceReasoningResetEvent:
		if event.StreamID == "" {
			stamped := *event
			stamped.StreamID = s.id
			e = &stamped
		}
	case *MessageAddedEvent:
		if event.StreamID == "" {
			stamped := *event
			stamped.StreamID = s.id
			e = &stamped
		}
	}
	s.next.Emit(e)
}

// emitAccepted is needed only for owed budget notifications. A normal
// stream keeps its existing EventSink behavior and display stamping. Warnings
// have no display stamp, so unwrap that sink before checking the real handoff.
func emitAccepted(sink EventSink, warning *WarningEvent) (accepted bool) {
	switch s := sink.(type) {
	case *channelSink:
		defer func() { recover() }() //nolint:errcheck // a closed channel did not accept the warning
		s.ch <- warning
		return true
	case boundedChannelSink:
		defer func() { recover() }() //nolint:errcheck // a closed channel did not accept the warning
		timer := time.NewTimer(s.wait)
		defer timer.Stop()
		select {
		case s.ch <- warning:
			return true
		case <-timer.C:
			slog.Warn("dropping event: consumer did not drain within the delivery deadline", "wait", s.wait)
			return false
		}
	case streamDisplaySink:
		return emitAccepted(s.next, warning)
	default:
		sink.Emit(warning)
		return true
	}
}
