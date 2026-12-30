package mcp

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/gateway"
	"github.com/docker/docker-agent/pkg/js"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/lifecycle"
	"github.com/docker/docker-agent/pkg/tools/workingdir"
	"github.com/docker/docker-agent/pkg/userconfig"
)

// CreateToolSet is used by the tools registry.
func CreateToolSet(ctx context.Context, toolset latest.Toolset, runConfig *config.RuntimeConfig) (tools.ToolSet, error) {
	ts, err := createToolSet(ctx, toolset, runConfig)
	if err != nil {
		return nil, err
	}
	userSettings := userconfig.Get()
	if setter, ok := ts.(interface{ SetExperimentalEvents(enabled bool) }); ok {
		setter.SetExperimentalEvents(userSettings.MCPEventsEnabled())
	}
	if setter, ok := ts.(interface{ SetExperimentalSkills(enabled bool) }); ok {
		setter.SetExperimentalSkills(userSettings.MCPSkillsEnabled())
	}
	if setter, ok := ts.(interface{ SetExperimentalTasks(enabled bool) }); ok {
		setter.SetExperimentalTasks(userSettings.MCPTasksEnabled())
	}
	return ts, nil
}

func createToolSet(ctx context.Context, toolset latest.Toolset, runConfig *config.RuntimeConfig) (tools.ToolSet, error) {
	envProvider := runConfig.EnvProvider()
	cwd := workingdir.Resolve(toolset.WorkingDir, runConfig.WorkingDir)

	if toolset.WorkingDir != "" && toolset.Ref == "" {
		if err := workingdir.CheckDirExists(cwd, "mcp"); err != nil {
			return nil, err
		}
	}

	switch {
	case toolset.Ref != "":
		mcpServerName := gateway.ParseServerRef(toolset.Ref)
		serverSpec, err := gateway.ServerSpec(ctx, mcpServerName)
		if err != nil {
			return nil, fmt.Errorf("fetching MCP server spec for %q: %w", mcpServerName, err)
		}

		if serverSpec.Type == "remote" {
			if toolset.WorkingDir != "" {
				return nil, fmt.Errorf("working_dir is not supported for MCP toolset %q: ref %q resolves to a remote server (no local subprocess)",
					toolset.Name, toolset.Ref)
			}
			return newRemoteToolset(
				toolset.Name,
				serverSpec.Remote.URL,
				serverSpec.Remote.TransportType,
				nil,
				nil,
				toolset.AllowPrivateIPsEnabled(),
				nil,
				oauthTokenStoreFromContext(ctx),
				lifecycle.PolicyFromConfig(toolset.Name, toolset.Lifecycle),
			), nil
		}

		if toolset.AllowPrivateIPsEnabled() {
			return nil, fmt.Errorf(
				"allow_private_ips is only supported for remote MCP toolsets: ref %q resolves to a local server",
				toolset.Ref,
			)
		}

		if toolset.WorkingDir != "" {
			if err := workingdir.CheckDirExists(cwd, "mcp"); err != nil {
				return nil, err
			}
		}

		env, err := environment.ExpandAll(ctx, environment.ToValues(toolset.Env), envProvider)
		if err != nil {
			return nil, fmt.Errorf("failed to expand the tool's environment variables: %w", err)
		}

		envProvider := environment.NewMultiProvider(
			environment.NewEnvListProvider(env),
			envProvider,
		)

		return NewGatewayToolset(ctx, toolset.Name, mcpServerName, serverSpec.Secrets, toolset.Config, envProvider, cwd, lifecycle.PolicyFromConfig(toolset.Name, toolset.Lifecycle))

	case toolset.Command != "":
		resolvedCommand, err := ensureCommand(ctx, toolset.Command, toolset.Version)
		if err != nil {
			slog.WarnContext(ctx, "MCP command not yet available, will retry",
				"command", toolset.Command, "error", err)
			resolvedCommand = toolset.Command
		}

		env, err := environment.ExpandAll(ctx, environment.ToValues(toolset.Env), envProvider)
		if err != nil {
			return nil, fmt.Errorf("failed to expand the tool's environment variables: %w", err)
		}
		env = mergeChildEnv(env)
		env = prependBinDirToEnv(env)

		ts := NewToolsetCommand(toolset.Name, resolvedCommand, toolset.Args, env, cwd, lifecycle.PolicyFromConfig(toolset.Name, toolset.Lifecycle))
		// Identify the server by its configured command, not the path it
		// resolved to: the same server resolves to the auto-install bin
		// directory on one run and to its bare name on another.
		ts.sourceIdentity = buildStdioIdentity(toolset.Name, toolset.Command, toolset.Args, cwd)
		return ts, nil

	case toolset.Remote.URL != "":
		return remoteToolsetFromConfig(ctx, toolset, envProvider), nil

	default:
		return nil, errors.New("mcp toolset requires either ref, command, or remote configuration")
	}
}

// NewRemoteToolsetFromConfig builds an unstarted toolset for a validated remote.url declaration.
func NewRemoteToolsetFromConfig(ctx context.Context, toolset latest.Toolset, envProvider environment.Provider) *Toolset {
	ts := remoteToolsetFromConfig(ctx, toolset, envProvider)
	userSettings := userconfig.Get()
	ts.SetExperimentalEvents(userSettings.MCPEventsEnabled())
	ts.SetExperimentalSkills(userSettings.MCPSkillsEnabled())
	ts.SetExperimentalTasks(userSettings.MCPTasksEnabled())
	return ts
}

func remoteToolsetFromConfig(ctx context.Context, toolset latest.Toolset, envProvider environment.Provider) *Toolset {
	// The URL identifies the connection; headers may rotate between requests.
	remoteURL := js.NewJsExpander(envProvider).Expand(ctx, toolset.Remote.URL, nil)

	ts := newRemoteToolset(
		toolset.Name,
		remoteURL,
		toolset.Remote.TransportType,
		toolset.Remote.Headers,
		toolset.Remote.OAuth,
		toolset.AllowPrivateIPsEnabled(),
		envProvider,
		oauthTokenStoreFromContext(ctx),
		lifecycle.PolicyFromConfig(toolset.Name, toolset.Lifecycle),
	)
	ts.SetStandaloneSSE(toolset.Remote.StandaloneSSE)
	// Identify the server by its configured URL template and by the endpoint
	// the template resolves to: rotating a ${env.X} credential in the query
	// must not unbind saved activations, while a ${env.URL} that now points at
	// another server, or selects another target through a query parameter,
	// must.
	ts.sourceIdentity = buildRemoteIdentity(toolset.Name, toolset.Remote.URL+"\x00"+remoteEndpoint(remoteURL), toolset.Remote.TransportType)
	return ts
}

