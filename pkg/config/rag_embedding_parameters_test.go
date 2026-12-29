package config

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/hcl"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/config/legacy"
)

func TestRAGStrategyConfig_Unmarshal_EmbeddingPositiveIntegers(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, token string
		wantError   bool
		want        string
	}{
		{name: "omitted"},
		{name: "null", token: "null"},
		{name: "positive", token: "1", want: "1"},
		{name: "max", token: strconv.Itoa(math.MaxInt), want: strconv.Itoa(math.MaxInt)},
		{name: "zero", token: "0", wantError: true},
		{name: "negative", token: "-1", wantError: true},
		{name: "fraction", token: "2.5", wantError: true},
		{name: "rounded to safe integer", token: "1.0000000000000001", want: "1"},
		{name: "whole decimal", token: "1.0", want: "1"},
		{name: "scientific", token: "1.0e+0", want: "1"},
		{name: "large decimal rounds out of int range", token: fmt.Sprintf("%d.0", math.MaxInt), wantError: strconv.IntSize == 64, want: strconv.Itoa(math.MaxInt)},
		{name: "quoted number", token: `"1"`, wantError: true},
		{name: "boolean", token: "true", wantError: true},
		{name: "overflow", token: "18446744073709551615", wantError: true},
	}
	for _, strategyType := range []string{"chunked-embeddings", "semantic-embeddings"} {
		for _, field := range []string{"embedding_batch_size", "max_embedding_concurrency", "max_indexing_concurrency"} {
			for _, format := range []string{"yaml", "json"} {
				for _, tt := range tests {
					t.Run(fmt.Sprintf("%s/%s/%s/%s", strategyType, field, format, tt.name), func(t *testing.T) {
						t.Parallel()
						var data string
						if format == "yaml" {
							data = fmt.Sprintf("type: %s\nthreshold: 0.25\n", strategyType)
							if tt.token != "" {
								data += fmt.Sprintf("%s: %s\n", field, tt.token)
							}
						} else {
							data = fmt.Sprintf(`{"type":%q,"threshold":0.25`, strategyType)
							if tt.token != "" {
								data += fmt.Sprintf(",%q:%s", field, tt.token)
							}
							data += "}"
						}
						var strategy latest.RAGStrategyConfig
						var err error
						if format == "yaml" {
							err = yaml.Unmarshal([]byte(data), &strategy)
						} else {
							err = json.Unmarshal([]byte(data), &strategy)
						}
						if tt.wantError {
							require.ErrorContains(t, err, field)
							return
						}
						require.NoError(t, err)
						require.InEpsilon(t, 0.25, strategy.Params["threshold"], 0.001)
						if tt.want == "" {
							require.Nil(t, strategy.Params[field])
							if tt.token == "" {
								require.NotContains(t, strategy.Params, field)
							}
						} else {
							require.Equal(t, tt.want, fmt.Sprint(strategy.Params[field]))
						}
						encoded, err := json.Marshal(strategy)
						require.NoError(t, err)
						var restored latest.RAGStrategyConfig
						require.NoError(t, json.Unmarshal(encoded, &restored))
						require.Equal(t, fmt.Sprint(strategy.Params[field]), fmt.Sprint(restored.Params[field]))
						require.InEpsilon(t, 0.25, restored.Params["threshold"], 0.001)
					})
				}
			}
		}
	}
	// An unrelated strategy's extension params are not consumed by either embedding strategy.
	if strconv.IntSize == 64 {
		var strategy latest.RAGStrategyConfig
		require.NoError(t, json.Unmarshal([]byte(`{"type":"chunked-embeddings","embedding_batch_size":9007199254740993}`), &strategy))
		require.Equal(t, "9007199254740993", fmt.Sprint(strategy.Params["embedding_batch_size"]))
	}
	var strategy latest.RAGStrategyConfig
	require.NoError(t, yaml.Unmarshal([]byte("type: bm25\nmax_indexing_concurrency: 0\n"), &strategy))
	require.Equal(t, "0", fmt.Sprint(strategy.Params["max_indexing_concurrency"]))
}

func TestLoad_RAGEmbeddingPositiveIntegers(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"", `version: "15"` + "\n"} {
		for _, field := range []string{"embedding_batch_size", "max_embedding_concurrency", "max_indexing_concurrency"} {
			for _, value := range []string{"0", "-1", "2.5", "1", strconv.Itoa(math.MaxInt), "18446744073709551615"} {
				t.Run(fmt.Sprintf("%s%s/%s", version, field, value), func(t *testing.T) {
					t.Parallel()
					input := version + fmt.Sprintf(`agents:
  root:
    model: openai/gpt-4o
    toolsets:
      - type: rag
        rag_config:
          docs: [./docs]
          strategies:
            - type: chunked-embeddings
              embedding_model: openai/text-embedding-3-small
              vector_dimensions: 1536
              %s: %s
`, field, value)
					cfg, err := Load(t.Context(), NewBytesSource("config.yaml", []byte(input)), WithVersions(legacy.Register))
					if value != "1" && value != strconv.Itoa(math.MaxInt) {
						require.ErrorContains(t, err, field)
						return
					}
					require.NoError(t, err)
					require.Equal(t, value, fmt.Sprint(cfg.Agents[0].Toolsets[0].RAGConfig.Strategies[0].Params[field]))
				})
			}
		}
	}
}

