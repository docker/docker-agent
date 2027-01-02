package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/compaction"
	"github.com/docker/docker-agent/pkg/runtime/compactor"
	"github.com/docker/docker-agent/pkg/session"
)

// One job belongs to one stream; only its owner may apply a result.
type backgroundCompaction struct {
	cancel       context.CancelFunc
	release      func()
	done         chan struct{}
	snapshot     *session.Session
	maxFirstKept int
	agent        *agent.Agent
	result       *compactor.Result
	applied      bool
	events       []Event
	mu           sync.Mutex
}

func (b *backgroundCompaction) Emit(e Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, e)
}

func (b *backgroundCompaction) flush(events EventSink) {
	b.mu.Lock()
	pending := b.events
	b.events = nil
	b.mu.Unlock()
	for _, e := range pending {
		events.Emit(e)
	}
}

func (b *backgroundCompaction) stop(events EventSink) {
	if b.done == nil {
		return
	}
	b.cancel()
	<-b.done
	b.flush(events)
	if b.result != nil {
		events.Emit(SessionCompactionCompleted(b.snapshot.ID, CompactionOutcomeSkipped, b.agent.Name()))
	}
	b.done = nil
	if b.release != nil {
		b.release()
	}
	b.result = nil
}

func (b *backgroundCompaction) wait(ctx context.Context, c *compactionCoordinator, sess *session.Session, events EventSink) {
	if b.done == nil {
		return
	}
	select {
	case <-b.done:
		b.poll(ctx, c, sess, events)
	case <-ctx.Done():
		b.stop(events)
	}
}

func (b *backgroundCompaction) poll(ctx context.Context, c *compactionCoordinator, sess *session.Session, events EventSink) {
	if b.done == nil {
		return
	}
	b.flush(events)
	select {
	case <-b.done:
	default:
		return
	}
	b.cancel()
	b.done = nil
	if b.release != nil {
		defer b.release()
	}
	b.flush(events)
	if b.result == nil {
		return
	}
	outcome := CompactionOutcomeSkipped
	// A manual/overflow compaction or history edit supersedes this snapshot.
	items := session.ConversationItems(sess.MessagesSnapshot())
	original := session.ConversationItems(b.snapshot.Messages)
	valid := len(items) >= len(original) && c.deps.resolveSessionAgent(sess) == b.agent
	if valid {
		before, err1 := json.Marshal(original)
		after, err2 := json.Marshal(items[:len(original)])
		valid = err1 == nil && err2 == nil && bytes.Equal(before, after)
	}
	if valid {
		for _, item := range items[len(original):] {
			if item.Summary != "" {
				valid = false
				break
			}
		}
	}
	if valid && ctx.Err() == nil {
		firstKeptLimit := len(original)
		if b.maxFirstKept > 0 && b.maxFirstKept < firstKeptLimit {
			firstKeptLimit = b.maxFirstKept
		}
		if b.result.FirstKeptEntry <= 0 || b.result.FirstKeptEntry > firstKeptLimit {
			b.result.FirstKeptEntry = firstKeptLimit
		}
		// Include the preserved tail (newly appended items and any excluded pending prompt)
		// in pressure accounting rather than resetting to summary-only usage.
		b.result.InputTokens += estimateConversationTailTokens(items, b.result.FirstKeptEntry)
		outcome = c.applyResult(ctx, sess, b.agent, b.result, compactionReasonThreshold, events)
		b.applied = outcome == CompactionOutcomeApplied
		convModel := c.sessionModel(ctx, sess, b.agent)
		modelID := c.effectiveModelID(ctx, b.agent, convModel)
		limit := c.effectiveContextLimit(ctx, b.agent, c.resolveContextLimit(ctx, convModel, modelID))
		c.deps.storeUsage(ctx, sess)
		events.Emit(NewTokenUsageEvent(sess.ID, b.agent.Name(), SessionUsage(sess, limit, b.agent.CompactionTrigger().EffectiveFraction(limit))))
	}
	events.Emit(SessionCompactionCompleted(sess.ID, outcome, b.agent.Name()))
	b.result = nil
}

func (c *compactionCoordinator) startBackground(ctx context.Context, sess *session.Session, a *agent.Agent) *backgroundCompaction {
	return c.startBackgroundJob(ctx, sess, a, false)
}

func (c *compactionCoordinator) startBackgroundJob(ctx context.Context, sess *session.Session, a *agent.Agent, excludePendingUser bool) *backgroundCompaction {
	if !c.acquire(sess.ID) {
		return nil
	}
	snapshot := sess.Clone()
	snapshot.AgentName = a.Name()
	input := snapshot
	var maxFirstKept int
	var reserveTokens int64
	var estimator compaction.Estimator
	if excludePendingUser {
		pending := inspectPendingUserTurn(sess, 0)
		if !pending.hasPriorHistory {
			c.release(sess.ID)
			return nil
		}
		if len(pending.pendingIndices) > 0 {
			input = cloneExcludingConversationItems(sess, pending.pendingIndices)
			input.AgentName = a.Name()
			maxFirstKept = pending.startItem
			reserveTokens = pending.tokens
			estimator = pending.estimator
		}
	}
	jobCtx, cancel := context.WithCancel(ctx)
	if c.deps.budget.warningContext != nil {
		jobCtx, _ = c.deps.budget.warningContext(jobCtx, sess, warningCompactionBackground)
	}
	b := &backgroundCompaction{
		snapshot:     snapshot,
		maxFirstKept: maxFirstKept,
		agent:        a,
		cancel:       cancel,
		done:         make(chan struct{}),
		release:      func() { c.release(sess.ID) },
	}
	done := b.done
	go func() {
		defer close(done)
		skip, msg, prompt := c.deps.hooks.preCompact(jobCtx, input, a, preCompactSourceFor(compactionReasonThreshold), b)
		if skip {
			if msg != "" {
				b.Emit(Warning(msg, a.Name()))
			}
			return
		}
		b.result = c.generate(jobCtx, input, a, prompt, compactionReasonThreshold, b, reserveTokens, estimator)
	}()
	return b
}