type mcpClient interface {
	Initialize(ctx context.Context, request *mcp.InitializeRequest) (*mcp.InitializeResult, error)
	ListTools(ctx context.Context, request *mcp.ListToolsParams) iter.Seq2[*mcp.Tool, error]
	CallTool(ctx context.Context, request *mcp.CallToolParams) (*mcp.CallToolResult, error)
	ListPrompts(ctx context.Context, request *mcp.ListPromptsParams) iter.Seq2[*mcp.Prompt, error]
	GetPrompt(ctx context.Context, request *mcp.GetPromptParams) (*mcp.GetPromptResult, error)
	SetElicitationHandler(handler tools.ElicitationHandler)
	SetOAuthSuccessHandler(handler func())
	SetManagedOAuth(managed bool)
	SetUnmanagedOAuthRedirectURI(uri string)
	SetToolListChangedHandler(handler func())
	SetPromptListChangedHandler(handler func())
	// ServerAddress returns the connection identifier (URL for remote
	// clients, executable name for stdio). Used by `Toolset.Start` to
	// stamp `server.address` on the parent `toolset.start` span so
	// initialize failures show which target produced them.
	ServerAddress() string
	// Wait blocks until the underlying connection is closed by the server.
	// It returns nil if the connection was closed gracefully.
	Wait() error
	Close(ctx context.Context) error
}

// Toolset represents a set of MCP tools.
//
// Connection lifecycle (initial connect, watcher goroutine, restart with
// backoff, graceful Stop) is delegated to a *lifecycle.Supervisor; the
// historical watchConnection / tryRestart / forceReconnectAndWait helpers
// have been replaced by the supervisor's Start / RestartAndWait / Stop.
type Toolset struct {
	name           string
	mcpClient      mcpClient
	apps           appPolicy
	logID          string
	description    string // user-visible description, set by constructors
	sourceIdentity string // stable non-secret identity for state persistence
	instructions   string

	supervisor *lifecycle.Supervisor

	// callTimeout bounds an individual callTool invocation, including its
	// one reconnect-retry. Zero means no timeout (use the caller's ctx).
	callTimeout time.Duration
	// sessionOwned connections are explicitly replaced, never auto-reconnected.
	sessionOwned bool

	mu sync.Mutex
	// refreshCtx belongs to the current connection, not the triggering request.
	refreshCtx context.Context //nolint:containedctx // cancelled when that connection closes
	// connGen tracks the active clientSession generation so delayed Close calls
	// from an older session cannot tear down a replacement session.
	connGen uint64

	// Cached tools and prompts, invalidated via MCP notifications and
	// supervisor disconnect callbacks. cacheGen is bumped on each
	// invalidation so that a concurrent Tools()/ListPrompts() call can
	// detect that its result is stale and drop it.
	cachedTools   []tools.Tool
	appTools      map[string]*mcp.Tool
	cachedPrompts []PromptInfo
	cacheGen      uint64

	// Subscribers are notified after a tool-list refresh or successful reconnect.
	toolsChangedSubs tools.ChangeSubscribers
}

// invalidateCache clears the cached tools and prompts and bumps the
// generation counter. The caller must hold ts.mu.
func (ts *Toolset) invalidateCache() {
	ts.cachedTools = nil
	ts.appTools = nil
	ts.cachedPrompts = nil
	ts.cacheGen++
}

// sessionMissingRetryTimeout is the maximum time to wait for the supervisor
// to restart the MCP server after an ErrSessionMissing error.
const sessionMissingRetryTimeout = 35 * time.Second

var (
	_ tools.ToolSet          = (*Toolset)(nil)
	_ tools.Describer        = (*Toolset)(nil)
	_ tools.SourceIdentifier = (*Toolset)(nil)
)

// Verify that Toolset implements optional capability interfaces
var (
	_ tools.Instructable     = (*Toolset)(nil)
	_ tools.Elicitable       = (*Toolset)(nil)
	_ tools.OAuthCapable     = (*Toolset)(nil)
	_ tools.ChangeSubscriber = (*Toolset)(nil)
)

// NewToolsetCommand creates a new MCP toolset from a command.
//
// The optional policy lets callers tune restart/backoff behaviour. When
// the zero value is passed the supervisor uses its built-in defaults
// (RestartOnFailure, 5 attempts, 1s..32s backoff). Internal callbacks
// (OnDisconnect, OnRestart, Logger) are always set by the constructor
// and any values passed in for those fields are ignored.
func NewToolsetCommand(name, command string, args, env []string, cwd string, policy ...lifecycle.Policy) *Toolset {
	slog.Debug("Creating Stdio MCP toolset", "command", command, "args", args)

	desc := buildStdioDescription(command, args)
	ts := &Toolset{
		name:           name,
		mcpClient:      newStdioCmdClient(command, args, env, cwd),
		logID:          command,
		description:    desc,
		sourceIdentity: buildStdioIdentity(name, command, args, cwd),
		callTimeout:    firstOrZero(policy).CallTimeout,
	}
	ts.supervisor = newSupervisor(ts, firstOrZero(policy))
	return ts
}

// NewSessionToolsetCommand creates an explicitly owned stdio connection with cancellable setup.
// It never reconnects automatically; callers replace it with a fresh instance after failure.
func NewSessionToolsetCommand(name, command string, args, env []string, cwd string) *Toolset {
	client := newStdioCmdClient(command, slices.Clone(args), slices.Clone(env), cwd)
	client.sessionOwned = true
	ts := &Toolset{
		name:           name,
		mcpClient:      client,
		logID:          command,
		description:    buildStdioDescription(command, args),
		sourceIdentity: buildStdioIdentity(name, command, args, cwd),
		sessionOwned:   true,
	}
	ts.supervisor = newSupervisor(ts, lifecycle.Policy{Restart: lifecycle.RestartNever})
	return ts
}

// NewRemoteToolset creates a new MCP toolset from a remote MCP Server.
//
// The optional policy lets callers tune restart/backoff behaviour;
// see NewToolsetCommand for the semantics.
func NewRemoteToolset(name, urlString, transport string, headers map[string]string, oauthConfig *latest.RemoteOAuthConfig, policy ...lifecycle.Policy) *Toolset {
	return newRemoteToolset(name, urlString, transport, headers, oauthConfig, false, nil, nil, policy...)
}

// NewRemoteToolsetWithAllowPrivateIPs creates a new remote MCP toolset and
// optionally permits requests to dial non-public IP addresses.
func NewRemoteToolsetWithAllowPrivateIPs(
	name, urlString, transport string,
	headers map[string]string,
	oauthConfig *latest.RemoteOAuthConfig,
	allowPrivateIPs bool,
	policy ...lifecycle.Policy,
) *Toolset {
	return newRemoteToolset(name, urlString, transport, headers, oauthConfig, allowPrivateIPs, nil, nil, policy...)
}

// newRemoteToolset is the shared constructor behind the exported remote
// toolset variants. env is optional: when non-nil, ${env.X} placeholders in
// header values are resolved against it on every outbound HTTP request; when
// nil (programmatic callers), header values are used as configured.
// tokenStore is optional too: nil selects the process-wide store, which is
// only built when actually needed so a per-session override never triggers
// the keyring.
func newRemoteToolset(
	name, urlString, transport string,
	headers map[string]string,
	oauthConfig *latest.RemoteOAuthConfig,
	allowPrivateIPs bool,
	env environment.Provider,
	tokenStore OAuthTokenStore,
	policy ...lifecycle.Policy,
) *Toolset {
	slog.Debug("Creating Remote MCP toolset",
		"server", sanitizeRemoteAddress(urlString),
		"transport", transport,
		"header_names", headerNames(headers),
		"allow_private_ips", allowPrivateIPs,
	)

	if tokenStore == nil {
		tokenStore = NewKeyringTokenStore()
	}

	desc := buildRemoteDescription(urlString, transport)
	ts := &Toolset{
		name:           name,
		mcpClient:      newRemoteClient(urlString, transport, headers, tokenStore, oauthConfig, allowPrivateIPs, env),
		logID:          sanitizeRemoteAddress(urlString),
		description:    desc,
		sourceIdentity: buildRemoteIdentity(name, remoteEndpoint(urlString), transport),
		callTimeout:    firstOrZero(policy).CallTimeout,
	}
	ts.supervisor = newSupervisor(ts, remotePolicy(firstOrZero(policy)))
	return ts
}

