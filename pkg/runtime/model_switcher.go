package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/harness"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/dmr/dmrmodels"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelinfo"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/team"
)

type modelSwitcherDeps struct {
	team               *team.Team
	newHarnessProvider func(cfg *latest.HarnessConfig) (harness.Provider, error)
	currentAgentName   func() string
	now                func() time.Time
}

// modelSwitcher owns model catalog resolution, model switching, thinking-level
// resolution, and discovered model context caching for a LocalRuntime.
type modelSwitcher struct {
	deps modelSwitcherDeps

	modelsDevFallback func() *modelsdev.Database
	store             ModelStore
	cfg               *modelcatalog.Config
	deferChatGPTAuth  bool
	providerRegistry  *provider.Registry
	catalogOnce       sync.Once
	modelCatalog      *modelcatalog.Catalog
	contexts          modelContextCache
	// dmrModelLister lists the models pulled locally in Docker Model Runner,
	// used to populate DMR entries in the model picker. Defaults to
	// dmrmodels.ListModelsWithMetadata in NewLocalRuntime; left nil by runtimes
	// built directly (e.g. tests) so DMR discovery stays opt-in.
	dmrModelLister func(ctx context.Context) ([]dmrmodels.Model, error)
}

func (m *modelSwitcher) initDefaults() {
	m.providerRegistry = provider.EmptyRegistry()
	m.dmrModelLister = dmrmodels.ListModelsWithMetadata
}

func (m *modelSwitcher) init(deps modelSwitcherDeps) {
	m.deps = deps
}

func (m *modelSwitcher) resolvedStore() ModelStore {
	if m.store != nil {
		return m.store
	}
	if m.cfg != nil && m.cfg.ModelsStore != nil {
		return m.cfg.ModelsStore
	}
	return &lazyModelStore{fallback: m.modelsDevFallback}
}

func (m *modelSwitcher) initStore() {
	if m.store == nil {
		// Precedence: an explicit WithModelStore (already set above) wins; then a
		// store carried on the modelcatalog.Config (the team loader shares the
		// one it warmed so the first /model open skips the cold catalog parse);
		// otherwise a lazy store constructed on first use.
		m.store = m.resolvedStore()
	}
	if m.modelCatalog != nil {
		m.modelCatalog.Store = m.store
	}
}

func (m *modelSwitcher) setConfig(cfg *modelcatalog.Config) {
	if cfg != nil && cfg.ProviderRegistry == nil {
		cfgCopy := *cfg
		cfgCopy.ProviderRegistry = m.providerRegistry
		cfg = &cfgCopy
	}
	if cfg != nil && cfg.ProviderRegistry != nil {
		m.providerRegistry = cfg.ProviderRegistry
	}
	m.cfg = cfg
}

func (m *modelSwitcher) agent(name string) (*agent.Agent, error) {
	if m.deps.team == nil {
		return nil, errors.New("team not configured")
	}
	return m.deps.team.Agent(name)
}

func (m *modelSwitcher) currentAgentName() string {
	if m.deps.currentAgentName == nil {
		return ""
	}
	return m.deps.currentAgentName()
}

func (r *LocalRuntime) modelSwitcherDeps() modelSwitcherDeps {
	return modelSwitcherDeps{
		team:               r.team,
		newHarnessProvider: r.newHarnessProvider,
		currentAgentName:   r.currentAgentName,
		now:                r.now,
	}
}

// SetAgentModel implements [ModelSwitcher.SetAgentModel] for LocalRuntime.
func (r *LocalRuntime) SetAgentModel(ctx context.Context, agentName, modelRef string) error {
	owner := r.modelSwitchOwner()
	owner.modelSwitchMu.Lock()
	defer owner.modelSwitchMu.Unlock()

	snap, err := r.models.setAgentModel(ctx, agentName, modelRef)
	if err != nil {
		return err
	}
	owner.recordLiveModelSwitch(agentName, "", snap)
	return nil
}

// SupportsModelSwitching reports whether the runtime was built with a
// [modelcatalog.Config], i.e. whether [LocalRuntime.SetAgentModel] / [LocalRuntime.AvailableModels]
// will return real data instead of the no-config empty path.
func (r *LocalRuntime) SupportsModelSwitching() bool {
	return r.models.supportsSwitching()
}

