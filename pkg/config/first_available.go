package config

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/catalog"
	"github.com/docker/docker-agent/pkg/model/provider/options"
)

// ResolveFirstAvailableModels resolves reachable `first_available` models in the
// config into concrete provider/model definitions by selecting the first
// candidate whose credentials are configured. The config is mutated in place so
// the rest of the pipeline (env-var gathering, model instantiation, runtime
// switching) sees regular model definitions for models that can be reached from
// agents, fallbacks, tool model overrides, skills and their toolsets, RAG
// reranking, or routing.
//
// Candidates are tried in order. A candidate is considered available when all
// the environment variables it requires are set; local providers (dmr, ollama)
// require none and therefore make reliable final fallbacks. When a models
// gateway is configured, the first candidate is selected since the gateway
// supplies the credentials. If interactive ChatGPT authentication is enabled,
// a candidate that only needs that login can be used after all available choices.
func ResolveFirstAvailableModels(ctx context.Context, cfg *latest.Config, modelsGateway string, env environment.Provider, opts ...options.Opt) error {
	// Snapshot which models are selectors before mutating the map, so the
	// nested-selector check is independent of map iteration order.
	selectors := map[string]bool{}
	for name, m := range cfg.Models {
		if m.IsFirstAvailable() {
			selectors[name] = true
		}
	}
	if len(selectors) == 0 {
		return nil
	}

	modelOpts := options.Apply(opts...)
	reachable, optional := reachableFirstAvailableModels(cfg, selectors)
	for _, name := range sortedKeys(reachable) {
		if err := resolveFirstAvailableModel(ctx, cfg, name, selectors, modelsGateway, env, modelOpts.DeferChatGPTAuth()); err != nil {
			return err
		}
	}

	// Determine effective title and compaction references only after the
	// agent's primary selectors are resolved: a winning candidate may carry
	// its own title_model or compaction_model (which can name another
	// selector), and a reference on an unused fallback model must not be
	// resolved.
	effective := reachableEffectiveModelSelectors(cfg, selectors, EffectiveTitleModelRef)
	for name := range reachableEffectiveModelSelectors(cfg, selectors, EffectiveCompactionModelRef) {
		effective[name] = true
	}
	for _, name := range sortedKeys(effective) {
		if reachable[name] {
			continue
		}
		if err := resolveFirstAvailableModel(ctx, cfg, name, selectors, modelsGateway, env, modelOpts.DeferChatGPTAuth()); err != nil {
			return err
		}
	}

	// Last, so that a selector also required above reports its error, and is
	// not resolved twice: resolving consumes its candidate list.
	for _, name := range sortedKeys(optional) {
		if effective[name] {
			continue
		}
		if err := resolveFirstAvailableModel(ctx, cfg, name, selectors, modelsGateway, env, modelOpts.DeferChatGPTAuth()); err != nil {
			slog.DebugContext(ctx, "Shared toolset model left unresolved", "model_name", name, "error", err)
		}
	}

	return nil
}

func resolveFirstAvailableModel(ctx context.Context, cfg *latest.Config, name string, selectors map[string]bool, modelsGateway string, env environment.Provider, deferChatGPTAuth bool) error {
	m := cfg.Models[name]
	chosen, ref, err := selectFirstAvailable(ctx, cfg, m.FirstAvailable, selectors, modelsGateway, env, deferChatGPTAuth)
	if err != nil {
		if missingErr, ok := errors.AsType[*firstAvailableMissingEnvError](err); ok {
			return missingErr
		}
		return fmt.Errorf("model '%s': %w", name, err)
	}

	slog.DebugContext(ctx, "Resolved first_available model",
		"model_name", name, "selected", ref, "provider", chosen.Provider, "model", chosen.Model)
	// The selector's description documents the selection itself; keep it over
	// the chosen candidate's own description.
	if m.Description != "" {
		chosen.Description = m.Description
	}
	cfg.Models[name] = chosen
	return nil
}

