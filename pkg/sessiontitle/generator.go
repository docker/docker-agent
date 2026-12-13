// Package sessiontitle provides session title generation using a one-shot LLM call.
// It is designed to be independent of pkg/runtime to avoid circular dependencies
// and the overhead of spinning up a nested runtime.
package sessiontitle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
)

const (
	systemPrompt     = "You are a helpful AI assistant that generates concise, descriptive titles for conversations. You will be given up to 2 recent user messages and asked to create a single-line title that captures the main topic. Never use newlines or line breaks in your response."
	userPromptFormat = "Based on the following recent user messages from a conversation with an AI assistant, generate a short, descriptive title (maximum 50 characters) that captures the main topic or purpose of the conversation. Return ONLY the title text on a single line, nothing else. Do not include any newlines, explanations, or formatting.\n\nRecent user messages:\n%s\n\n"

	refineSystemPrompt = "You are a helpful AI assistant that maintains concise, descriptive titles for conversations. Given the current title, the original user request, and recent user and assistant messages, decide whether the current title still accurately captures the main topic. If it is still accurate, reply with KEEP. Otherwise, reply with a single-line replacement title (maximum 50 characters) and nothing else. Never use newlines, quotes, or explanations."
	refineKeepToken    = "KEEP"

	// Gemini 3 may still consume a small hidden reasoning budget even when
	// thinking is disabled. The visible title is capped separately at 50 chars.
	titleMaxTokens = 128

	// titleGenerationTimeout is the maximum time to wait for title generation.
	// Title generation should be quick since we disable thinking and use low max_tokens.
	// If the API is slow or hanging (e.g., due to server-side thinking), we should timeout.
	titleGenerationTimeout = 30 * time.Second

	// Bounded prompt limits keep input token cost small even for long
	// conversations or large pasted user messages.
	maxInitialUserMessages  = 4
	maxInitialMessageRunes  = 400
	maxInitialTotalRunes    = 1600
	maxRefineTitleRunes     = 100
	maxRefineAnchorRunes    = 400
	maxRefineRecentMessages = 6
	maxRefineMessageRunes   = 350
	maxRefineTotalRunes     = 1600
)

// ConversationMessage is a plain-text user or assistant turn excerpt used for
// bounded title refinement. Tool outputs, tool calls, and schemas are excluded.
type ConversationMessage struct {
	Role chat.MessageRole
	Text string
}

// RefineRequest carries bounded conversation context for automatic title
// refinement. MaxModelCalls, when positive, caps the number of actual model
// calls (including fallbacks) attempted by Refine.
type RefineRequest struct {
	CurrentTitle   string
	OriginalPrompt string
	RecentMessages []ConversationMessage
	MaxModelCalls  int
}

// GenerateResult describes the outcome of a title generation attempt, including
// the actual number of provider/completer calls made across fallbacks.
type GenerateResult struct {
	Title      string
	ModelCalls int
}

// RefineResult describes the outcome of a title refinement call, including the
// actual number of model calls made across fallbacks.
// When Changed is false, the model judged the existing title still accurate.
type RefineResult struct {
	Title      string
	Changed    bool
	ModelCalls int
}

// Completer answers a one-shot prompt outside docker-agent's model providers,
// such as an external coding harness CLI.
type Completer interface {
	Name() string
	Complete(ctx context.Context, systemPrompt, prompt string) (string, error)
}

// Generator generates and refines session titles using a one-shot LLM completion.
type Generator struct {
	models     []provider.Provider
	completers []Completer
}

// New creates a title Generator from the ordered candidate models. Nil
// providers are skipped. Image-output-capable providers remain eligible
// because title-generation calls are explicitly text-only.
func New(models ...provider.Provider) *Generator {
	usable := make([]provider.Provider, 0, len(models))
	for _, model := range models {
		if model != nil {
			usable = append(usable, model)
		}
	}
	if len(usable) == 0 {
		return nil
	}
	return &Generator{models: usable}
}

