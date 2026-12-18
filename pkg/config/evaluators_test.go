package config

import (
	"encoding/json"
	"maps"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xeipuuv/gojsonschema"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
)

func TestEvaluatorCredentialsRespectModelsGateway(t *testing.T) {
	t.Parallel()
	cfg := &latest.Config{
		Providers: map[string]latest.ProviderConfig{"corp": {Provider: "typesafe", TokenKey: "CORP_KEY"}},
		Evaluators: map[string]latest.EvaluatorConfig{
			"risk":   {Provider: "corp", Model: "jev-latest", Type: "boolean", Instructions: "Assess risk"},
			"unused": {Provider: "typesafe", Model: "jev-latest", Type: "boolean", Instructions: "Assess risk", TokenKey: "UNUSED_KEY"},
		},
		Agents: latest.Agents{{Name: "root", Model: "openai/gpt-5-mini"}},
	}
	assert.Empty(t, RequiredEvaluatorEnvVars(t.Context(), cfg, environment.NewNoEnvProvider()))
	MergeAgentHooks(cfg, &latest.HooksConfig{ToolGuard: latest.HookMatcherConfigs{{Hooks: latest.HookDefinitions{{
		Type: "evaluator", Evaluator: "risk", EvaluatorPolicy: &latest.EvaluatorPolicy{
			Decisions: map[string]string{"true": "ask"}, MinProbability: 0.9, Fallback: "ask",
		},
	}}}}})
	require.NoError(t, cfg.Validate())
	assert.Equal(t, []string{"CORP_KEY"}, RequiredEvaluatorEnvVars(t.Context(), cfg, environment.NewNoEnvProvider()))
	for _, gateway := range []string{"", "https://gateway.example.com"} {
		err := CheckRequiredEnvVars(t.Context(), cfg, gateway, environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test"}))
		if gateway == "" {
			var missing *environment.RequiredEnvError
			require.ErrorAs(t, err, &missing)
			assert.Equal(t, []string{"CORP_KEY"}, missing.Missing)
			assert.False(t, missing.MissingModelCredentials)
		} else {
			require.NoError(t, err)
			assert.Empty(t, RequiredEvaluatorEnvVars(t.Context(), cfg, environment.NewNoEnvProvider(), options.WithGateway(gateway)))
		}
		require.NoError(t, CheckRequiredEnvVars(t.Context(), cfg, gateway, environment.NewMapEnvProvider(map[string]string{
			"OPENAI_API_KEY": "test", "CORP_KEY": "test",
		})))
	}
	def := cfg.Evaluators["risk"]
	def.TokenKey = "OVERRIDE_KEY"
	cfg.Evaluators["risk"] = def
	assert.Equal(t, []string{"OVERRIDE_KEY"}, RequiredEvaluatorEnvVars(t.Context(), cfg, environment.NewNoEnvProvider()))
	def.BypassModelsGateway = true
	cfg.Evaluators["risk"] = def
	assert.Equal(t, []string{"OVERRIDE_KEY"}, RequiredEvaluatorEnvVars(t.Context(), cfg, environment.NewNoEnvProvider(), options.WithGateway("https://gateway.example.com")))
	require.ErrorContains(t, CheckRequiredEnvVars(t.Context(), cfg, "https://gateway.example.com", environment.NewNoEnvProvider()), "OVERRIDE_KEY")
}

func TestEvaluatorHookSchemaEventRestrictions(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(schemaFile)
	require.NoError(t, err)
	schema, err := gojsonschema.NewSchema(gojsonschema.NewBytesLoader(data))
	require.NoError(t, err)
	hook := map[string]any{
		"type": "evaluator", "evaluator": "risk",
		"evaluator_policy": map[string]any{"decisions": map[string]string{"true": "ask"}, "min_probability": 0.9, "fallback": "ask"},
	}
	for _, event := range []string{"tool_guard", "pre_tool_use", "permission_request", "session_start", "prompt_file_guard", "skill_content_guard"} {
		t.Run(event, func(t *testing.T) {
			t.Parallel()
			var hooks any = []any{map[string]any{"hooks": []any{hook}}}
			if event == "session_start" || event == "prompt_file_guard" || event == "skill_content_guard" {
				hooks = []any{hook}
			}
			cfg := map[string]any{"agents": map[string]any{"root": map[string]any{"model": "openai/gpt-5-mini", "hooks": map[string]any{event: hooks}}}}
			result, err := schema.Validate(gojsonschema.NewGoLoader(cfg))
			require.NoError(t, err)
			assert.Equal(t, event == "tool_guard", result.Valid(), "%v", result.Errors())
		})
	}
}

func TestEvaluatorSchemaRejectsInvalidDefinitions(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(schemaFile)
	require.NoError(t, err)
	schema, err := gojsonschema.NewSchema(gojsonschema.NewBytesLoader(data))
	require.NoError(t, err)
	for _, definition := range []string{
		`{"provider":"typesafe","model":"jev","type":"choice","instructions":"Assess"}`,
		`{"provider":"typesafe","model":"jev","type":"boolean","instructions":"Assess","choices":{"a":"","b":""}}`,
		`{"provider":"typesafe","model":"jev","type":"score","instructions":"Assess","levels":["Only"]}`,
	} {
		var def any
		require.NoError(t, json.Unmarshal([]byte(definition), &def))
		result, err := schema.Validate(gojsonschema.NewGoLoader(map[string]any{"evaluators": map[string]any{"test": def}}))
		require.NoError(t, err)
		assert.False(t, result.Valid(), definition)
	}
}

func TestGoogleEvaluatorCredentialsMatchGoogleModels(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		tokenKey string
		env      map[string]string
		want     []string
	}{
		{name: "nothing set", want: []string{"GOOGLE_API_KEY"}},
		{name: "google key", env: map[string]string{"GOOGLE_API_KEY": "x"}, want: []string{"GOOGLE_API_KEY"}},
		{name: "gemini key", env: map[string]string{"GEMINI_API_KEY": "x"}, want: []string{"GEMINI_API_KEY"}},
		{name: "blank google falls back to gemini", env: map[string]string{"GOOGLE_API_KEY": " ", "GEMINI_API_KEY": "x"}, want: []string{"GEMINI_API_KEY"}},
		{name: "explicit gemini key", tokenKey: "GEMINI_API_KEY", env: map[string]string{"GOOGLE_API_KEY": "x"}, want: []string{"GEMINI_API_KEY"}},
		{name: "explicit google key accepts gemini", tokenKey: "GOOGLE_API_KEY", env: map[string]string{"GEMINI_API_KEY": "x"}, want: []string{"GEMINI_API_KEY"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &latest.Config{
				Evaluators: map[string]latest.EvaluatorConfig{"risk": {Provider: "google", Model: "gemini-decision-1", Type: "boolean", Instructions: "Assess risk", TokenKey: tt.tokenKey}},
				Agents:     latest.Agents{{Name: "root", Model: "openai/gpt-5-mini"}},
			}
			MergeAgentHooks(cfg, &latest.HooksConfig{ToolGuard: latest.HookMatcherConfigs{{Hooks: latest.HookDefinitions{{
				Type: "evaluator", Evaluator: "risk", EvaluatorPolicy: &latest.EvaluatorPolicy{
					Decisions: map[string]string{"true": "ask"}, MinProbability: 0.9, Fallback: "ask",
				},
			}}}}})
			require.NoError(t, cfg.Validate())
			env := environment.NewMapEnvProvider(tt.env)
			assert.Equal(t, tt.want, RequiredEvaluatorEnvVars(t.Context(), cfg, env))
			assert.Empty(t, RequiredEvaluatorEnvVars(t.Context(), cfg, env, options.WithGateway("https://gateway.example.com")))

			err := CheckRequiredEnvVars(t.Context(), cfg, "", environment.NewMapEnvProvider(mapsMerge(tt.env, "OPENAI_API_KEY")))
			switch {
			case len(tt.env) == 0:
				var missing *environment.RequiredEnvError
				require.ErrorAs(t, err, &missing)
				assert.Equal(t, []string{"GOOGLE_API_KEY"}, missing.Missing)
			case tt.tokenKey == "GEMINI_API_KEY":
				require.ErrorContains(t, err, "GEMINI_API_KEY")
			default:
				require.NoError(t, err)
			}
		})
	}
}

