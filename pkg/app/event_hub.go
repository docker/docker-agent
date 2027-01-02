package app

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/eventmerge"
)

const (
	defaultEventBufferSize  = 128
	defaultThrottleDuration = 50 * time.Millisecond
	subscriberBufferSize    = 1024
)

type eventGenerationKey struct{}

type generationEvent struct {
	generation uint64
	inner      tea.Msg
}

// eventHub owns the App's event bus, generation tracking, subscriber registry,
// fan-out, throttling, and event merging.
type eventHub struct {
	ctx              func() context.Context
	events           chan tea.Msg
	eventsDone       <-chan struct{}
	stopEvents       context.CancelFunc
	throttleDuration time.Duration

	budgetWarningMu        sync.RWMutex
	budgetWarningSessionID string
	pendingBudgetWarnings  []*pendingAppBudgetWarning
	retryBudgetWarnings    func()
	eventGeneration        atomic.Uint64
	startOnce              sync.Once
	subsMu                 sync.Mutex
	subs                   []*eventSubscriber
	fanoutOnce             sync.Once
}

func (h *eventHub) init(ctx context.Context, throttleDuration time.Duration) {
	eventsCtx, stopEvents := context.WithCancel(ctx) //nolint:gosec // G118: start binds cancellation to the App owner.
	h.ctx = func() context.Context { return context.WithoutCancel(ctx) }
	h.events = make(chan tea.Msg, defaultEventBufferSize)
	h.eventsDone = eventsCtx.Done()
	h.stopEvents = stopEvents
	h.throttleDuration = throttleDuration
	context.AfterFunc(eventsCtx, h.releaseBudgetWarnings)
}

// start binds bus lifetime to ctx once and runs init to start producers.
func (h *eventHub) start(ctx context.Context, init func()) {
	h.startOnce.Do(func() {
		// The shared bus belongs to the App owner, not any one subscriber.
		if h.stopEvents != nil {
			context.AfterFunc(ctx, h.stopEvents)
		}
		if init != nil {
			init()
		}
	})
}

func (h *eventHub) isClosed() bool {
	select {
	case <-h.eventsDone:
		return true
	default:
		return false
	}
}

// send publishes an event onto the bus, respecting context cancellation and bus shutdown.
func (h *eventHub) send(ctx context.Context, event tea.Msg) {
	_ = h.sendErr(ctx, event)
}

func (h *eventHub) sendErr(ctx context.Context, event tea.Msg) error {
	if h.isClosed() {
		return context.Canceled
	}
	select {
	case h.events <- h.stampEvent(ctx, operationEvent(ctx, event)):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-h.eventsDone:
		return context.Canceled
	}
}

// pump runs emit in a background goroutine and forwards its events onto the bus
// without blocking the caller.
func (h *eventHub) pump(ctx context.Context, emit func(runtime.EventSink)) {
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
			case h.events <- h.stampEvent(ctx, event):
			case <-ctx.Done():
			case <-h.eventsDone:
			default:
			}
		}
	}()
}

// retire advances the event generation and purges stale queued deliveries from
// reliable subscribers.
func (h *eventHub) retire() uint64 {
	h.budgetWarningMu.Lock()
	h.budgetWarningSessionID = ""
	generation := h.eventGeneration.Add(1)
	h.releaseBudgetWarningsLocked()
	h.budgetWarningMu.Unlock()
	h.subsMu.Lock()
	defer h.subsMu.Unlock()
	for _, sub := range h.subs {
		if sub.queue != nil {
			sub.queue.retire(generation)
		}
	}
	return generation
}

func (h *eventHub) isCurrentGeneration(generation uint64) bool {
	return generation == h.eventGeneration.Load()
}

func (h *eventHub) isRetired(ctx context.Context) bool {
	return !h.isCurrentGeneration(h.generationOf(ctx))
}

func (h *eventHub) eventContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, eventGenerationKey{}, h.eventGeneration.Load())
}

// ensureEventContext preserves the identity of work that was already stamped.
func (h *eventHub) ensureEventContext(ctx context.Context) context.Context {
	if _, ok := ctx.Value(eventGenerationKey{}).(uint64); ok {
		return ctx
	}
	return h.eventContext(ctx)
}

func (h *eventHub) stampEvent(ctx context.Context, event tea.Msg) tea.Msg {
	return generationEvent{generation: h.generationOf(ctx), inner: event}
}

func (h *eventHub) generationOf(ctx context.Context) uint64 {
	if generation, ok := ctx.Value(eventGenerationKey{}).(uint64); ok {
		return generation
	}
	return h.eventGeneration.Load()
}

