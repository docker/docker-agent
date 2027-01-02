package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/model/provider/contracts"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/session"
)

func (a *App) notifySessionChange(ctx context.Context, sess *session.Session) {
	if a.onSessionChange != nil {
		a.onSessionChange(ctx, a, sess)
	}
	// The control-plane hook has retired the previous event source and
	// registered the new one. Do not publish the new owner before that.
	a.events.setBudgetWarningOwner(sess.ID)
	if pending, ok := a.runtime.(interface{ DeliverPendingBudgetWarnings() }); ok {
		pending.DeliverPendingBudgetWarnings()
	}
}

// applyAgentLimits gives a session the limits of the selected agent, not those
// of a subagent that is still stopping. Call it before anything else can see
// the session. A remote server applies its own.
func (a *App) applyAgentLimits(sess *session.Session) {
	if rt, ok := a.runtime.(interface{ SelectedAgent() *agent.Agent }); ok {
		session.WithAgentLimits(rt.SelectedAgent())(sess)
	}
}

func (a *App) retireActiveRun() {
	a.RetireEvents()
	a.streams.cancelActive()
}

func (a *App) switchSession(ctx context.Context, sess *session.Session) {
	a.applyAgentLimits(sess)
	a.session = sess
	a.notifySessionChange(ctx, sess)
	// Clear first message so it won't be re-sent on re-init
	a.firstMessage = nil
	a.firstMessageAttach = ""
}

func (a *App) NewSession() {
	baseCtx := a.ctx()
	a.streams.withTransition(func() {
		a.retireActiveRun()
		startupCtx := a.events.eventContext(baseCtx)
		// Preserve user-controlled session flags
		// so they don't reset to default on /new
		var opts []session.Opt
		var priorPolicy session.SafetyPolicy
		if a.session != nil {
			// WithSafetyPolicy("") is a no-op, so a legacy session (no explicit
			// mode) keeps relying on the ToolsApproved flag alone; an explicit
			// strict/balanced choice — which leaves ToolsApproved=false — must be
			// carried over here or /new silently falls back to legacy behavior.
			opts = append(opts,
				session.WithToolsApproved(a.session.ToolsApproved),
				session.WithSafetyPolicy(a.session.GetSafetyPolicy()),
				session.WithHideToolResults(a.session.HideToolResults),
				session.WithWorkingDir(a.session.WorkingDir),
			)
			priorPolicy = a.session.GetPriorSafetyPolicy()
		}
		// There is no WithPriorSafetyPolicy option; writing the field before the
		// session is published via a.session keeps the write on an unshared
		// value, so it is safe. Preserving the toggle memory keeps an autonomous
		// escalation able to toggle back to its prior mode.
		sess := session.New(opts...)
		sess.PriorSafetyPolicy = priorPolicy
		a.switchSession(baseCtx, sess)

		// Re-emit startup info so the sidebar shows agent/tools info in the new session
		a.reEmitStartupInfoFor(startupCtx, sess)
	})
}

// ReplaceSession replaces the current session with the given session.
// This is used when loading a past session. It also re-emits startup info
// so the sidebar displays the agent and tool information.
// If the session has stored model overrides, they are applied to the runtime.
func (a *App) ReplaceSession(ctx context.Context, sess *session.Session) {
	a.streams.withTransition(func() {
		a.retireActiveRun()
		startupCtx := a.events.eventContext(ctx)
		a.switchSession(ctx, sess)

		// Apply stored model overrides before reopening run admission so the
		// replacement's model is installed first and overlapping replacements
		// cannot overwrite each other's runtime model.
		a.applySessionModelOverrides(startupCtx, sess)

		// Reset and re-emit startup info so the sidebar shows agent/tools info
		a.reEmitStartupInfoFor(startupCtx, sess)
	})
}

// applySessionModelOverrides applies any stored model overrides from a loaded session.
func (a *App) applySessionModelOverrides(ctx context.Context, sess *session.Session) {
	overrides, _ := sess.ModelStateSnapshot()
	if len(overrides) == 0 {
		slog.DebugContext(ctx, "No model overrides to apply from session", "session_id", sess.ID)
		return
	}

	// Check if runtime supports model switching
	ms, ok := a.runtime.(runtime.ModelSwitcher)
	if !ok || !ms.SupportsModelSwitching() {
		slog.DebugContext(ctx, "Runtime does not support model switching, skipping overrides")
		return
	}

	slog.DebugContext(ctx, "Applying model overrides from session", "session_id", sess.ID, "overrides", overrides)
	for agentName, modelRef := range overrides {
		if err := ms.SetAgentModel(ctx, agentName, modelRef); err != nil {
			// Log but don't fail - the session can still be used with default models
			slog.WarnContext(ctx, "Failed to apply model override from session", "agent", agentName, "model", modelRef, "error", err)
			a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Failed to apply model override for agent %q: %v", agentName, err), agentName))
		} else {
			slog.InfoContext(ctx, "Applied model override from session", "agent", agentName, "model", modelRef)
		}
	}
}

