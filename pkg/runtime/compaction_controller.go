package runtime

import (
	"context"
	"time"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/compaction"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/userconfig"
)

// compactionController belongs to one stream. Its methods run only on its
// owner goroutine, at boundaries where no model or tool call is in flight.
type compactionController struct {
	compaction          *compactionCoordinator
	session             *session.Session
	events              EventSink
	backgroundThreshold float64
	job                 *backgroundCompaction
	accountedThrough    int
}

func newCompactionController(coord *compactionCoordinator, sess *session.Session, events EventSink, settings *userconfig.Settings) *compactionController {
	c := &compactionController{compaction: coord, session: sess, events: events}
	if settings != nil && settings.BackgroundCompaction {
		c.backgroundThreshold = float64(settings.GetBackgroundCompactionThreshold()) / 100
	}
	return c
}

func (c *compactionController) BeforeTurn(ctx context.Context, a *agent.Agent, limit int64) {
	c.check(ctx, a, limit, 0, true)
}

func (c *compactionController) AfterMessages(ctx context.Context, a *agent.Agent, limit int64, messageCountBefore int) {
	c.check(ctx, a, limit, addedContextTokens(c.session, messageCountBefore), false)
}

func (c *compactionController) check(ctx context.Context, a *agent.Agent, limit, added int64, includePendingUser bool) {
	applied := c.collect(ctx, false)
	if applied {
		added = 0
	}
	if !c.compaction.isEnabled(a) || limit <= 0 || ctx.Err() != nil {
		return
	}
	if includePendingUser {
		pending := inspectPendingUserTurn(c.session, c.accountedThrough)
		if !pending.hasPriorHistory {
			return
		}
		if !applied {
			added = pending.unbilledTokens
		}
	}
	input, output := c.session.Usage()
	blocking := a.CompactionTrigger()
	if blocking.ShouldCompact(input, output, added, limit) {
		if c.collect(ctx, true) {
			added = 0
			if includePendingUser && !inspectPendingUserTurn(c.session, c.accountedThrough).hasPriorHistory {
				return
			}
		}
		input, output = c.session.Usage()
		if ctx.Err() == nil && blocking.ShouldCompact(input, output, added, limit) {
			if err := c.compaction.compact(ctx, c.session, "", compactionReasonThreshold, c.events, includePendingUser); err != nil {
				c.events.Emit(Warning(err.Error(), a.Name()))
			}
		}
		return
	}
	if c.backgroundThreshold > 0 && c.job == nil && !hasPendingCompactionTools(c.session) {
		blockingLimit := blocking.TokenLimit(limit)
		if compaction.ShouldCompact(input, output, added, blockingLimit, c.backgroundThreshold) {
			c.job = c.compaction.startBackgroundJob(ctx, c.session, a, includePendingUser)
		}
	}
}

// collect returns true when applying a summary replaced the usage estimate.
func (c *compactionController) collect(ctx context.Context, wait bool) bool {
	if c.job == nil {
		return false
	}
	if wait {
		c.job.wait(ctx, c.compaction, c.session, c.events)
	} else {
		c.job.poll(ctx, c.compaction, c.session, c.events)
	}
	if c.job.done != nil {
		return false
	}
	applied := c.job.applied
	c.job = nil
	if applied {
		c.accountedThrough = len(session.ConversationItems(c.session.MessagesSnapshot()))
	}
	return applied
}

func (c *compactionController) Close(ctx context.Context) {
	c.collect(ctx, false)
	if c.job != nil {
		c.job.stop(c.events)
		c.job = nil
	}
}

func addedContextTokens(sess *session.Session, messageCountBefore int) int64 {
	// Delegated sub-session content never enters this session's prompt.
	own := sess.OwnMessages()
	estimator := compaction.NewEstimator(func(yield func(*chat.Message) bool) {
		for i := range own {
			if !yield(&own[i].Message) {
				return
			}
		}
	})
	var added int64
	for i := messageCountBefore; i < len(own); i++ {
		added += estimator.EstimateMessageTokens(&own[i].Message)
	}
	return added
}

type pendingUserTurn struct {
	tokens          int64
	unbilledTokens  int64
	estimator       compaction.Estimator
	startItem       int
	pendingIndices  []int
	hasPriorHistory bool
}

func isActiveConversationMessage(item session.Item) bool {
	return item.IsMessage() &&
		item.Message.Message.Role != chat.MessageRoleSystem &&
		!chat.IsUsageOnlyMessage(&item.Message.Message)
}

func newConversationEstimator(items []session.Item) compaction.Estimator {
	return compaction.NewEstimator(func(yield func(*chat.Message) bool) {
		for i := range items {
			if items[i].IsMessage() && items[i].Message.Message.Role != chat.MessageRoleSystem {
				if !yield(&items[i].Message.Message) {
					return
				}
			}
		}
	})
}

func inspectPendingUserTurn(sess *session.Session, accountedThrough int) pendingUserTurn {
	replay := session.ReplayItems(sess.MessagesSnapshot())
	conv := make([]session.Item, 0, len(replay))
	replayToConv := make([]int, len(replay))
	for rIdx, item := range replay {
		if item.IsMessage() && session.StreamRetryRoot(&item.Message.Message) != "" && session.IsEmptyStreamRetry(&item.Message.Message) {
			replayToConv[rIdx] = -1
			continue
		}
		replayToConv[rIdx] = len(conv)
		conv = append(conv, item)
	}
	w := session.LatestSummaryWindow(conv, time.Time{})

	replayStart := len(replay)
	for rIdx, cIdx := range replayToConv {
		if cIdx == w.StartIndex {
			replayStart = rIdx
			break
		}
	}

	res := pendingUserTurn{startItem: len(conv)}
	for r := len(replay) - 1; r >= replayStart; r-- {
		cIdx := replayToConv[r]
		if cIdx < 0 {
			break
		}
		if replay[r].IsMessage() && chat.IsUsageOnlyMessage(&replay[r].Message.Message) {
			break
		}
		if !isActiveConversationMessage(replay[r]) {
			continue
		}
		if replay[r].Message.Message.Role != chat.MessageRoleUser {
			break
		}
		res.pendingIndices = append(res.pendingIndices, cIdx)
		res.startItem = cIdx
	}

	for i := w.StartIndex; i < res.startItem; i++ {
		if isActiveConversationMessage(conv[i]) {
			res.hasPriorHistory = true
			break
		}
	}

	if len(res.pendingIndices) > 0 {
		res.estimator = newConversationEstimator(replay)
		for _, idx := range res.pendingIndices {
			toks := res.estimator.EstimateMessageTokens(&conv[idx].Message.Message)
			res.tokens += toks
			if idx >= accountedThrough {
				res.unbilledTokens += toks
			}
		}
	}
	return res
}

func estimateConversationTailTokens(items []session.Item, start int) int64 {
	if start >= len(items) {
		return 0
	}
	estimator := newConversationEstimator(items)
	var total int64
	for i := max(start, 0); i < len(items); i++ {
		if isActiveConversationMessage(items[i]) {
			total += estimator.EstimateMessageTokens(&items[i].Message.Message)
		}
	}
	return total
}
