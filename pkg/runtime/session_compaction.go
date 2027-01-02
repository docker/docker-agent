package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/compaction"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelerrors"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime/compactor"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
	"github.com/docker/docker-agent/pkg/tools/builtin/backgroundjobs"
)

var errCompactionBudgetExceeded = errors.New("compaction budget exhausted")

// ErrCompactionInProgress indicates that the session already has an active compaction.
var ErrCompactionInProgress = errors.New("compaction already in progress")

// Compaction reasons reported to BeforeCompaction / AfterCompaction hooks.
const (
	compactionReasonThreshold = "threshold"
	compactionReasonOverflow  = "overflow"
	compactionReasonManual    = "manual"
)

// compactionBudget bridges compaction orchestration to the owning runtime's
// budget tracking without coupling compactionCoordinator to budget internals.
type compactionBudget struct {
	prepareChild  func(ctx context.Context) (shareOpt Opt, finish func(parent *session.Session, a *agent.Agent, events EventSink))
	checkExceeded func(ctx context.Context, a *agent.Agent, events EventSink) error
	recordNative  func(ctx context.Context, sess *session.Session, a *agent.Agent, usage *chat.Usage, cost *float64, elapsed time.Duration, events EventSink)
}

type compactionDeps struct {
	hooks                  *hookRunner
	toolDeferrals          *tools.DeferralTracker
	modelsStore            func() ModelStore
	persistCompaction      func(ctx context.Context, sess *session.Session, input, output int64, item session.Item) error
	now                    func() time.Time
	resolveSessionAgent    func(sess *session.Session) *agent.Agent
	sessionModel           func(ctx context.Context, sess *session.Session, a *agent.Agent) provider.Provider
	effectiveModelIDFor    func(ctx context.Context, a *agent.Agent, convModel provider.Provider) modelsdev.ID
	discoveredContextLimit func(ctx context.Context, p provider.Provider) int64
	storeUsage             func(ctx context.Context, sess *session.Session)
	emitError              func(ctx context.Context, sess *session.Session, code, msg string, events EventSink)
	getTools               func(ctx context.Context, sess *session.Session, a *agent.Agent, span trace.Span, events EventSink, allowStart bool) ([]tools.Tool, error)
	prepareMessages        func(ctx context.Context, sess *session.Session, a *agent.Agent, p provider.Provider, msgs []chat.Message) []chat.Message
	activeBackgroundWork   func(sess *session.Session, a *agent.Agent) ([]activeBackgroundJob, []agenttool.RunningTask)
	budget                 compactionBudget
}

// compactionCoordinator owns session-compaction configuration, in-flight
// guards, orchestration, and context-window resolution for a LocalRuntime.
type compactionCoordinator struct {
	enabled bool
	active  sync.Map // session ID -> struct{}
	deps    compactionDeps
}

func (c *compactionCoordinator) init(deps compactionDeps) {
	c.deps = deps
}

func (c *compactionCoordinator) setEnabled(v bool) {
	c.enabled = v
}

// isEnabled reports whether automatic compaction (proactive threshold
// trigger, post-overflow recovery) is active for the given agent: the
// runtime-wide option ANDed with the agent's own `session_compaction`
// config. Manual /compact is intentionally not gated by either flag.
func (c *compactionCoordinator) isEnabled(a *agent.Agent) bool {
	return c.enabled && a.SessionCompaction()
}

func (c *compactionCoordinator) acquire(sessionID string) bool {
	_, loaded := c.active.LoadOrStore(sessionID, struct{}{})
	return !loaded
}

func (c *compactionCoordinator) release(sessionID string) {
	c.active.Delete(sessionID)
}

func (c *compactionCoordinator) isActive(sessionID string) bool {
	_, running := c.active.Load(sessionID)
	return running
}

func (c *compactionCoordinator) sessionAgentName(sess *session.Session) string {
	if c.deps.resolveSessionAgent != nil {
		if a := c.deps.resolveSessionAgent(sess); a != nil {
			return a.Name()
		}
	}
	return ""
}

func (c *compactionCoordinator) sessionModel(ctx context.Context, sess *session.Session, a *agent.Agent) provider.Provider {
	if c.deps.sessionModel != nil {
		return c.deps.sessionModel(ctx, sess, a)
	}
	return a.Model(ctx)
}

func (c *compactionCoordinator) effectiveModelID(ctx context.Context, a *agent.Agent, convModel provider.Provider) modelsdev.ID {
	if c.deps.effectiveModelIDFor != nil {
		return c.deps.effectiveModelIDFor(ctx, a, convModel)
	}
	if convModel != nil {
		return convModel.ID()
	}
	return getAgentModelID(ctx, a)
}