func (m *modelSwitcher) supportsSwitching() bool {
	return m.cfg != nil
}

// RefreshModelsCatalog forces a refetch of the models.dev catalog backing
// the model picker, bypassing the store's refresh interval. It returns
// [ErrUnsupported] when the runtime's model store cannot refresh (e.g. an
// in-memory test store).
func (r *LocalRuntime) RefreshModelsCatalog(ctx context.Context) error {
	return r.models.refreshCatalog(ctx)
}

func (m *modelSwitcher) refreshCatalog(ctx context.Context) error {
	refresher, ok := m.store.(interface {
		Refresh(ctx context.Context) error
	})
	if !ok {
		return ErrUnsupported
	}
	return refresher.Refresh(ctx)
}

// CycleAgentThinkingLevel implements [ThinkingLevelController.CycleAgentThinkingLevel] for
// LocalRuntime. It reads the agent's current effective model, advances the
// thinking-effort level by one step through the levels that specific model
// supports (see [modelinfo.SupportedThinkingLevels]), re-creates the
// provider(s) with the new level, and installs them as a runtime override.
func (r *LocalRuntime) CycleAgentThinkingLevel(ctx context.Context, agentName string) (effort.Level, error) {
	return r.models.cycleAgentThinkingLevel(ctx, agentName)
}

func (m *modelSwitcher) cycleAgentThinkingLevel(ctx context.Context, agentName string) (effort.Level, error) {
	return m.applyAgentThinkingLevel(ctx, agentName, func(supported []effort.Level, current effort.Level) (effort.Level, error) {
		// Clamp first so a configured level the model does not support re-enters
		// the cycle at the nearest supported tier instead of resetting it. An
		// unset level (a harness on its CLI default) starts the cycle instead.
		if current != "" {
			current = effort.Clamp(supported, current)
		}
		return effort.NextSupportedLevel(supported, current), nil
	})
}

// SetAgentThinkingLevel implements [ThinkingLevelController.SetAgentThinkingLevel] for
// LocalRuntime. The requested level must be one the agent's current model
// supports; otherwise an error listing the supported levels is returned.
func (r *LocalRuntime) SetAgentThinkingLevel(ctx context.Context, agentName string, level effort.Level) (effort.Level, error) {
	return r.models.setAgentThinkingLevel(ctx, agentName, level)
}

func (m *modelSwitcher) setAgentThinkingLevel(ctx context.Context, agentName string, level effort.Level) (effort.Level, error) {
	return m.applyAgentThinkingLevel(ctx, agentName, func(supported []effort.Level, _ effort.Level) (effort.Level, error) {
		if !slices.Contains(supported, level) {
			return "", fmt.Errorf("thinking level %q is not supported by this model (supported: %s)", level, levelNames(supported))
		}
		return level, nil
	})
}

// levelNames renders levels as a comma-separated list for error messages.
func levelNames(levels []effort.Level) string {
	names := make([]string, len(levels))
	for i, l := range levels {
		names[i] = string(l)
	}
	return strings.Join(names, ", ")
}

// resolveThinkingLevelsForModels returns the thinking-effort levels
// supported by models[0] (the agent's primary effective model) plus its
// currently active level. It is the pure resolution step shared by
// resolveAgentThinkingLevels (the read-only getter path, which snapshots
// EffectiveModels itself) and applyAgentThinkingLevel (the setter path,
// which must reuse the exact same snapshot it later re-creates providers
// from — see resolveAgentThinkingLevels for why that sharing matters).
func (m *modelSwitcher) resolveThinkingLevelsForModels(ctx context.Context, models []provider.Provider) ([]effort.Level, effort.Level, error) {
	if len(models) == 0 {
		return nil, "", errors.New("agent has no model configured")
	}

	baseCfg := models[0].BaseConfig().ModelConfig
	if !m.modelSupportsThinking(ctx, &baseCfg) {
		return nil, "", fmt.Errorf("model %q does not support thinking levels: %w", baseCfg.DisplayOrModel(), ErrUnsupported)
	}

	return modelinfo.SupportedThinkingLevels(baseCfg.Provider, baseCfg.Model), currentThinkingLevel(&baseCfg), nil
}

