package webhook

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docker/docker-agent/pkg/backoff"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/js"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/useragent"
)

type templateExpander interface {
	Expand(ctx context.Context, text string, values map[string]string) string
	ExpandMap(ctx context.Context, values map[string]string) map[string]string
}

const (
	ToolNameSendWebhook = "send_webhook"
	category            = "webhook"
	maxRespRead         = 64 << 10
	defaultMaxAttempts  = 4
	defaultDedupeWindow = 30 * time.Second
	defaultMinInterval  = time.Second
)

type httpDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

var supportedProviders = []string{
	"slack", "discord", "ifttt", "telegram",
	"mattermost", "rocketchat", "googlechat", "teams", "generic",
}

func textPayload(msg, _, _, _ string) map[string]string {
	return map[string]string{"text": msg}
}

var providerPayloads = map[string]func(msg, value2, value3, chatID string) map[string]string{
	"generic":    textPayload,
	"slack":      textPayload,
	"mattermost": textPayload,
	"rocketchat": textPayload,
	"googlechat": textPayload,
	"teams":      textPayload,
	"discord": func(msg, _, _, _ string) map[string]string {
		return map[string]string{"content": msg}
	},
	"ifttt": func(msg, value2, value3, _ string) map[string]string {
		p := map[string]string{"value1": msg}
		if value2 != "" {
			p["value2"] = value2
		}
		if value3 != "" {
			p["value3"] = value3
		}
		return p
	},
	"telegram": func(msg, _, _, chatID string) map[string]string {
		return map[string]string{"chat_id": chatID, "text": msg}
	},
}

func normalizeProvider(p string) string {
	switch p = strings.ToLower(strings.TrimSpace(p)); p {
	case "":
		return "generic"
	case "google_chat", "gchat":
		return "googlechat"
	case "msteams", "microsoftteams", "microsoft_teams":
		return "teams"
	case "rocket.chat", "rocket_chat":
		return "rocketchat"
	default:
		return p
	}
}

func buildPayload(provider, message, value2, value3, chatID string) ([]byte, error) {
	build, ok := providerPayloads[provider]
	if !ok {
		return nil, fmt.Errorf("unknown provider %q (supported: %s)", provider, strings.Join(supportedProviders, ", "))
	}
	return json.Marshal(build(message, value2, value3, chatID))
}

type verdict int

const (
	delivered verdict = iota
	transient
	unconfirmed // retried too, but the server may have received the message
	permanent
)

type ToolSet struct {
	cfg      latest.WebhookToolConfig
	expander templateExpander
	client   httpDoer

	maxAttempts  int
	dedupeWindow time.Duration
	minInterval  time.Duration

	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) bool

	mu       sync.Mutex
	recent   map[string]time.Time // when it was delivered, zero until then
	lastSent time.Time

	cancels []context.CancelFunc
	stopped bool
	wg      sync.WaitGroup
}

var (
	_ tools.ToolSet      = (*ToolSet)(nil)
	_ tools.Startable    = (*ToolSet)(nil)
	_ tools.Instructable = (*ToolSet)(nil)
)

func New(cfg latest.WebhookToolConfig, expander templateExpander, timeout time.Duration) *ToolSet {
	if expander == nil {
		expander = (*js.Expander)(nil)
	}
	return &ToolSet{
		cfg:          cfg,
		expander:     expander,
		client:       httpclient.NewSafeClient(timeout, false),
		maxAttempts:  defaultMaxAttempts,
		dedupeWindow: defaultDedupeWindow,
		minInterval:  defaultMinInterval,
		now:          time.Now,
		sleep:        backoff.SleepWithContext,
		recent:       make(map[string]time.Time),
	}
}

func CreateToolSet(toolset latest.Toolset, runConfig *config.RuntimeConfig) (tools.ToolSet, error) {
	cfg := toolset.WebhookConfig
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, errors.New("webhook tool requires a url in webhook_config")
	}
	if _, ok := providerPayloads[normalizeProvider(cfg.Provider)]; !ok {
		return nil, fmt.Errorf("webhook tool: unknown provider %q (supported: %s)",
			cfg.Provider, strings.Join(supportedProviders, ", "))
	}
	if normalizeProvider(cfg.Provider) == "telegram" && strings.TrimSpace(cfg.ChatID) == "" {
		return nil, errors.New("webhook tool: provider telegram requires chat_id in webhook_config")
	}

	timeout := httpclient.DefaultToolHTTPTimeout
	if toolset.Timeout > 0 {
		timeout = time.Duration(toolset.Timeout) * time.Second
	}
	return New(cfg, js.NewJsExpander(runConfig.EnvProvider()), timeout), nil
}