// compactWithReason runs a session compaction with the supplied reason and
// emits a TokenUsageEvent so the UI immediately reflects the new context
// pressure.
//
// reason is reported to BeforeCompaction / AfterCompaction hooks as
// CompactionReason. Use [compactionReasonThreshold] for proactive
// threshold-of-context triggers (90% by default, tunable via
// compaction_threshold), [compactionReasonOverflow] for post-overflow
// auto-recovery, or [compactionReasonManual] for user-invoked compactions.
//
// PreCompact hooks fire first via the legacy [hooks.Input.Source] field
// ("auto" / "tool_overflow" / "overflow" / "manual"); they may cancel the
// compaction or contribute additional steering text. BeforeCompaction
// hooks then fire inside [compactionCoordinator.doCompact] with
// [Input.CompactionReason] set to the canonical reason; they may veto or
// supply a custom summary.
func (c *compactionCoordinator) compactWithReason(ctx context.Context, sess *session.Session, additionalPrompt, reason string, events EventSink) error {
	return c.compact(ctx, sess, additionalPrompt, reason, events, false)
}

func (c *compactionCoordinator) compact(ctx context.Context, sess *session.Session, additionalPrompt, reason string, events EventSink, excludePendingUser bool) error {
	if !c.acquire(sess.ID) {
		return ErrCompactionInProgress
	}
	defer c.release(sess.ID)

	var pending pendingUserTurn
	if excludePendingUser {
		pending = inspectPendingUserTurn(sess, 0)
		if !pending.hasPriorHistory {
			return nil
		}
	}

	// Stamp the session ID on ctx so the compaction LLM call carries
	// `X-Cagent-Session-Id` to the gateway. Manual compaction
	// (via `Summarize` from the App) bypasses `runStreamLoop`'s seed;
	// internal callers (proactive threshold, overflow recovery) already
	// run with a stamped ctx, but re-stamping is idempotent.
	ctx = httpclient.ContextWithSessionID(ctx, sess.ID)
	a := c.deps.resolveSessionAgent(sess)

	source := preCompactSourceFor(reason)
	skip, msg, extraPrompt := c.deps.hooks.preCompact(ctx, sess, a, source, events)
	if skip {
		slog.WarnContext(ctx, "pre_compact hook signalled skip",
			"agent", a.Name(), "session_id", sess.ID, "source", source, "reason", msg)
		if msg != "" {
			events.Emit(Warning(msg, a.Name()))
		}
		return nil
	}
	additionalPrompt = joinPrompts(additionalPrompt, extraPrompt)

	if excludePendingUser && len(pending.pendingIndices) > 0 {
		result := c.generate(ctx, cloneExcludingConversationItems(sess, pending.pendingIndices), a, additionalPrompt, reason, events, pending.tokens, pending.estimator)
		if result != nil {
			if result.FirstKeptEntry <= 0 || result.FirstKeptEntry > pending.startItem {
				result.FirstKeptEntry = pending.startItem
			}
			result.InputTokens += estimateConversationTailTokens(session.ConversationItems(sess.MessagesSnapshot()), result.FirstKeptEntry)
			outcome := c.applyResult(ctx, sess, a, result, reason, events)
			events.Emit(SessionCompactionCompleted(sess.ID, outcome, a.Name()))
		}
	} else {
		c.doCompact(ctx, sess, a, additionalPrompt, reason, events)
	}

	// Emit a TokenUsageEvent so the sidebar immediately reflects the
	// compaction: tokens drop to the summary size, context % drops, and
	// cost increases by the summary generation cost.
	convModel := c.sessionModel(ctx, sess, a)
	modelID := c.effectiveModelID(ctx, a, convModel)
	contextLimit := c.effectiveContextLimit(ctx, a, c.resolveContextLimit(ctx, convModel, modelID))
	c.deps.storeUsage(ctx, sess)
	events.Emit(NewTokenUsageEvent(sess.ID, a.Name(), SessionUsage(sess, contextLimit, a.CompactionTrigger().EffectiveFraction(contextLimit))))
	return nil
}

func cloneExcludingConversationItems(sess *session.Session, excludeIndices []int) *session.Session {
	clone := sess.Clone()
	items := session.ConversationItems(clone.Messages)
	filtered := make([]session.Item, 0, max(len(items)-len(excludeIndices), 0))
	for i, item := range items {
		if !slices.Contains(excludeIndices, i) {
			filtered = append(filtered, item)
		}
	}
	clone.Messages = filtered
	return clone
}

// runLiveRequest performs one queued manual compaction, forwarding all
// resulting events to the request's sink. When no terminal compaction event
// was emitted (a pre_compact or before_compaction hook vetoed the run), a
// completed/skipped event is synthesized, mirroring App.CompactSession's
// behavior for the root /compact path.
func (c *compactionCoordinator) runLiveRequest(ctx context.Context, sess *session.Session, req liveCompactionRequest) {
	// With ctx already cancelled (a teardown drain after Ctrl+C), attempting
	// the compaction model call would fail immediately and emit a noisy
	// started/failed pair. Consume the request and report a single terminal
	// skipped event instead, so the requester still observes a terminal
	// signal without a phantom failure.
	if ctx.Err() != nil {
		slog.InfoContext(ctx, "Skipping explicit compaction for live session: context already cancelled",
			"session_id", sess.ID, "agent", c.sessionAgentName(sess))
		req.events.Emit(SessionCompactionCompleted(sess.ID, CompactionOutcomeSkipped, c.sessionAgentName(sess)))
		return
	}

	slog.InfoContext(ctx, "Running explicit compaction for live session",
		"session_id", sess.ID, "agent", c.sessionAgentName(sess))

	completed := false
	sink := EventSinkFunc(func(event Event) {
		if e, ok := event.(*SessionCompactionEvent); ok && e.Status == "completed" {
			completed = true
		}
		req.events.Emit(event)
	})
	if err := c.compactWithReason(ctx, sess, req.additionalPrompt, compactionReasonManual, sink); err != nil {
		c.deps.emitError(ctx, sess, "", err.Error(), sink)
	}
	if !completed {
		req.events.Emit(SessionCompactionCompleted(sess.ID, CompactionOutcomeSkipped, c.sessionAgentName(sess)))
	}
}