// resolveAgentThinkingLevels resolves agentName's current effective model
// and returns the thinking-effort levels it supports plus its currently
// active level. This is the single source of truth shared by
// applyAgentThinkingLevel (which validates a pick against it) and
// CurrentAgentThinkingLevels (which exposes it read-only for /effort
// argument completion), so a level offered by one can never be rejected by
// the other (#3731).
//
// It is read-only, so a single EffectiveModels snapshot is correct here.
// applyAgentThinkingLevel must NOT call this: it needs the same snapshot
// for both resolution and provider recreation (a second, later
// EffectiveModels() call could race a concurrent /model change or scoped
// override and validate against one model while applying to another).
func (m *modelSwitcher) resolveAgentThinkingLevels(ctx context.Context, agentName string) ([]effort.Level, effort.Level, error) {
	if m.cfg == nil {
		return nil, "", ErrUnsupported
	}

	a, err := m.agent(agentName)
	if err != nil {
		return nil, "", fmt.Errorf("agent not found: %w", err)
	}
	if a.HasHarness() {
		caps, err := m.harnessThinkingLevels(harness.WithNonBlockingDiscovery(ctx), a.Harness())
		if err != nil {
			return nil, "", err
		}
		return caps.Levels, caps.Current, nil
	}

	return m.resolveThinkingLevelsForModels(ctx, a.EffectiveModels())
}

// ResolveCurrentAgentThinkingLevels returns the thinking-effort levels the
// current agent's active model supports, preserving lookup errors such as
// [harness.ErrDiscoveryPending] and [ErrUnsupported].
func (r *LocalRuntime) ResolveCurrentAgentThinkingLevels(ctx context.Context) ([]effort.Level, error) {
	return r.models.resolveCurrentAgentThinkingLevels(ctx)
}

func (m *modelSwitcher) resolveCurrentAgentThinkingLevels(ctx context.Context) ([]effort.Level, error) {
	supported, _, err := m.resolveAgentThinkingLevels(ctx, m.currentAgentName())
	if err != nil {
		return nil, err
	}
	return supported, nil
}

// CurrentAgentThinkingLevels returns the thinking-effort levels the current
// agent's active model supports, or nil when the runtime has no model
// switcher configured, the agent/model can't be resolved, or the model does
// not support thinking at all. Backs the /effort argument completer
// (#3731): candidates must come from this resolution, not the static effort
// vocabulary, because SetAgentThinkingLevel hard-rejects any level outside
// it.
func (r *LocalRuntime) CurrentAgentThinkingLevels(ctx context.Context) []effort.Level {
	return r.models.currentAgentThinkingLevels(ctx)
}

func (m *modelSwitcher) currentAgentThinkingLevels(ctx context.Context) []effort.Level {
	supported, err := m.resolveCurrentAgentThinkingLevels(ctx)
	if err != nil {
		return nil
	}
	return supported
}

// applyAgentThinkingLevel resolves the agent's current model, asks pick to
// choose the target level among the model's supported ones, re-creates the
// effective provider(s) with that level, and installs them as a runtime
// override. A harness agent gets a harness effort override instead.
//
// It snapshots EffectiveModels exactly once and reuses that same snapshot
// for both capability resolution and provider recreation. Taking a second,
// later snapshot would let a concurrent /model change or scoped override
// land in between: the level would be validated against one model but
// applied to another, and — if the second snapshot came back empty — the
// override could be silently cleared while still reporting success.
func (m *modelSwitcher) applyAgentThinkingLevel(ctx context.Context, agentName string, pick func(supported []effort.Level, current effort.Level) (effort.Level, error)) (effort.Level, error) {
	if m.cfg == nil {
		return "", ErrUnsupported
	}

	a, err := m.agent(agentName)
	if err != nil {
		return "", fmt.Errorf("agent not found: %w", err)
	}
	if a.HasHarness() {
		return m.applyHarnessThinkingLevel(ctx, a, pick)
	}

	models := a.EffectiveModels()
	supported, current, err := m.resolveThinkingLevelsForModels(ctx, models)
	if err != nil {
		return "", err
	}

	next, err := pick(supported, current)
	if err != nil {
		return "", err
	}

	// Re-create each effective provider (alloy models can have several) with
	// the new thinking level so the override preserves the existing pool.
	newProviders := make([]provider.Provider, 0, len(models))
	for _, mdl := range models {
		mc := mdl.BaseConfig().ModelConfig
		cfg := mc.Clone()
		cfg.ThinkingBudget = &latest.ThinkingBudget{Effort: string(next)}
		prov, err := m.createProviderFromConfig(ctx, cfg)
		if err != nil {
			return "", fmt.Errorf("failed to apply thinking level: %w", err)
		}
		newProviders = append(newProviders, prov)
	}

	a.SetModelOverride(newProviders...)
	slog.InfoContext(ctx, "Set agent thinking level", "agent", agentName, "level", next)
	return next, nil
}

