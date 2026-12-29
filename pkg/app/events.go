package app

import (
	"context"
	"log/slog"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/eventmerge"
)

const subscriberBufferSize = 1024

// sendEvent sends an event to the TUI, respecting context cancellation to
// avoid blocking on the channel when the consumer has stopped reading.
func (a *App) sendEvent(ctx context.Context, event tea.Msg) {
	_ = a.sendEventErr(ctx, event)
}

func (a *App) sendEventErr(ctx context.Context, event tea.Msg) error {
	select {
	case <-a.eventsDone:
		return context.Canceled
	default:
	}
	if a.cancelRetiredElicitation(ctx, event) {
		return nil
	}
	select {
	case a.events <- a.stampEvent(ctx, operationEvent(ctx, event)):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-a.eventsDone:
		return context.Canceled
	}
}

// EmitStartupInfo emits initial agent, team, and toolset information to the provided channel
func (a *App) EmitStartupInfo(ctx context.Context, events chan<- runtime.Event) {
	a.runtime.EmitStartupInfo(ctx, a.session, runtime.NewChannelSink(events))
}

// reEmitStartupInfo resets and re-emits startup info (agent, team, tools)
// through the events channel so the sidebar updates.
func (a *App) reEmitStartupInfo(ctx context.Context) {
	ctx = a.ensureEventContext(ctx)
	a.runtime.ResetStartupInfo()
	// Snapshot before handing off to the background goroutine so a later
	// ReplaceSession cannot race with this read.
	sess := a.session
	a.pumpToEvents(ctx, func(sink runtime.EventSink) {
		a.runtime.EmitStartupInfo(ctx, sess, sink)
	})
}

// refreshAgentInfo pushes fresh agent and team info through the events channel
// without re-running the heavier startup steps (tool discovery, token usage).
func (a *App) refreshAgentInfo(ctx context.Context) {
	a.pumpToEvents(ctx, func(sink runtime.EventSink) {
		a.runtime.EmitAgentInfo(ctx, sink)
	})
}

// pumpToEvents runs emit (which produces events into the supplied sink) in a
// background goroutine and forwards everything it emits to the app's events
// channel, without blocking the caller.
func (a *App) pumpToEvents(ctx context.Context, emit func(runtime.EventSink)) {
	go func() {
		ch := make(chan runtime.Event, 10)
		go func() {
			defer close(ch)
			emit(runtime.NewChannelSink(ch))
		}()
		for event := range ch {
			if ctx.Err() != nil {
				continue
			}
			select {
			case a.events <- a.stampEvent(ctx, event):
			case <-ctx.Done():
			case <-a.eventsDone:
			default:
			}
		}
	}()
}

// SubscribeWith subscribes to app events using a custom send function.
// Multiple concurrent subscribers are supported: a single fan-out goroutine
// drains the throttled event stream and dispatches a copy to each one.
// Slow subscribers drop events rather than block the bus.
func (a *App) SubscribeWith(ctx context.Context, send func(tea.Msg)) {
	ch := make(chan tea.Msg, subscriberBufferSize)
	sub := &eventSubscriber{ch: ch}
	a.addSubscriber(sub)
	defer a.removeSubscriber(sub)

	a.fanoutOnce.Do(a.startFanOut)

	for {
		select {
		case <-ctx.Done():
			return
		case <-a.eventsDone:
			return
		case msg := <-ch:
			send(msg)
		}
	}
}

// SubscribeReliable delivers every event in order, buffering without a size
// limit while send is blocked. Use it for the TUI: dropped deltas cannot recover.
// Cancellation discards pending events; send must unblock when ctx is canceled.
func (a *App) SubscribeReliable(ctx context.Context, send func(tea.Msg), opts ...SubscribeOption) {
	queue := newEventQueue()
	sub := &eventSubscriber{queue: queue}
	for _, opt := range opts {
		opt(sub)
	}
	a.addSubscriber(sub)
	if sub.registered != nil {
		sub.registered()
	}
	cleanup := func() {
		queue.close()
		a.removeSubscriber(sub)
	}
	finished := make(chan struct{})
	defer close(finished)
	defer cleanup()
	go func() {
		select {
		case <-ctx.Done():
		case <-a.eventsDone:
		case <-finished:
			return
		}
		cleanup()
	}()

	a.fanoutOnce.Do(a.startFanOut)

	for {
		msg, ok := queue.next(ctx, a.eventsDone)
		if !ok {
			return
		}
		send(msg)
	}
}

func (a *App) addSubscriber(sub *eventSubscriber) {
	a.subsMu.Lock()
	defer a.subsMu.Unlock()
	a.subs = append(a.subs, sub)
}

func (a *App) removeSubscriber(sub *eventSubscriber) {
	a.subsMu.Lock()
	defer a.subsMu.Unlock()
	a.subs = slices.DeleteFunc(a.subs, func(s *eventSubscriber) bool { return s == sub })
}