// doCompact orchestrates a session compaction. It is intentionally thin:
// the heavy lifting (extracting the conversation, running the LLM, computing
// the kept-tail boundary) lives in [compactor]; this function
// owns only what's runtime-private: hook dispatch, session mutation, event
// emission, and persistence.
//
// reason is one of [compactionReasonThreshold] (proactive threshold trigger),
// [compactionReasonOverflow] (post-overflow recovery) or
// [compactionReasonManual] (user-invoked /compact). It is forwarded to
// BeforeCompaction / AfterCompaction hooks.
//
// Hook integration:
//   - BeforeCompaction fires first. If a hook denies (Decision: "block"),
//     the runtime returns immediately without emitting any compaction
//     events; the conversation is left untouched.
//   - If a BeforeCompaction hook supplies a non-empty Summary in
//     HookSpecificOutput, the runtime applies that summary verbatim and
//     skips both native and LLM-based summarization. The kept-tail policy
//     stays consistent across the hook and LLM paths via
//     [compactor.ComputeFirstKeptEntry]; native compaction keeps no tail
//     (see [compactionCoordinator.compactNatively]).
//   - AfterCompaction fires after the summary has been applied; it is
//     observational.
//
// If no hooks are configured for any of these events, control flow is
// behaviourally identical to the original, hookless implementation.
//
// Note: the runtime does NOT re-fire session_start with Source="compact".
// session_start hook output is held as transient context that is threaded
// into every model call (see [hookRunner.sessionStart]), so
// env / cwd / OS info is automatically present after a compaction without
// any extra dispatch.
func (c *compactionCoordinator) doCompact(ctx context.Context, sess *session.Session, a *agent.Agent, additionalPrompt, reason string, events EventSink) {
	result := c.generate(ctx, sess, a, additionalPrompt, reason, events, 0, compaction.Estimator{})
	if result == nil {
		return
	}
	outcome := c.applyResult(ctx, sess, a, result, reason, events)
	events.Emit(SessionCompactionCompleted(sess.ID, outcome, a.Name()))
}

func (c *compactionCoordinator) generate(ctx context.Context, sess *session.Session, a *agent.Agent, additionalPrompt, reason string, events EventSink, reserveTokens int64, estimator compaction.Estimator) (result *compactor.Result) {
	convModel := c.sessionModel(ctx, sess, a)
	contextLimit, limitErr := c.contextLimitCheckedFor(ctx, a, convModel)
	keepLimit := contextLimit
	if primaryLimit := c.resolveContextLimit(ctx, convModel, c.effectiveModelID(ctx, a, convModel)); primaryLimit > 0 {
		if keepLimit <= 0 || primaryLimit < keepLimit {
			keepLimit = primaryLimit
		}
	}

	// before_compaction: hooks can veto or supply a custom summary.
	pre := c.deps.hooks.beforeCompaction(ctx, sess, a, reason, contextLimit, events)
	if pre != nil && !pre.Allowed {
		slog.InfoContext(ctx, "Session compaction skipped by before_compaction hook",
			"session_id", sess.ID, "agent", a.Name(), "reason", reason,
			"hook_message", pre.Message,
		)
		return nil
	}

	slog.DebugContext(ctx, "Generating summary for session", "session_id", sess.ID, "reason", reason)
	events.Emit(SessionCompaction(sess.ID, "started", a.Name()))
	// outcome qualifies the terminal "completed" event: "applied" when a
	// summary was written to the session, "skipped" for no-ops (nothing
	// to compact, empty model output), "failed" when an error was
	// emitted. UIs use it to avoid announcing success for a compaction
	// that did nothing.
	outcome := CompactionOutcomeApplied
	defer func() {
		if result == nil {
			events.Emit(SessionCompactionCompleted(sess.ID, outcome, a.Name()))
		}
	}()

	// Choose the strategy: a hook-supplied summary if before_compaction
	// returned one, then provider-native compaction when the model opts in,
	// otherwise the default LLM strategy.
	result = summaryFromHook(sess, a, pre, keepLimit, reserveTokens, estimator)
	if result == nil {
		native, err := nativeCompactor(ctx, a, convModel)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to generate session summary", "error", err)
			c.deps.emitError(ctx, sess, "", err.Error(), events)
			outcome = CompactionOutcomeFailed
			return nil
		}
		if native != nil {
			result, err = c.compactNatively(ctx, sess, a, native, additionalPrompt, events)
		} else {
			if limitErr != nil {
				c.deps.emitError(ctx, sess, "", limitErr.Error(), events)
				outcome = CompactionOutcomeFailed
				return nil
			}
			if contextLimit <= 0 {
				slog.WarnContext(ctx, "Session compaction cannot run: summary model context window unknown",
					"session_id", sess.ID, "agent", a.Name())
				events.Emit(WarningForSession(sess.ID, unknownContextWindowMessage(ctx, a, convModel), a.Name()))
				outcome = CompactionOutcomeFailed
				return nil
			}
			result, err = compactor.RunLLM(ctx, compactor.LLMArgs{
				Session:          sess,
				Agent:            a,
				Model:            convModel,
				AdditionalPrompt: additionalPrompt,
				ContextLimit:     contextLimit,
				ReserveTokens:    reserveTokens,
				KeepContextLimit: keepLimit,
				Estimator:        estimator,
				RunAgent: func(ctx context.Context, summaryAgent *agent.Agent, summarySession *session.Session) error {
					return c.runCompactionAgent(ctx, summaryAgent, summarySession, sess, events)
				},
			})
		}
		if errors.Is(err, errCompactionBudgetExceeded) {
			outcome = CompactionOutcomeSkipped
			return nil
		}
		if err != nil {
			slog.ErrorContext(ctx, "Failed to generate session summary", "error", err)
			c.deps.emitError(ctx, sess, "", err.Error(), events)
			outcome = CompactionOutcomeFailed
			return nil
		}
		if result == nil {
			// Empty summary — bail without applying anything.
			outcome = CompactionOutcomeSkipped
			return nil
		}
	}

	return result
}