func TestGoogleEvaluatorPreflightRejectsBlankKeys(t *testing.T) {
	t.Parallel()
	cfg := &latest.Config{
		Evaluators: map[string]latest.EvaluatorConfig{"risk": {Provider: "google", Model: "gemini-decision-1", Type: "boolean", Instructions: "Assess risk"}},
		Agents:     latest.Agents{{Name: "root", Model: "openai/gpt-5-mini"}},
	}
	MergeAgentHooks(cfg, &latest.HooksConfig{ToolGuard: latest.HookMatcherConfigs{{Hooks: latest.HookDefinitions{{
		Type: "evaluator", Evaluator: "risk", EvaluatorPolicy: &latest.EvaluatorPolicy{
			Decisions: map[string]string{"true": "ask"}, MinProbability: 0.9, Fallback: "ask",
		},
	}}}}})
	require.NoError(t, cfg.Validate())

	for _, env := range []map[string]string{
		{"GOOGLE_API_KEY": " "},
		{"GOOGLE_API_KEY": " ", "GEMINI_API_KEY": "\t"},
	} {
		err := CheckRequiredEnvVars(t.Context(), cfg, "", environment.NewMapEnvProvider(mapsMerge(env, "OPENAI_API_KEY")))
		var missing *environment.RequiredEnvError
		require.ErrorAs(t, err, &missing, env)
		assert.Equal(t, []string{"GOOGLE_API_KEY"}, missing.Missing)
	}
}

func mapsMerge(env map[string]string, extra string) map[string]string {
	merged := map[string]string{extra: "test"}
	maps.Copy(merged, env)
	return merged
}