func headerNames(headers map[string]string) []string {
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func remotePolicy(base lifecycle.Policy) lifecycle.Policy {
	if base.Restart == lifecycle.RestartOnFailure {
		// Remote MCP servers commonly close idle SSE/streaming connections
		// cleanly even though the server remains available. Treat on_failure as
		// always for this transport so those clean closes reconnect, while
		// preserving RestartNever opt-outs and stdio child-process semantics.
		base.Restart = lifecycle.RestartAlways
	}
	return base
}

// firstOrZero returns the first element of s or the zero value of T if
// s is empty. Used to give variadic optional arguments a clean default.
func firstOrZero[T any](s []T) T {
	if len(s) > 0 {
		return s[0]
	}
	var zero T
	return zero
}

// newSupervisor constructs a Supervisor wired to the toolset's mcpClient
// using the provided policy as a base. Internal callbacks (OnDisconnect,
// OnRestart, Shutdown, Logger) are always overridden so the supervisor can
// invalidate caches and refresh tools/prompts on reconnect; any values
// passed in for those fields are ignored.
//
// When the policy is the zero value, the supervisor uses its built-in
// defaults that match the historical mcp.Toolset behaviour:
// RestartOnFailure, max 5 attempts, 1s..32s exponential backoff.
func newSupervisor(ts *Toolset, base lifecycle.Policy) *lifecycle.Supervisor {
	connector := &clientConnector{ts: ts}
	policy := base
	policy.Shutdown = nil
	if ts.sessionOwned {
		policy.Shutdown = ts.shutdown
	}
	policy.Logger = slog.With("component", "mcp.supervisor", "server", ts.logID)
	policy.OnDisconnect = func(error) {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		ts.invalidateCache()
	}
	policy.OnRestart = func(context.Context) {
		ts.mu.Lock()
		refreshCtx := ts.refreshCtx
		ts.mu.Unlock()
		if refreshCtx == nil {
			return
		}
		// Refresh tool and prompt caches eagerly so subsequent
		// Tools()/ListPrompts() calls return the up-to-date data
		// from the new server. The new server may expose a
		// different set of tools/prompts and notifications won't
		// fire for tools that disappeared.
		ts.refreshToolCache(refreshCtx)
		ts.refreshPromptCache(refreshCtx)
	}
	return lifecycle.New(ts.logID, connector, policy)
}

// errServerUnavailable is returned by the connector when the MCP server could
// not be reached but the error is non-fatal (e.g. EOF, binary not found).
// Start() propagates this so the toolset stays unstarted, and the agent
// runtime retries via ensureToolSetsAreStarted on the next conversation turn.
//
// It aliases lifecycle.ErrServerUnavailable so that supervisor code can use
// errors.Is(err, lifecycle.ErrServerUnavailable) without importing this
// package.
var errServerUnavailable = lifecycle.ErrServerUnavailable

// WorkingDir returns the working directory of the underlying stdio client,
// or an empty string if this toolset uses a remote transport.
// This is intended for testing only.
func (ts *Toolset) WorkingDir() string {
	if c, ok := ts.mcpClient.(*stdioMCPClient); ok {
		return c.cwd
	}
	return ""
}

// Describe returns a short, user-visible description of this toolset instance.
// It never includes secrets.
func (ts *Toolset) Describe() string {
	return ts.description
}

// SourceIdentity returns a stable, non-secret identifier suitable for
// persisted tool activation bindings across restarts and config reordering.
func (ts *Toolset) SourceIdentity() string {
	if ts.sourceIdentity != "" {
		return ts.sourceIdentity
	}
	return ts.description
}

// Name returns the user-facing identifier for this MCP toolset.
//
// When the YAML provides a `name:` field it always wins (it's also the
// prefix applied to every tool exposed by the server, so a stable user
// choice). Otherwise we fall back to the description — "mcp(stdio
// cmd=docker)", "mcp(remote host=api.github.com)", "mcp(ref=duckduckgo)"
// — because that disambiguates between several unnamed MCP toolsets
// far better than the bare YAML type "mcp" the registry would otherwise
// fall back to.
func (ts *Toolset) Name() string {
	if ts.name != "" {
		return ts.name
	}
	return ts.description
}

// Kind returns a short, user-friendly classification of this toolset:
// "Remote MCP" for HTTP/SSE/streamable-HTTP transports and "MCP" for
// stdio-spawned servers. Used by status surfaces (e.g. the /tools
// dialog) to label the toolset without leaking Go type names.
func (ts *Toolset) Kind() string {
	if _, ok := ts.mcpClient.(*remoteMCPClient); ok {
		return "Remote MCP"
	}
	return "MCP"
}

// IsStarted reports whether the supervisor currently considers the toolset
// connected and serving requests. Used by tests and TUI status surfaces.
func (ts *Toolset) IsStarted() bool {
	if ts.supervisor == nil {
		return false
	}
	return ts.supervisor.IsReady()
}

// State returns a snapshot of the toolset's lifecycle state, suitable for
// status displays.
func (ts *Toolset) State() lifecycle.StateInfo {
	if ts.supervisor == nil {
		return lifecycle.StateInfo{State: lifecycle.StateStopped}
	}
	return ts.supervisor.State()
}

// Restart brings the toolset back up regardless of state. Failed or
// Stopped supervisors are recovered via Start (RestartAndWait would
// return immediately because `done` is closed). Otherwise the current
// session is dropped and we wait for the supervisor to reconnect, up to
// sessionMissingRetryTimeout.
func (ts *Toolset) Restart(ctx context.Context) error {
	if ts.supervisor == nil {
		return errors.New("toolset has no supervisor: must be created via NewToolsetCommand or NewRemoteToolset")
	}
	if ts.supervisor.State().State.IsTerminal() {
		return ts.supervisor.Start(ctx)
	}
	return ts.supervisor.RestartAndWait(ctx, sessionMissingRetryTimeout)
}

// SetStandaloneSSE opts a remote streamable toolset in to the transport's
// standalone SSE GET stream. Required for servers that send server-initiated
// requests outside of client calls (some MCP gateways send a
// keepalive ping on the standalone stream and close the session when
// it cannot be delivered). No-op for stdio toolsets. Call before Start; takes
// effect on the next connect.
func (ts *Toolset) SetStandaloneSSE(enable bool) {
	if c, ok := ts.mcpClient.(*remoteMCPClient); ok {
		c.SetStandaloneSSE(enable)
	}
}

// buildStdioDescription produces a user-visible description for a stdio MCP toolset.
func buildStdioDescription(command string, args []string) string {
	if len(args) == 0 {
		return "mcp(stdio cmd=" + command + ")"
	}
	return fmt.Sprintf("mcp(stdio cmd=%s args_len=%d)", command, len(args))
}

func buildStdioIdentity(name, command string, args []string, cwd string) string {
	h := sha256.New()
	writeField := func(s string) {
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(s)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(s))
	}
	writeField(command)
	var countBuf [8]byte
	binary.BigEndian.PutUint64(countBuf[:], uint64(len(args)))
	_, _ = h.Write(countBuf[:])
	for _, arg := range args {
		writeField(arg)
	}
	writeField(cwd)
	digest := hex.EncodeToString(h.Sum(nil))
	if name != "" {
		return fmt.Sprintf("mcp(stdio name=%s digest=%s)", name, digest)
	}
	return fmt.Sprintf("mcp(stdio digest=%s)", digest)
}