// NewFromCompleters creates a title Generator from the ordered candidate
// completers. Nil completers are skipped.
func NewFromCompleters(completers ...Completer) *Generator {
	usable := make([]Completer, 0, len(completers))
	for _, c := range completers {
		if c != nil {
			usable = append(usable, c)
		}
	}
	if len(usable) == 0 {
		return nil
	}
	return &Generator{completers: usable}
}

// SupportsRefinement reports whether this generator can perform bounded
// automatic title refinement. Only direct model providers are eligible;
// external coding harness completers are excluded because their CLI invocation
// cost cannot be tightly bounded.
func (g *Generator) SupportsRefinement() bool {
	return g != nil && len(g.models) > 0
}

// CandidateCount returns the total number of configured fallback candidates
// (models plus completers) that a single Generate attempt may try.
func (g *Generator) CandidateCount() int {
	if g == nil {
		return 0
	}
	return len(g.models) + len(g.completers)
}

// ModelCount returns the number of configured direct model candidates that a
// single Refine attempt may try.
func (g *Generator) ModelCount() int {
	if g == nil {
		return 0
	}
	return len(g.models)
}

// BuildInitialMessages extracts non-empty user message texts from a
// conversation history for initial title generation or manual regeneration.
// Tool outputs, system prompts, and non-text parts are ignored.
func BuildInitialMessages(messages []chat.Message) []string {
	var userMessages []string
	for i := range messages {
		if messages[i].Role != chat.MessageRoleUser {
			continue
		}
		if text := extractVisibleText(&messages[i]); text != "" {
			userMessages = append(userMessages, text)
		}
	}
	return boundInitialUserMessages(userMessages)
}

// BuildRefineRequest builds a bounded refinement request from the current
// title and conversation history. It keeps only visible user and assistant
// text, excluding tool outputs, tool calls, schemas, and system messages.
func BuildRefineRequest(currentTitle string, messages []chat.Message) RefineRequest {
	var (
		originalPrompt string
		originalIdx    = -1
		filtered       []ConversationMessage
	)

	for i := range messages {
		role := messages[i].Role
		if role != chat.MessageRoleUser && role != chat.MessageRoleAssistant {
			continue
		}
		text := extractVisibleText(&messages[i])
		if text == "" {
			continue
		}
		if role == chat.MessageRoleUser && originalIdx == -1 {
			originalPrompt = text
			originalIdx = len(filtered)
		}
		filtered = append(filtered, ConversationMessage{
			Role: role,
			Text: text,
		})
	}

	var recent []ConversationMessage
	if len(filtered) > 0 {
		start := max(0, len(filtered)-maxRefineRecentMessages)
		for i := start; i < len(filtered); i++ {
			// Avoid duplicating the original request anchor inside the recent window.
			if i == originalIdx {
				continue
			}
			recent = append(recent, filtered[i])
		}
	}

	return RefineRequest{
		CurrentTitle:   truncateRunes(strings.TrimSpace(currentTitle), maxRefineTitleRunes),
		OriginalPrompt: truncateRunes(originalPrompt, maxRefineAnchorRunes),
		RecentMessages: boundRefineMessages(recent),
	}
}

// Generate produces a title for a session based on the provided user messages.
// It performs one-shot LLM calls directly via the provider's
// CreateChatCompletionStream, avoiding the overhead of spinning up a nested
// runtime, and falls back to the next candidate on failure; completers come
// after models.
// Returns an empty string if no candidates or usable messages are configured.
func (g *Generator) Generate(ctx context.Context, sessionID string, userMessages []string) (string, error) {
	res, err := g.GenerateWithBudget(ctx, sessionID, userMessages, 0)
	return res.Title, err
}