type pendingEffortOverrideKey struct{}

// SetAgentModelWithEffort applies modelRef as the agent's model override while
// constructing every leaf provider (including alloy members and routed targets)
// with effortOverride already attached. Kept as a package-level function rather
// than a method on LocalRuntime so builds that never call it (e.g. wasm-small)
// can dead-code-eliminate it.
func SetAgentModelWithEffort(ctx context.Context, rt Runtime, agentName, modelRef, effortOverride string) error {
	ms, ok := rt.(ModelSwitcher)
	if !ok {
		return nil
	}
	if effortOverride != "" {
		ctx = context.WithValue(ctx, pendingEffortOverrideKey{}, effortOverride)
	}
	return ms.SetAgentModel(ctx, agentName, modelRef)
}

// harnessThinkingLevels resolves a harness agent's supported effort levels and
// current active level via its [harness.EffortResolver] provider.
func (m *modelSwitcher) harnessThinkingLevels(ctx context.Context, cfg *latest.HarnessConfig) (harness.EffortCapabilities, error) {
	if m.deps.newHarnessProvider != nil {
		if p, err := m.deps.newHarnessProvider(cfg); err == nil {
			if resolver, ok := p.(harness.EffortResolver); ok {
				caps, err := resolver.SupportedEffortLevels(ctx)
				if errors.Is(err, harness.ErrDiscoveryPending) {
					return harness.EffortCapabilities{}, err
				}
				if err != nil || len(caps.Levels) == 0 {
					return harness.EffortCapabilities{}, fmt.Errorf("harness %q does not support thinking levels: %w", cfg.Type, ErrUnsupported)
				}
				return caps, nil
			}
		}
	}
	return harness.EffortCapabilities{}, fmt.Errorf("harness %q does not support thinking levels: %w", cfg.Type, ErrUnsupported)
}

// harnessThinkingLabel is agentThinkingLabel for a harness agent. It requests
// non-blocking discovery so display-only team snapshots never block on an
// external CLI catalog lookup.
func (m *modelSwitcher) harnessThinkingLabel(ctx context.Context, cfg *latest.HarnessConfig) string {
	label, _ := m.harnessThinkingLabelWithPending(ctx, cfg)
	return label
}

func (m *modelSwitcher) harnessThinkingLabelWithPending(ctx context.Context, cfg *latest.HarnessConfig) (string, bool) {
	caps, err := m.harnessThinkingLevels(harness.WithNonBlockingDiscovery(ctx), cfg)
	switch {
	case errors.Is(err, harness.ErrDiscoveryPending):
		return "", true
	case err != nil:
		return "", false
	case caps.Current == "":
		return "adaptive", false
	case caps.Current == effort.None:
		return "off", false
	default:
		return string(caps.Current), false
	}
}

// applyHarnessThinkingLevel is applyAgentThinkingLevel for a harness agent:
// its next turns pass the picked level to the CLI.
func (m *modelSwitcher) applyHarnessThinkingLevel(ctx context.Context, a *agent.Agent, pick func(supported []effort.Level, current effort.Level) (effort.Level, error)) (effort.Level, error) {
	caps, err := m.harnessThinkingLevels(ctx, a.Harness())
	if err != nil {
		return "", err
	}

	next, err := pick(caps.Levels, caps.Current)
	if err != nil {
		return "", err
	}

	a.SetHarnessEffort(string(next))
	slog.InfoContext(ctx, "Set agent thinking level", "agent", a.Name(), "level", next)
	return next, nil
}