// buildRemoteDescription produces a user-visible description for a remote MCP toolset,
// exposing only the host (and port when present) from the URL.
func buildRemoteDescription(rawURL, transport string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "mcp(remote transport=" + transport + ")"
	}
	return "mcp(remote host=" + u.Host + " transport=" + transport + ")"
}

// buildGatewayIdentity identifies a catalog (ref: docker:...) toolset by its
// server ref plus an opaque digest of target configuration and working directory
// when set, distinguishing multiple declarations of the same ref (such as two
// docker:kubernetes clusters) without persisting config paths or secrets.
func buildGatewayIdentity(name, mcpServerName string, configData []byte, cwd string) string {
	var parts []string
	parts = append(parts, "ref="+mcpServerName)
	if name != "" {
		parts = append(parts, "name="+name)
	}
	if len(configData) > 0 || cwd != "" {
		h := sha256.New()
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(cwd)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(cwd))
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(configData)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write(configData)
		parts = append(parts, "cfg="+hex.EncodeToString(h.Sum(nil)))
	}
	return "mcp(" + strings.Join(parts, " ") + ")"
}

// remoteEndpoint returns what of a resolved remote URL names its server and
// target: scheme, host, path and the non-credential query, in canonical order.
func remoteEndpoint(rawURL string) string {
	return tools.CanonicalEndpointURL(rawURL)
}

// buildRemoteIdentity constructs a stable, opaque identity for a remote
// MCP toolset so persisted state distinguishes endpoints on the same host
// across declaration reordering without copying expanded URL paths,
// credentials, or query strings.
func buildRemoteIdentity(name, rawURL, transport string) string {
	if rawURL == "" {
		if name == "" {
			return ""
		}
		return fmt.Sprintf("mcp(remote name=%s transport=%s)", name, transport)
	}
	sum := sha256.Sum256([]byte(rawURL))
	digest := hex.EncodeToString(sum[:])
	if name != "" {
		return fmt.Sprintf("mcp(remote name=%s digest=%s transport=%s)", name, digest, transport)
	}
	return fmt.Sprintf("mcp(remote digest=%s transport=%s)", digest, transport)
}

// Start performs the initial connect via the supervisor. If the connect fails
// (e.g. the server binary is missing), Start returns the underlying error and
// the toolset stays in StateStopped; the caller is expected to retry.
func (ts *Toolset) Start(ctx context.Context) error {
	if ts.supervisor == nil {
		return errors.New("toolset has no supervisor: must be created via NewToolsetCommand or NewRemoteToolset")
	}
	// Stamp the connection identifier on the parent `toolset.start`
	// span before doing anything else so an Initialize failure (e.g.
	// the multi-replica MCP "session not found" 404 case) carries the
	// target address as `server.address` — without this, the error
	// message has the only clue and triage requires log greppage to
	// match toolsets to URLs.
	if ts.mcpClient != nil {
		if addr := ts.mcpClient.ServerAddress(); addr != "" {
			if span := trace.SpanFromContext(ctx); span.IsRecording() {
				span.SetAttributes(attribute.String("server.address", addr))
			}
		}
	}
	return ts.supervisor.Start(ctx)
}

// Stop tears the supervisor down. Idempotent.
func (ts *Toolset) Stop(ctx context.Context) error {
	slog.DebugContext(ctx, "Stopping MCP toolset", "server", ts.logID)
	if ts.supervisor == nil {
		return nil
	}
	if ts.sessionOwned {
		return ts.supervisor.Stop(ctx)
	}
	if err := ts.supervisor.Stop(ctx); err != nil && ctx.Err() == nil {
		slog.ErrorContext(ctx, "Failed to stop MCP toolset", "server", ts.logID, "error", err)
		return err
	}
	slog.DebugContext(ctx, "Stopped MCP toolset successfully", "server", ts.logID)
	return nil
}

// shutdown keeps session-owned transport cleanup inside the supervisor's stop barrier.
func (ts *Toolset) shutdown(ctx context.Context, teardown func() error) error {
	var forceClose func()
	var finalize func(context.Context) error
	switch client := ts.mcpClient.(type) {
	case *stdioMCPClient:
		forceClose = client.cancelProcess
	case *sessionRemoteClient:
		forceClose = client.forceClose
		finalize = client.Close
	}
	forced := make(chan struct{})
	stopForce := context.AfterFunc(ctx, func() { forceClose(); close(forced) })
	defer func() {
		if !stopForce() {
			<-forced
		}
		forceClose()
	}()
	err := teardown()
	if finalize != nil {
		err = errors.Join(err, finalize(ctx))
	}
	return errors.Join(err, ctx.Err())
}

// clientConnector adapts an mcpClient to the lifecycle.Connector interface.
// It owns the initialize handshake and exposes the shared mcpClient as a
// Session.
type clientConnector struct {
	ts *Toolset
}