func (h *eventHub) subscribeWith(ctx context.Context, send func(tea.Msg), opts ...SubscribeOption) {
	ch := make(chan tea.Msg, subscriberBufferSize)
	sub := &eventSubscriber{ch: ch}
	for _, opt := range opts {
		opt(sub)
	}
	h.addSubscriber(sub)
	if sub.registered != nil {
		sub.registered()
	}
	defer h.removeSubscriber(sub)

	h.ensureFanOut()

	for {
		select {
		case <-ctx.Done():
			return
		case <-h.eventsDone:
			return
		case msg := <-ch:
			sendSubscriberEvent(msg, send)
		}
	}
}

func (h *eventHub) subscribeReliable(ctx context.Context, send func(tea.Msg), opts ...SubscribeOption) {
	queue := newEventQueue()
	sub := &eventSubscriber{queue: queue}
	for _, opt := range opts {
		opt(sub)
	}
	h.addSubscriber(sub)
	if sub.registered != nil {
		sub.registered()
	}
	cleanup := func() {
		queue.close()
		h.removeSubscriber(sub)
	}
	finished := make(chan struct{})
	defer close(finished)
	defer cleanup()
	go func() {
		select {
		case <-ctx.Done():
		case <-h.eventsDone:
		case <-finished:
			return
		}
		cleanup()
	}()

	h.ensureFanOut()

	for {
		msg, ok := queue.next(ctx, h.eventsDone)
		if !ok {
			return
		}
		sendSubscriberEvent(msg, send)
	}
}

func (h *eventHub) addSubscriber(sub *eventSubscriber) {
	h.subsMu.Lock()
	h.subs = append(h.subs, sub)
	h.subsMu.Unlock()
	if h.retryBudgetWarnings != nil {
		h.retryBudgetWarnings()
	}
}

func (h *eventHub) removeSubscriber(sub *eventSubscriber) {
	h.subsMu.Lock()
	h.subs = slices.DeleteFunc(h.subs, func(s *eventSubscriber) bool { return s == sub })
	remaining := len(h.subs)
	h.subsMu.Unlock()
	h.budgetWarningMu.Lock()
	released := false
	for _, pending := range slices.Backward(h.pendingBudgetWarnings) {
		if index := slices.Index(pending.subscribers, sub); index >= 0 {
			pending.subscribers = slices.Delete(pending.subscribers, index, index+1)
			if pending.published && len(pending.subscribers) == 0 {
				h.releasePendingBudgetWarningLocked(pending)
				released = true
			}
		}
	}
	h.budgetWarningMu.Unlock()
	if released && remaining > 0 && h.retryBudgetWarnings != nil {
		h.retryBudgetWarnings()
	}
}

func (h *eventHub) snapshotSubscribers() []*eventSubscriber {
	h.subsMu.Lock()
	defer h.subsMu.Unlock()
	return slices.Clone(h.subs)
}

func (h *eventHub) ensureFanOut() {
	h.fanoutOnce.Do(h.startFanOut)
}

// appBudgetWarning is never merged with ordinary events. Acceptance reserves
// a pending runtime warning; the final subscriber settles the receipt.
type appBudgetWarning struct {
	event    *runtime.WarningEvent
	accepted chan bool
}

func (h *eventHub) acceptBudgetWarning(event *runtime.WarningEvent) bool {
	h.subsMu.Lock()
	subscribed := len(h.subs) != 0
	h.subsMu.Unlock()
	if !subscribed || !event.ReserveLocalBudgetWarning() {
		return false
	}
	notice := appBudgetWarning{event: event, accepted: make(chan bool, 1)}
	select {
	case h.events <- notice:
	case <-h.eventsDone:
		event.FinishLocalBudgetWarning(false)
		return false
	}
	select {
	case accepted := <-notice.accepted:
		if !accepted {
			event.FinishLocalBudgetWarning(false)
		}
		return accepted
	case <-h.eventsDone:
		event.FinishLocalBudgetWarning(false)
		return false
	}
}

func (h *eventHub) setBudgetWarningOwner(sessionID string) {
	h.budgetWarningMu.Lock()
	defer h.budgetWarningMu.Unlock()
	h.budgetWarningSessionID = sessionID
}

// startFanOut runs once per hub. It throttles the raw events channel and
// scatters every message to all currently-registered subscribers. Reliable
// subscribers queue every event; best-effort subscribers drop on overflow.
// Turn boundaries evict the oldest pending best-effort delivery to preserve
// turn accounting even when that subscriber falls behind.
func (h *eventHub) startFanOut() {
	throttled := h.throttleEvents(h.ctx(), h.events)
	go func() {
		for msg := range throttled {
			if notice, ok := msg.(appBudgetWarning); ok {
				// Snapshot the owner before calling any subscriber mapper.
				// A mapper may need the Supervisor lock held by retirement.
				owner := notice.event.BudgetWarningOwner()
				h.budgetWarningMu.RLock()
				generation := h.eventGeneration.Load()
				current := owner != "" && h.budgetWarningSessionID == owner
				h.budgetWarningMu.RUnlock()
				notice.accepted <- current && h.publishBudgetWarning(notice.event, generation, owner)
				continue
			}
			generation := h.eventGeneration.Load()
			if stamped, ok := msg.(generationEvent); ok {
				generation = stamped.generation
				if stamped.generation != h.eventGeneration.Load() {
					continue
				}
				msg = stamped.inner
			}
			h.publishEvent(msg, generation)
		}
	}()
}