// reachableFirstAvailableModels returns the selectors the config is known to
// use, and the optional ones only a discovered skill could reach: its SKILL.md,
// not loaded yet, may name any shared toolset.
func reachableFirstAvailableModels(cfg *latest.Config, selectors map[string]bool) (reachable, optional map[string]bool) {
	reachable = map[string]bool{}
	seen := map[string]bool{}

	hasRootReference := false

	var visit func(string)
	visit = func(ref string) {
		ref = strings.TrimSpace(ref)
		if ref == "" || seen[ref] {
			return
		}
		hasRootReference = true
		seen[ref] = true

		model, exists := cfg.Models[ref]
		if !exists {
			return
		}
		if selectors[ref] {
			reachable[ref] = true
			return
		}
		for _, rule := range model.Routing {
			visit(rule.Model)
		}
	}

	visitToolset := func(toolset latest.Toolset) {
		visit(toolset.Model)
		if toolset.RAGConfig != nil && toolset.RAGConfig.Results.Reranking != nil {
			visit(toolset.RAGConfig.Results.Reranking.Model)
		}
	}

	for _, agent := range cfg.Agents {
		if agent.Harness == nil {
			for ref := range strings.SplitSeq(agent.Model, ",") {
				visit(ref)
			}
			for _, ref := range agent.GetFallbackModels() {
				visit(ref)
			}
			// Compaction references are resolved after the primary
			// selectors, but they still count as agent references so
			// unrelated selectors stay untouched.
			if EffectiveCompactionModelRef(cfg, &agent) != "" {
				hasRootReference = true
			}
		}

		for _, toolset := range agent.Toolsets {
			visitToolset(toolset)
		}

		for _, skill := range agent.Skills.Inline {
			if skill.Context == "fork" {
				visit(skill.Model)
				for _, ref := range skill.Toolsets {
					visitToolset(cfg.Toolsets[ref])
				}
			}
		}
	}

	if !hasRootReference {
		return selectors, nil
	}

	required := maps.Clone(reachable)
	if slices.ContainsFunc(cfg.Agents, func(a latest.AgentConfig) bool { return len(a.Skills.Sources) > 0 }) {
		for _, toolset := range cfg.Toolsets {
			visitToolset(toolset)
		}
	}
	maps.DeleteFunc(reachable, func(name string, _ bool) bool { return required[name] })
	return required, reachable
}

// reachableEffectiveModelSelectors returns the first_available selectors
// referenced by the effective title or compaction model returned by refForAgent
// for each agent. It is called after the agent's primary selectors have been
// resolved, so the reference reflects the chosen candidate. A selector that is
// named by the effective reference must be resolved before the teamloader
// instantiates it, but only that effective reference is visited: a reference on
// an unused fallback model is not.
func reachableEffectiveModelSelectors(cfg *latest.Config, selectors map[string]bool, refForAgent func(*latest.Config, *latest.AgentConfig) string) map[string]bool {
	reachable := map[string]bool{}
	seen := map[string]bool{}

	var visit func(string)
	visit = func(ref string) {
		ref = strings.TrimSpace(ref)
		if ref == "" || seen[ref] {
			return
		}
		seen[ref] = true

		model, exists := cfg.Models[ref]
		if !exists {
			return
		}
		if selectors[ref] {
			reachable[ref] = true
			return
		}
		for _, rule := range model.Routing {
			visit(rule.Model)
		}
	}

	for _, agent := range cfg.Agents {
		if agent.Harness == nil {
			visit(refForAgent(cfg, &agent))
		}
	}

	return reachable
}

// selectFirstAvailable returns the config of the first candidate that has
// credentials configured, along with the reference that was selected.
func selectFirstAvailable(ctx context.Context, cfg *latest.Config, refs []string, selectors map[string]bool, modelsGateway string, env environment.Provider, deferChatGPTAuth bool) (latest.ModelConfig, string, error) {
	var missingByCandidate []firstAvailableMissingCandidate
	var loginCandidate latest.ModelConfig
	var loginRef string

	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}

		candidate, err := resolveCandidate(cfg, ref, selectors)
		if err != nil {
			return latest.ModelConfig{}, "", err
		}

		missing, err := modelMissingCredentials(ctx, cfg, &candidate, modelsGateway, env)
		if err != nil {
			return latest.ModelConfig{}, "", err
		}
		if len(missing) == 0 {
			return candidate, ref, nil
		}
		if deferChatGPTAuth && loginRef == "" {
			required, err := requiredEnvVarsForModelConfig(ctx, &candidate, cfg, env, true)
			if err != nil {
				return latest.ModelConfig{}, "", err
			}
			if !slices.ContainsFunc(missing, func(name string) bool { return required.names[name] }) {
				loginCandidate, loginRef = candidate, ref
			}
		}
		missingByCandidate = append(missingByCandidate, firstAvailableMissingCandidate{
			Ref:     ref,
			Missing: missing,
		})
	}

	if loginRef != "" {
		return loginCandidate, loginRef, nil
	}
	if len(missingByCandidate) > 0 {
		return latest.ModelConfig{}, "", &firstAvailableMissingEnvError{Candidates: missingByCandidate}
	}
	return latest.ModelConfig{}, "", fmt.Errorf("no first_available candidate has credentials configured (tried: %s)", strings.Join(refs, ", "))
}

type firstAvailableMissingCandidate struct {
	Ref     string
	Missing []string
}

type firstAvailableMissingEnvError struct {
	Candidates []firstAvailableMissingCandidate
}

var _ error = &firstAvailableMissingEnvError{}

func (e *firstAvailableMissingEnvError) Error() string {
	var msg strings.Builder

	fmt.Fprintln(&msg, "No 'first_available' candidate has credentials configured.")
	fmt.Fprintln(&msg, "Set the environment variables for at least one candidate:")
	example := "OPENAI_API_KEY"
	for i, candidate := range e.Candidates {
		fmt.Fprintf(&msg, " - %s: %s\n", candidate.Ref, strings.Join(candidate.Missing, ", "))
		if i == 0 && len(candidate.Missing) > 0 {
			example = candidate.Missing[0]
		}
	}
	msg.WriteString("\n")
	msg.WriteString(environment.SecretSourcesHelp(example))
	msg.WriteString("\nOr run `docker agent setup` to configure a provider or local model interactively.\n")
	fmt.Fprintf(&msg, "Step-by-step model setup (API key or local): %s\n", environment.ModelSetupDocsURL)

	return msg.String()
}

