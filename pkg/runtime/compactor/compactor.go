// Package compactor owns session-aware compaction work that used to live
// inline in pkg/runtime: extracting the conversation to summarize,
// computing the kept-tail boundary, and running the default LLM-based
// summarization strategy.
//
// The runtime calls into this package once it has decided that
// compaction should run (proactive and background triggers in
// compaction_controller.go, overflow recovery in loop_steps.go, manual
// /compact via Summarize) and once it has dispatched the
// before_compaction hook (which may supply its own summary, in which case
// only [ComputeFirstKeptEntry] is used and [RunLLM] is skipped).
// The runtime owns event emission and session mutation; this package
// produces the summary text and reports the structural facts the
// runtime needs to apply it.
//
// This separation is deliberate: nothing in here imports pkg/runtime,
// which keeps the dependency direction clean (runtime → compactor) and
// lets future strategies (a non-LLM truncator, a remote summarizer, a
// model-specific variant) live alongside [RunLLM] without bloating the
// runtime package.
package compactor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/compaction"
	"github.com/docker/docker-agent/pkg/hooks/builtins"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelerrors"
	"github.com/docker/docker-agent/pkg/session"
)

// MaxSummaryTokens caps the summary's output length when using the
// default LLM strategy. Exposed because the runtime clones the summary
// model with this cap when resolving its context window. For small context
// windows the effective cap is scaled down via [summaryTokenBudget] so the summary call
// never consumes more than a quarter of the window.
const MaxSummaryTokens = 16_000

// maxKeepTokens is the runtime's policy for how much recent
// conversation to preserve verbatim across a compaction. Messages
// fitting in this window are kept aside; the rest are the candidates
// to summarize. For small context windows the effective budget is
// scaled down via [keepTokenBudget] so the kept tail never occupies
// more than a fifth of the window.
const maxKeepTokens = 20_000

// maxSummaryOverflowRetries bounds how many times a summary request that
// overflowed the model's window is retried with half the conversation.
const maxSummaryOverflowRetries = 3

// summaryTokenBudget returns the output-token cap for the summary
// call, scaled to the context window. The fixed [MaxSummaryTokens]
// cap works for large windows but exceeds small ones entirely (e.g. a
// local model with provider_opts.context_size of 8k), which used to
// leave no room for the conversation being summarized — the
// summarizer then received an empty conversation and produced a
// confused non-summary that wiped the session history.
func summaryTokenBudget(contextLimit int64) int64 {
	return min(MaxSummaryTokens, contextLimit/4)
}

// keepTokenBudget returns the verbatim-keep budget for a compaction,
// scaled to the context window so that the kept tail plus summaryTokens
// and any reserved tokens for preserved trailing messages fit within
// keepLimit. A non-positive keepLimit (hook-supplied summaries may run
// without a resolvable model definition) falls back to the unscaled policy.
func keepTokenBudget(keepLimit, summaryTokens, reserveTokens int64) int64 {
	budget := int64(maxKeepTokens)
	if keepLimit > 0 {
		budget = min(budget, keepLimit/5)
	}
	if keepLimit <= 0 {
		if reserveTokens > 0 {
			return max(0, budget-reserveTokens)
		}
		return budget
	}
	if summaryTokens <= 0 && reserveTokens <= 0 {
		return budget
	}
	available := keepLimit - max(summaryTokens, 0) - max(reserveTokens, 0)
	return max(0, min(budget, available))
}

// Result is the structural outcome of running a compaction strategy.
// The runtime applies it to the parent session by appending a
// session.Item with FirstKeptEntry set, resetting the running
// input/output token tally, and recording Cost as the item's cost.
type Result struct {
	// Summary is the text that replaces the compacted conversation.
	Summary string
	// FirstKeptEntry is the conversation index of the first message
	// preserved verbatim after compaction (see [session.ConversationItems]).
	// All earlier non-system messages are folded into Summary.
	FirstKeptEntry int
	// Cost is the dollar cost of producing Summary (zero for non-LLM
	// strategies).
	Cost     float64
	Unpriced bool
	// Model names the model that produced Summary (empty for non-LLM
	// strategies), so cost-per-model breakdowns can attribute Cost.
	Model string
	// Usage is the token usage of the summarization call(s) behind Cost
	// (zero for non-LLM strategies).
	Usage chat.Usage
	// InputTokens is the new "input tokens so far" tally for the
	// parent session after compaction. The runtime assigns it to
	// sess.InputTokens; sess.OutputTokens is reset to 0.
	InputTokens int64
	// Verbatim marks summaries supplied by a before_compaction hook that the
	// runtime must persist and emit byte-for-byte without appending notes.
	Verbatim bool
	// Compaction is the provider-native payload behind Summary (nil for
	// the LLM and hook strategies). The runtime persists it on the
	// summary item so the producing provider can replay it.
	Compaction *chat.CompactionResult
}

