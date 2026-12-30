// Package a2a provides a toolset implementation for connecting to remote A2A agents.
package a2a

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"net/http"
	neturl "net/url"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/js"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/upstream"
)

type streamingSender interface {
	SendStreamingMessage(ctx context.Context, req *a2a.SendMessageRequest) iter.Seq2[a2a.Event, error]
}

type headerExpander interface {
	ExpandMap(ctx context.Context, values map[string]string) map[string]string
}

// Toolset implements tools.ToolSet for A2A remote agents.
type Toolset struct {
	name            string
	url             string
	headers         map[string]string
	timeout         time.Duration
	allowPrivateIPs bool
	expander        headerExpander
	client          streamingSender
	card            *a2a.AgentCard
	mu              sync.RWMutex
}

// Option configures a Toolset.
type Option func(*Toolset)

// WithTimeout overrides the default timeout (see
// [httpclient.DefaultToolHTTPTimeout]) of the agent card request, and of the
// silence of the agent during a call.
func WithTimeout(d time.Duration) Option {
	return func(t *Toolset) { t.timeout = d }
}

// WithAllowPrivateIPs disables SSRF dial-time protection so the a2a tool
// can reach internal services. Off by default; matches the behaviour of
// the same flag on `fetch`, `api`, `openapi` and remote `mcp`.
func WithAllowPrivateIPs(allow bool) Option {
	return func(t *Toolset) { t.allowPrivateIPs = allow }
}

func WithExpander(expander headerExpander) Option {
	if expander == nil {
		expander = (*js.Expander)(nil)
	}
	return func(t *Toolset) { t.expander = expander }
}

// Verify interface compliance
var (
	_ tools.ToolSet          = (*Toolset)(nil)
	_ tools.Startable        = (*Toolset)(nil)
	_ tools.Instructable     = (*Toolset)(nil)
	_ tools.SourceIdentifier = (*Toolset)(nil)
)

// CreateToolSet is used by the tools registry.
func CreateToolSet(ctx context.Context, toolset latest.Toolset, runConfig *config.RuntimeConfig) (tools.ToolSet, error) {
	var opts []Option

	if toolset.Timeout > 0 {
		opts = append(opts, WithTimeout(time.Duration(toolset.Timeout)*time.Second))
	}
	if toolset.AllowPrivateIPsEnabled() {
		opts = append(opts, WithAllowPrivateIPs(true))
	}
	expander := js.NewJsExpander(runConfig.EnvProvider())
	opts = append(opts, WithExpander(expander))

	return NewToolset(toolset.Name, toolset.URL, toolset.Headers, opts...), nil
}