// MissingModelCredentials reports that the missing variables are model
// credentials: first_available candidates are models by definition. It lets
// callers (e.g. the CLI's setup offer) classify this error without exporting
// the type.
func (e *firstAvailableMissingEnvError) MissingModelCredentials() bool { return true }

// resolveCandidate turns a candidate reference into a ModelConfig. The
// reference is first looked up as a named model; otherwise it is parsed as an
// inline "provider/model" spec. A candidate that is itself a first_available
// selector is rejected to avoid recursive selectors.
func resolveCandidate(cfg *latest.Config, ref string, selectors map[string]bool) (latest.ModelConfig, error) {
	if selectors[ref] {
		return latest.ModelConfig{}, fmt.Errorf("first_available candidate '%s' is itself a first_available selector", ref)
	}
	if mc, exists := cfg.Models[ref]; exists {
		if err := validateCandidateProvider(cfg, ref, mc.Provider); err != nil {
			return latest.ModelConfig{}, err
		}
		return mc, nil
	}

	parsed, err := latest.ParseModelRef(ref)
	if err != nil {
		return latest.ModelConfig{}, fmt.Errorf("first_available candidate '%s' is not a known model nor a valid 'provider/model' spec", ref)
	}
	if err := validateCandidateProvider(cfg, ref, parsed.Provider); err != nil {
		return latest.ModelConfig{}, err
	}
	return parsed, nil
}

func validateCandidateProvider(cfg *latest.Config, ref, provider string) error {
	if provider == "" || catalog.IsKnownProvider(provider) {
		return nil
	}
	if _, exists := cfg.Providers[provider]; exists {
		return nil
	}
	return fmt.Errorf("first_available candidate '%s' uses unknown provider '%s'", ref, provider)
}

// modelMissingCredentials returns the credentials required by a model that are
// not configured in the environment. Models that require no env vars (e.g.
// local dmr/ollama providers) have no missing credentials and are considered
// available. When a gateway is configured, credentials are supplied by the
// gateway — except for candidates that bypass it (explicit
// bypass_models_gateway or a custom base_url, which implies the bypass) and
// therefore still need their own credentials.
func modelMissingCredentials(ctx context.Context, cfg *latest.Config, model *latest.ModelConfig, modelsGateway string, env environment.Provider) ([]string, error) {
	if modelsGateway != "" && !model.BypassModelsGateway && !latest.HasCustomBaseURL(*model, cfg.Providers) {
		return nil, nil
	}

	required, err := requiredEnvVarsForModelConfig(ctx, model, cfg, env, false)
	if err != nil {
		return nil, err
	}

	var missing []string
	for _, name := range sortedKeys(required.names) {
		if required.value(ctx, env, name) == "" {
			slog.DebugContext(ctx, "First-available candidate missing credentials", "env", name, "provider", model.Provider, "model", model.Model)
			missing = append(missing, name)
		}
	}
	return missing, nil
}

func requiredEnvVarsForModelConfig(ctx context.Context, model *latest.ModelConfig, cfg *latest.Config, env environment.Provider, deferChatGPTAuth bool) (*modelEnvVars, error) {
	required := newModelEnvVars()
	addEnvVarsForModelConfig(ctx, model, cfg.Providers, required, env, deferChatGPTAuth)

	for _, rule := range model.Routing {
		ruleModel, err := resolveRoutingRuleModel(cfg, rule.Model)
		if err != nil {
			return nil, err
		}
		addEnvVarsForModelConfig(ctx, &ruleModel, cfg.Providers, required, env, deferChatGPTAuth)
	}

	return required, nil
}

func resolveRoutingRuleModel(cfg *latest.Config, ref string) (latest.ModelConfig, error) {
	if model, exists := cfg.Models[ref]; exists {
		if model.IsFirstAvailable() {
			return latest.ModelConfig{}, fmt.Errorf("routing target '%s' is a first_available selector and cannot be used as a first_available candidate dependency", ref)
		}
		if len(model.Routing) > 0 {
			return latest.ModelConfig{}, fmt.Errorf("routing target '%s' has routing rules and cannot be used as a first_available candidate dependency", ref)
		}
		if err := validateCandidateProvider(cfg, ref, model.Provider); err != nil {
			return latest.ModelConfig{}, err
		}
		return model, nil
	}

	parsed, err := latest.ParseModelRef(ref)
	if err != nil {
		return latest.ModelConfig{}, fmt.Errorf("routing target '%s' is not a known model nor a valid 'provider/model' spec", ref)
	}
	if err := validateCandidateProvider(cfg, ref, parsed.Provider); err != nil {
		return latest.ModelConfig{}, err
	}
	return parsed, nil
}