// startFanOut runs once per App. It throttles the raw events channel and
// scatters every message to all currently-registered subscribers. Reliable
// subscribers queue every event; best-effort subscribers drop on overflow.
// Turn boundaries evict the oldest pending best-effort delivery to preserve
// turn accounting even when that subscriber falls behind.
func (a *App) startFanOut() {
	throttled := a.throttleEvents(a.ctx(), a.events)
	go func() {
		for msg := range throttled {
			generation := a.eventGeneration.Load()
			if stamped, ok := msg.(generationEvent); ok {
				generation = stamped.generation
				if stamped.generation != a.eventGeneration.Load() {
					continue
				}
				msg = stamped.inner
			}
			a.subsMu.Lock()
			subs := slices.Clone(a.subs)
			a.subsMu.Unlock()
			for _, sub := range subs {
				delivery := msg
				if sub.prepareGeneration != nil {
					delivery = sub.prepareGeneration(msg, generation)
					if delivery == nil {
						continue
					}
				}
				if sub.prepare != nil {
					delivery = sub.prepare(msg)
					if delivery == nil {
						continue
					}
				}
				if sub.queue != nil {
					sub.queue.pushGeneration(delivery, generation)
					continue
				}
				ch := sub.ch
				select {
				case ch <- msg:
				default:
					if !isTurnBoundaryEvent(msg) {
						slog.Warn("app: subscriber buffer full, dropping event")
						continue
					}
					// Evict the oldest pending message (racing the subscriber's
					// own receive is fine: either way a slot frees up), then
					// retry once. Still full means the subscriber is wedged;
					// drop as before rather than block the fan-out.
					select {
					case <-ch:
					default:
					}
					select {
					case ch <- msg:
					default:
						slog.Warn("app: subscriber buffer full, dropping turn-boundary event")
					}
				}
			}
		}
	}()
}

// isTurnBoundaryEvent reports whether msg is one of the events consumers use
// to track turn state (running/waiting/failed/paused) and identity (title).
// These are low-frequency and keep best-effort consumers' turn accounting
// usable on overflow. Content deltas are also irrecoverable; TUI consumers
// must use SubscribeReliable instead.
func isTurnBoundaryEvent(msg tea.Msg) bool {
	switch msg.(type) {
	case *runtime.StreamStartedEvent,
		*runtime.StreamStoppedEvent,
		*runtime.UserMessageEvent,
		*runtime.ErrorEvent,
		*runtime.PausedEvent,
		*runtime.SessionTitleEvent:
		return true
	default:
		return false
	}
}

// throttleEvents buffers and merges rapid events to prevent UI flooding
func (a *App) throttleEvents(ctx context.Context, in <-chan tea.Msg) <-chan tea.Msg {
	out := make(chan tea.Msg, 128)

	go func() {
		defer close(out)

		var buffer []tea.Msg
		var timerCh <-chan time.Time

		flush := func() {
			for _, msg := range a.mergeEvents(buffer) {
				select {
				case out <- msg:
				case <-ctx.Done():
					return
				case <-a.eventsDone:
					return
				}
			}
			buffer = buffer[:0]
			timerCh = nil
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-a.eventsDone:
				return

			case msg, ok := <-in:
				if !ok {
					return
				}

				buffer = append(buffer, msg)
				if a.shouldThrottle(msg) {
					if timerCh == nil {
						timerCh = time.After(a.throttleDuration)
					}
				} else {
					flush()
				}

			case <-timerCh:
				flush()
			}
		}
	}()

	return out
}

// shouldThrottle determines if an event should be buffered/throttled
func (a *App) shouldThrottle(msg tea.Msg) bool {
	if stamped, ok := msg.(generationEvent); ok {
		msg = stamped.inner
	}
	return eventmerge.Mergeable(msg)
}

// mergeEvents merges consecutive similar events to reduce UI updates. Events
// of different generations are never merged together.
func (a *App) mergeEvents(events []tea.Msg) []tea.Msg {
	result := make([]tea.Msg, 0, len(events))

	for i := 0; i < len(events); {
		first, ok := events[i].(generationEvent)
		n := i + 1
		if !ok {
			for n < len(events) {
				if _, stamped := events[n].(generationEvent); stamped {
					break
				}
				n++
			}
			result = append(result, eventmerge.Merge(events[i:n])...)
			i = n
			continue
		}

		run := []tea.Msg{first.inner}
		for ; n < len(events); n++ {
			next, ok := events[n].(generationEvent)
			if !ok || next.generation != first.generation {
				break
			}
			run = append(run, next.inner)
		}
		for _, merged := range eventmerge.Merge(run) {
			result = append(result, generationEvent{generation: first.generation, inner: merged})
		}
		i = n
	}

	return result
}
