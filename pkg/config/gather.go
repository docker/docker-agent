package config

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/docker/docker-agent/pkg/chatgpt"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/gateway"
	"github.com/docker/docker-agent/pkg/model/provider/catalog"
	"github.com/docker/docker-agent/pkg/model/provider/options"
)

type modelEnvVars struct {
	names    map[string]bool
	explicit map[string]bool
}

func newModelEnvVars() *modelEnvVars {
	return &modelEnvVars{names: make(map[string]bool), explicit: make(map[string]bool)}
}

func (vars *modelEnvVars) value(ctx context.Context, env environment.Provider, name string) string {
	if vars.explicit[name] {
		token, _ := env.Get(environment.WithoutChatGPTLogin(ctx), name)
		return strings.TrimSpace(token)
	}
	value, _ := env.Get(ctx, name)
	return value
}

// gatherMissingEnvVars finds out which environment variables are required by the models and tools.
// It returns the missing variables, whether any of them is a model-provider
// credential (as opposed to a tool secret), and any non-fatal error
// encountered during tool discovery.
func gatherMissingEnvVars(ctx context.Context, cfg *latest.Config, modelsGateway string, env environment.Provider, evaluatorOpts ...options.Opt) (missing []string, missingModelCreds bool, toolErr error) {
	modelOpts := options.Apply(evaluatorOpts...)
	modelEnv := gatherEnvVarsForModels(ctx, cfg, modelsGateway, env, modelOpts.DeferChatGPTAuth())
	requiredEnv := maps.Clone(modelEnv.names)

	// The gateway supplies evaluator credentials unless explicitly bypassed.
	opts := append([]options.Opt{options.WithGateway(modelsGateway)}, evaluatorOpts...)
	evaluatorEnv := map[string]bool{}
	for _, name := range RequiredEvaluatorEnvVars(ctx, cfg, env, opts...) {
		requiredEnv[name] = true
		evaluatorEnv[name] = true
	}

	// Tools
	names, err := GatherEnvVarsForTools(ctx, cfg)
	if err != nil {
		// Store tool preflight error but continue checking models
		toolErr = err
	}
	// Always add tool env vars, even when some toolsets had preflight errors.
	// Previously, a preflight error from one toolset would cause all tool
	// env vars to be silently skipped.
	for _, e := range names {
		requiredEnv[e] = true
	}

	for _, e := range sortedKeys(requiredEnv) {
		// Evaluators reject whitespace-only credentials at runtime.
		if v := modelEnv.value(ctx, env, e); v == "" || (evaluatorEnv[e] && strings.TrimSpace(v) == "") {
			missing = append(missing, e)
			missingModelCreds = missingModelCreds || modelEnv.names[e]
		}
	}

	return missing, missingModelCreds, toolErr
}

func GatherEnvVarsForModels(ctx context.Context, cfg *latest.Config, env environment.Provider) []string {
	return RequiredModelEnvVars(ctx, cfg, "", env)
}

// RequiredModelEnvVars returns the env vars the config's models need under
// the given gateway configuration, mirroring the run-time preflight check:
// every model credential when no models gateway is set, and only those of
// models that bypass the gateway otherwise (the gateway supplies credentials
// for routed models).
func RequiredModelEnvVars(ctx context.Context, cfg *latest.Config, modelsGateway string, env environment.Provider) []string {
	names, _ := ModelEnvRequirements(ctx, cfg, modelsGateway, env)
	return names
}

// ModelEnvRequirements also identifies credentials that cannot use a stored login.
func ModelEnvRequirements(ctx context.Context, cfg *latest.Config, modelsGateway string, env environment.Provider) (names []string, explicit map[string]bool) {
	required := gatherEnvVarsForModels(ctx, cfg, modelsGateway, env, false)
	return sortedKeys(required.names), required.explicit
}

// gatherEnvVarsForModels collects the env vars required by model-backed agents.
// When a gateway is configured, only models that bypass it need credentials.
func gatherEnvVarsForModels(ctx context.Context, cfg *latest.Config, modelsGateway string, env environment.Provider, deferChatGPTAuth bool) *modelEnvVars {
	requiredEnv := newModelEnvVars()
	bypassOnly := modelsGateway != ""

	// Inspect only the models that are actually used by docker-agent model-backed agents.
	for _, agent := range cfg.Agents {
		if agent.Harness != nil {
			continue
		}
		modelNames := strings.SplitSeq(agent.Model, ",")
		for modelName := range modelNames {
			modelName = strings.TrimSpace(modelName)
			gatherEnvVarsForModel(ctx, cfg, modelName, requiredEnv, env, bypassOnly, deferChatGPTAuth)
		}
		gatherEnvVarsForCompactionModel(ctx, cfg, &agent, requiredEnv, env, bypassOnly, deferChatGPTAuth)
	}

	return requiredEnv
}