// RunAgent runs an agent against a session, blocking until the agent
// stops. The runtime supplies an implementation when calling [RunLLM];
// this avoids creating an import cycle on pkg/runtime (we'd otherwise
// need runtime.New to spin up the compaction sub-runtime).
type RunAgent func(ctx context.Context, a *agent.Agent, sess *session.Session) error

// LLMArgs is the input to [RunLLM].
type LLMArgs struct {
	// Session is the parent session whose conversation is being
	// compacted. The strategy reads from it but does not mutate it.
	Session *session.Session
	// Agent is the parent agent. Its compaction model (or, absent one,
	// its own model) is cloned (with structured output disabled and a
	// hard MaxTokens cap) to perform the summarization.
	Agent *agent.Agent
	// Model is the conversation model to use when Agent has no dedicated
	// compaction model. If nil, Agent.Model(ctx) is used.
	Model provider.Provider
	// AdditionalPrompt is an optional extra instruction appended to
	// the canonical compaction prompt (e.g. "focus on code changes").
	// Empty in the proactive/overflow paths; populated by the manual
	// /compact command.
	AdditionalPrompt string
	// ContextLimit is the summary model's context-window size in
	// tokens, used to truncate the conversation we hand to the
	// summarizer so the request itself doesn't blow the window.
	// Required: zero is rejected, since the LLM strategy needs a real
	// number to work with.
	ContextLimit int64
	// ReserveTokens is the estimated token size of preserved trailing
	// messages (such as a pending user prompt excluded from compaction)
	// that will remain in the prompt alongside the summary and kept tail.
	// When positive, the kept-tail budget is reduced so summary + kept
	// tail + reserved tokens stay within the context window.
	ReserveTokens int64
	// KeepContextLimit optionally caps the context window used to size
	// the kept-tail budget when the conversation model has a smaller
	// window than the summary model. Zero falls back to ContextLimit.
	KeepContextLimit int64
	// Estimator optionally supplies the token estimator used to size the
	// kept tail so it matches the scale used to compute ReserveTokens.
	// Zero value recalibrates on the compaction input.
	Estimator compaction.Estimator
	// RunAgent runs the synthesized compaction agent against the
	// synthesized child session. Required.
	RunAgent RunAgent
}