func (c *compactionCoordinator) applyResult(ctx context.Context, sess *session.Session, a *agent.Agent, result *compactor.Result, reason string, events EventSink) string {
	contextLimit := c.contextLimitFor(ctx, a, c.sessionModel(ctx, sess, a))
	// Capture the pre-compaction token counts so the after_compaction
	// hook can observe what was summarized ("compacted from X to Y").
	// We snapshot before applying the result because the apply step
	// resets sess.OutputTokens to 0 and replaces sess.InputTokens with
	// the new summary's estimated size.
	preInputTokens, preOutputTokens := sess.Usage()

	summary := result.Summary
	inputTokens := result.InputTokens
	if !result.Verbatim {
		if bgNote := c.activeBackgroundSummary(sess, a); bgNote != "" {
			summary = summary + "\n\n" + bgNote
			baseTokens := compaction.EstimateMessageTokens(&chat.Message{
				Role:    chat.MessageRoleUser,
				Content: session.SummaryMessageContent(result.Summary),
			})
			updatedTokens := compaction.EstimateMessageTokens(&chat.Message{
				Role:    chat.MessageRoleUser,
				Content: session.SummaryMessageContent(summary),
			})
			if delta := updatedTokens - baseTokens; delta > 0 {
				inputTokens += delta
			}
		}
	}

	// Apply and persist the summary as one intrinsic successful-compaction step.
	compactionID := uuid.NewV4().String()
	item := session.Item{
		CompactionID:   compactionID,
		Summary:        summary,
		FirstKeptEntry: result.FirstKeptEntry,
		Cost:           result.Cost,
		Unpriced:       result.Unpriced,
		Model:          result.Model,
		Usage:          summaryUsage(result),
		Compaction:     result.Compaction,
	}
	// Atomically persist the metadata and summary before mutating the live
	// session. A failed write is a failed compaction: no success summary event
	// is emitted and the in-memory continuation remains unchanged.
	if err := c.deps.persistCompaction(ctx, sess, inputTokens, 0, item); err != nil {
		slog.ErrorContext(ctx, "Failed to persist session compaction", "session_id", sess.ID, "error", err)
		c.deps.emitError(ctx, sess, "", fmt.Sprintf("Failed to persist session compaction: %v", err), events)
		return CompactionOutcomeFailed
	}

	if result.Compaction != nil && c.deps.toolDeferrals != nil {
		c.deps.toolDeferrals.Reset(sess.ID)
	}
	slog.DebugContext(ctx, "Generated session summary", "session_id", sess.ID, "summary_length", len(summary))
	events.Emit(SessionSummaryWithID(sess.ID, compactionID, summary, a.Name(), result.FirstKeptEntry, result.Cost, result.Model, summaryUsage(result)))

	// after_compaction: observational. Fired only when a summary was
	// actually applied to the session. The hook receives the
	// pre-compaction token counts (what was summarized) so observability
	// handlers can compute "compacted from X to Y"; the new (lower)
	// counts live on sess.InputTokens / sess.OutputTokens after this
	// returns and are exposed via the next TokenUsageEvent.
	c.deps.hooks.afterCompaction(ctx, sess, a, reason, contextLimit, preInputTokens, preOutputTokens, summary, events)
	return CompactionOutcomeApplied
}

type activeBackgroundJob struct {
	job         backgroundjobs.RunningJob
	ownerAgent  string // non-empty when owned by another agent's toolset (e.g. before a handoff)
	canHandBack bool   // true when the compacting agent can hand back to ownerAgent
}

func (c *compactionCoordinator) activeBackgroundSummary(sess *session.Session, a *agent.Agent) string {
	if c.deps.activeBackgroundWork == nil {
		return ""
	}
	jobs, tasks := c.deps.activeBackgroundWork(sess, a)
	if len(jobs) == 0 && len(tasks) == 0 {
		return ""
	}
	now := time.Now
	if c.deps.now != nil {
		now = c.deps.now
	}
	return formatActiveBackgroundWork(now(), jobs, tasks)
}