// gatherEnvVarsForCompactionModel collects the env vars required by the
// agent's effective compaction model (agent > model > provider precedence,
// see [EffectiveCompactionModelRef]), so its credentials surface in the same
// consolidated preflight error as the primary model's. A named reference goes
// through the regular per-model path (which also covers routing rules); an
// inline "provider/model" spec is parsed directly. Invalid references are
// ignored here — they fail with a dedicated error when the model is built.
func gatherEnvVarsForCompactionModel(ctx context.Context, cfg *latest.Config, agent *latest.AgentConfig, requiredEnv *modelEnvVars, env environment.Provider, bypassOnly, deferChatGPTAuth bool) {
	ref := EffectiveCompactionModelRef(cfg, agent)
	if ref == "" {
		return
	}
	if _, exists := cfg.Models[ref]; exists {
		gatherEnvVarsForModel(ctx, cfg, ref, requiredEnv, env, bypassOnly, deferChatGPTAuth)
		return
	}
	inline, err := latest.ParseModelRef(ref)
	if err != nil {
		return
	}
	if !bypassOnly || latest.HasCustomBaseURL(inline, cfg.Providers) {
		addEnvVarsForModelConfig(ctx, &inline, cfg.Providers, requiredEnv, env, deferChatGPTAuth)
	}
}

// gatherEnvVarsForModel collects required environment variables for a single model,
// including any models referenced in its routing rules.
//
// When bypassOnly is true, a leaf's credentials are collected only when that
// leaf effectively bypasses the gateway. A routing model bypasses its whole
// subtree (the runtime propagates the flag to the fallback and every routed
// target), and a routed named model can additionally opt in on its own.
func gatherEnvVarsForModel(ctx context.Context, cfg *latest.Config, modelName string, requiredEnv *modelEnvVars, env environment.Provider, bypassOnly, deferChatGPTAuth bool) {
	model := cfg.Models[modelName]
	rootBypassed := model.BypassModelsGateway

	// The model's own provider/model is a leaf: either the model itself or, for
	// a router, its fallback. The runtime rebuilds a router's fallback from its
	// "provider/model" spec (see rulebased.NewClient), resolving it as a named
	// model when one exists and keeping only provider/model otherwise; mirror
	// that here so router-level base_url/token_key are not misattributed to the
	// fallback. A custom base_url implies the bypass: such endpoints are never
	// routed through the models gateway (see createDirectProvider).
	leaf := model
	if len(model.Routing) > 0 {
		leaf = routerFallbackLeaf(cfg, model)
	}
	if !bypassOnly || rootBypassed || leaf.BypassModelsGateway || latest.HasCustomBaseURL(leaf, cfg.Providers) {
		addEnvVarsForModelConfig(ctx, &leaf, cfg.Providers, requiredEnv, env, deferChatGPTAuth)
	}

	// If the model has routing rules, also check all referenced models.
	for _, rule := range model.Routing {
		ruleModelName := rule.Model
		if ruleModel, exists := cfg.Models[ruleModelName]; exists {
			// Named model reference. A routed target bypasses when the router
			// does (propagation), when it sets its own flag, or when it dials a
			// custom base_url (implied bypass).
			if !bypassOnly || rootBypassed || ruleModel.BypassModelsGateway || latest.HasCustomBaseURL(ruleModel, cfg.Providers) {
				addEnvVarsForModelConfig(ctx, &ruleModel, cfg.Providers, requiredEnv, env, deferChatGPTAuth)
			}
		} else if providerName, _, ok := strings.Cut(ruleModelName, "/"); ok {
			// Inline spec (e.g., "openai/gpt-4o") - infer env vars from provider.
			// Inline specs carry no flag of their own; they bypass via the
			// router's propagated bypass or a custom provider's base_url.
			inlineModel := latest.ModelConfig{Provider: providerName}
			if !bypassOnly || rootBypassed || latest.HasCustomBaseURL(inlineModel, cfg.Providers) {
				addEnvVarsForModelConfig(ctx, &inlineModel, cfg.Providers, requiredEnv, env, deferChatGPTAuth)
			}
		}
	}
}