// GenerateWithBudget produces a title for a session while bounding and
// reporting the actual number of model/completer calls made across fallbacks.
// When maxModelCalls > 0, fallback stops once that many actual model/completer
// calls have been executed. ModelCalls is populated in the returned result even
// when an error is returned.
func (g *Generator) GenerateWithBudget(ctx context.Context, sessionID string, userMessages []string, maxModelCalls int) (res GenerateResult, err error) {
	if g == nil || g.CandidateCount() == 0 {
		return GenerateResult{}, nil
	}

	bounded := boundInitialUserMessages(userMessages)
	if len(bounded) == 0 {
		return GenerateResult{}, nil
	}

	// Title generation runs outside the run loop, so the session ID
	// is not yet on ctx. Stamp it here so the gateway-bound LLM calls
	// below carry `X-Cagent-Session-Id` and remain attributable to
	// the originating session.
	ctx = httpclient.ContextWithSessionID(ctx, sessionID)

	attrs := []attribute.KeyValue{
		attribute.String(genai.AttrConversationID, sessionID),
		attribute.Int("cagent.sessiontitle.candidate_count", g.CandidateCount()),
	}
	if maxModelCalls > 0 {
		attrs = append(attrs, attribute.Int("cagent.sessiontitle.max_model_calls", maxModelCalls))
	}

	// Wrap the whole title-generation in a span so the boundary is
	// visible on the session timeline. The inner per-attempt LLM
	// calls each get their own `chat {model}` CLIENT child span via
	// the provider decorator.
	ctx, span := otel.Tracer("github.com/docker/docker-agent/pkg/sessiontitle").Start(
		ctx,
		"sessiontitle.generate",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attrs...),
	)
	defer func() {
		span.SetAttributes(attribute.Int("cagent.sessiontitle.model_calls", res.ModelCalls))
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	// Apply timeout to prevent hanging on slow or unresponsive models.
	ctx, cancel := context.WithTimeout(ctx, titleGenerationTimeout)
	defer cancel()

	slog.DebugContext(ctx, "Generating title for session", "session_id", sessionID, "message_count", len(bounded), "max_model_calls", maxModelCalls)

	var errs []error
	budgetExhausted := false
	for idx := range g.CandidateCount() {
		if maxModelCalls > 0 && res.ModelCalls >= maxModelCalls {
			budgetExhausted = true
			break
		}
		// Assign to the named-return `err` so a context cancellation
		// is observed by the deferred span closure as a recorded
		// error rather than silently slipping through.
		if err = ctx.Err(); err != nil { //nolint:gocritic // assigns to named return `err` for deferred span observability
			return res, err
		}

		title, name, calls, attemptErr := g.attempt(ctx, idx, bounded)
		res.ModelCalls += calls
		if attemptErr == nil {
			res.Title = title
			slog.DebugContext(ctx, "Generated session title",
				"session_id", sessionID,
				"title", title,
				"model", name,
				"model_calls", res.ModelCalls)
			return res, nil
		}

		errs = append(errs, attemptErr)
		// Per-attempt failures are logged at Debug because we still have
		// fallbacks; the final error joins every attempt so callers see
		// which model failed and why instead of just the last one.
		slog.DebugContext(ctx, "Title generation attempt failed",
			"session_id", sessionID,
			"model", name,
			"attempt", idx+1,
			"model_calls", res.ModelCalls,
			"error", attemptErr)
	}

	if budgetExhausted {
		return res, fmt.Errorf("title model call budget (%d) exhausted after %d model call(s): %w", maxModelCalls, res.ModelCalls, errors.Join(errs...))
	}
	return res, fmt.Errorf("all %d title model(s) failed (%d model call(s)): %w", g.CandidateCount(), res.ModelCalls, errors.Join(errs...))
}