func formatActiveBackgroundWork(now time.Time, jobs []activeBackgroundJob, tasks []agenttool.RunningTask) string {
	if len(jobs) == 0 && len(tasks) == 0 {
		return ""
	}

	var ownJobs, otherAgentJobs []activeBackgroundJob
	for _, j := range jobs {
		if j.ownerAgent == "" {
			ownJobs = append(ownJobs, j)
		} else {
			otherAgentJobs = append(otherAgentJobs, j)
		}
	}

	var b strings.Builder
	b.WriteString("## Active Background Work\n")
	b.WriteString("The following background work was still running when the conversation was compacted:")

	if len(ownJobs) > 0 {
		b.WriteString("\n\n### Background Jobs (inspect with `view_background_job` or wait with `wait_background_job`)")
		for _, j := range ownJobs {
			elapsed := max(now.Sub(j.job.StartTime).Round(time.Second), 0)
			fmt.Fprintf(&b, "\n- `%s` (running for %s)", j.job.ID, elapsed)
		}
	}

	if len(otherAgentJobs) > 0 {
		b.WriteString("\n\n### Background Jobs (owned by another agent; not accessible via this agent's background job tools)")
		for _, j := range otherAgentJobs {
			elapsed := max(now.Sub(j.job.StartTime).Round(time.Second), 0)
			if j.canHandBack {
				fmt.Fprintf(&b, "\n- `%s` (owner agent `%s`; hand back to `%s` to inspect or wait; running for %s)", j.job.ID, j.ownerAgent, j.ownerAgent, elapsed)
			} else {
				fmt.Fprintf(&b, "\n- `%s` (owner agent `%s`; running for %s)", j.job.ID, j.ownerAgent, elapsed)
			}
		}
	}

	if len(tasks) > 0 {
		b.WriteString("\n\n### Background Subagents (inspect with `view_background_agent` or wait with `wait_background_agents`)")
		for _, task := range tasks {
			elapsed := max(now.Sub(task.StartTime).Round(time.Second), 0)
			fmt.Fprintf(&b, "\n- `%s`: agent `%s` (running for %s)", task.ID, task.AgentName, elapsed)
		}
	}

	return b.String()
}

// summaryUsage lifts a result's usage into the *chat.Usage form session
// items and events carry, mapping the zero value (hook-supplied summaries,
// no LLM call) to nil so nothing pretends tokens were consumed.
func summaryUsage(result *compactor.Result) *chat.Usage {
	if result.Usage == (chat.Usage{}) {
		return nil
	}
	return new(result.Usage)
}

// summaryFromHook lifts a before_compaction hook's Summary verdict into
// a [compactor.Result] that the runtime can apply with the same code
// path as the LLM strategy. Returns nil when no hook supplied a
// summary (the caller then tries native compaction, else [compactor.RunLLM]).
//
// The hook only contributes the summary text; the runtime fills in the
// kept-tail boundary (matching the LLM path's policy) and estimates the
// summary's token count for session bookkeeping. The Result.Cost is
// left at its zero value because no LLM call ran — the hook produced
// the summary itself, so there's nothing to bill.
func summaryFromHook(sess *session.Session, a *agent.Agent, pre *hooks.Result, contextLimit, reserveTokens int64, estimator compaction.Estimator) *compactor.Result {
	if pre == nil || pre.Summary == "" {
		return nil
	}
	slog.Debug("Using compaction summary from before_compaction hook",
		"session_id", sess.ID, "agent", a.Name(), "summary_length", len(pre.Summary))
	summaryTokens := estimator.EstimateMessageTokens(&chat.Message{
		Role:    chat.MessageRoleUser,
		Content: session.SummaryMessageContent(pre.Summary),
	})
	return &compactor.Result{
		Summary:        pre.Summary,
		FirstKeptEntry: compactor.ComputeFirstKeptEntryWithReserve(sess, contextLimit, summaryTokens, reserveTokens, estimator),
		// Estimate the summary's token count for session bookkeeping;
		// no LLM was called so Cost stays at the zero value.
		InputTokens: summaryTokens,
		Verbatim:    true,
	}
}

// contextLimit returns the context-window limit of the model that generates
// the summary: the dedicated compaction model when one is configured,
// otherwise the agent's own model. Returns 0 when it can't be resolved.
// Failure is non-fatal: a before_compaction hook may supply its own summary
// and never need the model definition. The LLM strategy itself enforces
// ContextLimit > 0.
//
// See [compactionCoordinator.resolveContextLimit] for the resolution order;
// we pass the cloned summary-call provider so its provider_opts (which match
// the underlying model) are considered.
func (c *compactionCoordinator) contextLimit(ctx context.Context, a *agent.Agent) int64 {
	return c.contextLimitFor(ctx, a, nil)
}

func (c *compactionCoordinator) contextLimitFor(ctx context.Context, a *agent.Agent, convModel provider.Provider) int64 {
	limit, err := c.contextLimitCheckedFor(ctx, a, convModel)
	if err != nil {
		slog.DebugContext(ctx, "Compaction context window unresolvable", "error", err)
	}
	return limit
}

