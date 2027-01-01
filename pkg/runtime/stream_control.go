package runtime

import (
	"context"
	"errors"
	"log/slog"
	"sync"
)

var (
	// ErrSteerQueueFull indicates that no more steering messages can be queued.
	ErrSteerQueueFull = errors.New("steer queue full")
	// ErrFollowUpQueueFull indicates that no more follow-up messages can be queued.
	ErrFollowUpQueueFull = errors.New("follow-up queue full")
)

// streamControl owns interactive stream control state: confirmation resume
// signaling, steer and follow-up message queues, idle recall wake-ups, and the
// iteration-boundary pause gate.
type streamControl struct {
	resumeChan chan ResumeRequest // Queues a decision delivered before the prompt emitter parks.

	// steerQueue stores urgent mid-turn messages. The agent loop drains
	// ALL pending messages after tool execution, before the stop check.
	// Use it under steerMu, so that purgeQueuedRecalls is atomic for every
	// MessageQueue implementation. recallMu is taken before steerMu.
	steerMu    sync.Mutex
	steerQueue MessageQueue

	// followUpQueue stores end-of-turn messages. The agent loop pops
	// exactly ONE message after the model stops and stop-hooks have run.
	followUpQueue MessageQueue

	// recallHandler wakes embedders (TUI/App) when a tool recall arrives after
	// the active RunStream has gone idle. Protected by recallMu because tool
	// callbacks can fire from background goroutines.
	recallMu      sync.RWMutex
	recallHandler RecallHandler

	// pauseMu guards pauseCh.
	pauseMu sync.Mutex
	// pauseCh is non-nil and open while /pause has paused the run loop;
	// nil otherwise. See TogglePause and waitIfPaused.
	pauseCh chan struct{}
}

// armResume discards an earlier decision before publishing a new prompt.
func (c *streamControl) armResume() {
	select {
	case <-c.resumeChan:
	default:
	}
}

func (c *streamControl) resume(agentName string, req ResumeRequest) {
	slog.Debug("Resuming runtime", "agent", agentName, "type", req.Type, "reason", req.Reason)

	// Defensive validation:
	//
	// The runtime may be resumed by multiple entry points (API, CLI, TUI, tests).
	// Even if upstream layers perform validation, the runtime must never assume
	// the ResumeType is valid. Accepting invalid values here leads to confusing
	// downstream behavior where tool execution fails without a clear cause.
	if !IsValidResumeType(req.Type) {
		slog.Warn(
			"Invalid resume type received; ignoring resume request",
			"agent", agentName,
			"confirmation_type", req.Type,
			"valid_types", ValidResumeTypes(),
		)
		return
	}
	// Normalize legacy verbs (approve-session, approve-safe,
	// approve-safer) so every downstream consumer sees the current set.
	req.Type = NormalizeResumeType(req.Type)

	// Attempt to deliver the resume signal to the execution loop.
	//
	// The channel is non-blocking by design to avoid deadlocks if the runtime
	// is not currently waiting for a confirmation (e.g. already resumed,
	// canceled, or shutting down).
	select {
	case c.resumeChan <- req:
		slog.Debug("Resume signal sent", "agent", agentName)
	default:
		slog.Debug(
			"Resume channel not ready; resume signal dropped",
			"agent", agentName,
			"confirmation_type", req.Type,
		)
	}
}

func (c *streamControl) steer(ctx context.Context, msg QueuedMessage) error {
	c.steerMu.Lock()
	defer c.steerMu.Unlock()
	if !c.steerQueue.Enqueue(ctx, msg) {
		return ErrSteerQueueFull
	}
	return nil
}

func (c *streamControl) followUp(ctx context.Context, msg QueuedMessage) error {
	if !c.followUpQueue.Enqueue(ctx, msg) {
		return ErrFollowUpQueueFull
	}
	return nil
}

func (c *streamControl) cancelSteer(id string) bool {
	c.steerMu.Lock()
	defer c.steerMu.Unlock()
	q, ok := c.steerQueue.(cancelableMessageQueue)
	return ok && q.Cancel(id)
}

func (c *streamControl) cancelFollowUp(id string) bool {
	q, ok := c.followUpQueue.(cancelableMessageQueue)
	return ok && q.Cancel(id)
}

func (c *streamControl) drainSteer(ctx context.Context) []QueuedMessage {
	c.steerMu.Lock()
	defer c.steerMu.Unlock()
	return c.steerQueue.Drain(ctx)
}

func (c *streamControl) dequeueFollowUp(ctx context.Context) (QueuedMessage, bool) {
	return c.followUpQueue.Dequeue(ctx)
}

func (c *streamControl) setRecallHandler(handler RecallHandler) {
	c.recallMu.Lock()
	defer c.recallMu.Unlock()
	c.recallHandler = handler
}

func (c *streamControl) recall(ctx context.Context, msg QueuedMessage, hasActiveRootStream bool) error {
	msg.Recall = true
	if hasActiveRootStream {
		return c.steer(ctx, msg)
	}

	handler, err := c.recallHandlerOrSteer(ctx, msg)
	if handler == nil {
		return err
	}
	if !handler(ctx, msg) {
		return errors.New("recall handler rejected message")
	}
	return nil
}

