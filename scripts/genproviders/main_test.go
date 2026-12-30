package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/model/provider/catalog"
)

func TestFormatCredentials(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		provider catalog.Provider
		want     string
	}{
		{
			name:     "single token env var",
			provider: catalog.Provider{Name: "openai", TokenEnvVars: []string{"OPENAI_API_KEY"}},
			want:     "`OPENAI_API_KEY`",
		},
		{
			name:     "multiple token env vars",
			provider: catalog.Provider{Name: "google", TokenEnvVars: []string{"GOOGLE_API_KEY", "GEMINI_API_KEY"}},
			want:     "`GOOGLE_API_KEY` or `GEMINI_API_KEY`",
		},
		{
			name: "base URL template vars",
			provider: catalog.Provider{
				Name:         "cloudflare-ai-gateway",
				TokenEnvVars: []string{"CLOUDFLARE_API_TOKEN"},
				BaseURL:      "https://gateway.ai.cloudflare.com/v1/${CLOUDFLARE_ACCOUNT_ID}/${CLOUDFLARE_GATEWAY_ID}/compat",
			},
			want: "`CLOUDFLARE_API_TOKEN` + `CLOUDFLARE_ACCOUNT_ID` + `CLOUDFLARE_GATEWAY_ID`",
		},
		{
			name: "base URL lowercase and env-prefixed vars",
			provider: catalog.Provider{
				Name:         "custom-endpoint",
				TokenEnvVars: []string{"CUSTOM_API_KEY"},
				BaseURL:      "https://api.example.com/${account_id}/${env.REGION}/${account_id}/v1",
			},
			want: "`CUSTOM_API_KEY` + `account_id` + `REGION`",
		},
		{
			name: "requires configuration appends base_url",
			provider: catalog.Provider{
				Name:                  "azure",
				TokenEnvVars:          []string{"AZURE_API_KEY"},
				RequiresConfiguration: true,
			},
			want: "`AZURE_API_KEY` + `base_url`",
		},
		{
			name: "docs_credentials overrides hint and token env vars",
			provider: catalog.Provider{
				Name:            "amazon-bedrock",
				TokenEnvVars:    []string{"AWS_BEARER_TOKEN_BEDROCK"},
				Hint:            "AWS_ACCESS_KEY_ID (or AWS_PROFILE, AWS_ROLE_ARN, AWS_BEARER_TOKEN_BEDROCK)",
				DocsCredentials: "`AWS_BEARER_TOKEN_BEDROCK` or the standard AWS credentials chain",
			},
			want: "`AWS_BEARER_TOKEN_BEDROCK` or the standard AWS credentials chain",
		},
		{
			name: "hint overrides token env vars",
			provider: catalog.Provider{
				Name:         "chatgpt",
				TokenEnvVars: []string{"CHATGPT_OAUTH_TOKEN"},
				Hint:         "sign in with your ChatGPT account: `docker agent setup`",
			},
			want: "sign in with your ChatGPT account: `docker agent setup`",
		},
		{
			name:     "no token env vars is local",
			provider: catalog.Provider{Name: "dmr"},
			want:     "None (local)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, formatCredentials(tt.provider))
		})
	}
}

func TestRenderTable(t *testing.T) {
	t.Parallel()

	docsDir := t.TempDir()
	for _, slug := range []string{"openai", "bedrock", "mistral"} {
		dir := filepath.Join(docsDir, slug)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "index.md"), []byte("---\ntitle: test\n---\n"), 0o644))
	}

	providers := []catalog.Provider{
		{Name: "zeta", TokenEnvVars: []string{"ZETA_API_KEY"}},
		{Name: "amazon-bedrock", DisplayName: "AWS Bedrock", DocsSlug: "bedrock", Hint: "AWS credentials"},
		{Name: "mistral", DisplayName: "Mistral", TokenEnvVars: []string{"MISTRAL_API_KEY"}},
		{Name: "openai", DisplayName: "OpenAI", TokenEnvVars: []string{"OPENAI_API_KEY"}},
		{Name: "airub", TokenEnvVars: []string{"AIRUB_API_KEY"}},
	}

	got, err := renderTable(providers, docsDir)
	require.NoError(t, err)

	want := "" +
		"| Provider | Alias | API Key / Env Variable |\n" +
		"| --- | --- | --- |\n" +
		"| [OpenAI](../openai/index.md) | `openai` | `OPENAI_API_KEY` |\n" +
		"| [AWS Bedrock](../bedrock/index.md) | `amazon-bedrock` | AWS credentials |\n" +
		"| airub | `airub` | `AIRUB_API_KEY` |\n" +
		"| [Mistral](../mistral/index.md) | `mistral` | `MISTRAL_API_KEY` |\n" +
		"| zeta | `zeta` | `ZETA_API_KEY` |\n"

	assert.Equal(t, want, got)
}

func TestRenderTableInvalidDocsSlug(t *testing.T) {
	t.Parallel()

	_, err := renderTable([]catalog.Provider{
		{Name: "broken", DisplayName: "Broken", DocsSlug: "missing-dir", TokenEnvVars: []string{"BROKEN_KEY"}},
	}, t.TempDir())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing-dir")
}

func TestUpdateOverview(t *testing.T) {
	t.Parallel()

	initial := "Header\n\n" + beginMarker + "\n\nold content\n\n" + endMarker + "\n\nFooter\n"
	table := "| Provider | Alias | API Key / Env Variable |\n| --- | --- | --- |\n| OpenAI | `openai` | `OPENAI_API_KEY` |\n"

	updated, err := updateOverview(initial, table)
	require.NoError(t, err)

	expected := "Header\n\n" + beginMarker + "\n\n" +
		"| Provider | Alias | API Key / Env Variable |\n| --- | --- | --- |\n| OpenAI | `openai` | `OPENAI_API_KEY` |\n\n" +
		endMarker + "\n\nFooter\n"
	assert.Equal(t, expected, updated)

	// Running a second time is idempotent.
	second, err := updateOverview(updated, table)
	require.NoError(t, err)
	assert.Equal(t, updated, second)
}

func TestUpdateOverviewMissingMarkers(t *testing.T) {
	t.Parallel()

	_, err := updateOverview("no markers here", "| a |")
	require.Error(t, err)
	assert.Contains(t, err.Error(), beginMarker)

	_, err = updateOverview(beginMarker+"\nno end", "| a |")
	require.Error(t, err)
	assert.Contains(t, err.Error(), endMarker)
}