func (c *compactionCoordinator) contextLimitChecked(ctx context.Context, a *agent.Agent) (int64, error) {
	return c.contextLimitCheckedFor(ctx, a, nil)
}

func (c *compactionCoordinator) contextLimitCheckedFor(ctx context.Context, a *agent.Agent, convModel provider.Provider) (int64, error) {
	if a == nil {
		return 0, nil
	}
	model := compactionSummaryModel(ctx, a, convModel)
	if model == nil {
		return 0, nil
	}
	summaryModel, err := provider.Clone(ctx, model,
		options.WithStructuredOutput(nil),
		options.WithMaxTokens(compactor.MaxSummaryTokens),
	)
	if err != nil {
		return 0, fmt.Errorf("resolving compaction context window: %w", err)
	}
	return c.resolveContextLimit(ctx, summaryModel, summaryModel.ID()), nil
}

// compactionSummaryModel returns the model that makes the summary call: the
// dedicated compaction model when one is configured, otherwise convModel (or
// the agent's own model when convModel is nil).
func compactionSummaryModel(ctx context.Context, a *agent.Agent, convModel provider.Provider) provider.Provider {
	if m := a.CompactionModel(); m != nil {
		return m
	}
	if convModel != nil {
		return convModel
	}
	return a.Model(ctx)
}

// unknownContextWindowMessage tells the user which model's context window is
// missing and how to declare it, without guessing a limit.
func unknownContextWindowMessage(ctx context.Context, a *agent.Agent, convModel provider.Provider) string {
	const fix = "Define that model in the models section with context_window set to its context window (inline provider/model references cannot set context_window), or point compaction_model at a model with a known context window."
	model := compactionSummaryModel(ctx, a, convModel)
	if model == nil {
		return "Session compaction failed: the summary model's context window is unknown. " + fix
	}
	if a.CompactionModel() != nil {
		return fmt.Sprintf("Session compaction failed: the compaction model %q has no known context window. %s", model.ID().String(), fix)
	}
	return fmt.Sprintf("Session compaction failed: model %q has no known context window, and it also runs the summary because no compaction_model is set. %s", model.ID().String(), fix)
}

// effectiveContextLimit returns the context budget the running session
// operates within: the primary model's window, capped by the dedicated
// compaction model's (smaller) window when one is configured. It drives both
// the proactive compaction trigger and the UI context gauge, so the gauge
// fills to the compaction threshold (~90% by default) right as compaction
// fires and the summary call can always ingest the conversation it must
// compact. This is the maintainers' resolution
// for issue #3241 for the case where the dedicated compaction model has the
// smaller context window.
//
// With no dedicated compaction model it is simply primaryLimit (behaviour
// unchanged). A non-positive compaction limit (an unresolvable compaction-model
// definition) falls back to primaryLimit so a misconfigured compaction model
// never suppresses compaction; conversely, when only the compaction model's
// window is resolvable (e.g. a local primary absent from the catalogue), that
// window is used so compaction still runs.
func (c *compactionCoordinator) effectiveContextLimit(ctx context.Context, a *agent.Agent, primaryLimit int64) int64 {
	if a == nil || a.CompactionModel() == nil {
		return primaryLimit
	}
	compactionLimit := c.contextLimit(ctx, a)
	if compactionLimit <= 0 {
		return primaryLimit
	}
	if primaryLimit <= 0 {
		return compactionLimit
	}
	return min(primaryLimit, compactionLimit)
}

// capAttribution resolves the identity of the agent's dedicated compaction
// model together with both models' context windows, for callers that need to
// attribute a possibly-capped effective context limit to the model that
// imposes it. Returns a zero compactionModel and zero limits when the agent
// has no dedicated compaction model configured.
func (c *compactionCoordinator) capAttribution(ctx context.Context, a *agent.Agent, modelID modelsdev.ID) (compactionModel string, primaryLimit, compactionLimit int64) {
	if a == nil {
		return "", 0, 0
	}
	cm := a.CompactionModel()
	if cm == nil {
		return "", 0, 0
	}
	return cm.ID().String(), c.resolveContextLimit(ctx, a.Model(ctx), modelID), c.contextLimit(ctx, a)
}

// compactionCaps reports whether a dedicated compaction model's window
// actually reduces the effective context limit below the primary model's
// own window — the condition under which UIs should attribute the cap to
// the compaction model.
func compactionCaps(primaryLimit, compactionLimit int64) bool {
	return compactionLimit > 0 && compactionLimit < primaryLimit
}