func (h *eventHub) releaseBudgetWarnings() {
	h.budgetWarningMu.Lock()
	defer h.budgetWarningMu.Unlock()
	h.releaseBudgetWarningsLocked()
}

func (h *eventHub) releaseBudgetWarningsLocked() {
	for len(h.pendingBudgetWarnings) > 0 {
		h.releasePendingBudgetWarningLocked(h.pendingBudgetWarnings[len(h.pendingBudgetWarnings)-1])
	}
}

type pendingAppBudgetWarning struct {
	warning                  *runtime.WarningEvent
	subscribers              []*eventSubscriber
	published                bool
	required, delivered      uint32
	released, retryOnRelease bool
}

func (h *eventHub) retryVisibleBudgetWarnings() {
	h.budgetWarningMu.Lock()
	for _, p := range h.pendingBudgetWarnings {
		// The runtime cannot retry while another receiver still holds the reservation.
		p.retryOnRelease = true
	}
	h.budgetWarningMu.Unlock()
	if h.retryBudgetWarnings != nil {
		h.retryBudgetWarnings()
	}
}

func (p *pendingAppBudgetWarning) complete() bool {
	return p.required != 0 && p.delivered&p.required == p.required
}

func (h *eventHub) releasePendingBudgetWarningLocked(p *pendingAppBudgetWarning) {
	h.pendingBudgetWarnings = slices.DeleteFunc(h.pendingBudgetWarnings, func(w *pendingAppBudgetWarning) bool { return w == p })
	p.released = !p.complete()
	p.warning.FinishLocalBudgetWarning(!p.released)
}

func (h *eventHub) finishPendingBudgetWarningLocked(p *pendingAppBudgetWarning) {
	h.releasePendingBudgetWarningLocked(p)
	// A reveal during an outstanding GET receipt must not be lost. Retry once
	// after the receipt releases the warning; an ordinary rejection does not retry.
	if p.released && p.retryOnRelease && h.retryBudgetWarnings != nil {
		go h.retryBudgetWarnings()
	}
}

type queuedBudgetWarning struct {
	msg    tea.Msg
	accept func() bool
	reject func()
}

// The generation is checked again at the actual leaf, not just when the
// subscriber queues the notice. A settled receipt is valid for other live
// broadcast subscribers in the same generation.
func (h *eventHub) settleBudgetWarning(p *pendingAppBudgetWarning, generation uint64, owner string, sub *eventSubscriber, delivered bool) bool {
	h.budgetWarningMu.Lock()
	defer h.budgetWarningMu.Unlock()
	if p.released || h.budgetWarningSessionID != owner || h.eventGeneration.Load() != generation || h.isClosed() {
		return false
	}
	p.subscribers = slices.DeleteFunc(p.subscribers, func(s *eventSubscriber) bool { return s == sub })
	if delivered {
		role := sub.budgetRole()
		p.delivered |= role
		p.warning.AckAppBudgetWarningRole(role)
	}
	if p.published && (p.complete() || len(p.subscribers) == 0) {
		h.finishPendingBudgetWarningLocked(p)
	}
	return delivered
}