// CurrentModelConfigs returns the configurations of the local agent's effective models.
func (a *App) CurrentModelConfigs() []contracts.Config {
	rt, ok := a.runtime.(interface{ CurrentAgent() *agent.Agent })
	if !ok {
		return nil
	}
	current := rt.CurrentAgent()
	if current == nil {
		return nil
	}
	models := current.EffectiveModels()
	configs := make([]contracts.Config, 0, len(models))
	for _, model := range models {
		configs = append(configs, model.BaseConfig())
	}
	return configs
}

// CurrentAgentModel returns the model ID for the current agent.
// Returns the tracked model from AgentInfoEvent, or falls back to session overrides.
// Returns empty string if no model information is available (fail-open scenario).
func (a *App) CurrentAgentModel(ctx context.Context) string {
	if a.currentAgentModel != "" {
		return a.currentAgentModel
	}
	// Fallback to session overrides
	if a.session != nil {
		agentName := a.runtime.CurrentAgentName(ctx)
		if modelRef, ok := a.session.AgentModelOverride(agentName); ok {
			return modelRef
		}
	}
	return ""
}

// TrackCurrentAgentModel updates the tracked model ID for the current agent.
// This is called when AgentInfoEvent is received from the runtime.
func (a *App) TrackCurrentAgentModel(model string) {
	a.currentAgentModel = model
}

// SetCurrentAgentModel sets the model for the current agent and persists
// the override in the session. Returns an error if model switching is not
// supported by the runtime (e.g., remote runtimes).
// Pass an empty modelRef to clear the override and use the agent's default model.
func (a *App) SetCurrentAgentModel(ctx context.Context, modelRef string) error {
	ms, ok := a.runtime.(runtime.ModelSwitcher)
	if !ok {
		return errors.New("model switching not supported by this runtime")
	}

	agentName := a.runtime.CurrentAgentName(ctx)

	// Set the model override on the runtime (empty modelRef clears the override)
	if err := ms.SetAgentModel(ctx, agentName, modelRef); err != nil {
		if errors.Is(err, runtime.ErrUnsupported) {
			return errors.New("model switching not supported by this runtime")
		}
		return err
	}

	a.session.SetAgentModelOverride(agentName, modelRef)
	if modelRef == "" {
		slog.DebugContext(ctx, "Cleared model override from session", "session_id", a.session.ID, "agent", agentName)
	} else {
		slog.DebugContext(ctx, "Set model override in session", "session_id", a.session.ID, "agent", agentName, "model", modelRef)
	}

	// Persist the session
	if store := a.runtime.SessionStore(); store != nil {
		if err := store.UpdateSession(ctx, a.session); err != nil {
			return fmt.Errorf("failed to persist model override: %w", err)
		}
		overrides, _ := a.session.ModelStateSnapshot()
		slog.DebugContext(ctx, "Persisted session with model override", "session_id", a.session.ID, "overrides", overrides)
	}

	// Re-emit startup info so the sidebar updates with the new model
	a.reEmitStartupInfo(ctx)

	return nil
}

// agentThinkingLevelsProvider is an optional runtime capability: resolving
// the thinking-effort levels the current agent's active model supports.
// Only the local runtime (which holds the agent and its model config)
// implements it; remote runtimes don't, so /effort argument completion
// simply offers no candidates for them.
type agentThinkingLevelsProvider interface {
	CurrentAgentThinkingLevels(ctx context.Context) []effort.Level
}

type agentThinkingLevelsResolver interface {
	ResolveCurrentAgentThinkingLevels(ctx context.Context) ([]effort.Level, error)
}

// ResolveCurrentAgentThinkingLevels returns the thinking-effort levels
// supported by the current agent's active model, preserving errors such as
// [harness.ErrDiscoveryPending] and [runtime.ErrUnsupported].
func (a *App) ResolveCurrentAgentThinkingLevels(ctx context.Context) ([]effort.Level, error) {
	if r, ok := a.runtime.(agentThinkingLevelsResolver); ok {
		return r.ResolveCurrentAgentThinkingLevels(ctx)
	}
	if p, ok := a.runtime.(agentThinkingLevelsProvider); ok {
		return p.CurrentAgentThinkingLevels(ctx), nil
	}
	return nil, runtime.ErrUnsupported
}