// resolveContextLimit resolves the effective context window size for a
// model. Resolution order:
//
//  1. The window the user declared, when set, is authoritative: the
//     model-level context_window, or provider_opts.context_size for DMR
//     (see [latest.ModelConfig.ContextWindow]). This makes compaction work
//     for models that aren't catalogued in models.dev (e.g. a HuggingFace
//     GGUF or a custom openai_responses endpoint).
//  2. Otherwise, the provider's discovered runtime context window.
//  3. Otherwise, the models.dev catalogue limit looked up by id.
//  4. Otherwise, 0 (caller treats this as "can't compact").
func (c *compactionCoordinator) resolveContextLimit(ctx context.Context, p provider.Provider, id modelsdev.ID) int64 {
	if n := declaredContextLimit(p); n > 0 {
		return n
	}
	if c.deps.discoveredContextLimit != nil {
		if n := c.deps.discoveredContextLimit(ctx, p); n > 0 {
			return n
		}
	}
	if c.deps.modelsStore != nil {
		if store := c.deps.modelsStore(); store != nil {
			m, err := store.GetModel(ctx, id)
			if err == nil && m != nil && m.Limit.Context > 0 {
				return int64(m.Limit.Context)
			}
		}
	}
	return 0
}

// declaredContextLimit returns the context window declared for a provider's
// resolved [latest.ModelConfig], or 0 when none applies. resolveContextLimit
// checks it first; for models absent from the models.dev catalogue it and the
// provider's discovered window (see discoveredContextLimit) are the only
// sources.
func declaredContextLimit(p provider.Provider) int64 {
	if p == nil {
		return 0
	}
	cfg := p.BaseConfig()
	return cfg.ModelConfig.EffectiveContextWindow()
}

// runCompactionAgent runs an agent against a sub-session for compaction.
// It is the runtime-side glue [compactor] invokes via callback,
// which avoids creating an import cycle on pkg/runtime.
//
// The summary uses the parent's pricing and budgets, even when invoked manually.
func (c *compactionCoordinator) runCompactionAgent(ctx context.Context, a *agent.Agent, sess, parent *session.Session, events EventSink) error {
	opts := []Opt{WithSessionCompaction(false)}
	if c.deps.modelsStore != nil {
		if store := c.deps.modelsStore(); store != nil {
			opts = append(opts, WithModelStore(store))
		}
	}
	if c.deps.now != nil {
		opts = append(opts, WithClock(c.deps.now))
	}
	var finishBudget func(parent *session.Session, a *agent.Agent, events EventSink)
	if c.deps.budget.prepareChild != nil {
		var shareOpt Opt
		shareOpt, finishBudget = c.deps.budget.prepareChild(ctx)
		if shareOpt != nil {
			opts = append(opts, shareOpt)
		}
	}

	t := team.New(team.WithAgents(a))
	rt, err := New(ctx, t, opts...)
	if err != nil {
		return err
	}

	var runErr error
	for event := range rt.RunStream(ctx, sess) {
		switch e := event.(type) {
		case *BudgetExceededEvent:
			// Never let the child's synthetic stop message replace the conversation.
			runErr = errCompactionBudgetExceeded
			events.Emit(Warning(fmt.Sprintf("Compaction skipped: %s limit reached (used %s of %s).", e.ConfigPath, e.Used, e.Max), a.Name()))
		case *ErrorEvent:
			if runErr == nil {
				runErr = errors.New(e.Error)
				// Keep token overflows typed so the compactor can retry smaller.
				if e.Code == ErrorCodeContextExceeded {
					runErr = childTokenOverflowError{msg: e.Error}
				}
			}
		}
	}
	if finishBudget != nil {
		finishBudget(parent, a, events)
	}
	return runErr
}

// childTokenOverflowError carries a compaction child run's context_exceeded error:
// the message stays verbatim while [modelerrors.OverflowKindOf] still sees a
// token overflow.
type childTokenOverflowError struct{ msg string }

func (e childTokenOverflowError) Error() string { return e.msg }

func (e childTokenOverflowError) Unwrap() error {
	return &modelerrors.ContextOverflowError{Underlying: errors.New(e.msg), Kind: modelerrors.OverflowKindTokens}
}

// preCompactSourceFor maps the canonical compaction reason
// ([compactionReasonThreshold] / [compactionReasonOverflow] /
// [compactionReasonManual]) onto the [hooks.Input.Source] string
// surfaced by the pre_compact hook ("auto" / "overflow" / "manual").
// Unknown reasons fall through unchanged so future, more specific
// reasons (e.g. "tool_overflow") can be forwarded verbatim without
// touching this map.
func preCompactSourceFor(reason string) string {
	switch reason {
	case compactionReasonThreshold:
		return "auto"
	case compactionReasonOverflow:
		return "overflow"
	case compactionReasonManual:
		return "manual"
	default:
		return reason
	}
}

// joinPrompts concatenates two non-empty prompt fragments with a blank
// line, returning whichever is non-empty when the other isn't. Used by
// compactWithReason to splice pre_compact's additional_context into
// the caller's additionalPrompt without having to special-case empty
// strings at the callsite.
func joinPrompts(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "\n\n" + b
	}
}