// agentThinkingLabel returns a short, user-facing label for the effective
// thinking-effort level of the agent's current model: the effort level (e.g.
// "high"), "adaptive" for adaptive budgets, the decimal token count for
// token-based budgets, "off" when thinking is disabled on a reasoning-capable
// model, or "" when the model has no selectable thinking configuration to
// display. A harness agent shows its effort, "adaptive" while its CLI picks it.
func (m *modelSwitcher) agentThinkingLabel(ctx context.Context, a *agent.Agent) string {
	if a.HasHarness() {
		return m.harnessThinkingLabel(ctx, a.Harness())
	}
	models := a.EffectiveModels()
	if len(models) == 0 {
		return ""
	}
	cfg := models[0].BaseConfig().ModelConfig
	// Only models that can actually reason get a thinking line.
	if !m.modelSupportsThinking(ctx, &cfg) {
		return ""
	}
	budget := cfg.ThinkingBudget
	if budget == nil || budget.IsDisabled() {
		return "off"
	}
	if l, ok := budget.EffortLevel(); ok {
		return l.String()
	}
	if budget.IsAdaptive() {
		return "adaptive"
	}
	return strconv.Itoa(budget.Tokens) // token-based budget
}

// modelSupportsThinking reports whether cfg names a model that accepts a
// user-selectable thinking-effort level. It first trusts an explicit,
// enabled thinking_budget (covers reasoning models the heuristics below
// don't recognise), then falls back to per-provider model heuristics.
func (m *modelSwitcher) modelSupportsThinking(ctx context.Context, cfg *latest.ModelConfig) bool {
	if modelSupportsThinkingLocally(cfg) {
		return true
	}
	if m.store != nil {
		if mdl, err := m.store.GetModel(ctx, modelsdev.NewID(cfg.Provider, cfg.Model)); err == nil && mdl != nil {
			return modelinfo.IsClaudeFamily(mdl.Family)
		}
	}
	return false
}

func modelSupportsThinkingLocally(cfg *latest.ModelConfig) bool {
	if cfg.ThinkingBudget != nil && !cfg.ThinkingBudget.IsDisabled() {
		return true
	}
	if modelinfo.UsesReasoningEffort(cfg.Model) || modelinfo.UsesThinkingLevel(cfg.Model) {
		return true
	}
	model := strings.ToLower(cfg.Model)
	// Claude family (Anthropic / Bedrock / Vertex) supports adaptive thinking.
	if modelinfo.IsBedrockClaudeID(cfg.Model) || strings.HasPrefix(model, "claude-") {
		return true
	}
	return false
}

// AgentThinkingConfiguration reports a conservative, network-free single-model selector.
// A blank current level means an unset, adaptive, or token-based budget, not "none".
func (r *LocalRuntime) AgentThinkingConfiguration(agentName string) ([]effort.Level, effort.Level) {
	return r.models.agentThinkingConfiguration(agentName)
}

func (m *modelSwitcher) agentThinkingConfiguration(agentName string) ([]effort.Level, effort.Level) {
	if m.cfg == nil {
		return nil, ""
	}
	a, err := m.agent(agentName)
	if err != nil || a.HasHarness() {
		return nil, ""
	}
	models := a.EffectiveModels()
	if len(models) != 1 {
		return nil, ""
	}
	cfg := models[0].BaseConfig().ModelConfig
	capability := cfg
	// Budget-only recognition disappears when a provider normalizes "none" to nil.
	capability.ThinkingBudget = nil
	if len(cfg.Routing) != 0 || !modelSupportsThinkingLocally(&capability) {
		return nil, ""
	}
	level, _ := cfg.ThinkingBudget.EffortLevel()
	return modelinfo.SupportedThinkingLevels(cfg.Provider, cfg.Model), level
}

// currentThinkingLevel maps a model config's thinking_budget onto an
// [effort.Level]. A nil, disabled, token-based, or adaptive budget is
// reported as [effort.None] so the first cycle step lands on a concrete
// effort level.
func currentThinkingLevel(cfg *latest.ModelConfig) effort.Level {
	if l, ok := cfg.ThinkingBudget.EffortLevel(); ok {
		return l
	}
	return effort.None
}

