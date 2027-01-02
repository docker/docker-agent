package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/config/legacy"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sessiontitle"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/teamloader"
	loaderdefaults "github.com/docker/docker-agent/pkg/teamloader/defaults"
	"github.com/docker/docker-agent/pkg/version"
)

var (
	ErrAgentNotFound          = errors.New("agent source not found")
	ErrAgentSourceUnavailable = errors.New("agent source unavailable")
)

// runtimeFactory resolves agent sources, loads teams and configs, builds
// session runtimes, and seeds one-shot author safety defaults for newly
// created API sessions.
type runtimeFactory struct {
	sources         config.Sources
	sourcesPtr      *config.Sources
	sessionStore    session.Store
	runConfig       *config.RuntimeConfig
	refreshInterval time.Duration

	// pendingSafetyDefaults tracks sessions created by CreateSession in this
	// process without any user/API safety choice. Author-declared YAML
	// defaults (selected agent safety, then runtime.safety) are only known
	// once the team is loaded, so they are applied when the first runtime is
	// built for such a session and the ID is dropped. Older persisted sessions
	// resumed with an empty mode never appear here and are never re-defaulted.
	pendingSafetyDefaults *concurrent.Map[string, struct{}]

	// newRuntime, when non-nil, replaces runtime.New as the runtime
	// constructor in Build. Test seam: lets a build fail deterministically
	// after the team has been loaded or inspect the loaded team.
	newRuntime func(context.Context, *team.Team, ...runtime.Opt) (runtime.Runtime, error)
}

func newRuntimeFactory(
	ctx context.Context,
	sources config.Sources,
	sessionStore session.Store,
	refreshInterval time.Duration,
	runConfig *config.RuntimeConfig,
) *runtimeFactory {
	loaders := make(config.Sources, len(sources))
	for name, source := range sources {
		loaders[name] = newSourceLoader(ctx, source, refreshInterval)
	}

	return &runtimeFactory{
		sources:               loaders,
		sessionStore:          sessionStore,
		runConfig:             runConfig,
		refreshInterval:       refreshInterval,
		pendingSafetyDefaults: concurrent.NewMap[string, struct{}](),
	}
}

func (f *runtimeFactory) runtimeConfig() *config.RuntimeConfig {
	if f.runConfig != nil {
		return f.runConfig
	}
	return &config.RuntimeConfig{}
}

// MarkPendingSafetyDefault marks sessionID as eligible for one-shot
// author-declared YAML safety default seeding on its first runtime build.
func (f *runtimeFactory) MarkPendingSafetyDefault(sessionID string) {
	if f == nil || f.pendingSafetyDefaults == nil {
		return
	}
	f.pendingSafetyDefaults.Store(sessionID, struct{}{})
}

// ClearPendingSafetyDefault removes any pending author safety default marker
// for sessionID (e.g. when the session is deleted or the user picks a mode).
func (f *runtimeFactory) ClearPendingSafetyDefault(sessionID string) {
	if f == nil || f.pendingSafetyDefaults == nil {
		return
	}
	f.pendingSafetyDefaults.Delete(sessionID)
}