// Refine reviews an automatically generated title against bounded conversation
// context and returns either a replacement title or Changed=false when the
// existing title is still accurate. Only direct model providers are used;
// external harness completers are never invoked for refinement. ModelCalls is
// populated in the returned result even when an error is returned.
func (g *Generator) Refine(ctx context.Context, sessionID string, req RefineRequest) (res RefineResult, err error) {
	if !g.SupportsRefinement() {
		return RefineResult{}, nil
	}

	currentTitle := truncateRunes(strings.TrimSpace(req.CurrentTitle), maxRefineTitleRunes)
	originalPrompt := truncateRunes(strings.TrimSpace(req.OriginalPrompt), maxRefineAnchorRunes)
	recent := boundRefineMessages(req.RecentMessages)
	if currentTitle == "" || (originalPrompt == "" && len(recent) == 0) {
		return RefineResult{Title: currentTitle, Changed: false}, nil
	}

	ctx = httpclient.ContextWithSessionID(ctx, sessionID)

	attrs := []attribute.KeyValue{
		attribute.String(genai.AttrConversationID, sessionID),
		attribute.Int("cagent.sessiontitle.candidate_count", len(g.models)),
	}
	if req.MaxModelCalls > 0 {
		attrs = append(attrs, attribute.Int("cagent.sessiontitle.max_model_calls", req.MaxModelCalls))
	}

	ctx, span := otel.Tracer("github.com/docker/docker-agent/pkg/sessiontitle").Start(
		ctx,
		"sessiontitle.refine",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attrs...),
	)
	defer func() {
		span.SetAttributes(attribute.Int("cagent.sessiontitle.model_calls", res.ModelCalls))
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	ctx, cancel := context.WithTimeout(ctx, titleGenerationTimeout)
	defer cancel()

	promptMessages := buildRefinePrompt(currentTitle, originalPrompt, recent)
	slog.DebugContext(ctx, "Refining title for session", "session_id", sessionID, "recent_count", len(recent), "max_model_calls", req.MaxModelCalls)

	var errs []error
	budgetExhausted := false
	for idx, model := range g.models {
		if req.MaxModelCalls > 0 && res.ModelCalls >= req.MaxModelCalls {
			budgetExhausted = true
			break
		}
		if err = ctx.Err(); err != nil { //nolint:gocritic // assigns to named return `err` for deferred span observability
			return res, err
		}

		raw, calls, attemptErr := generateOnce(ctx, model, promptMessages)
		res.ModelCalls += calls
		if attemptErr == nil {
			parsed := parseRefineResponse(currentTitle, raw)
			res.Title = parsed.Title
			res.Changed = parsed.Changed
			slog.DebugContext(ctx, "Refined session title",
				"session_id", sessionID,
				"changed", res.Changed,
				"title", res.Title,
				"model", model.ID().String(),
				"model_calls", res.ModelCalls)
			return res, nil
		}

		errs = append(errs, attemptErr)
		slog.DebugContext(ctx, "Title refinement attempt failed",
			"session_id", sessionID,
			"model", model.ID().String(),
			"attempt", idx+1,
			"model_calls", res.ModelCalls,
			"error", attemptErr)
	}

	if budgetExhausted {
		return res, fmt.Errorf("title model call budget (%d) exhausted after %d model call(s): %w", req.MaxModelCalls, res.ModelCalls, errors.Join(errs...))
	}
	return res, fmt.Errorf("all %d title model(s) failed (%d model call(s)): %w", len(g.models), res.ModelCalls, errors.Join(errs...))
}

// attempt asks the idx-th candidate for a title, models first, and returns
// the candidate's name and actual provider/completer model calls executed.
func (g *Generator) attempt(ctx context.Context, idx int, userMessages []string) (title, name string, calls int, err error) {
	if idx < len(g.models) {
		model := g.models[idx]
		title, calls, err = generateOnce(ctx, model, buildPrompt(userMessages))
		return title, model.ID().String(), calls, err
	}
	c := g.completers[idx-len(g.models)]
	title, err = completeOnce(ctx, c, buildUserPrompt(userMessages))
	return title, c.Name(), 1, err
}

// completeOnce is generateOnce for a Completer.
func completeOnce(ctx context.Context, c Completer, prompt string) (string, error) {
	raw, err := c.Complete(ctx, systemPrompt, prompt)
	if err != nil {
		return "", fmt.Errorf("completer %q: %w", c.Name(), err)
	}

	title := sanitizeTitle(raw)
	if title == "" {
		return "", fmt.Errorf("empty title output from completer %q", c.Name())
	}
	return title, nil
}