// setAgentModel applies modelRef as the agent's model override and
// returns a snapshot of the value that was just stored. The snapshot is
// captured atomically with the store (it is the pointer returned by
// SetModelOverride itself), so there is no window where another caller
// could intervene and the snapshot would refer to a different value.
//
// SetAgentModel is a thin wrapper that discards the snapshot; callers that
// want to do a CAS-based restore (see WithAgentModel) use this method
// directly to keep the snapshot.
func (m *modelSwitcher) setAgentModel(ctx context.Context, agentName, modelRef string) (agent.ModelOverrideSnapshot, error) {
	if m.cfg == nil {
		return agent.ModelOverrideSnapshot{}, errors.New("model switching not configured for this runtime")
	}

	a, err := m.agent(agentName)
	if err != nil {
		return agent.ModelOverrideSnapshot{}, fmt.Errorf("agent not found: %w", err)
	}

	providers, err := m.resolveOverrideProviders(ctx, modelRef)
	if err != nil {
		return agent.ModelOverrideSnapshot{}, err
	}

	snap := a.SetModelOverride(providers...)
	switch len(providers) {
	case 0:
		slog.InfoContext(ctx, "Cleared agent model override (using default)", "agent", agentName)
	case 1:
		slog.InfoContext(ctx, "Set agent model override", "agent", agentName, "model", providers[0].ID().String(), "model_ref", modelRef)
	default:
		slog.InfoContext(ctx, "Set agent model override (alloy)", "agent", agentName, "model_ref", modelRef, "model_count", len(providers))
	}
	return snap, nil
}

// resolveOverrideProviders resolves modelRef to the provider slice to
// install on an agent without mutating the agent. An empty modelRef resolves
// to a nil slice (clear override / use default).
func (m *modelSwitcher) resolveOverrideProviders(ctx context.Context, modelRef string) ([]provider.Provider, error) {
	if m.cfg == nil {
		return nil, errors.New("model switching not configured for this runtime")
	}

	if modelRef == "" {
		return nil, nil
	}

	// Check if modelRef is a named model from config
	if modelConfig, exists := m.cfg.Models[modelRef]; exists {
		modelConfig.Name = modelRef
		// Check if this is an alloy model (no provider, comma-separated models)
		if isAlloyModelConfig(modelConfig) {
			providers, err := m.resolveModelRefs(ctx, modelConfig.Model)
			if err != nil {
				return nil, fmt.Errorf("failed to create alloy model from config: %w", err)
			}
			return providers, nil
		}

		prov, err := m.createProviderFromConfig(ctx, &modelConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to create model from config: %w", err)
		}
		return []provider.Provider{prov}, nil
	}

	// Check if this is an inline alloy spec (comma-separated provider/model specs)
	// e.g., "openai/gpt-4o,anthropic/claude-sonnet-4-0"
	if isInlineAlloySpec(modelRef) {
		providers, err := m.resolveModelRefs(ctx, modelRef)
		if err != nil {
			return nil, fmt.Errorf("failed to create inline alloy model: %w", err)
		}
		return providers, nil
	}

	// Try single inline spec (provider/model)
	prov, err := m.resolveModelRef(ctx, modelRef)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve model %q: %w", modelRef, err)
	}
	return []provider.Provider{prov}, nil
}