type SendArgs struct {
	Message string `json:"message" jsonschema:"The message text to deliver"`
	Value2  string `json:"value2,omitempty" jsonschema:"IFTTT value2 field (provider=ifttt only)"`
	Value3  string `json:"value3,omitempty" jsonschema:"IFTTT value3 field (provider=ifttt only)"`
}

func (t *ToolSet) send(ctx context.Context, args SendArgs, rt tools.Runtime) (*tools.ToolCallResult, error) {
	if strings.TrimSpace(args.Message) == "" {
		return tools.ResultError("Error: message is required."), nil
	}

	if refused := t.admit(args); refused != nil {
		return refused, nil
	}

	if rt != nil && rt.Supports(tools.CapabilityRecall) {
		bg, cancel, ok := t.deliveryContext(ctx)
		if ok {
			id := rand.Text()[:8]
			t.wg.Go(func() {
				defer cancel()
				msg, _, failed := t.deliver(bg, args)
				t.finish(args, failed)
				if failed {
					// Another agent may read this: leave out the message, which can be
					// private, and the server's answer, which can repeat it.
					if err := rt.Recall(bg, fmt.Sprintf("⚠️ %s (delivery %s)", msg, id)); err != nil {
						slog.WarnContext(bg, "Failed to enqueue webhook delivery-failure recall", "error", err)
					}
				}
			})
			return tools.ResultSuccess(fmt.Sprintf(
				"Queued delivery %s to the %s webhook. You will only be notified if it ultimately fails.",
				id, normalizeProvider(t.cfg.Provider),
			)), nil
		}
		cancel()
	}

	msg, detail, failed := t.deliver(ctx, args)
	t.finish(args, failed)
	if failed {
		return tools.ResultError(msg + "\n" + detail), nil
	}
	return tools.ResultSuccess(msg), nil
}

// deliver returns the outcome and, for a failure, what the last attempt reported.
func (t *ToolSet) deliver(ctx context.Context, args SendArgs) (msg, detail string, failed bool) {
	provider := normalizeProvider(t.cfg.Provider)
	var (
		reason, warning string
		retryAfter      time.Duration
	)

	for attempt := range t.maxAttempts {
		if attempt > 0 {
			if !t.sleep(ctx, t.retryDelay(attempt, retryAfter)) {
				return fmt.Sprintf("Delivery to the %s webhook was cancelled after %d attempt(s): %s.%s",
					provider, attempt, reason, warning), detail, true
			}
		}

		var v verdict
		v, retryAfter, reason, detail = t.attempt(ctx, args)
		switch v {
		case delivered:
			return fmt.Sprintf("Delivered to the %s webhook (attempt %d/%d).",
				provider, attempt+1, t.maxAttempts), "", false
		case permanent:
			return fmt.Sprintf("Delivery to the %s webhook failed permanently: %s.%s", provider, reason, warning), detail, true
		case unconfirmed:
			warning = " The server may have received the message: sending it again can duplicate it."
		case transient:
		}
	}
	return fmt.Sprintf("Delivery to the %s webhook failed after %d attempt(s): %s.%s",
		provider, t.maxAttempts, reason, warning), detail, true
}

func (t *ToolSet) retryDelay(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		if retryAfter > backoff.MaxRetryAfterWait {
			return backoff.MaxRetryAfterWait
		}
		return retryAfter
	}
	return backoff.Calculate(attempt)
}

// attempt returns a short reason, and a detail that can hold parts of the message.
func (t *ToolSet) attempt(ctx context.Context, args SendArgs) (v verdict, retryAfter time.Duration, reason, detail string) {
	const invalid = "invalid configuration"
	endpoint := t.expander.Expand(ctx, t.cfg.URL, nil)
	if u, err := url.Parse(endpoint); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return permanent, 0, invalid, "configured url is not a valid http(s) URL"
	}

	body, err := buildPayload(normalizeProvider(t.cfg.Provider), args.Message, args.Value2, args.Value3, t.cfg.ChatID)
	if err != nil {
		return permanent, 0, invalid, err.Error()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		// http.NewRequestWithContext may return a *url.Error; its Error() string embeds
		// the full request URL which may contain secrets.
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			return permanent, 0, invalid, urlErr.Err.Error()
		}
		return permanent, 0, invalid, err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	useragent.SetIdentity(req)
	for k, v := range t.expander.ExpandMap(ctx, t.cfg.Headers) {
		req.Header.Set(k, v)
	}

	var sent atomic.Bool
	resp, err := t.client.Do(req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteHeaders: func() { sent.Store(true) },
	})))
	if err != nil {
		v = transient
		if sent.Load() {
			v = unconfirmed
		}
		// http.Client.Do returns *url.Error on network failures; its Error() string
		// embeds the full request URL which may carry embedded secrets (e.g. Slack/Discord tokens).
		// Unwrap to expose only the underlying cause and never the URL.
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			return v, 0, "no answer", "request failed: " + urlErr.Err.Error()
		}
		return v, 0, "no answer", "request failed: " + err.Error()
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxRespRead))
	reason, detail = fmt.Sprintf("HTTP %d", resp.StatusCode), snippet(respBody)

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return delivered, 0, "", ""
	case resp.StatusCode == http.StatusTooManyRequests:
		return transient, parseRetryAfter(resp.Header.Get("Retry-After")), reason, detail
	case resp.StatusCode >= 500:
		return unconfirmed, parseRetryAfter(resp.Header.Get("Retry-After")), reason, detail
	default:
		return permanent, 0, reason, detail
	}
}