func (c *clientConnector) Connect(ctx context.Context) (lifecycle.Session, error) {
	ts := c.ts

	// Background reconnects (watcher goroutine retrying after a disconnect)
	// must not block on interactive flows such as OAuth prompts, because the
	// elicitation bridge is not reliably available outside of a user turn.
	// Marking the context non-interactive here ensures a background 401
	// returns AuthorizationRequiredError → lifecycle.ErrAuthRequired →
	// StateFailed immediately, and the next interactive turn recovers cleanly.
	if lifecycle.IsBackgroundReconnect(ctx) {
		ctx = WithoutInteractivePrompts(ctx)
	}

	// The MCP toolset connection needs to persist beyond the initial HTTP
	// request that triggered its creation. When OAuth succeeds, subsequent
	// agent requests should reuse the already-authenticated MCP connection.
	// But if the connection's underlying context is tied to the first HTTP
	// request, it gets cancelled when that request completes, killing the
	// connection even though OAuth succeeded.
	//
	// The detachment is the right default for the *connection's* lifetime,
	// but it also hides user-initiated cancellation from operations that
	// run inside Connect and need to react to it -- most importantly, the
	// OAuth flow's wait for an elicitation reply or out-of-band callback.
	// We stash the caller's original ctx on the detached one (as a value)
	// so handleUnmanagedOAuthFlow can opt into observing it; see
	// cancellable_parent.go for the full rationale.
	parentCtx := ctx
	ctx = context.WithoutCancel(ctx)
	ctx = withCancellableParent(ctx, parentCtx)
	refreshCtx, cancel := context.WithCancel(ctx)
	connected := false
	defer func() {
		if !connected {
			cancel()
		}
	}()

	slog.DebugContext(ctx, "Starting MCP toolset", "server", ts.logID)

	// Register notification handlers: they invalidate caches and refresh
	// eagerly so subsequent Tools()/ListPrompts() calls see fresh data.
	// They are re-registered on every Connect so that a fresh client
	// session inherits them.
	ts.mcpClient.SetToolListChangedHandler(func() {
		if refreshCtx.Err() != nil {
			return
		}
		ts.mu.Lock()
		ts.invalidateCache()
		ts.mu.Unlock()
		slog.DebugContext(ctx, "MCP server notified tool list changed, refreshing", "server", ts.logID)
		if !ts.sessionOwned {
			ts.refreshToolCache(refreshCtx)
		}
	})
	ts.mcpClient.SetPromptListChangedHandler(func() {
		if refreshCtx.Err() != nil {
			return
		}
		ts.mu.Lock()
		ts.invalidateCache()
		ts.mu.Unlock()
		slog.DebugContext(ctx, "MCP server notified prompt list changed, refreshing", "server", ts.logID)
		if !ts.sessionOwned {
			ts.refreshPromptCache(refreshCtx)
		}
	})

	initRequest := &mcp.InitializeRequest{
		Params: &mcp.InitializeParams{
			ClientInfo: &mcp.Implementation{
				Name:    "docker agent",
				Version: "1.0.0",
			},
			Capabilities: &mcp.ClientCapabilities{
				Elicitation: &mcp.ElicitationCapabilities{
					Form: &mcp.FormElicitationCapabilities{},
					URL:  &mcp.URLElicitationCapabilities{},
				},
			},
		},
	}

	if ts.apps.enabled.Load() {
		initRequest.Params.Capabilities.AddExtension(appsExtension, map[string]any{"mimeTypes": []string{appMIMEType}})
	}

	// Note: a retry loop for "failed to send initialized notification" used
	// to live here. Its predicate matched an error string only the retired
	// mark3labs/mcp-go client produced; neither transport in the official
	// modelcontextprotocol/go-sdk (in use since 814d46a1) emits that string,
	// so the loop was dead code (docker/docker-agent#3601). Transient
	// initialize failures are handled by the supervisor's restart policy
	// instead.
	result, err := ts.mcpClient.Initialize(ctx, initRequest)
	if err != nil {
		classified := lifecycle.Classify(err)
		if errors.Is(classified, lifecycle.ErrServerUnavailable) {
			slog.DebugContext(ctx, "MCP client unavailable, will retry on next conversation turn",
				"server", ts.logID,
				"error", err,
			)
			return nil, errServerUnavailable
		}
		// Map auth-related transport failures to ErrAuthRequired so the
		// supervisor treats them as permanent (no retry storm) and the
		// toolset lands in StateFailed for clean interactive recovery on
		// the next turn. Two signals to check:
		//
		// 1. AuthorizationRequiredError / OAuthDeclinedError from the
		//    transport: enrichConnectError re-emits these through the SDK's
		//    %v wrapping so errors.As still works.
		// 2. lifecycle.Classify detected "invalid_token" in the error
		//    message, which also resolves to ErrAuthRequired.
		if IsAuthorizationRequired(err) || IsOAuthDeclined(err) || errors.Is(classified, lifecycle.ErrAuthRequired) {
			return nil, fmt.Errorf("%w: %w", lifecycle.ErrAuthRequired, err)
		}
		slog.ErrorContext(ctx, "Failed to initialize MCP client", "error", err)
		return nil, fmt.Errorf("failed to initialize MCP client: %w", err)
	}

	slog.DebugContext(ctx, "Started MCP toolset successfully", "server", ts.logID)
	var (
		bound boundSessionClient
		snap  boundSession
	)
	// Session-owned clients (such as sessionRemoteClient) never auto-reconnect
	// and rely on their custom Close wrapper (e.g. sessionRemoteError).
	if !ts.sessionOwned {
		if sc, ok := ts.mcpClient.(boundSessionClient); ok {
			bound = sc
			snap = sc.captureBoundSession()
		}
	}

	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.invalidateCache()
	ts.instructions = result.Instructions
	ts.refreshCtx = refreshCtx
	ts.connGen++
	gen := ts.connGen
	connected = true

	return &clientSession{
		ts:     ts,
		client: ts.mcpClient,
		bound:  bound,
		snap:   snap,
		gen:    gen,
		cancel: cancel,
	}, nil
}

type boundSessionClient interface {
	captureBoundSession() boundSession
	clearSession(s *mcp.ClientSession)
	isCurrentSession(s *mcp.ClientSession) bool
	waitBoundSession(b boundSession) error
	closeBoundSession(b boundSession) error
}

// clientSession adapts an mcpClient's Wait/Close to the lifecycle.Session
// interface. For reconnectable clients, Wait, Detach, and Close are bound to
// the exact session snapshot created by Connect.
type clientSession struct {
	ts        *Toolset
	client    mcpClient
	bound     boundSessionClient
	snap      boundSession
	gen       uint64
	cancel    context.CancelFunc
	closeOnce sync.Once
	closeErr  error
}

func (s *clientSession) Wait() error {
	var err error
	if s.bound != nil {
		err = s.bound.waitBoundSession(s.snap)
	} else {
		err = s.client.Wait()
	}
	s.cancel()
	return err
}

// Detach synchronously clears the shared client's reference to this session
// (without I/O) so subsequent calls wait for reconnect rather than dispatching
// onto a session scheduled for background teardown.
func (s *clientSession) Detach() {
	s.cancel()
	if s.bound != nil {
		s.bound.clearSession(s.snap.session)
	}
}

// CanAcceptCalls reports whether this session is still the active session on
// the underlying client. After an unforced disconnect clears the SDK session
// in Wait, this returns false even before the watcher unpublishes the session
// from the supervisor.
func (s *clientSession) CanAcceptCalls() bool {
	if s.bound != nil {
		return s.bound.isCurrentSession(s.snap.session)
	}
	return true
}

func (s *clientSession) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.cancel()
		if s.bound != nil {
			s.closeErr = s.bound.closeBoundSession(s.snap)
			return
		}
		if s.ts != nil {
			s.ts.mu.Lock()
			current := s.ts.connGen == s.gen
			if current {
				s.ts.connGen++
			}
			s.ts.mu.Unlock()
			if !current {
				return
			}
		}
		s.closeErr = s.client.Close(ctx)
	})
	return s.closeErr
}

func (ts *Toolset) Instructions() string {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.instructions
}

