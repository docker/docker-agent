package strategy

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestFormatASTContext(t *testing.T) {
	t.Parallel()
	metadata := map[string]string{
		"symbol_name":        "Init",
		"symbol_kind":        "method",
		"signature":          "func (p *chatPage) Init() tea.Cmd",
		"doc":                "Init prepares the chat page.",
		"package":            "chat",
		"additional_symbols": "InitSidebar",
		"custom_note":        "requires session state",
	}

	formatted := formatASTContext(metadata)
	if formatted == "" {
		t.Fatalf("expected formatted AST context but got empty string")
	}

	if !strings.Contains(formatted, "AST context:") {
		t.Fatalf("expected prefix 'AST context:' in %q", formatted)
	}

	if !strings.Contains(formatted, "- Symbol: Init") {
		t.Fatalf("expected symbol line in %q", formatted)
	}

	if !strings.Contains(formatted, "- Custom Note: requires session state") {
		t.Fatalf("expected custom key to be humanized in %q", formatted)
	}

	if got := formatASTContext(nil); got != "" {
		t.Fatalf("expected empty string for nil metadata, got %q", got)
	}
}

func TestCalculateSemanticUsageCostContextTier(t *testing.T) {
	t.Parallel()

	store := modelsdev.NewDatabaseStore(&modelsdev.Database{Providers: map[string]modelsdev.Provider{
		"test": {Models: map[string]modelsdev.Model{
			"model": {Cost: &modelsdev.Cost{
				Input: 1, Output: 2, CacheRead: 0.1, CacheWrite: 1.25,
				Tiers: []modelsdev.CostTier{{
					Rates: modelsdev.Rates{Input: 3, Output: 4, CacheRead: 0.3, CacheWrite: 3.75},
					Tier:  modelsdev.TierSpec{Type: "context", Size: 200_000},
				}},
			}},
		}},
	}})
	usage := &chat.Usage{InputTokens: 100_000, CachedInputTokens: 50_000, CacheWriteTokens: 50_000, OutputTokens: 1_000}
	id := modelsdev.NewID("test", "model")
	assert.InDelta(t, (100_000+50_000*0.1+50_000*1.25+1_000*2)/1e6,
		calculateSemanticUsageCost(t.Context(), store, id, usage), 1e-9)
	usage.CacheWriteTokens++
	assert.InDelta(t, (100_000*3+50_000*0.3+50_001*3.75+1_000*4)/1e6,
		calculateSemanticUsageCost(t.Context(), store, id, usage), 1e-9)
}

func TestCalculateSemanticUsageCostDoesNotDoubleCountReasoningTokens(t *testing.T) {
	t.Parallel()

	store := modelsdev.NewDatabaseStore(&modelsdev.Database{Providers: map[string]modelsdev.Provider{
		"test": {Models: map[string]modelsdev.Model{
			"model": {Cost: &modelsdev.Cost{
				Input: 1, Output: 2, CacheRead: 0.1, CacheWrite: 1.25,
			}},
		}},
	}})
	usage := &chat.Usage{
		InputTokens:       100,
		CachedInputTokens: 20,
		CacheWriteTokens:  10,
		OutputTokens:      50,
		ReasoningTokens:   40,
	}
	id := modelsdev.NewID("test", "model")
	want := (100*1 + 20*0.1 + 10*1.25 + 50*2) / 1e6
	assert.InDelta(t, want, calculateSemanticUsageCost(t.Context(), store, id, usage), 1e-9)
}

type fakeSemanticStream struct {
	sent  bool
	usage *chat.Usage
}

func (s *fakeSemanticStream) Recv() (chat.MessageStreamResponse, error) {
	if s.sent {
		return chat.MessageStreamResponse{}, io.EOF
	}
	s.sent = true
	return chat.MessageStreamResponse{
		Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: "summary"}}},
		Usage:   s.usage,
	}, nil
}

func (s *fakeSemanticStream) Close() {}

type fakeSemanticChatProvider struct {
	id    modelsdev.ID
	usage *chat.Usage
}

func (p *fakeSemanticChatProvider) ID() modelsdev.ID        { return p.id }
func (p *fakeSemanticChatProvider) BaseConfig() base.Config { return base.Config{} }
func (p *fakeSemanticChatProvider) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	return &fakeSemanticStream{usage: p.usage}, nil
}

func TestSemanticEmbeddingsUsageDoesNotDoubleCountReasoningTokens(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	docPath := filepath.Join(tmpDir, "doc.go")
	require.NoError(t, os.WriteFile(docPath, []byte("package main\nfunc main() {}\n"), 0o600))

	modelsStore := modelsdev.NewDatabaseStore(&modelsdev.Database{Providers: map[string]modelsdev.Provider{
		"test": {Models: map[string]modelsdev.Model{
			"chat-model": {Cost: &modelsdev.Cost{
				Input: 1, Output: 2, CacheRead: 0.1, CacheWrite: 1.25,
			}},
		}},
	}})

	chatUsage := &chat.Usage{
		InputTokens:       100,
		CachedInputTokens: 20,
		CacheWriteTokens:  10,
		OutputTokens:      50,
		ReasoningTokens:   40,
	}

	registry := provider.NewRegistry(map[string]provider.Factory{
		"test": func(_ context.Context, cfg *latest.ModelConfig, _ environment.Provider, _ ...options.Opt) (provider.Provider, error) {
			if cfg.Model == "chat-model" {
				return &fakeSemanticChatProvider{
					id:    modelsdev.NewID("test", "chat-model"),
					usage: chatUsage,
				}, nil
			}
			return &fakeEmbeddingProvider{failFirst: 0}, nil
		},
	})
	runConfig := &config.RuntimeConfig{
		EnvProviderOverride:    environment.NewMapEnvProvider(nil),
		ModelsDevStoreOverride: modelsStore,
		ProviderRegistry:       registry,
	}

	buildCtx := BuildContext{
		RAGName:       "test",
		ParentDir:     tmpDir,
		Env:           runConfig.EnvProvider(),
		RuntimeConfig: runConfig,
		Models: map[string]latest.ModelConfig{
			"embed": {Provider: "test", Model: "fake-embed"},
			"chat":  {Provider: "test", Model: "chat-model"},
		},
	}

	var dbCfg latest.RAGDatabaseConfig
	require.NoError(t, dbCfg.UnmarshalYAML(func(v any) error {
		*(v.(*string)) = filepath.Join(tmpDir, "semantic.db")
		return nil
	}))

	cfg, err := NewSemanticEmbeddingsFromConfig(t.Context(), latest.RAGStrategyConfig{
		Type:     "semantic-embeddings",
		Database: dbCfg,
		Params: map[string]any{
			"embedding_model":   "embed",
			"chat_model":        "chat",
			"vector_dimensions": 2,
		},
	}, buildCtx, nil)
	require.NoError(t, err)
	defer func() { _ = cfg.Strategy.Close() }()

	store, ok := cfg.Strategy.(*VectorStore)
	require.True(t, ok)

	require.NoError(t, store.Initialize(t.Context(), []string{docPath}, cfg.Chunking))

	tokens, cost := store.GetIndexingUsage()
	// 100 input + 20 cached + 10 cache write + 50 output (includes 40 reasoning) + 1 embedding token = 181.
	assert.Equal(t, int64(181), tokens)
	wantCost := (100*1 + 20*0.1 + 10*1.25 + 50*2) / 1e6
	assert.InDelta(t, wantCost, cost, 1e-9)
}
