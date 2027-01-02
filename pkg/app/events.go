package app

import (
	"context"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

// sendEvent sends an event to the TUI, respecting context cancellation to
// avoid blocking on the channel when the consumer has stopped reading.
func (a *App) sendEvent(ctx context.Context, event tea.Msg) {
	_ = a.sendEventErr(ctx, event)
}

func (a *App) sendEventErr(ctx context.Context, event tea.Msg) error {
	if a.events.isClosed() {
		return context.Canceled
	}
	if a.cancelRetiredElicitation(ctx, event) {
		return nil
	}
	return a.events.sendErr(ctx, event)
}

// cancelRetiredElicitation answers a request raised by a retired conversation
// (e.g. its background job) after RetireEvents ran; delivering it would only
// get it discarded downstream.
func (a *App) cancelRetiredElicitation(ctx context.Context, event tea.Msg) bool {
	request, ok := event.(*runtime.ElicitationRequestEvent)
	if !ok || !a.events.isRetired(ctx) {
		return false
	}
	_ = a.runtime.ResumeElicitation(context.WithoutCancel(ctx), tools.ElicitationActionCancel, nil, request.ElicitationID)
	return true
}

// EmitStartupInfo emits initial agent, team, and toolset information to the provided channel.
func (a *App) EmitStartupInfo(ctx context.Context, events chan<- runtime.Event) {
	a.runtime.EmitStartupInfo(ctx, a.session, runtime.NewChannelSink(events))
}

// reEmitStartupInfo resets and re-emits startup info (agent, team, tools)
// through the events channel so the sidebar updates.
func (a *App) reEmitStartupInfo(ctx context.Context) {
	a.reEmitStartupInfoFor(ctx, a.session)
}

func (a *App) reEmitStartupInfoFor(ctx context.Context, sess *session.Session) {
	ctx = a.events.ensureEventContext(ctx)
	a.runtime.ResetStartupInfo()
	a.events.pump(ctx, func(sink runtime.EventSink) {
		a.runtime.EmitStartupInfo(ctx, sess, sink)
	})
}

// refreshAgentInfo pushes fresh agent and team info through the events channel
// without re-running the heavier startup steps (tool discovery, token usage).
func (a *App) refreshAgentInfo(ctx context.Context) {
	a.events.pump(ctx, func(sink runtime.EventSink) {
		a.runtime.EmitAgentInfo(ctx, sink)
	})
}

// SubscribeWith subscribes to app events using a custom send function.
// Multiple concurrent subscribers are supported: a single fan-out goroutine
// drains the throttled event stream and dispatches a copy to each one.
// Slow subscribers drop events rather than block the bus.
func (a *App) SubscribeWith(ctx context.Context, send func(tea.Msg)) {
	a.events.subscribeWith(ctx, send)
}

// SubscribeObserver receives best-effort events without settling the owning
// view's budget-warning receipt. It is intended for passive event hooks.
// If ready is non-nil it runs after the subscription is registered.
func (a *App) SubscribeObserver(ctx context.Context, send func(tea.Msg), ready func()) {
	a.events.subscribeWith(ctx, send, func(sub *eventSubscriber) {
		sub.budgetWarningObserver = true
		sub.registered = ready
	})
}

// SubscribeReliable delivers every event in order, buffering without a size
// limit while send is blocked. Use it for the TUI: dropped deltas cannot recover.
// Cancellation discards pending events; send must unblock when ctx is canceled.
func (a *App) SubscribeReliable(ctx context.Context, send func(tea.Msg), opts ...SubscribeOption) {
	a.events.subscribeReliable(ctx, send, opts...)
}

// RetireEvents discards deliveries belonging to a replaced conversation.
// Its pending elicitations are cancelled: once their events are discarded
// nothing could answer them, and the tools that raised them would hang.
func (a *App) RetireEvents() {
	gen := a.events.retire()
	a.resetRecallSlots(gen)
	if canceler, ok := a.runtime.(interface{ CancelElicitations() }); ok {
		canceler.CancelElicitations()
	}
	if retire, ok := a.runtime.(interface{ RetireRecalls() }); ok {
		retire.RetireRecalls()
	}
	if retire, ok := a.runtime.(interface{ RetireBackgroundEvents() }); ok {
		retire.RetireBackgroundEvents()
		ctx := a.events.eventContext(a.ctx())
		a.runtime.OnBackgroundEvent(func(event runtime.Event) { a.sendEvent(ctx, event) })
	}
}

// RetryPendingBudgetWarnings offers the owning App's unconsumed warnings
// when a view becomes visible again.
func (a *App) RetryPendingBudgetWarnings() {
	a.events.retryVisibleBudgetWarnings()
}

// IsEventGeneration checks producer identity at the final consumer boundary.
func (a *App) IsEventGeneration(generation uint64) bool {
	return a.events.isCurrentGeneration(generation)
}
