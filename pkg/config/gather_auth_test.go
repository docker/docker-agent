package config

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
)

func TestGatherEnvVarsForModels_WIFAuth(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		cfg         *latest.Config
		wantPresent []string
		wantAbsent  []string
	}{
		{
			name: "model-level WIF skips ANTHROPIC_API_KEY and surfaces env source",
			cfg: &latest.Config{
				Agents: []latest.AgentConfig{{Name: "a", Model: "claude"}},
				Models: map[string]latest.ModelConfig{
					"claude": {
						Provider: "anthropic",
						Model:    "claude-x",
						Auth: &latest.AuthConfig{
							Type: latest.AuthTypeWorkloadIdentityFederation,
							Federation: &latest.FederationAuthConfig{
								FederationRuleID: "fdrl_abc",
								OrganizationID:   "org",
								IdentityToken: &latest.IdentityTokenSourceConfig{
									Env: "OIDC_ID_TOKEN",
								},
							},
						},
					},
				},
			},
			wantPresent: []string{"OIDC_ID_TOKEN"},
			wantAbsent:  []string{"ANTHROPIC_API_KEY"},
		},
		{
			name: "URL source with header expansion surfaces ${VAR} references",
			cfg: &latest.Config{
				Agents: []latest.AgentConfig{{Name: "a", Model: "claude"}},
				Models: map[string]latest.ModelConfig{
					"claude": {
						Provider: "anthropic",
						Model:    "claude-x",
						Auth: &latest.AuthConfig{
							Type: latest.AuthTypeWorkloadIdentityFederation,
							Federation: &latest.FederationAuthConfig{
								FederationRuleID: "fdrl_abc",
								OrganizationID:   "org",
								IdentityToken: &latest.IdentityTokenSourceConfig{
									URL:           "${ACTIONS_ID_TOKEN_REQUEST_URL}&audience=https://api.anthropic.com",
									Headers:       map[string]string{"Authorization": "bearer ${ACTIONS_ID_TOKEN_REQUEST_TOKEN}"},
									ResponseField: "value",
								},
							},
						},
					},
				},
			},
			wantPresent: []string{"ACTIONS_ID_TOKEN_REQUEST_URL", "ACTIONS_ID_TOKEN_REQUEST_TOKEN"},
			wantAbsent:  []string{"ANTHROPIC_API_KEY"},
		},
		{
			name: "URL source with header expansion surfaces ${env.VAR} references",
			cfg: &latest.Config{
				Agents: []latest.AgentConfig{{Name: "a", Model: "claude"}},
				Models: map[string]latest.ModelConfig{
					"claude": {
						Provider: "anthropic",
						Model:    "claude-x",
						Auth: &latest.AuthConfig{
							Type: latest.AuthTypeWorkloadIdentityFederation,
							Federation: &latest.FederationAuthConfig{
								FederationRuleID: "fdrl_abc",
								OrganizationID:   "org",
								IdentityToken: &latest.IdentityTokenSourceConfig{
									URL:           "${env.ACTIONS_ID_TOKEN_REQUEST_URL}&audience=https://api.anthropic.com",
									Headers:       map[string]string{"Authorization": "bearer ${env.ACTIONS_ID_TOKEN_REQUEST_TOKEN}"},
									ResponseField: "value",
								},
							},
						},
					},
				},
			},
			wantPresent: []string{"ACTIONS_ID_TOKEN_REQUEST_URL", "ACTIONS_ID_TOKEN_REQUEST_TOKEN"},
			wantAbsent:  []string{"ANTHROPIC_API_KEY", "env.ACTIONS_ID_TOKEN_REQUEST_URL", "env.ACTIONS_ID_TOKEN_REQUEST_TOKEN"},
		},
		{
			name: "provider-level WIF is inherited by models that don't override",
			cfg: &latest.Config{
				Agents: []latest.AgentConfig{{Name: "a", Model: "claude"}},
				Providers: map[string]latest.ProviderConfig{
					"claude": {
						Provider: "anthropic",
						Auth: &latest.AuthConfig{
							Type: latest.AuthTypeWorkloadIdentityFederation,
							Federation: &latest.FederationAuthConfig{
								FederationRuleID: "fdrl_abc",
								OrganizationID:   "org",
								IdentityToken: &latest.IdentityTokenSourceConfig{
									File: "/var/run/secrets/anthropic/token",
								},
							},
						},
					},
				},
				Models: map[string]latest.ModelConfig{
					"claude": {Provider: "claude", Model: "claude-x"},
				},
			},
			wantAbsent: []string{"ANTHROPIC_API_KEY"},
		},
		{
			name: "file source has no env var dependency",
			cfg: &latest.Config{
				Agents: []latest.AgentConfig{{Name: "a", Model: "claude"}},
				Models: map[string]latest.ModelConfig{
					"claude": {
						Provider: "anthropic",
						Model:    "claude-x",
						Auth: &latest.AuthConfig{
							Type: latest.AuthTypeWorkloadIdentityFederation,
							Federation: &latest.FederationAuthConfig{
								FederationRuleID: "fdrl_abc",
								OrganizationID:   "org",
								IdentityToken: &latest.IdentityTokenSourceConfig{
									File: "/tmp/token",
								},
							},
						},
					},
				},
			},
			wantAbsent: []string{"ANTHROPIC_API_KEY"},
		},
		{
			name: "no auth still requires ANTHROPIC_API_KEY",
			cfg: &latest.Config{
				Agents: []latest.AgentConfig{{Name: "a", Model: "claude"}},
				Models: map[string]latest.ModelConfig{
					"claude": {Provider: "anthropic", Model: "claude-x"},
				},
			},
			wantPresent: []string{"ANTHROPIC_API_KEY"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GatherEnvVarsForModels(t.Context(), tt.cfg, environment.NewNoEnvProvider())
			for _, want := range tt.wantPresent {
				assert.Contains(t, got, want, "expected %q in %v", want, got)
			}
			for _, absent := range tt.wantAbsent {
				assert.NotContains(t, got, absent, "did not expect %q in %v", absent, got)
			}
		})
	}
}

func TestDeferredChatGPTAuthRequiresExplicitTokenKeys(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, modelKey, providerKey, requiredKey string
	}{
		{name: "stored login"},
		{name: "canonical stored login key", providerKey: "CHATGPT_OAUTH_TOKEN"},
		{name: "model key", modelKey: "MODEL_TOKEN", providerKey: "PROVIDER_TOKEN", requiredKey: "MODEL_TOKEN"},
		{name: "inherited key", providerKey: "PROVIDER_TOKEN", requiredKey: "PROVIDER_TOKEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := &latest.Config{
				Agents: []latest.AgentConfig{{Name: "agent", Model: "chat"}},
				Models: map[string]latest.ModelConfig{
					"chat": {Provider: "custom", Model: "gpt-5.2", TokenKey: tc.modelKey, BaseURL: "https://chatgpt.com/backend-api/codex"},
				},
				Providers: map[string]latest.ProviderConfig{
					"custom": {Provider: "chatgpt", TokenKey: tc.providerKey},
				},
			}
			required := gatherEnvVarsForModels(t.Context(), cfg, "", environment.NewNoEnvProvider(), true).names
			if tc.requiredKey == "" {
				assert.Empty(t, required)
			} else {
				assert.Equal(t, map[string]bool{tc.requiredKey: true}, required)
			}
		})
	}
}