// Build loads the agent team and constructs a cold-path runtime for sess.
// When elicitationSink is non-nil it is wired to both OnElicitationRequest
// (when supported) and OnBackgroundEvent. Author-declared safety defaults are
// committed only after construction succeeds.
func (f *runtimeFactory) Build(
	ctx context.Context,
	sess *session.Session,
	agentFilename, currentAgent string,
	elicitationSink func(runtime.Event),
	extra ...runtime.Opt,
) (_ runtime.Runtime, _ *sessiontitle.Generator, _ *team.Team, err error) {
	// Every call is a cold-path construction (caller short-circuits
	// cached hits), so a span here attributes per-request first-use
	// latency (team load + runtime construction) without adding noise
	// on warm paths.
	ctx, span := otel.Tracer("github.com/docker/docker-agent/pkg/server").Start(
		ctx, "session.runtime_init",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attribute.String("gen_ai.conversation.id", sess.ID)),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	rc := f.runtimeConfig()

	loadResult, err := f.loadTeamWithConfig(ctx, agentFilename, teamloader.WithWorkingDir(sess.WorkingDir))
	if err != nil {
		return nil, nil, nil, err
	}
	t := loadResult.Team

	// Resolve the team's default agent when no specific agent was requested.
	agt, err := t.AgentOrDefault(currentAgent)
	if err != nil {
		return nil, nil, nil, err
	}
	currentAgent = agt.Name()
	session.WithAgentLimits(agt)(sess)

	// Select (but do not yet commit) the author-declared safety default:
	// the selected agent's safety first, then the config-wide
	// runtime.safety. Committing — mutating the session, persisting,
	// consuming the pending marker — waits until the whole construction
	// below has succeeded, so a failed build leaves the session eligible
	// for a retry with a different config/agent whose default may differ
	// (see applyAuthorSafetyDefault).
	authorSafetyDefault := session.SafetyPolicy(agt.Safety())
	if authorSafetyDefault == "" {
		authorSafetyDefault = session.SafetyPolicy(t.RuntimeSafety())
	}

	modelSwitcherCfg := &modelcatalog.Config{
		Models:             loadResult.Models,
		Providers:          loadResult.Providers,
		ModelsGateway:      rc.ModelsGateway,
		EncryptedConfig:    loadResult.EncryptedConfig,
		EnvProvider:        rc.EnvProvider(),
		ProviderRegistry:   loadResult.ProviderRegistry,
		AgentDefaultModels: loadResult.AgentDefaultModels,
	}
	// Reuse the models.dev store the team loader already warmed so the
	// /api/sessions/:id/models picker doesn't re-pay the cold catalog parse.
	if store, storeErr := rc.ModelsDevStore(); storeErr == nil {
		modelSwitcherCfg.ModelsStore = store
	} else {
		slog.WarnContext(ctx, "Failed to obtain shared models.dev store; runtime will use its own", "error", storeErr)
	}

	opts := []runtime.Opt{
		runtime.WithCurrentAgent(currentAgent),
		runtime.WithManagedOAuth(false),
		runtime.WithUnmanagedOAuthRedirectURI(rc.MCPOAuthRedirectURI),
		runtime.WithSessionStore(f.sessionStore),
		// Match the tracer scope used by the CLI; without this the
		// API-server runtime's startSpan is a no-op so all the
		// runtime.* spans go silent in HTTP-server mode.
		runtime.WithTracer(otel.Tracer(version.AppName)),
		runtime.WithModelSwitcherConfig(modelSwitcherCfg),
		runtime.WithModelsDevFallback(rc.ModelsDevFallback),
		runtime.WithBudget(loadResult.Budget),
		runtime.WithNamedBudgets(loadResult.Budgets, loadResult.AgentBudgets),
	}
	opts = append(opts, extra...)
	newRuntime := runtime.New
	if f.newRuntime != nil {
		newRuntime = f.newRuntime
	}
	run, err := newRuntime(ctx, t, opts...)
	if err != nil {
		return nil, nil, nil, err
	}
	// If any later construction step fails, close the runtime before
	// returning: the caller only ever sees the error, so an unclosed
	// runtime would leak its tool sets.
	defer func() {
		if err != nil {
			if closeErr := run.Close(); closeErr != nil {
				slog.WarnContext(ctx, "Failed to close runtime after failed construction", "session_id", sess.ID, "error", closeErr)
			}
		}
	}()

	// Give this session an out-of-band, session-scoped route for
	// elicitations raised while nobody is synchronously reading this
	// specific RunSession call's stream — most notably background jobs
	// (run_background_agent) that outlive the request that started them.
	// Without a sink, elicitationHandler's headless fast-decline path ("no
	// sink means no UI") fires for every background elicitation raised
	// through the API even though an HTTP client CAN answer it via POST
	// /api/sessions/:id/elicitation (#3584).
	if elicitationSink != nil {
		if sub, ok := run.(runtime.ElicitationRequestSubscriber); ok {
			sub.OnElicitationRequest(elicitationSink)
		}
		run.OnBackgroundEvent(elicitationSink)
	}

	// Apply any stored per-agent model overrides so that a session
	// resumed (or freshly created with overrides via CreateSession) uses
	// the requested models instead of the agent's defaults.
	overrides, _ := sess.ModelStateSnapshot()
	applyStoredOverrides(ctx, sess.ID, run, overrides)

	// May be nil when the agent has no configured title candidate; a nil
	// generator skips title generation.
	titleGen := sessiontitle.New(agt.TitleModels(ctx)...)

	// Construction succeeded: the selected author default may now be
	// committed and the pending marker consumed, exactly once.
	f.applyAuthorSafetyDefault(ctx, sess, authorSafetyDefault)

	slog.DebugContext(ctx, "Runtime created for session", "session_id", sess.ID)

	return run, titleGen, t, nil
}