func (ts *Toolset) Tools(ctx context.Context) ([]tools.Tool, error) {
	if !ts.IsStarted() {
		return nil, lifecycle.ErrNotStarted
	}
	ts.mu.Lock()
	if ts.cachedTools != nil {
		result := ts.cachedTools
		ts.mu.Unlock()
		return result, nil
	}
	// Snapshot the generation so we can detect invalidation after the unlock.
	gen := ts.cacheGen
	ts.mu.Unlock()

	slog.DebugContext(ctx, "Listing MCP tools (cache miss)", "server", ts.logID)

	var eventToolsList []tools.Tool
	if client, ok := ts.mcpClient.(interface {
		eventTools(prefix string) []tools.Tool
	}); ok {
		eventToolsList = client.eventTools(ts.name)
		if ts.callTimeout > 0 {
			for i := range eventToolsList {
				h := eventToolsList[i].Handler
				eventToolsList[i].Handler = func(ctx context.Context, call tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
					callCtx, cancel := context.WithTimeout(ctx, ts.callTimeout)
					defer cancel()
					res, err := h(callCtx, call, rt)
					if err != nil && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
						return nil, fmt.Errorf("%w after %s", tools.ErrCallTimeout, ts.callTimeout)
					}
					return res, err
				}
			}
		}
	}

	resp := ts.mcpClient.ListTools(ctx, &mcp.ListToolsParams{})

	var toolsList []tools.Tool
	var appTools map[string]*mcp.Tool
	if ts.apps.enabled.Load() {
		appTools = make(map[string]*mcp.Tool)
	}
	for t, err := range resp {
		if err != nil {
			var rpcErr *jsonrpc.Error
			if (len(eventToolsList) > 0 || ts.SupportsMCPSkills()) && errors.As(err, &rpcErr) && rpcErr.Code == jsonrpc.CodeMethodNotFound {
				break
			}
			return nil, err
		}

		if appTools != nil {
			appTools[t.Name] = t
			if !visibleTo(t, "model") {
				continue
			}
		}

		tool := ts.definition(t)
		toolsList = append(toolsList, tool)

		slog.DebugContext(ctx, "Added MCP tool", "tool", tool.Name)
	}

	toolsList = append(toolsList, eventToolsList...)

	slog.DebugContext(ctx, "Listed MCP tools", "count", len(toolsList), "server", ts.logID)

	ts.mu.Lock()
	defer ts.mu.Unlock()
	// Only populate the cache if no invalidation happened while we were
	// fetching from the server. Otherwise drop the result so the next
	// caller re-fetches with the latest data.
	if ts.cacheGen == gen {
		ts.cachedTools = toolsList
		ts.appTools = appTools
	}

	return toolsList, nil
}

func (ts *Toolset) definition(t *mcp.Tool) tools.Tool {
	tool := tools.Tool{
		Name:         ts.exposedName(t.Name),
		Category:     "mcp",
		Description:  t.Description,
		Parameters:   t.InputSchema,
		OutputSchema: t.OutputSchema,
		Handler:      ts.callTool,
	}
	if t.Annotations != nil {
		tool.Annotations = tools.ToolAnnotations(*t.Annotations)
	}
	return tool
}

// refreshToolCache fetches the tool list from the server and populates the
// cache. It is called by the ToolListChanged notification handler so that
// the cache is already warm by the time the runtime loop calls Tools().
func (ts *Toolset) refreshToolCache(ctx context.Context) {
	if _, err := ts.Tools(ctx); err != nil {
		slog.WarnContext(ctx, "Failed to refresh tools after notification", "server", ts.logID, "error", err)
		return
	}

	ts.toolsChangedSubs.Notify()
}

// refreshPromptCache fetches the prompt list from the server and populates
// the cache. It is called by the PromptListChanged notification handler.
func (ts *Toolset) refreshPromptCache(ctx context.Context) {
	if _, err := ts.ListPrompts(ctx); err != nil {
		slog.WarnContext(ctx, "Failed to refresh prompts after notification", "server", ts.logID, "error", err)
	}
}

func (ts *Toolset) callTool(ctx context.Context, toolCall tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
	slog.DebugContext(ctx, "Calling MCP tool", "tool", toolCall.Function.Name, "arguments", toolCall.Function.Arguments)

	start := time.Now()

	toolCall.Function.Arguments = cmp.Or(toolCall.Function.Arguments, "{}")
	var args map[string]any
	dec := json.NewDecoder(strings.NewReader(toolCall.Function.Arguments))
	dec.UseNumber()
	if err := dec.Decode(&args); err != nil {
		slog.ErrorContext(ctx, "Failed to parse tool arguments", "tool", toolCall.Function.Name, "error", err)
		return nil, fmt.Errorf("failed to parse tool arguments: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("unexpected trailing data after JSON object")
		}
		slog.ErrorContext(ctx, "Failed to parse tool arguments", "tool", toolCall.Function.Name, "error", err)
		return nil, fmt.Errorf("failed to parse tool arguments: %w", err)
	}

	// Strip null values from arguments. Some models (e.g. OpenAI) send explicit
	// null for optional parameters, but MCP servers may reject them because
	// null is not a valid value for the declared parameter type (e.g. string).
	// Omitting the key is semantically equivalent to null for optional params.
	for k, v := range args {
		if v == nil {
			delete(args, k)
		}
	}

	// Tools() prefixes every exposed tool with `<ts.name>_` when the toolset
	// has a YAML name (or the catalog id, for mcpcatalog-activated servers).
	// The remote MCP server doesn't know about that prefix, so we have to
	// strip it before forwarding the call — otherwise every tool call comes
	// back as "tool not found".
	serverToolName := toolCall.Function.Name
	if ts.name != "" {
		serverToolName = strings.TrimPrefix(serverToolName, ts.name+"_")
	}

	request := &mcp.CallToolParams{}
	request.Name = serverToolName
	request.Arguments = args

	// callCtx scopes the whole call (including the reconnect-retry below)
	// as one budget. It is a child of ctx, never a replacement for it: the
	// connection/session context is detached separately (context.WithoutCancel
	// in clientConnector.Connect) and must never be bounded here — a fired
	// call_timeout must only cancel this call, not tear down the session.
	callCtx := ctx
	if ts.callTimeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, ts.callTimeout)
		defer cancel()
	}

	origin := ts.appSource(serverToolName)
	resp, dispatched, fallbackGen, err := ts.dispatchCallTool(callCtx, request)

	// Separate connection recovery from request replay. Only typed failures
	// proving the server did not accept the invocation (direct missing session
	// or no local session yet) are replayed once; ambiguous disconnects on
	// either attempt recover the connection in the background and report that
	// the tool may have run.
	if err != nil && !ts.sessionOwned && !isTaskExecutionError(err) && callCtx.Err() == nil && canReplayCallTool(err) {
		slog.WarnContext(ctx, "MCP call failed before acceptance, waiting for reconnect and retrying", "tool", toolCall.Function.Name, "server", ts.logID, "error", err)
		var match func(lifecycle.Session) bool
		if !errors.Is(err, errSessionNotInitialized) {
			match = ts.sessionMatcher(dispatched, fallbackGen)
		}
		if waitErr := ts.supervisor.RestartAndWaitIf(callCtx, sessionMissingRetryTimeout, match); waitErr != nil {
			return nil, ts.classifyCallToolError(ctx, callCtx, toolCall, start, fmt.Errorf("failed to reconnect after call failure: %w", waitErr))
		}
		origin = ts.appSource(serverToolName)
		resp, dispatched, fallbackGen, err = ts.dispatchCallTool(callCtx, request)
	}
	if err != nil && !ts.sessionOwned && !isTaskExecutionError(err) && callCtx.Err() == nil && isConnectionError(err) && !canReplayCallTool(err) {
		slog.WarnContext(ctx, "MCP connection lost during tool call; reconnecting without replaying", "tool", toolCall.Function.Name, "server", ts.logID, "error", err)
		ts.requestRestartForSession(callCtx, dispatched, fallbackGen)
		return nil, ts.classifyCallToolError(ctx, callCtx, toolCall, start, fmt.Errorf("connection lost while waiting for tool result (the tool may have already run): %w", err))
	}
	if err != nil {
		return nil, ts.classifyCallToolError(ctx, callCtx, toolCall, start, err)
	}

	result := processMCPContent(resp)
	if origin != nil && origin.live() && ctx.Err() == nil {
		result.MCPApp = &tools.MCPApp{Source: origin, URI: origin.uri, Tool: origin.tool, Arguments: args, Result: resp}
	}
	slog.DebugContext(ctx, "MCP tool call completed", "tool", toolCall.Function.Name, "output_length", len(result.Output))
	slog.DebugContext(ctx, result.Output)
	return result, nil
}