func (r *LocalRuntime) compactionDeps() compactionDeps {
	return compactionDeps{
		hooks:         &r.hooks,
		toolDeferrals: &r.toolDeferrals,
		modelsStore:   func() ModelStore { return r.models.store },
		persistCompaction: func(ctx context.Context, sess *session.Session, input, output int64, item session.Item) error {
			return r.sessionStore.PersistCompaction(ctx, sess, input, output, item)
		},
		now:                    func() time.Time { return r.now() },
		resolveSessionAgent:    r.resolveSessionAgent,
		sessionModel:           r.sessionModel,
		effectiveModelIDFor:    r.effectiveModelIDFor,
		discoveredContextLimit: r.models.discoveredContextLimit,
		storeUsage:             r.storeUsage,
		emitError:              r.emitError,
		getTools:               r.toolsets.getTools,
		prepareMessages:        r.prepareMessagesForCompaction,
		activeBackgroundWork:   r.activeBackgroundWork,
		budget: compactionBudget{
			prepareChild: func(ctx context.Context) (Opt, func(parent *session.Session, a *agent.Agent, events EventSink)) {
				budget := r.ensureBudgetFor(ctx)
				warnUnpriced := !budget.unpricedSpend()
				return withSharedBudget(budget), func(parent *session.Session, a *agent.Agent, events EventSink) {
					if budget == nil {
						return
					}
					if warnUnpriced && budget.unpricedSpend() {
						events.Emit(Warning(unpricedSpendWarning, a.Name()))
					}
					events.Emit(BudgetUsage(parent.ID, a.Name(), budget.snapshot()))
				}
			},
			checkExceeded: func(ctx context.Context, a *agent.Agent, events EventSink) error {
				if breach := r.ensureBudgetFor(ctx).exceededFor(a.Name()); breach != nil {
					events.Emit(Warning(fmt.Sprintf("Compaction skipped: %s limit reached (used %s of %s).", breach.configPath(), breach.Used, breach.Max), a.Name()))
					return errCompactionBudgetExceeded
				}
				return nil
			},
			recordNative: r.recordBudget,
		},
	}
}

func (r *LocalRuntime) activeBackgroundWork(sess *session.Session, a *agent.Agent) ([]activeBackgroundJob, []agenttool.RunningTask) {
	var jobs []activeBackgroundJob
	if sess != nil && sess.ID != "" {
		seen := make(map[*backgroundjobs.ToolSet]struct{})
		collectJobs := func(toolSets []tools.ToolSet, ownerAgent string, canHandBack bool) {
			for _, ts := range toolSets {
				for _, bg := range tools.FindAll[*backgroundjobs.ToolSet](ts) {
					if _, ok := seen[bg]; ok {
						continue
					}
					seen[bg] = struct{}{}
					for _, job := range bg.RunningJobs() {
						if job.SessionID != sess.ID {
							continue
						}
						jobs = append(jobs, activeBackgroundJob{
							job:         job,
							ownerAgent:  ownerAgent,
							canHandBack: canHandBack,
						})
					}
				}
			}
		}
		if a != nil {
			collectJobs(a.ToolSets(), "", false)
		}
		collectJobs(sess.ExtraToolSets, "", false)
		if r.team != nil {
			handoffsAllowed := sess.AgentName == "" || sess.AllowsAgentHandoffs()
			for _, other := range r.team.ReachableAgents() {
				if other == nil || other == a {
					continue
				}
				canHandBack := handoffsAllowed && a != nil && slices.ContainsFunc(a.Handoffs(), func(target *agent.Agent) bool {
					return target != nil && target.Name() == other.Name()
				})
				collectJobs(other.ToolSets(), other.Name(), canHandBack)
			}
		}
		if len(jobs) > 1 {
			slices.SortFunc(jobs, func(a, b activeBackgroundJob) int {
				if c := a.job.StartTime.Compare(b.job.StartTime); c != 0 {
					return c
				}
				if c := cmp.Compare(a.job.ID, b.job.ID); c != 0 {
					return c
				}
				return cmp.Compare(a.ownerAgent, b.ownerAgent)
			})
		}
	}

	var tasks []agenttool.RunningTask
	if r.delegation.bgAgents != nil {
		for _, task := range r.delegation.bgAgents.RunningTasks() {
			if sess == nil || task.ParentSessionID == "" || task.ParentSessionID == sess.ID {
				tasks = append(tasks, task)
			}
		}
	}
	return jobs, tasks
}

// Summarize generates a summary for the session based on the conversation history.
// The additionalPrompt parameter allows users to provide additional instructions
// for the summarization (e.g., "focus on code changes" or "include action items").
//
// Summarize is the public entry point used by user-driven /compact actions; it
// reports compactionReasonManual to BeforeCompaction / AfterCompaction hooks
// and "manual" to PreCompact hooks.
// Internal callers (proactive threshold, overflow recovery) use
// [compactionCoordinator.compactWithReason] directly to forward a more specific reason.
func (r *LocalRuntime) Summarize(ctx context.Context, sess *session.Session, additionalPrompt string, events EventSink) {
	// Manual compaction bypasses RunStream, but native compaction may start tools.
	ctx = genai.WithConversationID(ctx, sess.ID)
	ctx = tools.WithHandlerScope(ctx, tools.HandlerScope{
		Elicitation: r.elicitationHandler,
		OAuthSuccess: func() {
			events.Emit(Authorization(tools.ElicitationActionAccept, r.resolveSessionAgent(sess).Name()))
		},
	})
	r.toolsets.configureHandlers(r.resolveSessionAgent(sess))
	if err := r.compaction.compactWithReason(ctx, sess, additionalPrompt, compactionReasonManual, events); err != nil {
		r.emitError(ctx, sess, "", err.Error(), events)
	}
}
