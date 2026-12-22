package openai

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"uuid"

	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"

	"github.com/docker/docker-agent/pkg/chatgpt"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
)

// The ChatGPT Codex backend authenticates with a ChatGPT account OAuth token
// instead of an API key and requires Codex-specific request headers. See
// pkg/chatgpt for the login flow and token refresh.
const (
	chatgptBetaHeader   = "responses=experimental"
	chatgptWSBetaHeader = "responses_websockets=2026-02-06"

	// chatgptDefaultInstructions is sent when the conversation carries no
	// system message: the Codex backend rejects requests without an
	// instructions field.
	chatgptDefaultInstructions = "You are a helpful assistant."
)

// isChatGPTProvider reports whether the model config targets the ChatGPT
// account (subscription) provider.
func isChatGPTProvider(cfg *latest.ModelConfig) bool {
	return cfg != nil && cfg.Provider == chatgpt.ProviderName
}

func usesCustomChatGPTTokenKey(key string) bool {
	return key != "" && key != chatgpt.TokenEnvVar
}

// chatgptTokenSource resolves the access token for every request.
func chatgptTokenSource(env environment.Provider, tokenKey string, interactiveLogin, allowStored bool) func(context.Context) (string, error) {
	tokenKey = cmp.Or(tokenKey, chatgpt.TokenEnvVar)
	return func(ctx context.Context) (string, error) {
		if !allowStored {
			ctx = environment.WithoutChatGPTLogin(ctx)
		}
		if token, _ := env.Get(ctx, tokenKey); strings.TrimSpace(token) != "" {
			return token, nil
		}
		if !allowStored {
			return "", fmt.Errorf("chatgpt provider: set %s explicitly for this configuration", tokenKey)
		}
		token, err := chatgpt.AccessToken(ctx)
		if err != nil {
			if interactiveLogin {
				return "", fmt.Errorf("chatgpt provider: %w; use /login in the TUI, run `docker agent setup`, or set %s", err, tokenKey)
			}
			return "", fmt.Errorf("chatgpt provider: %w; sign in with `docker agent setup` or set %s", err, tokenKey)
		}
		return token, nil
	}
}

// chatgptHeaderInjector resolves a fresh ChatGPT OAuth token and applies the
// Codex backend auth headers to an http.Header. Shared by the HTTP middleware
// and the WebSocket handshake so both transports authenticate identically.
type chatgptHeaderInjector struct {
	tokenSource func(context.Context) (string, error)
	sessionID   string

	// The account id lives in the JWT and only changes when the token does,
	// so memoize the parse instead of decoding on every request.
	mu            sync.Mutex
	lastToken     string
	lastAccountID string
}

func newChatGPTHeaderInjector(tokenSource func(context.Context) (string, error)) *chatgptHeaderInjector {
	return &chatgptHeaderInjector{
		tokenSource: tokenSource,
		sessionID:   uuid.NewV4().String(),
	}
}

func (i *chatgptHeaderInjector) accountID(token string) string {
	i.mu.Lock()
	defer i.mu.Unlock()
	if token != i.lastToken {
		i.lastToken, i.lastAccountID = token, chatgpt.AccountIDFromToken(token)
	}
	return i.lastAccountID
}

func (i *chatgptHeaderInjector) apply(ctx context.Context, header http.Header, betaHeader string) error {
	token, err := i.tokenSource(ctx)
	if err != nil {
		return err
	}
	header.Set("Authorization", "Bearer "+token)
	if id := i.accountID(token); id != "" && header.Get("chatgpt-account-id") == "" {
		header.Set("chatgpt-account-id", id)
	}
	if betaHeader != "" && header.Get("OpenAI-Beta") == "" {
		header.Set("OpenAI-Beta", betaHeader)
	}
	if header.Get("originator") == "" {
		header.Set("originator", chatgpt.Originator)
	}
	if header.Get("session_id") == "" {
		header.Set("session_id", i.sessionID)
	}
	return nil
}

// chatgptAuthMiddleware injects the Codex backend auth headers on every
// request, re-resolving the token so a long session survives access-token
// expiry. Headers already set by the user (provider_opts.http_headers) win,
// except Authorization, which must always carry a fresh token.
func chatgptAuthMiddleware(auth *chatgptHeaderInjector) option.Middleware {
	return func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		if err := auth.apply(req.Context(), req.Header, chatgptBetaHeader); err != nil {
			return nil, err
		}
		return next(req)
	}
}

// applyChatGPTResponsesPolicy adapts a Responses API request to the ChatGPT
// Codex backend, which is stricter than the platform API:
//   - store must be false (the backend is stateless for third-party clients);
//   - instructions are required, so system messages move into that field;
//   - client-side sampling and output caps (temperature, top_p,
//     max_output_tokens) are rejected for the served models and are dropped;
//   - reasoning summaries must use the "auto" granularity.
func applyChatGPTResponsesPolicy(ctx context.Context, params *responses.ResponseNewParams) {
	params.Store = param.NewOpt(false)

	if instructions := extractSystemInstructions(params); instructions != "" {
		params.Instructions = param.NewOpt(instructions)
	} else {
		params.Instructions = param.NewOpt(chatgptDefaultInstructions)
	}

	if params.Temperature.Valid() || params.TopP.Valid() || params.MaxOutputTokens.Valid() {
		slog.DebugContext(ctx, "Dropping sampling parameters not supported by the ChatGPT backend",
			"temperature", params.Temperature.Valid(),
			"top_p", params.TopP.Valid(),
			"max_output_tokens", params.MaxOutputTokens.Valid())
		params.Temperature = param.Opt[float64]{}
		params.TopP = param.Opt[float64]{}
		params.MaxOutputTokens = param.Opt[int64]{}
	}

	if params.Reasoning.Summary != "" {
		params.Reasoning.Summary = shared.ReasoningSummaryAuto
	}
}

// extractSystemInstructions removes every system message from the request
// input and returns their concatenated text. docker-agent emits one system
// message per source (agent instruction plus each toolset's instructions);
// the Codex backend expects all of them in the top-level instructions field.
func extractSystemInstructions(params *responses.ResponseNewParams) string {
	items := params.Input.OfInputItemList
	var instructions []string
	kept := items[:0]
	for _, item := range items {
		if item.OfInputMessage != nil && item.OfInputMessage.Role == "system" {
			for _, part := range item.OfInputMessage.Content {
				if part.OfInputText != nil && strings.TrimSpace(part.OfInputText.Text) != "" {
					instructions = append(instructions, part.OfInputText.Text)
				}
			}
			continue
		}
		kept = append(kept, item)
	}
	params.Input.OfInputItemList = kept
	return strings.Join(instructions, "\n\n")
}