// classifyCallToolError funnels every callTool failure path (the initial
// call, the reconnect-retry wait, and the retried call) through one
// classification, in order:
//  1. Canceled — checked against the caller's ctx, which wins even though
//     callCtx also reads Canceled once its parent is canceled.
//  2. call_timeout expiry — ctx.Err() == nil attributes the deadline to
//     our own timer rather than a parent/session deadline.
//  3. Everything else — the existing generic wrap.
func (ts *Toolset) classifyCallToolError(ctx, callCtx context.Context, toolCall tools.ToolCall, start time.Time, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		slog.DebugContext(ctx, "CallTool canceled by context", "tool", toolCall.Function.Name)
		return err
	}
	if ts.callTimeout > 0 && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		elapsed := time.Since(start)
		slog.WarnContext(ctx, "MCP tool call timed out", "tool", toolCall.Function.Name, "server", ts.logID, "call_timeout", ts.callTimeout, "elapsed", elapsed)
		if span := trace.SpanFromContext(ctx); span.IsRecording() {
			span.AddEvent("mcp.tool_call.timeout", trace.WithAttributes(
				attribute.String("tool", toolCall.Function.Name),
				attribute.String("call_timeout", ts.callTimeout.String()),
				attribute.String("elapsed", elapsed.String()),
			))
		}
		return fmt.Errorf("%w after %s", tools.ErrCallTimeout, ts.callTimeout)
	}
	slog.ErrorContext(ctx, "Failed to call MCP tool", "tool", toolCall.Function.Name, "error", err)
	return fmt.Errorf("failed to call tool: %w", err)
}

func processMCPContent(toolResult *mcp.CallToolResult) *tools.ToolCallResult {
	var text strings.Builder
	var images, audios []tools.MediaContent
	var documents []tools.DocumentContent

	// Each content block is a separate item (FastMCP, for instance, returns
	// one TextContent per element of a list result), so blocks must not run
	// together: "a.txt" + "b.txt" would reach the model as "a.txtb.txt".
	// A block that already ends or starts with whitespace ("See: ") is joined
	// as is, so text followed by a link or resource still reads inline.
	// Trade-off: a server that split one logical string across blocks would
	// now get a newline at each split. The SDKs serialize a value into a
	// single block, so no known server does this.
	write := func(s string) {
		if s == "" {
			return
		}
		if cur := text.String(); cur != "" && !endsWithSpace(cur) && !startsWithSpace(s) {
			text.WriteByte('\n')
		}
		text.WriteString(s)
	}

	for _, c := range toolResult.Content {
		switch c := c.(type) {
		case *mcp.TextContent:
			write(c.Text)
		case *mcp.ImageContent:
			images = append(images, encodeMedia(c.Data, c.MIMEType))
		case *mcp.AudioContent:
			audios = append(audios, encodeMedia(c.Data, c.MIMEType))
		case *mcp.ResourceLink:
			if c.Name != "" {
				// Escape ] in name and ) in URI to prevent broken markdown links.
				name := strings.ReplaceAll(c.Name, "]", "\\]")
				uri := strings.ReplaceAll(c.URI, ")", "%29")
				write(fmt.Sprintf("[%s](%s)", name, uri))
			} else {
				write(c.URI)
			}
		case *mcp.EmbeddedResource:
			if c.Resource == nil {
				continue
			}
			if c.Resource.Text != "" {
				write(c.Resource.Text)
				continue
			}
			if len(c.Resource.Blob) > 0 {
				switch {
				case strings.HasPrefix(c.Resource.MIMEType, "image/"), c.Resource.MIMEType == "application/pdf":
					documents = append(documents, encodeDocument(c.Resource.Blob, c.Resource.MIMEType, c.Resource.URI))
				case strings.HasPrefix(c.Resource.MIMEType, "text/"):
					documents = append(documents, encodeTextDocument(string(c.Resource.Blob), c.Resource.MIMEType, c.Resource.URI))
				case strings.HasPrefix(c.Resource.MIMEType, "audio/"):
					audios = append(audios, encodeMedia(c.Resource.Blob, c.Resource.MIMEType))
				default:
					write(fmt.Sprintf("[embedded resource %s (%s, %d bytes)]",
						c.Resource.URI, c.Resource.MIMEType, len(c.Resource.Blob)))
				}
			}
		}
	}

	return &tools.ToolCallResult{
		Output:            cmp.Or(text.String(), "no output"),
		IsError:           toolResult.IsError,
		Images:            images,
		Audios:            audios,
		Documents:         documents,
		StructuredContent: toolResult.StructuredContent,
	}
}

func endsWithSpace(s string) bool {
	r, _ := utf8.DecodeLastRuneInString(s)
	return unicode.IsSpace(r)
}

func startsWithSpace(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsSpace(r)
}

// encodeMedia re-encodes raw bytes (as decoded by the MCP SDK) back to base64
// for our internal MediaContent representation.
func encodeMedia(data []byte, mimeType string) tools.MediaContent {
	return tools.MediaContent{
		Data:     base64.StdEncoding.EncodeToString(data),
		MimeType: mimeType,
	}
}

func encodeDocument(data []byte, mimeType, uri string) tools.DocumentContent {
	return tools.DocumentContent{
		Name:     embeddedResourceName(uri, mimeType),
		URI:      uri,
		Data:     base64.StdEncoding.EncodeToString(data),
		MimeType: mimeType,
	}
}

func encodeTextDocument(text, mimeType, uri string) tools.DocumentContent {
	return tools.DocumentContent{
		Name:     embeddedResourceName(uri, mimeType),
		URI:      uri,
		Text:     text,
		MimeType: mimeType,
	}
}

func embeddedResourceName(uri, mimeType string) string {
	if uri != "" {
		namePath := uri
		if parsed, err := url.Parse(uri); err == nil && parsed.Path != "" {
			namePath = parsed.Path
		}
		if base := path.Base(namePath); base != "." && base != "/" && base != "" {
			return base
		}
	}

	switch mimeType {
	case "application/pdf":
		return "resource.pdf"
	case "image/jpeg":
		return "resource.jpg"
	case "image/png":
		return "resource.png"
	case "image/gif":
		return "resource.gif"
	case "image/webp":
		return "resource.webp"
	default:
		return "resource"
	}
}

func (ts *Toolset) SetElicitationHandler(handler tools.ElicitationHandler) {
	ts.mcpClient.SetElicitationHandler(handler)
}

func (ts *Toolset) SetOAuthSuccessHandler(handler func()) {
	ts.mcpClient.SetOAuthSuccessHandler(handler)
}

func (ts *Toolset) SetManagedOAuth(managed bool) {
	ts.mcpClient.SetManagedOAuth(managed)
}