// applyAuthorSafetyDefault seeds an API-created session that carries no
// user safety choice with the author-declared YAML default selected by
// Build (the selected agent's safety first, then the config-wide
// runtime.safety). It must only run once the session's first runtime has
// been fully constructed: a failed build keeps the pending marker and
// leaves the session untouched, so a retry — possibly with a different
// config or agent — applies that configuration's default instead. Only
// sessions this process created via CreateSession (pendingSafetyDefaults)
// are seeded, so an older persisted session resumed with an empty mode is
// never re-defaulted behind the user's back. The marker is consumed even
// when no default applies: later rebuilds and agent switches must not
// change an established mode.
func (f *runtimeFactory) applyAuthorSafetyDefault(ctx context.Context, sess *session.Session, policy session.SafetyPolicy) {
	if f.pendingSafetyDefaults == nil {
		return
	}
	if _, pending := f.pendingSafetyDefaults.Load(sess.ID); !pending {
		return
	}
	f.pendingSafetyDefaults.Delete(sess.ID)

	// Re-check: the client may have chosen a mode between CreateSession and
	// this first run (safety_policy update or the legacy tools_approved
	// toggle); a user choice always wins over author defaults.
	if sess.GetSafetyPolicy() != "" {
		return
	}
	if policy == "" {
		return
	}

	// SetSafetyPolicy keeps the legacy ToolsApproved flag in sync.
	sess.SetSafetyPolicy(policy)
	// Persist so the default survives resumes after this process exits.
	// RunSession persists the session again right after building the
	// runtime, so a failure here is logged rather than failing the run.
	if f.sessionStore != nil {
		if err := f.sessionStore.UpdateSession(ctx, sess); err != nil {
			slog.WarnContext(ctx, "failed to persist author-declared safety default",
				"session_id", sess.ID, "safety_policy", string(policy), "err", err)
		}
	}
}

// LoadAgentConfig loads an agent configuration through the same source
// resolution boundary as agent execution.
func (f *runtimeFactory) LoadAgentConfig(ctx context.Context, agentFilename string) (*latest.Config, error) {
	agentSource, err := f.resolveSource(agentFilename)
	if err != nil {
		return nil, err
	}

	cfg, err := config.Load(ctx, agentSource, config.WithVersions(legacy.Register))
	if err != nil {
		return nil, f.sourceLoadError(agentFilename, err)
	}
	return cfg, nil
}

// AgentToolCount loads the agent's team and returns the number of tools
// available to the given agent. When agentName is empty, it resolves to
// the team's default agent.
func (f *runtimeFactory) AgentToolCount(ctx context.Context, agentFilename, agentName string) (int, error) {
	t, err := f.loadTeam(ctx, agentFilename)
	if err != nil {
		return 0, err
	}
	return countAgentToolsAndDispose(ctx, t, agentName)
}

func (f *runtimeFactory) sourceLoadError(agentFilename string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, config.ErrSourceFetchFailed) {
		return fmt.Errorf("%w: load %q: %w", ErrAgentSourceUnavailable, agentFilename, err)
	}
	return fmt.Errorf("load %q: %w", agentFilename, err)
}