// WithAgentModel applies modelRef as a model override on the named agent
// and returns a function that restores the previous override safely.
//
// The returned restore func is always non-nil. On success it uses
// pointer-identity compare-and-swap on the agent's override, so a
// concurrent change made between the apply and the restore (e.g. by the
// TUI model picker) is preserved instead of being clobbered. The post-
// apply snapshot is captured atomically with the store inside
// SetModelOverride, so there is no window where a concurrent change
// could be misattributed to this scope. On error the agent is left
// untouched and restore is a no-op, so callers can always defer it
// without nil-checking.
func (r *LocalRuntime) WithAgentModel(ctx context.Context, agentName, modelRef string) (restore func(), err error) {
	noop := func() {}
	owner := r.modelSwitchOwner()
	owner.modelSwitchMu.Lock()
	a, err := r.team.Agent(agentName)
	if err != nil {
		owner.modelSwitchMu.Unlock()
		return noop, fmt.Errorf("agent not found: %w", err)
	}
	prev := a.SnapshotModelOverride()
	ours, err := r.models.setAgentModel(ctx, agentName, modelRef)
	if err != nil {
		owner.modelSwitchMu.Unlock()
		return noop, err
	}
	scope := &scopedModelOverride{prev: prev, ours: ours}
	if owner.activeModelScopes == nil {
		owner.activeModelScopes = make(map[string][]*scopedModelOverride)
	}
	owner.activeModelScopes[agentName] = append(owner.activeModelScopes[agentName], scope)
	owner.modelSwitchMu.Unlock()

	return func() {
		owner.modelSwitchMu.Lock()
		if scope.restored {
			owner.modelSwitchMu.Unlock()
			return
		}
		scope.restored = true
		scopes := slices.DeleteFunc(owner.activeModelScopes[agentName], func(s *scopedModelOverride) bool {
			return s == scope
		})
		if len(scopes) == 0 {
			delete(owner.activeModelScopes, agentName)
		} else {
			owner.activeModelScopes[agentName] = scopes
		}
		if !scope.invalidated || scope.replacementModel == "" {
			a.RestoreModelOverride(scope.prev, scope.ours)
			owner.modelSwitchMu.Unlock()
			return
		}
		if a.SnapshotModelOverride() != scope.ours {
			owner.modelSwitchMu.Unlock()
			return
		}
		replacementModel := scope.replacementModel
		replacementSessionID := scope.replacementSessionID
		owner.modelSwitchMu.Unlock()

		restoreCtx := context.Background()
		if r.ctx != nil {
			restoreCtx = r.ctx()
		}
		providers, err := r.models.resolveOverrideProviders(restoreCtx, replacementModel)

		owner.modelSwitchMu.Lock()
		defer owner.modelSwitchMu.Unlock()
		if err != nil {
			a.RestoreModelOverride(agent.ModelOverrideSnapshot{}, scope.ours)
			owner.invalidateScopedPredecessor(agentName, scope.ours, "", "")
			return
		}
		if snap, ok := a.CompareAndSwapModelOverride(scope.ours, providers...); ok {
			owner.recordLiveModelSwitch(agentName, replacementSessionID, snap)
		} else {
			owner.invalidateScopedPredecessor(agentName, scope.ours, replacementModel, replacementSessionID)
		}
	}, nil
}

// resolveModelRef resolves a model reference to a single provider.
// The reference can be a named model from the config or an inline
// "provider/model" spec (e.g. "openai/gpt-4o-mini").
func (m *modelSwitcher) resolveModelRef(ctx context.Context, modelRef string) (provider.Provider, error) {
	if m.cfg == nil {
		return nil, errors.New("model switching not configured for this runtime")
	}

	// Try named model from config first.
	if modelCfg, exists := m.cfg.Models[modelRef]; exists {
		if isAlloyModelConfig(modelCfg) {
			return nil, fmt.Errorf("model reference %q is an alloy (multi-model) config and cannot be used as a single model override", modelRef)
		}
		modelCfg.Name = modelRef
		return m.createProviderFromConfig(ctx, &modelCfg)
	}

	// Try inline "provider/model" format.
	inlineCfg, err := latest.ParseModelRef(modelRef)
	if err != nil {
		return nil, fmt.Errorf("invalid model reference %q: expected a model name from config or 'provider/model' format", modelRef)
	}

	return m.createProviderFromConfig(ctx, &inlineCfg)
}

// isAlloyModelConfig checks if a model config is an alloy model (multiple models).
func isAlloyModelConfig(cfg latest.ModelConfig) bool {
	return cfg.Provider == "" && strings.Contains(cfg.Model, ",")
}

// isInlineAlloySpec checks if a model reference is an inline alloy specification.
// An inline alloy is comma-separated provider/model specs like "openai/gpt-4o,anthropic/claude-sonnet-4-0".
func isInlineAlloySpec(modelRef string) bool {
	if !strings.Contains(modelRef, ",") {
		return false
	}
	// Check that each part looks like a provider/model spec
	// and count valid parts (need at least 2 for an alloy)
	validParts := 0
	for part := range strings.SplitSeq(modelRef, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.Contains(part, "/") {
			return false
		}
		validParts++
	}
	return validParts >= 2
}