func (ts *Toolset) SetUnmanagedOAuthRedirectURI(uri string) {
	ts.mcpClient.SetUnmanagedOAuthRedirectURI(uri)
}

func (ts *Toolset) SubscribeToolsChanged(handler func()) func() {
	return ts.toolsChangedSubs.Subscribe(handler)
}

// ListPrompts retrieves available prompts from the MCP server.
// Returns a slice of PromptInfo containing metadata about each available prompt
// including name, description, and argument specifications.
func (ts *Toolset) ListPrompts(ctx context.Context) ([]PromptInfo, error) {
	if !ts.IsStarted() {
		return nil, lifecycle.ErrNotStarted
	}
	ts.mu.Lock()
	if ts.cachedPrompts != nil {
		result := ts.cachedPrompts
		ts.mu.Unlock()
		return result, nil
	}
	gen := ts.cacheGen
	ts.mu.Unlock()

	slog.DebugContext(ctx, "Listing MCP prompts (cache miss)", "server", ts.logID)

	// Call the underlying MCP client to list prompts
	resp := ts.mcpClient.ListPrompts(ctx, &mcp.ListPromptsParams{})

	var promptsList []PromptInfo
	for prompt, err := range resp {
		if err != nil {
			slog.WarnContext(ctx, "Error listing MCP prompt", "error", err)
			return promptsList, err
		}

		// Convert MCP prompt to our internal PromptInfo format
		promptInfo := PromptInfo{
			Name:        prompt.Name,
			Description: prompt.Description,
			Arguments:   make([]PromptArgument, 0),
		}

		// Convert arguments if they exist
		if prompt.Arguments != nil {
			for _, arg := range prompt.Arguments {
				promptArg := PromptArgument{
					Name:        arg.Name,
					Description: arg.Description,
					Required:    arg.Required,
				}
				promptInfo.Arguments = append(promptInfo.Arguments, promptArg)
			}
		}

		promptsList = append(promptsList, promptInfo)
		slog.DebugContext(ctx, "Added MCP prompt", "prompt", prompt.Name, "args_count", len(promptInfo.Arguments))
	}

	slog.DebugContext(ctx, "Listed MCP prompts", "count", len(promptsList), "server", ts.logID)

	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.cacheGen == gen {
		ts.cachedPrompts = promptsList
	}

	return promptsList, nil
}

// GetPrompt retrieves a specific prompt with provided arguments from the MCP server.
// This method executes the prompt and returns the result content.
func (ts *Toolset) GetPrompt(ctx context.Context, name string, arguments map[string]string) (*mcp.GetPromptResult, error) {
	if !ts.IsStarted() {
		return nil, lifecycle.ErrNotStarted
	}

	slog.DebugContext(ctx, "Getting MCP prompt", "prompt", name, "arguments", arguments)

	// Prepare the request parameters
	request := &mcp.GetPromptParams{
		Name:      name,
		Arguments: arguments,
	}

	// Call the underlying MCP client to get the prompt
	result, err := ts.mcpClient.GetPrompt(ctx, request)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to get MCP prompt", "prompt", name, "error", err)
		return nil, fmt.Errorf("failed to get prompt %s: %w", name, err)
	}

	slog.DebugContext(ctx, "Retrieved MCP prompt", "prompt", name, "messages_count", len(result.Messages))
	return result, nil
}

func (ts *Toolset) dispatchCallTool(ctx context.Context, request *mcp.CallToolParams) (*mcp.CallToolResult, *mcp.ClientSession, uint64, error) {
	// For reconnectable sessionClient implementations, only dispatch onto the
	// session currently published to the supervisor so a call cannot run on a
	// newly initialized SDK session before the supervisor can recover it.
	if !ts.sessionOwned && ts.supervisor != nil {
		if sc, ok := ts.mcpClient.(interface {
			callOnSession(ctx context.Context, expected *mcp.ClientSession, request *mcp.CallToolParams) (*mcp.CallToolResult, error)
		}); ok {
			cs, ok := ts.supervisor.CurrentSession().(*clientSession)
			if !ok || cs.snap.session == nil {
				return nil, nil, 0, errSessionNotInitialized
			}
			resp, err := sc.callOnSession(ctx, cs.snap.session, request)
			if errors.Is(err, tools.ErrMCPAppUnavailable) {
				return nil, nil, 0, errSessionNotInitialized
			}
			return resp, cs.snap.session, cs.gen, err
		}
	}
	ts.mu.Lock()
	gen := ts.connGen
	ts.mu.Unlock()
	resp, err := ts.mcpClient.CallTool(ctx, request)
	return resp, nil, gen, err
}

func (ts *Toolset) sessionMatcher(dispatched *mcp.ClientSession, fallbackGen uint64) func(lifecycle.Session) bool {
	return func(sess lifecycle.Session) bool {
		cs, ok := sess.(*clientSession)
		if !ok {
			return true
		}
		if dispatched != nil {
			return cs.snap.session == dispatched
		}
		return fallbackGen == 0 || cs.gen == fallbackGen
	}
}

func (ts *Toolset) requestRestartForSession(ctx context.Context, dispatched *mcp.ClientSession, fallbackGen uint64) {
	if ts.supervisor == nil {
		return
	}
	ts.supervisor.RequestRestart(ctx, ts.sessionMatcher(dispatched, fallbackGen))
}

// canReplayCallTool reports whether err is a typed failure proving the server
// did not accept the tool invocation (direct missing session or no local
// session yet). It deliberately avoids error-string matching and tool
// annotations, and treats ErrSessionMissing combined with ErrConnectionClosed
// as ambiguous (go-sdk retires already-dispatched in-flight calls that way when
// another concurrent request receives HTTP 404).
func canReplayCallTool(err error) bool {
	if errors.Is(err, errSessionNotInitialized) {
		return true
	}
	return errors.Is(err, mcp.ErrSessionMissing) && !errors.Is(err, mcp.ErrConnectionClosed)
}

// isConnectionError reports whether err indicates a lost or broken transport
// rather than a JSON-RPC response from a live MCP connection.
func isConnectionError(err error) bool {
	if errors.Is(err, mcp.ErrSessionMissing) ||
		errors.Is(err, errSessionNotInitialized) ||
		errors.Is(err, mcp.ErrConnectionClosed) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	// Check after typed transport errors: go-sdk wraps HTTP transport failures
	// with internal jsonrpc2.ErrRejected (*jsonrpc.Error) alongside io.EOF or net.Error.
	if _, ok := errors.AsType[*jsonrpc.Error](err); ok {
		return false
	}
	classified := lifecycle.Classify(err)
	return errors.Is(classified, lifecycle.ErrTransport) ||
		errors.Is(classified, lifecycle.ErrSessionMissing) ||
		errors.Is(classified, lifecycle.ErrServerUnavailable)
}

// mergeChildEnv returns the child environment with the toolset's configured values taking
// precedence over the host's. exec.Cmd dedupes duplicate keys by keeping the LAST entry, so the
// host environment has to come first; appending os.Environ() last made every key the host also
// exports win, which silently ran the toolset with the host's value (the opposite of what
// shell/script toolsets document and of what tests pin for them).
func mergeChildEnv(configured []string) []string {
	return append(os.Environ(), configured...)
}