// RunLLM is the default LLM-based summarization strategy. It clones the
// parent agent's compaction model (or its own model) with summary-friendly
// options, builds a fresh compaction agent + child session, hands the work to
// [LLMArgs.RunAgent], and returns the produced summary together with
// the kept-tail boundary the runtime needs to apply it.
//
// Returns (nil, nil) when no conversation fits the summarization budget or
// the model returns an empty summary; callers
// should treat that as "compaction was a no-op" and skip the apply
// step.
func RunLLM(ctx context.Context, args LLMArgs) (result *Result, err error) {
	// One INTERNAL `compaction` span covers the LLM-driven summarization
	// strategy end-to-end. The inner LLM call gets its own `chat {model}`
	// CLIENT child span via the provider decorator, so this parent span
	// is a useful aggregate boundary (context limit, summary tokens,
	// outcome) without duplicating per-call timing data.
	ctx, span := otel.Tracer("github.com/docker/docker-agent/pkg/runtime/compactor").Start(
		ctx,
		"compaction",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.Int64("cagent.compaction.context_limit", args.ContextLimit),
		),
	)
	summaryAttempts := 0
	defer func() {
		if summaryAttempts > 0 {
			span.SetAttributes(attribute.Int("cagent.compaction.summary_attempts", summaryAttempts))
		}
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		if result != nil {
			// `Result.InputTokens` holds the compaction sub-session's
			// *output* token count (the summary length), which becomes
			// the parent's new input tally — name the span attribute by what the
			// value is, not by what the source struct field is named.
			span.SetAttributes(
				attribute.Int("cagent.compaction.summary_output_tokens", int(result.InputTokens)),
				attribute.Float64("cagent.compaction.cost", result.Cost),
				attribute.Int("cagent.compaction.first_kept_entry", result.FirstKeptEntry),
			)
		}
		span.End()
	}()

	if args.RunAgent == nil {
		return nil, errors.New("compactor: RunAgent is required")
	}
	if args.Agent == nil {
		return nil, errors.New("compactor: Agent is required")
	}
	if args.ContextLimit <= 0 {
		return nil, errors.New("compactor: ContextLimit must be > 0")
	}
	// A dedicated compaction model (when configured) generates the summary;
	// otherwise the summary runs on the agent's own model. ContextLimit was
	// resolved against this same model by the runtime, so the token budgets
	// below are scaled to the window that will actually serve the call.
	baseModel := args.Agent.CompactionModel()
	if baseModel == nil {
		baseModel = args.Model
	}
	if baseModel == nil {
		baseModel = args.Agent.Model(ctx)
	}
	if baseModel == nil {
		return nil, errors.New("compactor: agent has no model")
	}

	summaryModel, err := provider.Clone(ctx, baseModel,
		options.WithStructuredOutput(nil),
		options.WithMaxTokens(summaryTokenBudget(args.ContextLimit)),
		options.WithCompacting(),
	)
	if err != nil {
		return nil, fmt.Errorf("compactor: cloning summary model: %w", err)
	}

	compactionAgent := agent.New(args.Agent.Name(), "", agent.WithModel(summaryModel), agent.WithStreamIdleTimeout(args.Agent.StreamIdleTimeout()))

	keepLimit := args.ContextLimit
	if args.KeepContextLimit > 0 && args.KeepContextLimit < keepLimit {
		keepLimit = args.KeepContextLimit
	}
	keepBudget := keepTokenBudget(keepLimit, summaryTokenBudget(args.ContextLimit), args.ReserveTokens)

	// conversationBudget caps the conversation handed to the summarizer;
	// zero means "whatever fits ContextLimit".
	var (
		conversationBudget int64
		priorCost          float64
		priorUsage         chat.Usage
		priorUnpriced      bool
		overflowErr        error
	)
	for attempt := 0; ; attempt++ {
		messages, firstKeptEntry, conversationTokens := extractMessages(args.Session, compactionAgent, args.ContextLimit, keepBudget, args.Estimator, args.AdditionalPrompt, conversationBudget)

		// The first and last entries are the synthesized compaction
		// system/user prompts; anything between them is the conversation to
		// summarize. Running the summarizer without a conversation would
		// make it fabricate a "there is no history" reply that then
		// REPLACES the real session history, so treat this as a no-op
		// instead (the session is left untouched).
		if len(messages) <= 2 {
			if overflowErr != nil {
				return nil, fmt.Errorf("run compaction agent: %w", overflowErr)
			}
			slog.WarnContext(ctx, "Compaction skipped: no conversation messages fit the summarization budget",
				"session_id", args.Session.ID, "context_limit", args.ContextLimit, "conversation_budget", conversationBudget)
			return nil, nil
		}

		compactionSession := session.New(
			session.WithTitle("Generating summary"),
			session.WithMessages(toItems(messages)),
			// The summarization run happens in the same workspace as the session
			// being compacted; empty stays empty for workspace-less sessions.
			session.WithWorkingDir(args.Session.WorkingDir),
		)
		seedLen := len(compactionSession.Messages)

		summaryAttempts++
		if err := args.RunAgent(ctx, compactionAgent, compactionSession); err != nil {
			// ContextLimit is often a catalogue figure; the serving route can
			// enforce a smaller window, in which case the summary request (nearly
			// the whole history) overflows exactly like the request it is meant
			// to rescue. Retry with half the conversation each time.
			if attempt >= maxSummaryOverflowRetries || modelerrors.OverflowKindOf(err) != modelerrors.OverflowKindTokens || conversationTokens < 2 {
				return nil, fmt.Errorf("run compaction agent: %w", err)
			}
			_, failedUsage := runUsage(compactionSession, seedLen)
			overflowErr = err
			priorCost += compactionSession.TotalCost()
			priorUnpriced = priorUnpriced || compactionSession.HasUnpricedUsage()
			priorUsage.Add(&failedUsage)
			conversationBudget = conversationTokens / 2
			slog.WarnContext(ctx, "Summary request overflowed the model's context window; retrying with less conversation",
				"session_id", args.Session.ID, "attempt", attempt+1,
				"conversation_tokens", conversationTokens, "conversation_budget", conversationBudget)
			continue
		}

		// Only assistant content produced by the summarization run counts as
		// the summary. The session was seeded with the conversation being
		// summarized, so GetLastAssistantMessageContent would fall back to the
		// conversation's own last assistant reply when the model returned an
		// empty response — and that bogus "summary" would then replace the
		// real history. Scanning past the seed makes an empty model response
		// a no-op instead.
		summary := lastAssistantContentAfter(compactionSession, seedLen)
		if summary == "" {
			slog.WarnContext(ctx, "Compaction skipped: summarization model produced no summary",
				"session_id", args.Session.ID, "model", summaryModel.ID().String())
			return nil, nil
		}

		model, usage := runUsage(compactionSession, seedLen)
		usage.Add(&priorUsage)
		return &Result{
			Summary:        summary,
			FirstKeptEntry: firstKeptEntry,
			Cost:           priorCost + compactionSession.TotalCost(),
			Unpriced:       priorUnpriced || compactionSession.HasUnpricedUsage(),
			Model:          model,
			Usage:          usage,
			InputTokens:    compactionSession.OutputTokens,
		}, nil
	}
}