// routerFallbackLeaf mirrors how the runtime resolves a router's fallback
// (see rulebased.NewClient): the "provider/model" spec is looked up as a
// named model first, otherwise reparsed inline, which keeps only the
// provider and model fields.
func routerFallbackLeaf(cfg *latest.Config, router latest.ModelConfig) latest.ModelConfig {
	spec := router.Provider + "/" + router.Model
	if fallback, exists := cfg.Models[spec]; exists {
		return fallback
	}
	return latest.ModelConfig{Provider: router.Provider, Model: router.Model}
}

// addEnvVarsForModelConfig adds required environment variables for a model config.
// It checks custom providers first, then built-in aliases, then hardcoded fallbacks.
func addEnvVarsForModelConfig(ctx context.Context, model *latest.ModelConfig, customProviders map[string]latest.ProviderConfig, vars *modelEnvVars, env environment.Provider, deferChatGPTAuth bool) {
	requiredEnv := vars.names
	// The model and base_url fields support ${env.X}/${X} substitution, so any
	// variable they reference must be set for the provider to be built (issue
	// #2261). Collect these regardless of the credential logic below, which can
	// return early (e.g. when base_url is set).
	for _, field := range []string{model.Model, model.BaseURL} {
		for _, name := range environment.Refs(field) {
			requiredEnv[name] = true
		}
	}
	// A provider-level base_url is merged into the model at runtime when the
	// model does not override it (see mergeFromProviderConfig), so its ${env.X}
	// references must be resolvable too.
	if model.BaseURL == "" {
		if provCfg, exists := customProviders[model.Provider]; exists {
			for _, name := range environment.Refs(provCfg.BaseURL) {
				requiredEnv[name] = true
			}
		}
	}

	// A model with non-API-key auth (e.g. Workload Identity Federation) does
	// not require a TokenKey or the hardcoded API-key env var. Instead, the
	// env vars referenced by its identity-token source are required.
	if auth := latest.EffectiveAuth(*model, customProviders); auth != nil {
		for _, name := range auth.EnvVars() {
			requiredEnv[name] = true
		}
		return
	}

	if provider, custom := customProviders[model.Provider]; cmp.Or(provider.Provider, model.Provider) == chatgpt.ProviderName {
		tokenKey := cmp.Or(model.TokenKey, provider.TokenKey, chatgpt.TokenEnvVar)
		// Built-in aliases get the catalog URL before expansion. Named
		// providers without a URL use the OpenAI client's endpoint defaults.
		baseURL := cmp.Or(model.BaseURL, provider.BaseURL)
		if !custom && baseURL == "" {
			baseURL = catalog.Lookup(chatgpt.ProviderName).BaseURL
		}
		endpoint, err := environment.Expand(ctx, baseURL, env)
		if err != nil || tokenKey != chatgpt.TokenEnvVar || !catalog.IsChatGPTLoginEndpoint(cmp.Or(endpoint, os.Getenv("OPENAI_BASE_URL"))) {
			requiredEnv[tokenKey] = true
			vars.explicit[tokenKey] = true
			return
		}
		if !deferChatGPTAuth {
			requiredEnv[chatgpt.TokenEnvVar] = true
		}
		return
	}

	if model.TokenKey != "" {
		requiredEnv[model.TokenKey] = true
		return
	}
	if model.BaseURL != "" {
		return
	}
	if customProviders != nil {
		// Check custom providers from config
		if provCfg, exists := customProviders[model.Provider]; exists {
			if provCfg.TokenKey != "" {
				requiredEnv[provCfg.TokenKey] = true
			} else if provCfg.BaseURL == "" {
				// Custom providers with a base_url and no token_key are intentionally
				// unauthenticated; native provider aliases without a base_url use the
				// effective provider's default credentials.
				effective := provCfg.Provider
				if effective == "" {
					effective = "openai"
				}
				addEnvVarsForAPI(ctx, effective, model, requiredEnv, env)
			}
			return
		}
	}
	if alias, exists := catalog.Find(model.Provider); exists {
		// Check built-in aliases
		switch {
		case alias.APIType == "google" || alias.APIType == "amazon-bedrock":
			addEnvVarsForAPI(ctx, alias.APIType, model, requiredEnv, env)
		case len(alias.TokenEnvVars) > 0:
			requiredEnv[effectiveTokenKey(ctx, env, model.Provider, alias.TokenEnvVars[0])] = true
		}
		// A templated alias base URL (e.g. Cloudflare's account/gateway-scoped
		// endpoint) references env vars that must resolve when the provider is
		// built, so surface them in the preflight check too.
		for _, name := range environment.Refs(alias.BaseURL) {
			requiredEnv[name] = true
		}
	} else {
		addEnvVarsForAPI(ctx, model.Provider, model, requiredEnv, env)
	}
}