// CurrentAgentThinkingLevels returns the thinking-effort levels supported by
// the current agent's active model, or nil when the runtime cannot resolve
// this (remote runtime, unresolvable agent/model, or a model that does not
// support thinking at all). Backs the /effort argument completer (#3731).
func (a *App) CurrentAgentThinkingLevels(ctx context.Context) []effort.Level {
	p, ok := a.runtime.(agentThinkingLevelsProvider)
	if !ok {
		return nil
	}
	return p.CurrentAgentThinkingLevels(ctx)
}

// CycleAgentThinkingLevel advances the current agent's thinking-effort level
// to the next value in its provider's cycle and returns the newly selected
// level. The change applies to the running session only (it is not persisted
// as a model override). Returns an error wrapping [runtime.ErrUnsupported]
// when the runtime or model cannot cycle thinking levels.
func (a *App) CycleAgentThinkingLevel(ctx context.Context) (effort.Level, error) {
	tc, ok := a.runtime.(runtime.ThinkingLevelController)
	if !ok {
		return "", runtime.ErrUnsupported
	}
	agentName := a.runtime.CurrentAgentName(ctx)
	level, err := tc.CycleAgentThinkingLevel(ctx, agentName)
	if err != nil {
		return "", err
	}
	// Refresh only the agent/team info so the sidebar reflects the updated
	// thinking level. We intentionally avoid reEmitStartupInfo here: it would
	// re-run tool discovery and make the sidebar's tool count flicker.
	a.refreshAgentInfo(ctx)
	return level, nil
}

// SetAgentThinkingLevel sets the current agent's thinking-effort level to the
// requested value and returns the applied level. Like
// [App.CycleAgentThinkingLevel], the change applies to the running session
// only. Returns an error wrapping [runtime.ErrUnsupported] when the runtime
// or model cannot switch thinking levels.
func (a *App) SetAgentThinkingLevel(ctx context.Context, level effort.Level) (effort.Level, error) {
	tc, ok := a.runtime.(runtime.ThinkingLevelController)
	if !ok {
		return "", runtime.ErrUnsupported
	}
	agentName := a.runtime.CurrentAgentName(ctx)
	applied, err := tc.SetAgentThinkingLevel(ctx, agentName, level)
	if err != nil {
		return "", err
	}
	a.refreshAgentInfo(ctx)
	return applied, nil
}

// RefreshModelsCatalog forces a refetch of the models.dev catalog that
// backs catalog-driven model discovery. Refreshing is an optional
// runtime capability: only the local runtime exposes it, so remote
// runtimes report [runtime.ErrUnsupported].
func (a *App) RefreshModelsCatalog(ctx context.Context) error {
	refresher, ok := a.runtime.(interface {
		RefreshModelsCatalog(ctx context.Context) error
	})
	if !ok {
		return runtime.ErrUnsupported
	}
	return refresher.RefreshModelsCatalog(ctx)
}

// AvailableModels returns the list of models available for selection.
// Returns nil if model switching is not supported.
func (a *App) AvailableModels(ctx context.Context) []modelcatalog.ModelChoice {
	start := time.Now()
	ms, ok := a.runtime.(runtime.ModelSwitcher)
	if !ok || !ms.SupportsModelSwitching() {
		slog.DebugContext(ctx, "App available models skipped; model switching unsupported", "duration", time.Since(start))
		return nil
	}

	agentName := a.runtime.CurrentAgentName(ctx)
	currentRef := ""
	var customRefs []string
	if a.session != nil {
		var overrides map[string]string
		overrides, customRefs = a.session.ModelStateSnapshot()
		currentRef = overrides[agentName]
	}

	runtimeStart := time.Now()
	baseModels := ms.AvailableModels(ctx)
	runtimeDuration := time.Since(runtimeStart)
	decorateStart := time.Now()
	models := modelcatalog.DecorateModelChoices(baseModels, currentRef, customRefs)
	slog.DebugContext(ctx, "App available models completed",
		"duration", time.Since(start),
		"runtime_duration", runtimeDuration,
		"decorate_duration", time.Since(decorateStart),
		"base_models", len(baseModels),
		"models", len(models),
		"custom_refs", len(customRefs),
		"agent", agentName,
	)
	return models
}

// SupportsModelSwitching returns true if the runtime supports model switching.
func (a *App) SupportsModelSwitching() bool {
	ms, ok := a.runtime.(runtime.ModelSwitcher)
	return ok && ms.SupportsModelSwitching()
}