// runUsage aggregates the model name and token usage of the messages the
// summarization run appended past the seeded conversation, so the summary's
// cost can be attributed to the model that actually served the call. When a
// fallback switches models mid-run, the last model deliberately wins: it is
// the one that produced the applied summary.
func runUsage(sess *session.Session, seedLen int) (string, chat.Usage) {
	var model string
	var usage chat.Usage
	for i := seedLen; i < len(sess.Messages); i++ {
		item := sess.Messages[i]
		if !item.IsMessage() {
			continue
		}
		msg := item.Message.Message
		if msg.Model != "" {
			model = msg.Model
		}
		usage.Add(msg.Usage)
	}
	return model, usage
}

// ComputeFirstKeptEntry returns the conversation index of the
// first message preserved verbatim after compaction, given the
// [keepTokenBudget] window for contextLimit. Used by the runtime when
// a hook supplies its own summary so the kept-tail policy stays
// consistent across the two strategies.
func ComputeFirstKeptEntry(sess *session.Session, contextLimit int64) int {
	return ComputeFirstKeptEntryWithReserve(sess, contextLimit, summaryTokenBudget(contextLimit), 0, compaction.Estimator{})
}

// ComputeFirstKeptEntryWithReserve is like [ComputeFirstKeptEntry] but
// reduces the kept-tail budget to leave room for summaryTokens and
// reserveTokens of preserved trailing messages (such as a pending user
// prompt), sizing the kept tail with estimator when non-zero.
func ComputeFirstKeptEntryWithReserve(sess *session.Session, contextLimit, summaryTokens, reserveTokens int64, estimator compaction.Estimator) int {
	messages, sessIndices, itemCount := sess.CompactionInput()
	messages = builtins.BoundToolMessages(messages)
	return firstKeptSessionIndex(sessIndices, itemCount, compaction.SplitIndexForKeepWithEstimator(messages, keepTokenBudget(contextLimit, summaryTokens, reserveTokens), estimator))
}

