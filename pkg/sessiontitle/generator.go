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

	// MaxAutoCandidates caps how many fallback candidates a single automatic
	// generation or refinement attempt may invoke (3 attempts * 2 <= 6 calls).
	MaxAutoCandidates = 2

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

// Completer answers a one-shot prompt outside docker-agent's model providers,
// such as an external coding harness CLI.
type Completer interface {
	Name() string
	Complete(ctx context.Context, systemPrompt, prompt string) (string, error)
}

// Generator generates session titles using a one-shot LLM completion.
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
// external coding harness completers are excluded.
func (g *Generator) SupportsRefinement() bool {
	return g != nil && len(g.models) > 0
}

// BuildInitialMessages extracts trimmed plain-text user messages from a
// conversation for initial title generation or manual regeneration.
func BuildInitialMessages(messages []chat.Message) []string {
	var out []string
	for i := range messages {
		if messages[i].Role != chat.MessageRoleUser {
			continue
		}
		if text := extractVisibleText(&messages[i]); text != "" {
			out = append(out, text)
		}
	}
	return out
}

// Generate produces a title for a session based on the provided user messages.
// It performs one-shot LLM calls directly via the provider's
// CreateChatCompletionStream, avoiding the overhead of spinning up a nested
// runtime, and falls back to the next candidate on failure; completers come
// after models.
// Returns an empty string if no candidates or messages are configured.
func (g *Generator) Generate(ctx context.Context, sessionID string, userMessages []string) (title string, err error) {
	return g.generate(ctx, sessionID, userMessages, g.candidateCount())
}

// GenerateAuto is like Generate but caps fallback candidates to MaxAutoCandidates
// so automatic title attempts stay within the per-session call budget.
func (g *Generator) GenerateAuto(ctx context.Context, sessionID string, userMessages []string) (title string, err error) {
	return g.generate(ctx, sessionID, userMessages, min(g.candidateCount(), MaxAutoCandidates))
}

func (g *Generator) generate(ctx context.Context, sessionID string, userMessages []string, maxCandidates int) (title string, err error) {
	bounded := boundInitialUserMessages(userMessages)
	if g == nil || maxCandidates <= 0 || len(bounded) == 0 {
		return "", nil
	}

	// Title generation runs outside the run loop, so the session ID
	// is not yet on ctx. Stamp it here so the gateway-bound LLM calls
	// below carry `X-Cagent-Session-Id` and remain attributable to
	// the originating session.
	ctx = httpclient.ContextWithSessionID(ctx, sessionID)

	// Wrap the whole title-generation in a span so the boundary is
	// visible on the session timeline. The inner per-attempt LLM
	// calls each get their own `chat {model}` CLIENT child span via
	// the provider decorator.
	ctx, span := otel.Tracer("github.com/docker/docker-agent/pkg/sessiontitle").Start(
		ctx,
		"sessiontitle.generate",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String(genai.AttrConversationID, sessionID),
			attribute.Int("cagent.sessiontitle.candidate_count", maxCandidates),
		),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	// Apply timeout to prevent hanging on slow or unresponsive models.
	ctx, cancel := context.WithTimeout(ctx, titleGenerationTimeout)
	defer cancel()

	slog.DebugContext(ctx, "Generating title for session", "session_id", sessionID, "message_count", len(bounded))

	var errs []error
	for idx := range maxCandidates {
		// Assign to the named-return `err` so a context cancellation
		// is observed by the deferred span closure as a recorded
		// error rather than silently slipping through.
		if err = ctx.Err(); err != nil { //nolint:gocritic // assigns to named return `err` for deferred span observability
			return "", err
		}

		title, name, err := g.attempt(ctx, idx, bounded)
		if err == nil {
			slog.DebugContext(ctx, "Generated session title", "session_id", sessionID, "title", title, "model", name)
			return title, nil
		}

		errs = append(errs, err)
		// Per-attempt failures are logged at Debug because we still have
		// fallbacks; the final error joins every attempt so callers see
		// which model failed and why instead of just the last one.
		slog.DebugContext(ctx, "Title generation attempt failed",
			"session_id", sessionID,
			"model", name,
			"attempt", idx+1,
			"error", err)
	}

	return "", fmt.Errorf("all %d title model(s) failed: %w", maxCandidates, errors.Join(errs...))
}