// addEnvVarsForAPI adds credentials required by the implemented API's auth scheme.
func addEnvVarsForAPI(ctx context.Context, providerType string, model *latest.ModelConfig, requiredEnv map[string]bool, env environment.Provider) {
	switch providerType {
	case "openai":
		requiredEnv["OPENAI_API_KEY"] = true
	case "anthropic":
		requiredEnv["ANTHROPIC_API_KEY"] = true
	case "google":
		if model.ProviderOpts["project"] == nil && model.ProviderOpts["location"] == nil {
			value, _ := env.Get(ctx, "GOOGLE_GENAI_USE_VERTEXAI")
			useVertexAI, _ := strconv.ParseBool(value)
			publisher, _ := model.ProviderOpts["publisher"].(string)
			if useVertexAI || (publisher != "" && !strings.EqualFold(publisher, "google")) {
				requiredEnv["GOOGLE_CLOUD_PROJECT"] = true
				requiredEnv["GOOGLE_CLOUD_LOCATION"] = true
			} else if value, _ := env.Get(ctx, "GEMINI_API_KEY"); value == "" {
				requiredEnv["GOOGLE_API_KEY"] = true
			}
		}
	}
}

// effectiveTokenKey returns the first of the provider's token variables that is set, or key when none is.
func effectiveTokenKey(ctx context.Context, env environment.Provider, provider, key string) string {
	for _, candidate := range catalog.TokenKeys(provider, key) {
		if value, _ := env.Get(ctx, candidate); strings.TrimSpace(value) != "" {
			return candidate
		}
	}
	return key
}

func GatherEnvVarsForTools(ctx context.Context, cfg *latest.Config) ([]string, error) {
	requiredEnv := map[string]bool{}
	var errs []error

	for i := range cfg.Agents {
		agent := cfg.Agents[i]

		for j := range agent.Toolsets {
			toolSet := agent.Toolsets[j]
			ref := toolSet.Ref
			if toolSet.Type != "mcp" || ref == "" {
				continue
			}

			mcpServerName := gateway.ParseServerRef(ref)
			secrets, err := gateway.RequiredEnvVars(ctx, mcpServerName)
			if err != nil {
				errs = append(errs, fmt.Errorf("reading which secrets the MCP server needs for %s: %w", ref, err))
				continue
			}

			for _, secret := range secrets {
				value, ok := toolSet.Env[secret.Env]
				if !ok {
					requiredEnv[secret.Env] = true
				} else {
					// Use the same normalization the runtime applies, so `${env.X}`
					// discovers X rather than the literal name "env.X".
					for _, name := range environment.Refs(value) {
						requiredEnv[name] = true
					}
				}
			}
		}
	}

	if len(errs) > 0 {
		return sortedKeys(requiredEnv), fmt.Errorf("tool env preflight: %w", errors.Join(errs...))
	}
	return sortedKeys(requiredEnv), nil
}

func sortedKeys(requiredEnv map[string]bool) []string {
	return slices.Sorted(maps.Keys(requiredEnv))
}

// RequiredEvaluatorEnvVars mirrors the effective evaluator connection options.
// Like models, a provider with several token variables requires the first one set in env.
func RequiredEvaluatorEnvVars(ctx context.Context, cfg *latest.Config, env environment.Provider, opts ...options.Opt) []string {
	required := map[string]bool{}
	for _, a := range cfg.Agents {
		for _, matchers := range a.Hooks.Events() {
			for _, matcher := range matchers {
				for _, hook := range matcher.Hooks {
					if hook.Type != "evaluator" {
						continue
					}
					def, ok := cfg.Evaluators[hook.Evaluator]
					if !ok {
						continue
					}
					resolved, err := def.Resolve(cfg.Providers)
					if err != nil {
						continue
					}
					connection := options.ForEvaluator(resolved, opts...)
					if connection.Gateway() == "" && connection.TokenSource() == nil {
						required[effectiveTokenKey(ctx, env, resolved.Provider, resolved.TokenKey)] = true
					}
				}
			}
		}
	}
	return sortedKeys(required)
}