func (c *streamControl) recallHandlerOrSteer(ctx context.Context, msg QueuedMessage) (RecallHandler, error) {
	c.recallMu.RLock()
	defer c.recallMu.RUnlock()
	if c.recallHandler == nil {
		// Steer under the lock so a background task's handOverRecalls
		// cannot miss the message.
		return nil, c.steer(ctx, msg)
	}
	return c.recallHandler, nil
}

// purgeQueuedRecalls drops any recall messages buffered in steerQueue while
// preserving non-recall user steer messages and their order. Caller must hold
// recallMu.Lock.
func (c *streamControl) purgeQueuedRecalls() {
	// Without the lock, a concurrent steer could take the room Drain frees
	// and the queue would refuse a message it had already accepted.
	c.steerMu.Lock()
	defer c.steerMu.Unlock()
	if c.steerQueue == nil {
		return
	}
	for _, msg := range c.steerQueue.Drain(context.Background()) {
		if !msg.Recall && !c.steerQueue.Enqueue(context.Background(), msg) {
			slog.Warn("Steer queue refused a message it had accepted", "message_id", msg.ID)
		}
	}
}

// redirectRecalls atomically installs handler and drains any recalls already
// buffered in the steer queue, passing them to onDrained while holding recallMu.
func (c *streamControl) redirectRecalls(ctx context.Context, handler RecallHandler, onDrained func([]QueuedMessage)) {
	c.recallMu.Lock()
	defer c.recallMu.Unlock()
	c.recallHandler = handler
	onDrained(c.drainSteer(ctx))
}

func (c *streamControl) queueStatus() QueueStatus {
	c.steerMu.Lock()
	defer c.steerMu.Unlock()
	status := QueueStatus{}
	if steerQ, ok := c.steerQueue.(*inMemoryMessageQueue); ok {
		status.SteerDepth, status.SteerCapacity = steerQ.status()
	}
	if followupQ, ok := c.followUpQueue.(*inMemoryMessageQueue); ok {
		status.FollowupDepth, status.FollowupCapacity = followupQ.status()
	}
	return status
}

func (r *LocalRuntime) Resume(_ context.Context, req ResumeRequest) {
	r.control.resume(r.currentAgentName(), req)
}

// Steer enqueues a user message for urgent mid-turn injection into the
// running agent loop. The message will be picked up after the current batch
// of tool calls finishes but before the loop checks whether to stop.
func (r *LocalRuntime) Steer(ctx context.Context, msg QueuedMessage) error {
	return r.control.steer(ctx, msg)
}

// FollowUp enqueues a message to be processed after the current agent turn
// finishes. Unlike Steer, follow-ups are popped one at a time and each gets
// a full undivided agent turn.
func (r *LocalRuntime) FollowUp(ctx context.Context, msg QueuedMessage) error {
	return r.control.followUp(ctx, msg)
}

func (r *LocalRuntime) CancelSteer(_ context.Context, id string) bool {
	return r.control.cancelSteer(id)
}

func (r *LocalRuntime) CancelFollowUp(_ context.Context, id string) bool {
	return r.control.cancelFollowUp(id)
}

// SetRecallHandler registers an embedder-owned wake-up path for tool recalls.
// When unset, recalls fall back to the steer queue and are consumed by the next
// active RunStream.
func (r *LocalRuntime) SetRecallHandler(handler RecallHandler) {
	r.control.setRecallHandler(handler)
}

// RetireRecalls invalidates recall handles captured by earlier conversations so
// delayed or retried recalls cannot be steered into or wake a replacement turn,
// and purges any recalls already buffered in the steer queue.
func (r *LocalRuntime) RetireRecalls() {
	r.control.recallMu.Lock()
	defer r.control.recallMu.Unlock()
	r.recallGeneration.Add(1)
	r.control.purgeQueuedRecalls()
}

func (r *LocalRuntime) recall(ctx context.Context, msg QueuedMessage) error {
	return r.control.recall(ctx, msg, r.activeRootStreams.Load() > 0)
}

func (r *LocalRuntime) recallForGeneration(ctx context.Context, msg QueuedMessage, gen uint64) error {
	msg.Recall = true
	handler, err := r.recallHandlerOrSteerForGeneration(ctx, msg, gen)
	if handler == nil {
		return err
	}
	if !handler(ctx, msg) {
		return errors.New("recall handler rejected message")
	}
	return nil
}

func (r *LocalRuntime) recallHandlerOrSteerForGeneration(ctx context.Context, msg QueuedMessage, gen uint64) (RecallHandler, error) {
	r.control.recallMu.RLock()
	defer r.control.recallMu.RUnlock()
	if r.recallGeneration.Load() != gen {
		return nil, nil
	}
	if r.activeRootStreams.Load() > 0 || r.control.recallHandler == nil {
		return nil, r.control.steer(ctx, msg)
	}
	return r.control.recallHandler, nil
}

func (r *LocalRuntime) QueueStatus() QueueStatus {
	return r.control.queueStatus()
}