// resolveModelRefs resolves a comma-separated list of model references into
// providers. Each reference is first looked up in the config by name; if not
// found it is parsed as an inline "provider/model" spec.
func (m *modelSwitcher) resolveModelRefs(ctx context.Context, commaSeparatedRefs string) ([]provider.Provider, error) {
	var providers []provider.Provider

	for ref := range strings.SplitSeq(commaSeparatedRefs, ",") {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}

		// Check if this ref exists as a named model in config
		if modelCfg, exists := m.cfg.Models[ref]; exists {
			modelCfg.Name = ref
			prov, err := m.createProviderFromConfig(ctx, &modelCfg)
			if err != nil {
				return nil, fmt.Errorf("failed to create provider for %q: %w", ref, err)
			}
			providers = append(providers, prov)
			continue
		}

		// Parse as provider/model
		inlineCfg, parseErr := latest.ParseModelRef(ref)
		if parseErr != nil {
			return nil, fmt.Errorf("invalid model reference %q: expected 'provider/model' format or a named model from config", ref)
		}

		prov, err := m.createProviderFromConfig(ctx, &inlineCfg)
		if err != nil {
			return nil, fmt.Errorf("failed to create provider for %q: %w", ref, err)
		}
		providers = append(providers, prov)
	}

	if len(providers) == 0 {
		return nil, errors.New("no valid models found in model reference list")
	}

	return providers, nil
}

// AvailableModels returns configured and discovered choices for the active agent.
func (r *LocalRuntime) AvailableModels(ctx context.Context) []modelcatalog.ModelChoice {
	return r.models.availableModels(ctx)
}

func (m *modelSwitcher) availableModels(ctx context.Context) []modelcatalog.ModelChoice {
	if m.cfg == nil {
		return nil
	}
	return m.catalog().AvailableModels(ctx, m.currentAgentName())
}

func (m *modelSwitcher) catalog() *modelcatalog.Catalog {
	m.catalogOnce.Do(func() {
		m.modelCatalog = &modelcatalog.Catalog{
			Config:  m.cfg,
			Store:   m.resolvedStore(),
			Now:     m.deps.now,
			ListDMR: m.dmrModelLister,
		}
	})
	return m.modelCatalog
}

// createProviderFromConfig creates a provider from a ModelConfig using the runtime's configuration.
func (m *modelSwitcher) createProviderFromConfig(ctx context.Context, cfg *latest.ModelConfig) (provider.Provider, error) {
	opts := []options.Opt{
		options.WithGateway(m.cfg.ModelsGateway),
		options.WithEncryptedConfig(m.cfg.EncryptedConfig),
		options.WithProviders(m.cfg.Providers),
	}

	if m.deferChatGPTAuth {
		opts = append(opts, options.WithDeferredChatGPTAuth())
	}

	// Use max_tokens from config if specified, otherwise look up from models.dev
	if cfg.MaxTokens != nil {
		opts = append(opts, options.WithMaxTokens(*cfg.MaxTokens))
	} else if m.store != nil {
		mdl, err := m.store.GetModel(ctx, modelsdev.NewID(cfg.Provider, cfg.Model))
		if err == nil && mdl != nil {
			opts = append(opts, options.WithMaxTokens(mdl.Limit.Output))
		}
	}

	if store, ok := m.store.(*modelsdev.Store); ok && store != nil {
		opts = append(opts, options.WithModelsDevStore(store))
	}
	if options.EffortOverrideEnabled {
		if eo, ok := ctx.Value(pendingEffortOverrideKey{}).(string); ok && eo != "" {
			opts = append(opts, options.WithEffortOverride(eo))
		}
	}

	registry := m.cfg.ProviderRegistry
	if registry == nil {
		registry = m.providerRegistry
	}
	if registry == nil {
		registry = provider.EmptyRegistry()
	}
	return registry.NewWithModels(ctx,
		cfg,
		m.cfg.Models,
		m.cfg.EnvProvider,
		opts...,
	)
}

// WithDeferredChatGPTAuth allows a saved or selected model to be restored
// before the interactive user has signed in.
func WithDeferredChatGPTAuth() Opt {
	return func(r *LocalRuntime) {
		r.models.deferChatGPTAuth = true
	}
}

// WithModelSwitcherConfig sets the model switcher configuration for the runtime.
func WithModelSwitcherConfig(cfg *modelcatalog.Config) Opt {
	return func(r *LocalRuntime) {
		r.models.setConfig(cfg)
	}
}