func (f *runtimeFactory) loadTeam(ctx context.Context, agentFilename string) (*team.Team, error) {
	agentSource, err := f.resolveSource(agentFilename)
	if err != nil {
		return nil, err
	}

	t, err := teamloader.Load(ctx, agentSource, f.runtimeConfig(), loaderdefaults.Opts()...)
	if err != nil {
		return nil, f.sourceLoadError(agentFilename, err)
	}
	return t, nil
}

// loadTeamWithConfig is like loadTeam but also returns the loaded model and
// provider configuration so the runtime can be wired for model switching.
func (f *runtimeFactory) loadTeamWithConfig(ctx context.Context, agentFilename string, opts ...teamloader.Opt) (*teamloader.LoadResult, error) {
	agentSource, err := f.resolveSource(agentFilename)
	if err != nil {
		return nil, err
	}

	allOpts := append(loaderdefaults.Opts(), opts...)
	result, err := teamloader.LoadWithConfig(ctx, agentSource, f.runtimeConfig(), allOpts...)
	if err != nil {
		return nil, f.sourceLoadError(agentFilename, err)
	}
	return result, nil
}

// resolveSource looks up the agent source for agentFilename.
//
// An exact match is always preferred so that distinct variants served side by
// side (e.g. two gordonTag values in the same process) keep their own sources.
// When there is no exact match, it falls back to matching on a stable identity
// that ignores volatile URL query parameters (see config.StableSourceKey). This
// lets a session created under one variant resume under another after the
// server is relaunched with a different tag — the exact key recorded by the
// client no longer exists, but the underlying agent does.
//
// The fallback only fires when it is unambiguous: if several live sources share
// the same stable identity, resolving would be a guess, so it returns the
// not-found error instead of silently picking one.
func (f *runtimeFactory) currentSources() config.Sources {
	if f.sourcesPtr != nil {
		return *f.sourcesPtr
	}
	return f.sources
}

func (f *runtimeFactory) resolveSource(agentFilename string) (config.Source, error) {
	sources := f.currentSources()
	if agentSource, found := sources[agentFilename]; found {
		return agentSource, nil
	}

	want := config.StableSourceKey(agentFilename)
	var match config.Source
	var matches int
	for key, source := range sources {
		if config.StableSourceKey(key) == want {
			match = source
			matches++
		}
	}
	if matches == 1 {
		return match, nil
	}

	return nil, fmt.Errorf("%w: agent not found: %s", ErrAgentNotFound, agentFilename)
}

// applyStoredOverrides applies the persisted per-agent model overrides on
// the freshly created runtime. Failures are logged at WARN and otherwise
// ignored: a stored override that no longer resolves (e.g. because the
// model was removed from the agent's config) must not prevent the
// session from being resumed with the agent's default model.
func applyStoredOverrides(ctx context.Context, sessionID string, run runtime.Runtime, overrides map[string]string) {
	ms, ok := run.(runtime.ModelSwitcher)
	if len(overrides) == 0 || !ok || !ms.SupportsModelSwitching() {
		return
	}
	for agentName, modelRef := range overrides {
		if err := ms.SetAgentModel(ctx, agentName, modelRef); err != nil {
			slog.WarnContext(ctx, "Failed to apply stored model override", "session_id", sessionID, "agent", agentName, "model", modelRef, "error", err)
		}
	}
}

func countAgentToolsAndDispose(ctx context.Context, t *team.Team, agentName string) (int, error) {
	defer func() {
		if err := t.Dispose(ctx); err != nil {
			slog.ErrorContext(ctx, "Failed to dispose toolsets after counting agent tools", "error", err)
		}
	}()

	a, err := t.AgentOrDefault(agentName)
	if err != nil {
		return 0, err
	}

	agentTools, err := a.Tools(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to get tools: %w", err)
	}

	return len(agentTools), nil
}