// extractMessages returns the messages to send to the compaction
// model, plus the index (into sess.Messages) of the first message
// that is kept verbatim after compaction. The caller is responsible
// for actually preserving that tail; this function only computes the
// boundary.
//
// The returned messages always begin with the canonical compaction
// system prompt and end with the user prompt (optionally extended by
// additionalPrompt). [session.Session.CompactionInput] clears cost and
// cache-control flags on the conversation so the summarization request
// doesn't accidentally pin a cache checkpoint or accrue duplicate cost.
//
// If the conversation tail itself doesn't fit in
// (contextLimit − summary budget − prompt-overhead), older messages
// are dropped from the front of the to-compact list to make room. A
// positive conversationBudget tightens that budget further. The third
// return value is the estimated size of the conversation actually sent.
func extractMessages(sess *session.Session, _ *agent.Agent, contextLimit, keepBudget int64, keepEstimator compaction.Estimator, additionalPrompt string, conversationBudget int64) ([]chat.Message, int, int64) {
	messages, sessIndices, itemCount := sess.CompactionInput()
	messages = builtins.BoundToolMessages(messages)

	splitIdx := compaction.SplitIndexForKeepWithEstimator(messages, keepBudget, keepEstimator)
	firstKeptEntry := firstKeptSessionIndex(sessIndices, itemCount, splitIdx)
	messages = messages[:splitIdx]

	systemPromptMessage := chat.Message{
		Role:      chat.MessageRoleSystem,
		Content:   compaction.SystemPrompt,
		CreatedAt: time.Now().Format(time.RFC3339),
	}
	userPrompt := compaction.UserPrompt
	if additionalPrompt != "" {
		userPrompt += "\n\n" + additionalPrompt
	}
	userPromptMessage := chat.Message{
		Role:      chat.MessageRoleUser,
		Content:   userPrompt,
		CreatedAt: time.Now().Format(time.RFC3339),
	}

	contextAvailable := max(int64(0),
		contextLimit-summaryTokenBudget(contextLimit)-
			compaction.EstimateMessageTokens(&systemPromptMessage)-
			compaction.EstimateMessageTokens(&userPromptMessage))
	if conversationBudget > 0 {
		contextAvailable = min(contextAvailable, conversationBudget)
	}
	// On overflow retries keep a prior summary in front: front-truncation
	// would drop it first, losing all history it carries.
	all := messages
	var pinned []chat.Message
	if conversationBudget > 0 && len(all) > 1 && isPriorSummary(sess, all[0]) {
		pinned, messages = all[:1], all[1:]
	}
	// Same estimator as FirstIndexInBudget, so a retry budgeted at half of
	// conversationTokens is guaranteed to send less.
	estimator := compaction.NewSliceEstimator(messages)
	pinnedTokens := estimateTokens(estimator, pinned)
	if pinnedTokens >= contextAvailable {
		pinned, messages, pinnedTokens = nil, all, 0
		estimator = compaction.NewSliceEstimator(messages)
	}
	firstIndex := compaction.FirstIndexInBudget(messages, contextAvailable-pinnedTokens)
	if firstIndex < len(messages) {
		messages = messages[firstIndex:]
	} else {
		messages = nil
	}
	conversationTokens := pinnedTokens + estimateTokens(estimator, messages)
	if len(pinned) > 0 && len(messages) == 0 {
		slog.Warn("Summary retry budget only fits the prior summary; conversation since it is not summarized",
			"session_id", sess.ID, "conversation_budget", conversationBudget)
	}

	request := make([]chat.Message, 0, len(pinned)+len(messages)+2)
	request = append(request, systemPromptMessage)
	request = append(request, pinned...)
	request = append(request, messages...)
	request = append(request, userPromptMessage)
	return request, firstKeptEntry, conversationTokens
}

// isPriorSummary reports whether m is the synthetic message
// [session.Session.CompactionInput] emits for the session's last summary.
func isPriorSummary(sess *session.Session, m chat.Message) bool {
	last := sess.LastSummary()
	return last != "" && m.Role == chat.MessageRoleUser && m.Content == session.SummaryMessageContent(last)
}

func estimateTokens(estimator compaction.Estimator, messages []chat.Message) int64 {
	var n int64
	for i := range messages {
		n += estimator.EstimateMessageTokens(&messages[i])
	}
	return n
}

// firstKeptSessionIndex translates a split index produced against the
// chat-message list returned by [session.Session.CompactionInput] back to an
// index in the conversation, suitable for the new summary's
// FirstKeptEntry. Out-of-range splits map to itemCount, matching the
// "compact everything; keep nothing of the tail" sentinel that
// session.buildSessionSummaryMessages handles by skipping the
// conversation loop.
//
// itemCount MUST come from the same [session.Session.CompactionInput]
// snapshot as sessIndices (i.e. via CompactionInput), not a fresh
// sess.ItemCount() call: the live session can already hold an append
// that landed after the snapshot was taken, which would describe a
// boundary the snapshot never had (#3590).
func firstKeptSessionIndex(sessIndices []int, itemCount, splitIdx int) int {
	if splitIdx >= len(sessIndices) {
		return itemCount
	}
	return sessIndices[splitIdx]
}

// lastAssistantContentAfter returns the content of the last non-empty
// assistant message appended to sess after the first seedLen items, or
// "" when the run produced none. Whitespace-only replies are skipped
// so a trailing blank token doesn't hide an earlier valid summary.
// sess is the throwaway compaction sub-session, owned exclusively by
// the caller once RunAgent has returned.
func lastAssistantContentAfter(sess *session.Session, seedLen int) string {
	for i := len(sess.Messages) - 1; i >= seedLen; i-- {
		item := sess.Messages[i]
		if item.IsMessage() && item.Message.Message.Role == chat.MessageRoleAssistant {
			if trimmed := strings.TrimSpace(item.Message.Message.Content); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// toItems wraps a flat slice of chat messages into session items so a
// fresh session can be built from them for the compaction sub-run.
func toItems(messages []chat.Message) []session.Item {
	items := make([]session.Item, len(messages))
	for i, message := range messages {
		items[i] = session.Item{Message: &session.Message{Message: message}}
	}
	return items
}