func (h *eventHub) publishBudgetWarning(warning *runtime.WarningEvent, generation uint64, owner string) bool {
	subs := h.snapshotSubscribers()
	var required uint32
	for _, sub := range subs {
		required |= sub.budgetRole()
	}
	required, delivered := warning.AppBudgetWarningRoles(required)
	p := &pendingAppBudgetWarning{warning: warning, required: required, delivered: delivered}
	h.budgetWarningMu.Lock()
	if h.budgetWarningSessionID != owner || h.eventGeneration.Load() != generation || h.isClosed() {
		h.budgetWarningMu.Unlock()
		return false
	}
	h.pendingBudgetWarnings = append(h.pendingBudgetWarnings, p)
	h.budgetWarningMu.Unlock()
	accepted := false
	// This bit tracks best-effort observer broadcast, never a required receipt.
	const observerSeen = uint32(4)
	for _, sub := range subs {
		role := sub.budgetRole()
		if role == 0 {
			role = observerSeen
		}
		if delivered&role != 0 {
			continue
		}
		// Mappers may take Supervisor.mu. Never hold budgetWarningMu while
		// invoking a mapper or the consumer.
		var settled atomic.Bool
		accept := func() bool {
			return settled.CompareAndSwap(false, true) && h.settleBudgetWarning(p, generation, owner, sub, true)
		}
		reject := func() {
			if settled.CompareAndSwap(false, true) {
				h.settleBudgetWarning(p, generation, owner, sub, false)
			}
		}
		var delivery tea.Msg = warning
		if sub.budgetWarningObserver {
			delivery = warning.WithoutAppBudgetWarningReceipts()
		} else if sub.explicitBudgetWarningAck {
			delivery = warning.WithAppBudgetWarningReceipt(accept, reject)
		}
		delivery = sub.prepareEvent(delivery, generation)
		if delivery == nil {
			continue
		}
		if sub.budgetWarningObserver {
			// Passive observers still obey the generation at the actual
			// delivery leaf, without settling the owning view's receipt.
			delivery = queuedBudgetWarning{msg: delivery, accept: func() bool {
				h.budgetWarningMu.RLock()
				defer h.budgetWarningMu.RUnlock()
				return h.budgetWarningSessionID == owner && h.eventGeneration.Load() == generation && !h.isClosed()
			}, reject: func() {}}
		} else if !sub.explicitBudgetWarningAck {
			delivery = queuedBudgetWarning{msg: delivery, accept: accept, reject: reject}
		}
		h.budgetWarningMu.Lock()
		h.subsMu.Lock()
		registered := slices.Contains(h.subs, sub)
		h.subsMu.Unlock()
		if registered && !p.released && h.budgetWarningSessionID == owner && h.eventGeneration.Load() == generation && !h.isClosed() {
			var queued bool
			if sub.queue != nil {
				queued = sub.queue.pushGeneration(delivery, generation)
			} else {
				select {
				case sub.ch <- delivery:
					queued = true
				default:
				}
			}
			if queued {
				if sub.budgetWarningObserver {
					warning.AckAppBudgetWarningRole(observerSeen)
				} else {
					p.subscribers = append(p.subscribers, sub)
					accepted = true
				}
			}
		}
		h.budgetWarningMu.Unlock()
	}
	h.budgetWarningMu.Lock()
	defer h.budgetWarningMu.Unlock()
	p.published = true
	if p.complete() || len(p.subscribers) == 0 {
		h.finishPendingBudgetWarningLocked(p)
	}
	return accepted
}

// Both subscriber kinds settle a warning at the same delivery boundary.
func sendSubscriberEvent(msg tea.Msg, send func(tea.Msg)) {
	if warning, ok := msg.(queuedBudgetWarning); ok {
		if warning.accept() {
			send(warning.msg)
		}
		return
	}
	send(msg)
}

func (sub *eventSubscriber) prepareEvent(msg tea.Msg, generation uint64) tea.Msg {
	if sub.prepareGeneration != nil {
		msg = sub.prepareGeneration(msg, generation)
	}
	if msg != nil && sub.prepare != nil {
		msg = sub.prepare(msg)
	}
	return msg
}

func (h *eventHub) publishEvent(msg tea.Msg, generation uint64) {
	for _, sub := range h.snapshotSubscribers() {
		delivery := sub.prepareEvent(msg, generation)
		if delivery == nil {
			continue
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
			// Evict the oldest pending message for turn accounting, then retry.
			select {
			case evicted := <-ch:
				if warning, ok := evicted.(queuedBudgetWarning); ok {
					warning.reject()
				}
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

// throttleEvents buffers and merges rapid events to prevent UI flooding.
func (h *eventHub) throttleEvents(ctx context.Context, in <-chan tea.Msg) <-chan tea.Msg {
	out := make(chan tea.Msg, defaultEventBufferSize)

	go func() {
		defer close(out)

		var buffer []tea.Msg
		var timerCh <-chan time.Time

		flush := func() {
			for _, msg := range h.mergeEvents(buffer) {
				select {
				case out <- msg:
				case <-ctx.Done():
					return
				case <-h.eventsDone:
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
			case <-h.eventsDone:
				return

			case msg, ok := <-in:
				if !ok {
					return
				}

				buffer = append(buffer, msg)
				if h.shouldThrottle(msg) {
					if timerCh == nil {
						timerCh = time.After(h.throttleDuration)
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

func (h *eventHub) shouldThrottle(msg tea.Msg) bool {
	if stamped, ok := msg.(generationEvent); ok {
		msg = stamped.inner
	}
	return eventmerge.Mergeable(msg)
}

// mergeEvents merges consecutive similar events to reduce UI updates. Events
// of different generations are never merged together.
func (h *eventHub) mergeEvents(events []tea.Msg) []tea.Msg {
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