// NewToolset creates a new A2A toolset for the given URL.
func NewToolset(name, url string, headers map[string]string, opts ...Option) *Toolset {
	t := &Toolset{
		name:     name,
		url:      url,
		headers:  headers,
		timeout:  httpclient.DefaultToolHTTPTimeout,
		expander: (*js.Expander)(nil),
	}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

func sanitizeURLForLog(rawURL string) string {
	u, err := neturl.Parse(rawURL)
	if err != nil || u.Host == "" {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// SourceIdentity returns a stable, opaque identifier for deferred toolset persistence.
func (t *Toolset) SourceIdentity() string {
	sum := sha256.Sum256([]byte(tools.CanonicalEndpointURL(t.url)))
	digest := hex.EncodeToString(sum[:])
	if t.name != "" {
		return fmt.Sprintf("a2a(name=%s digest=%s)", t.name, digest)
	}
	return fmt.Sprintf("a2a(digest=%s)", digest)
}

// Instructions returns instructions for using the A2A toolset.
func (t *Toolset) Instructions() string {
	t.mu.RLock()
	card := t.card
	t.mu.RUnlock()

	if card == nil {
		return ""
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "## %s\n\n%s\n", card.Name, card.Description)

	for _, skill := range card.Skills {
		fmt.Fprintf(&sb, "- **%s**: %s\n", skill.Name, skill.Description)
	}

	return sb.String()
}

// Tools returns the tools available from the remote A2A agent.
func (t *Toolset) Tools(_ context.Context) ([]tools.Tool, error) {
	t.mu.RLock()
	card := t.card
	t.mu.RUnlock()

	if card == nil {
		return nil, errors.New("A2A toolset not started")
	}

	// If skills are defined, create a tool for each skill; otherwise create one tool for the agent
	skills := card.Skills
	if len(skills) == 0 {
		skills = []a2a.AgentSkill{{ID: card.Name, Name: card.Name, Description: card.Description}}
	}

	result := make([]tools.Tool, 0, len(skills))
	for _, skill := range skills {
		name := cmp.Or(skill.ID, skill.Name)
		if t.name != "" {
			name = fmt.Sprintf("%s_%s", t.name, name)
		}
		name = sanitizeToolName(name)

		result = append(result, tools.Tool{
			Name:        name,
			Category:    "a2a",
			Description: fmt.Sprintf("Calls the '%s' skill of the %s agent. %s", skill.Name, card.Name, skill.Description),
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"message": map[string]any{
						"type":        "string",
						"description": "The message or request to send to the agent",
					},
				},
				"required": []string{"message"},
			},
			Handler:     t.createHandler(),
			Annotations: tools.ToolAnnotations{Title: name},
		})
	}

	return result, nil
}

// Start connects to the A2A agent and fetches the agent card.
func (t *Toolset) Start(ctx context.Context) error {
	slog.DebugContext(ctx, "Starting A2A toolset", "server", sanitizeURLForLog(t.url), "timeout", t.timeout, "allow_private_ips", t.allowPrivateIPs)

	// Use the SSRF-safe client to fetch the agent card so a malicious or
	// misconfigured `url:` cannot reach loopback / RFC1918 / link-local
	// addresses (cloud metadata at 169.254.169.254 in particular). The
	// `allow_private_ips: true` opt-in disables this for legitimate
	// internal-service use.
	client := httpclient.ClientForAllowPrivateIPs(t.timeout, t.allowPrivateIPs)
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	// Recorder sits only in front of the card-resolution GET(s); it never
	// reaches the JSON-RPC transport chain built from base below.
	rec := &retryAfterRecorder{base: base}
	client.Transport = rec

	resolver := &agentcard.Resolver{Client: client, CardParser: parseAgentCard}
	// url is a base URL; without WithPath the resolver would fetch a non-root path as the card itself.
	card, err := resolver.Resolve(ctx, t.url, agentcard.WithPath(a2asrv.WellKnownAgentCardPath))
	if err != nil {
		return enrichCardError(err, rec)
	}

	headers := t.expander.ExpandMap(ctx, t.headers)
	// Scope headers to the interface the factory selects, which need not be the first one listed.
	clientFor := func(iface *a2a.AgentInterface) *http.Client {
		c := *client
		c.Timeout = 0 // replaced by silenceTransport
		c.Transport = limitTransport{&silenceTransport{
			base:    upstream.NewHeaderTransportForOrigin(base, iface.URL, headers),
			timeout: t.timeout,
		}}
		return &c
	}

	a2aClient, err := a2aclient.NewFromCard(
		ctx, card,
		a2aclient.WithDefaultsDisabled(),
		a2aclient.WithTransport(a2a.TransportProtocolJSONRPC, a2aclient.TransportFactoryFn(
			func(_ context.Context, _ *a2a.AgentCard, iface *a2a.AgentInterface) (a2aclient.Transport, error) {
				return a2aclient.NewJSONRPCTransport(iface.URL, clientFor(iface)), nil
			})),
		a2aclient.WithCompatTransport(a2av0.Version, a2a.TransportProtocolJSONRPC, a2aclient.TransportFactoryFn(
			func(_ context.Context, _ *a2a.AgentCard, iface *a2a.AgentInterface) (a2aclient.Transport, error) {
				return a2av0.NewJSONRPCTransport(a2av0.JSONRPCTransportConfig{URL: iface.URL, Client: clientFor(iface)}), nil
			})),
	)
	if err != nil {
		return fmt.Errorf("failed to create A2A client: %w", err)
	}

	t.mu.Lock()
	t.client = a2aClient
	t.card = card
	t.mu.Unlock()

	slog.DebugContext(ctx, "A2A toolset started", "agent", card.Name, "skills", len(card.Skills))
	return nil
}

// Stop disconnects from the A2A agent.
func (t *Toolset) Stop(_ context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.client = nil
	t.card = nil
	return nil
}

func (t *Toolset) createHandler() tools.ToolHandler {
	return func(ctx context.Context, toolCall tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
		var args struct {
			Message string `json:"message"`
		}
		if err := tools.UnmarshalToolArguments(ctx, toolCall, &args); err != nil {
			return nil, fmt.Errorf("failed to parse arguments: %w", err)
		}

		t.mu.RLock()
		client := t.client
		t.mu.RUnlock()

		if client == nil {
			return nil, errors.New("A2A client not initialized")
		}

		req := &a2a.SendMessageRequest{
			Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(args.Message)),
		}

		response := answer{artifacts: map[a2a.ArtifactID]*strings.Builder{}}
		for event, err := range client.SendStreamingMessage(ctx, req) {
			if err != nil {
				// The runtime takes context.Canceled for a call stopped by the user.
				if errors.Is(err, context.Canceled) && ctx.Err() == nil {
					return nil, fmt.Errorf("A2A call failed: no data from the agent for %s", t.timeout)
				}
				if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
					return nil, fmt.Errorf("A2A call failed: the agent sent more than %d MB", maxAnswerBytes>>20)
				}
				return nil, fmt.Errorf("A2A call failed: %w", err)
			}
			response.add(event)
		}

		return response.result(), nil
	}
}

func extractText(parts a2a.ContentParts) string {
	var sb strings.Builder
	for _, part := range parts {
		if part != nil {
			sb.WriteString(part.Text())
		}
	}
	return sb.String()
}

func sanitizeToolName(name string) string {
	result := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			return r
		}
		return '_'
	}, name)

	result = strings.Trim(result, "_")
	for strings.Contains(result, "__") {
		result = strings.ReplaceAll(result, "__", "_")
	}

	return strings.ToLower(result)
}