// generateOnce performs a single one-shot title generation call against
// baseModel and returns the sanitized title alongside the actual number of
// model calls executed (0 if cloning failed before calling the provider, or
// max(1, len(UsageAttempts)) if the provider reported multiple server-side
// fallback hops).
func generateOnce(ctx context.Context, baseModel provider.Provider, messages []chat.Message) (string, int, error) {
	// Clone the model with title-generation-specific options so each attempt
	// gets a consistent, low-token one-shot call.
	titleModel, err := provider.Clone(
		ctx,
		baseModel,
		options.WithStructuredOutput(nil),
		options.WithMaxTokens(titleMaxTokens),
		options.WithNoThinking(),
		options.WithGeneratingTitle(),
	)
	if err != nil {
		return "", 0, fmt.Errorf("model %q: cloning title model: %w", baseModel.ID(), err)
	}

	stream, err := titleModel.CreateChatCompletionStream(ctx, messages, nil)
	if err != nil {
		return "", 1, fmt.Errorf("model %q: %w", baseModel.ID(), err)
	}

	raw, calls, err := drainStream(stream)
	if err != nil {
		return "", calls, fmt.Errorf("model %q: %w", baseModel.ID(), err)
	}

	title := sanitizeTitle(raw)
	if title == "" {
		return "", calls, fmt.Errorf("empty title output from model %q", baseModel.ID())
	}
	return title, calls, nil
}

// drainStream reads the entire content of a chat completion stream and returns
// the concatenated delta content plus the observed model-call count (at least
// 1, or more if the provider reported multiple server-side UsageAttempts).
// The stream is always closed before returning.
func drainStream(stream chat.MessageStream) (string, int, error) {
	defer stream.Close()

	var content strings.Builder
	calls := 1
	for {
		response, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return content.String(), calls, nil
		}
		if err != nil {
			return "", calls, err
		}
		if len(response.UsageAttempts) > calls {
			calls = len(response.UsageAttempts)
		}
		if len(response.Choices) > 0 {
			content.WriteString(response.Choices[0].Delta.Content)
		}
	}
}

// buildPrompt formats the user messages into the system+user message pair
// sent to the model.
func buildPrompt(userMessages []string) []chat.Message {
	return []chat.Message{
		{Role: chat.MessageRoleSystem, Content: systemPrompt},
		{Role: chat.MessageRoleUser, Content: buildUserPrompt(userMessages)},
	}
}

// buildUserPrompt formats the user messages into the title request.
func buildUserPrompt(userMessages []string) string {
	var formatted strings.Builder
	for i, msg := range userMessages {
		fmt.Fprintf(&formatted, "%d. %s\n", i+1, msg)
	}
	return fmt.Sprintf(userPromptFormat, formatted.String())
}

func buildRefinePrompt(currentTitle, originalPrompt string, recent []ConversationMessage) []chat.Message {
	return []chat.Message{
		{Role: chat.MessageRoleSystem, Content: refineSystemPrompt},
		{Role: chat.MessageRoleUser, Content: buildRefineUserPrompt(currentTitle, originalPrompt, recent)},
	}
}

func buildRefineUserPrompt(currentTitle, originalPrompt string, recent []ConversationMessage) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Current title: %s\n\n", currentTitle)
	if originalPrompt != "" {
		fmt.Fprintf(&b, "Original request:\n%s\n\n", originalPrompt)
	}
	if len(recent) > 0 {
		b.WriteString("Recent conversation:\n")
		for _, msg := range recent {
			label := "User"
			if msg.Role == chat.MessageRoleAssistant {
				label = "Assistant"
			}
			fmt.Fprintf(&b, "%s: %s\n", label, msg.Text)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "If the current title is still accurate, respond with exactly: %s\n", refineKeepToken)
	b.WriteString("Otherwise, return ONLY a new short, descriptive title (maximum 50 characters) on a single line.")
	return b.String()
}