func parseRetryAfter(v string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || secs <= 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	if s == "" {
		return "(no body)"
	}
	return s
}

func dedupeKey(args SendArgs) string {
	sum := sha256.Sum256([]byte(args.Message + "\x00" + args.Value2 + "\x00" + args.Value3))
	return hex.EncodeToString(sum[:8])
}

// admit records the message as pending, or returns why it must not be sent now.
func (t *ToolSet) admit(args SendArgs) *tools.ToolCallResult {
	t.mu.Lock()
	defer t.mu.Unlock()
	now, key, provider := t.now(), dedupeKey(args), normalizeProvider(t.cfg.Provider)
	at, known := t.recent[key]
	if known && at.IsZero() {
		return tools.ResultError("Error: an identical message is still being delivered to the " + provider +
			" webhook; send it again only if you are told that it failed.")
	}
	if known && now.Sub(at) <= t.dedupeWindow {
		return tools.ResultSuccess("Suppressed: an identical message was already delivered to the " + provider +
			" webhook within the last " + t.dedupeWindow.String() + ".")
	}
	if elapsed := now.Sub(t.lastSent); !t.lastSent.IsZero() && elapsed < t.minInterval {
		return tools.ResultError(fmt.Sprintf(
			"Error: rate limited; wait %s before sending another notification.", (t.minInterval - elapsed).Round(time.Millisecond),
		))
	}
	t.recent[key] = time.Time{}
	t.lastSent = now
	return nil
}

// finish starts the window that suppresses duplicates of a delivered message,
// and lets a failed one be sent again.
func (t *ToolSet) finish(args SendArgs, failed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	maps.DeleteFunc(t.recent, func(_ string, at time.Time) bool {
		return !at.IsZero() && now.Sub(at) > t.dedupeWindow
	})
	if failed {
		delete(t.recent, dedupeKey(args))
	} else {
		t.recent[dedupeKey(args)] = now
	}
}

func (t *ToolSet) deliveryContext(callCtx context.Context) (context.Context, context.CancelFunc, bool) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(callCtx))
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return ctx, cancel, false
	}
	t.cancels = append(t.cancels, cancel)
	return ctx, cancel, true
}

func (t *ToolSet) Start(context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopped = false
	return nil
}

func (t *ToolSet) Stop(context.Context) error {
	t.mu.Lock()
	t.stopped = true
	cancels := t.cancels
	t.cancels = nil
	t.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	t.wg.Wait()
	return nil
}

func (t *ToolSet) Tools(context.Context) ([]tools.Tool, error) {
	return []tools.Tool{
		{
			Name:     ToolNameSendWebhook,
			Category: category,
			Description: "Send a notification to the configured webhook (Slack, Discord, IFTTT, Telegram, Mattermost, " +
				"Rocket.Chat, Google Chat, Teams, or a generic endpoint). The destination is set in the agent's " +
				"configuration, so you only supply the message. Delivery is retried automatically; you are notified " +
				"only if it ultimately fails.",
			Parameters:              tools.MustSchemaFor[SendArgs](),
			OutputSchema:            tools.MustSchemaFor[string](),
			Handler:                 tools.NewRuntimeHandler(t.send),
			Annotations:             tools.ToolAnnotations{Title: "Send Webhook"},
			AddDescriptionParameter: true,
		},
	}, nil
}

func (t *ToolSet) Instructions() string {
	return `## Webhook Tool

send_webhook(message) delivers a notification to the destination configured for
this agent. You do not choose the destination or its credentials.

- Delivery is reliable: transient failures (rate limits, 5xx, network errors) are
  retried with backoff, honouring the server's Retry-After.
- It is fire-and-forget: the call returns immediately and you are messaged only
  if delivery ultimately fails.
- Identical messages sent again within a short window are suppressed, and
  notifications are rate limited, so avoid resending on your own, unless you are
  told that the delivery failed.`
}