// Refine evaluates whether an automatically generated title still matches the
// conversation using bounded plain-text context (current title, original request,
// and recent user/assistant turns). If still accurate, changed is false.
func (g *Generator) Refine(ctx context.Context, sessionID, currentTitle string, messages []chat.Message) (title string, changed bool, err error) {
	trimmedTitle := strings.TrimSpace(currentTitle)
	if !g.SupportsRefinement() || trimmedTitle == "" {
		return "", false, nil
	}

	var originalPrompt string
	var recent []chat.Message
	for i := range messages {
		if messages[i].Role != chat.MessageRoleUser && messages[i].Role != chat.MessageRoleAssistant {
			continue
		}
		text := extractVisibleText(&messages[i])
		if text == "" {
			continue
		}
		if messages[i].Role == chat.MessageRoleUser && originalPrompt == "" {
			originalPrompt = truncateRunes(text, maxRefineAnchorRunes)
		}
		recent = append(recent, chat.Message{Role: messages[i].Role, Content: text})
	}
	boundedRecent := boundRefineMessages(recent)
	if originalPrompt == "" && len(boundedRecent) == 0 {
		return trimmedTitle, false, nil
	}

	ctx = httpclient.ContextWithSessionID(ctx, sessionID)
	maxCandidates := min(len(g.models), MaxAutoCandidates)

	ctx, span := otel.Tracer("github.com/docker/docker-agent/pkg/sessiontitle").Start(
		ctx,
		"sessiontitle.refine",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String(genai.AttrConversationID, sessionID),
			attribute.Int("cagent.sessiontitle.candidate_count", maxCandidates),
		),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	ctx, cancel := context.WithTimeout(ctx, titleGenerationTimeout)
	defer cancel()

	prompt := buildRefinePrompt(truncateRunes(trimmedTitle, maxRefineTitleRunes), originalPrompt, boundedRecent)
	var errs []error
	for idx := range maxCandidates {
		if err = ctx.Err(); err != nil { //nolint:gocritic // assigns to named return `err` for deferred span observability
			return "", false, err
		}
		model := g.models[idx]
		candidate, callErr := generateOnce(ctx, model, prompt)
		if callErr == nil {
			refinedTitle, refinedChanged := parseRefineResponse(trimmedTitle, candidate)
			slog.DebugContext(ctx, "Refined session title", "session_id", sessionID, "changed", refinedChanged, "title", refinedTitle, "model", model.ID().String())
			return refinedTitle, refinedChanged, nil
		}
		errs = append(errs, callErr)
		slog.DebugContext(ctx, "Title refinement attempt failed", "session_id", sessionID, "model", model.ID().String(), "attempt", idx+1, "error", callErr)
	}

	return "", false, fmt.Errorf("all %d title refinement model(s) failed: %w", maxCandidates, errors.Join(errs...))
}

func (g *Generator) candidateCount() int {
	return len(g.models) + len(g.completers)
}

// attempt asks the idx-th candidate for a title, models first, and returns
// the candidate's name for logs.
func (g *Generator) attempt(ctx context.Context, idx int, userMessages []string) (title, name string, err error) {
	if idx < len(g.models) {
		model := g.models[idx]
		title, err = generateOnce(ctx, model, buildPrompt(userMessages))
		return title, model.ID().String(), err
	}
	c := g.completers[idx-len(g.models)]
	title, err = completeOnce(ctx, c, buildUserPrompt(userMessages))
	return title, c.Name(), err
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
// baseModel and returns the sanitized title. An error is returned if the
// stream cannot be created, if reading from it fails, or if the model
// produced no usable output.
func generateOnce(ctx context.Context, baseModel provider.Provider, messages []chat.Message) (string, error) {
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
		return "", fmt.Errorf("model %q: cloning title model: %w", baseModel.ID(), err)
	}

	stream, err := titleModel.CreateChatCompletionStream(ctx, messages, nil)
	if err != nil {
		return "", fmt.Errorf("model %q: %w", baseModel.ID(), err)
	}

	raw, err := drainStream(stream)
	if err != nil {
		return "", fmt.Errorf("model %q: %w", baseModel.ID(), err)
	}

	title := sanitizeTitle(raw)
	if title == "" {
		return "", fmt.Errorf("empty title output from model %q", baseModel.ID())
	}
	return title, nil
}

// drainStream reads the entire content of a chat completion stream and
// returns the concatenated delta content. The stream is always closed before
// returning.
func drainStream(stream chat.MessageStream) (string, error) {
	defer stream.Close()

	var content strings.Builder
	for {
		response, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return content.String(), nil
		}
		if err != nil {
			return "", err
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

func buildRefinePrompt(currentTitle, originalPrompt string, recent []chat.Message) []chat.Message {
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
			fmt.Fprintf(&b, "%s: %s\n", label, msg.Content)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "If the current title is still accurate, respond with exactly: %s\n", refineKeepToken)
	b.WriteString("Otherwise, return ONLY a new short, descriptive title (maximum 50 characters) on a single line.")
	return []chat.Message{
		{Role: chat.MessageRoleSystem, Content: refineSystemPrompt},
		{Role: chat.MessageRoleUser, Content: b.String()},
	}
}

func parseRefineResponse(currentTitle, candidate string) (string, bool) {
	normalized := strings.TrimSpace(strings.Trim(candidate, `"'`+"`"+`.`))
	if strings.EqualFold(normalized, refineKeepToken) || strings.TrimSpace(candidate) == strings.TrimSpace(currentTitle) {
		return strings.TrimSpace(currentTitle), false
	}
	return candidate, true
}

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
		clipped := truncateRunes(msg, min(maxInitialMessageRunes, remaining))
		if clipped == "" {
			continue
		}
		out = append(out, clipped)
		remaining -= utf8.RuneCountInString(clipped)
	}
	return out
}

func boundRefineMessages(messages []chat.Message) []chat.Message {
	if len(messages) > maxRefineRecentMessages {
		messages = messages[len(messages)-maxRefineRecentMessages:]
	}
	remaining := maxRefineTotalRunes
	kept := make([]chat.Message, 0, len(messages))
	for i := len(messages) - 1; i >= 0 && remaining > 0; i-- {
		text := truncateRunes(messages[i].Content, min(maxRefineMessageRunes, remaining))
		if text == "" {
			continue
		}
		kept = append(kept, chat.Message{Role: messages[i].Role, Content: text})
		remaining -= utf8.RuneCountInString(text)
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