func parseRefineResponse(currentTitle, candidate string) RefineResult {
	normalized := strings.TrimSpace(strings.Trim(candidate, `"'`+"`"+`.`))
	if strings.EqualFold(normalized, refineKeepToken) || strings.TrimSpace(candidate) == strings.TrimSpace(currentTitle) {
		return RefineResult{Title: strings.TrimSpace(currentTitle), Changed: false}
	}
	return RefineResult{Title: candidate, Changed: true}
}

// boundInitialUserMessages selects and caps user messages so initial generation
// and manual regeneration stay within a predictable input budget. When more
// than maxInitialUserMessages exist, it keeps the original first message plus
// the most recent tail.
func boundInitialUserMessages(userMessages []string) []string {
	var nonEmpty []string
	for _, msg := range userMessages {
		if trimmed := strings.TrimSpace(msg); trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	if len(nonEmpty) == 0 {
		return nil
	}

	selected := nonEmpty
	if len(nonEmpty) > maxInitialUserMessages {
		selected = make([]string, 0, maxInitialUserMessages)
		selected = append(selected, nonEmpty[0])
		selected = append(selected, nonEmpty[len(nonEmpty)-(maxInitialUserMessages-1):]...)
	}

	out := make([]string, 0, len(selected))
	remaining := maxInitialTotalRunes
	for _, msg := range selected {
		if remaining <= 0 {
			break
		}
		capRunes := min(maxInitialMessageRunes, remaining)
		clipped := truncateRunes(msg, capRunes)
		if clipped == "" {
			continue
		}
		out = append(out, clipped)
		remaining -= utf8.RuneCountInString(clipped)
	}
	return out
}

// boundRefineMessages keeps only user/assistant plain-text entries within the
// recent window and total character cap, prioritizing the most recent messages.
func boundRefineMessages(messages []ConversationMessage) []ConversationMessage {
	var valid []ConversationMessage
	for _, msg := range messages {
		if msg.Role != chat.MessageRoleUser && msg.Role != chat.MessageRoleAssistant {
			continue
		}
		text := strings.TrimSpace(msg.Text)
		if text == "" {
			continue
		}
		valid = append(valid, ConversationMessage{
			Role: msg.Role,
			Text: truncateRunes(text, maxRefineMessageRunes),
		})
	}
	if len(valid) > maxRefineRecentMessages {
		valid = valid[len(valid)-maxRefineRecentMessages:]
	}

	// Keep newest messages first when enforcing the total budget, then restore
	// chronological order.
	remaining := maxRefineTotalRunes
	kept := make([]ConversationMessage, 0, len(valid))
	for i := len(valid) - 1; i >= 0 && remaining > 0; i-- {
		msg := valid[i]
		n := utf8.RuneCountInString(msg.Text)
		if n > remaining {
			msg.Text = truncateRunes(msg.Text, remaining)
			n = utf8.RuneCountInString(msg.Text)
		}
		if msg.Text == "" {
			continue
		}
		kept = append(kept, msg)
		remaining -= n
	}

	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	return kept
}

func extractVisibleText(msg *chat.Message) string {
	if msg == nil {
		return ""
	}
	if text := strings.TrimSpace(msg.Content); text != "" {
		return text
	}
	if len(msg.MultiContent) == 0 {
		return ""
	}
	var parts []string
	for _, part := range msg.MultiContent {
		if part.Type != chat.MessagePartTypeText {
			continue
		}
		if text := strings.TrimSpace(part.Text); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	var b strings.Builder
	b.Grow(maxRunes)
	count := 0
	for _, r := range s {
		if count >= maxRunes-1 {
			break
		}
		b.WriteRune(r)
		count++
	}
	b.WriteRune('…')
	return b.String()
}

// sanitizeTitle returns the first non-empty trimmed line of title, with any
// stray carriage returns removed. This guarantees a single-line title safe
// for TUI rendering.
func sanitizeTitle(title string) string {
	for line := range strings.SplitSeq(title, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return strings.ReplaceAll(line, "\r", "")
		}
	}
	return ""
}