func TestValidate_RAGEmbeddingPositiveIntegers(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		value any
		bad   bool
	}{
		{"unset", nil, false}, {"int", 3, false}, {"int64", int64(3), false}, {"uint64", uint64(3), false}, {"integral float64", float64(3), false}, {"zero", 0, true}, {"negative int64", int64(-1), true}, {"float fraction", 0.5, true}, {"float overflow", math.Ldexp(1, 63), true}, {"overflow", uint64(math.MaxUint64), true}, {"string", "3", true}, {"bool", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := latest.Config{RAG: map[string]latest.RAGToolset{"docs": {Toolset: latest.Toolset{Type: "rag", RAGConfig: &latest.RAGConfig{Strategies: []latest.RAGStrategyConfig{{Type: "chunked-embeddings", Params: map[string]any{"max_indexing_concurrency": tt.value}}}}}}}}
			err := cfg.Validate()
			if tt.bad {
				require.ErrorContains(t, err, "max_indexing_concurrency")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestLoad_RAGEmbeddingPositiveIntegers_ReusableDefinitions(t *testing.T) {
	t.Parallel()
	for _, header := range []string{"rag:\n  docs:\n", "toolsets:\n  docs:\n    type: rag\n    rag_config:\n"} {
		t.Run(header, func(t *testing.T) {
			t.Parallel()
			indent := "    "
			if header[0] == 't' {
				indent = "      "
			}
			for _, v := range []string{"0", "1"} {
				input := "agents:\n  root:\n    model: openai/gpt-4o\n" + header + indent + "docs: [./docs]\n" + indent + "strategies:\n" + indent + "  - type: semantic-embeddings\n" + indent + "    max_embedding_concurrency: " + v + "\n"
				_, err := Load(t.Context(), NewBytesSource("config.yaml", []byte(input)))
				if v == "0" {
					require.ErrorContains(t, err, "max_embedding_concurrency")
				} else {
					require.NoError(t, err)
				}
			}
		})
	}
}

func TestRAGEmbeddingIntegerTokens(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, input, want string
		bad               bool
	}{
		{"JSON exponent", `{"type":"chunked-embeddings","embedding_batch_size":1e0}`, "1", false},
		{"YAML tagged float", "type: chunked-embeddings\nembedding_batch_size: !!float 1.0\n", "1", false},
		{"YAML underscore", "type: chunked-embeddings\nembedding_batch_size: 1_000.0\n", "1000", false},
		{"YAML anchor", "type: chunked-embeddings\nvalue: &v 1.0000000000000001\nembedding_batch_size: *v\n", "1", false},
		{"YAML merge", "type: chunked-embeddings\nbase: &v {embedding_batch_size: 1.0}\n<<: *v\n", "1", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var cfg latest.RAGStrategyConfig
			var err error
			if tt.name == "JSON exponent" {
				err = json.Unmarshal([]byte(tt.input), &cfg)
			} else {
				err = yaml.Unmarshal([]byte(tt.input), &cfg)
			}
			if tt.bad {
				require.ErrorContains(t, err, "embedding_batch_size")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, fmt.Sprint(cfg.Params["embedding_batch_size"]))
		})
	}
}

func TestLoad_RAGEmbeddingHCL(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		token string
		bad   bool
	}{{"1", false}, {"1.0", false}, {"1e0", false}, {"0", true}, {"2.5", true}, {"-1", true}} {
		t.Run(tt.token, func(t *testing.T) {
			t.Parallel()
			h := fmt.Sprintf(`agent "root" {
 model = "openai/gpt-4o"
 toolsets = [{ type="rag", rag_config={ docs=["./docs"], strategies=[{ type="chunked-embeddings", embedding_batch_size=%s }] } }]
}`, tt.token)
			_, err := Load(t.Context(), hcl.NewSource(NewBytesSource("config.hcl", []byte(h))))
			if tt.bad {
				require.ErrorContains(t, err, "embedding_batch_size")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestLoad_RAGEmbeddingDecodedValueParity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		token string
		want  string
		bad   bool
	}{{"1.0", "1", false}, {"1.0000000000000001", "1", false}, {"2.5", "", true}, {"0", "", true}, {".inf", "", true}, {".nan", "", true}} {
		t.Run(tc.token, func(t *testing.T) {
			t.Parallel()
			input := fmt.Sprintf(`agents:
  root:
    model: openai/gpt-4o
    toolsets:
      - type: rag
        rag_config:
          docs: [./docs]
          strategies:
            - type: chunked-embeddings
              embedding_batch_size: %s
`, tc.token)
			cfg, loadErr := Load(t.Context(), NewBytesSource("config.yaml", []byte(input)))
			var direct latest.RAGStrategyConfig
			directErr := yaml.Unmarshal([]byte("type: chunked-embeddings\nembedding_batch_size: "+tc.token+"\n"), &direct)
			if tc.bad {
				require.Error(t, loadErr)
				require.ErrorContains(t, directErr, "embedding_batch_size")
				return
			}
			require.NoError(t, loadErr)
			require.NoError(t, directErr)
			require.Equal(t, tc.want, fmt.Sprint(cfg.Agents[0].Toolsets[0].RAGConfig.Strategies[0].Params["embedding_batch_size"]))
			require.Equal(t, tc.want, fmt.Sprint(direct.Params["embedding_batch_size"]))
		})
	}
}

func TestRAGEmbeddingJSONPreservesSafeDecodedTypes(t *testing.T) {
	t.Parallel()
	var cfg latest.RAGStrategyConfig
	require.NoError(t, json.Unmarshal([]byte(`{"type":"chunked-embeddings","embedding_batch_size":50,"max_embedding_concurrency":3,"max_indexing_concurrency":1.0}`), &cfg))
	require.Equal(t, map[string]any{"embedding_batch_size": float64(50), "max_embedding_concurrency": float64(3), "max_indexing_concurrency": float64(1)}, cfg.Params)
}
