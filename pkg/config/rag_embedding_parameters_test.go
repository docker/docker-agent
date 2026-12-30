package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/hcl"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/config/legacy"
	"github.com/docker/docker-agent/pkg/config/types"
)

// Compare the effective integer, not a float64's formatting or YAML's
// choice of concrete numeric type.
func requireEmbeddingInt(t *testing.T, want int, value any) {
	t.Helper()
	switch n := value.(type) {
	case int:
		require.Equal(t, want, n)
	case int64:
		require.Equal(t, int64(want), n)
	case uint64:
		require.Equal(t, uint64(want), n)
	case float64:
		require.True(t, n >= 1 && n < math.Ldexp(1, strconv.IntSize-1) && math.Trunc(n) == n)
		require.Equal(t, want, int(n))
	default:
		t.Fatalf("unexpected parameter type: %T", n)
	}
}

func requireEmbeddingIntString(t *testing.T, want string, value any) {
	t.Helper()
	n, err := strconv.Atoi(want)
	require.NoError(t, err)
	requireEmbeddingInt(t, n, value)
}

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
		{name: "rounded to safe integer", token: "1.0000000000000001", wantError: true},
		{name: "whole decimal", token: "1.0", want: "1"},
		{name: "scientific", token: "1.0e+0", want: "1"},
		{name: "large decimal", token: fmt.Sprintf("%d.0", math.MaxInt), want: strconv.Itoa(math.MaxInt)},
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
							requireEmbeddingIntString(t, tt.want, strategy.Params[field])
						}
						encoded, err := json.Marshal(strategy)
						require.NoError(t, err)
						var restored latest.RAGStrategyConfig
						require.NoError(t, json.Unmarshal(encoded, &restored))
						if tt.want == "" {
							require.Nil(t, restored.Params[field])
						} else {
							requireEmbeddingIntString(t, tt.want, restored.Params[field])
						}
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
					requireEmbeddingIntString(t, value, cfg.Agents[0].Toolsets[0].RAGConfig.Strategies[0].Params[field])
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
		{"YAML fractional anchor", "type: chunked-embeddings\nvalue: &v 1.0000000000000001\nembedding_batch_size: *v\n", "1", false},
		{"YAML whole-number anchor", "type: chunked-embeddings\nvalue: &v 1.0\nembedding_batch_size: *v\n", "1", false},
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
			requireEmbeddingIntString(t, tt.want, cfg.Params["embedding_batch_size"])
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
	}{{"1.0", "1", false}, {"1.0000000000000001", "", true}, {"2.5", "", true}, {"0", "", true}, {".inf", "", true}, {".nan", "", true}} {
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
			requireEmbeddingIntString(t, tc.want, cfg.Agents[0].Toolsets[0].RAGConfig.Strategies[0].Params["embedding_batch_size"])
			requireEmbeddingIntString(t, tc.want, direct.Params["embedding_batch_size"])
		})
	}
}

func TestRAGEmbeddingJSONPreservesSafeDecodedTypes(t *testing.T) {
	t.Parallel()
	var cfg latest.RAGStrategyConfig
	require.NoError(t, json.Unmarshal([]byte(`{"type":"chunked-embeddings","embedding_batch_size":50,"max_embedding_concurrency":3,"max_indexing_concurrency":1.0}`), &cfg))
	require.Equal(t, map[string]any{"embedding_batch_size": float64(50), "max_embedding_concurrency": float64(3), "max_indexing_concurrency": float64(1)}, cfg.Params)
}

func TestRAGEmbeddingJSONExactIntegers(t *testing.T) {
	t.Parallel()
	maxToken := strconv.Itoa(math.MaxInt)
	type testCase struct {
		token string
		want  int
	}
	tests := []testCase{
		{"0.99999999999999999", 0},
		{"1.0000000000000001", 0},
		{"10000000000000000001e-19", 0},
		{"1e-999999999999999999999", 0},
		{"1e999999999999999999999", 0},
		{"0e999999999999999999999", 0},
		{"-1.0e0", 0},
		{"0.0", 0},
		{"true", 0},
		{"\"1\"", 0},
		{"[]", 0},
		{"{}", 0},
		{"1.000", 1},
		{"10e-1", 1},
		{"0.001e+3", 1},
		{"120.00e-1", 12},
		{"1e+00000000000000000000000000000000000003", 1000},
		{maxToken + ".0", math.MaxInt},
		{maxToken + "0e-1", math.MaxInt},
		{maxToken + ".1", 0},
		{strconv.FormatUint(uint64(math.MaxInt)+1, 10) + ".0", 0},
	}
	if strconv.IntSize == 64 {
		v, err := strconv.Atoi("1000000000000000128")
		require.NoError(t, err)
		tests = append(tests, testCase{"1000000000000000128.0", v})
	}
	for _, strategyType := range []string{"chunked-embeddings", "semantic-embeddings"} {
		for _, field := range []string{"embedding_batch_size", "max_embedding_concurrency", "max_indexing_concurrency"} {
			for _, tt := range tests {
				t.Run(strategyType+"/"+field+"/"+tt.token, func(t *testing.T) {
					t.Parallel()
					var cfg latest.Config
					input := fmt.Sprintf(`{"agents":[{"name":"root","model":"openai/gpt-4o","toolsets":[{"type":"rag","rag_config":{"docs":["./docs"],"strategies":[{"type":%q,%q:%s,"threshold":0.25}]}}]}]}`, strategyType, field, tt.token)
					err := json.Unmarshal([]byte(input), &cfg)
					if tt.want == 0 {
						require.Error(t, err)
						return
					}
					require.NoError(t, err)
					require.NoError(t, cfg.Validate())
					check := func(config latest.Config) {
						params := config.Agents[0].Toolsets[0].RAGConfig.Strategies[0].Params
						require.IsType(t, float64(0), params["threshold"])
						require.InEpsilon(t, 0.25, params["threshold"], 0.001)
						requireEmbeddingInt(t, tt.want, params[field])
					}
					check(cfg)
					var restored latest.Config
					require.NoError(t, types.TryCloneThroughJSON(cfg, &restored))
					check(restored)
				})
			}
		}
	}
}

func TestRAGEmbeddingJSONLongCompensatedExponent(t *testing.T) {
	t.Parallel()
	var cfg latest.RAGStrategyConfig
	token := "1" + strings.Repeat("0", 100000) + "e-100000"
	input := `{"type":"chunked-embeddings","embedding_batch_size":` + token + "}"
	require.NoError(t, json.Unmarshal([]byte(input), &cfg))
	require.Equal(t, map[string]any{"embedding_batch_size": float64(1)}, cfg.Params)
}

func TestRAGEmbeddingJSONDuplicateAndCaseSensitiveKeys(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  map[string]any
	}{
		{"last integer wins", `{"type":"chunked-embeddings","embedding_batch_size":0.99999999999999999,"embedding_batch_size":2}`, map[string]any{"embedding_batch_size": float64(2)}},
		{"last fraction rejected", `{"type":"chunked-embeddings","embedding_batch_size":2,"embedding_batch_size":0.99999999999999999}`, nil},
		{"last embedding type validates", `{"type":"bm25","type":"chunked-embeddings","embedding_batch_size":0.99999999999999999}`, nil},
		{"last non-embedding type does not validate", `{"type":"chunked-embeddings","type":"bm25","embedding_batch_size":0.99999999999999999}`, map[string]any{"embedding_batch_size": float64(1)}},
		{"case-sensitive key", `{"type":"chunked-embeddings","EMBEDDING_BATCH_SIZE":0.99999999999999999,"embedding_batch_size":2}`, map[string]any{"EMBEDDING_BATCH_SIZE": float64(1), "embedding_batch_size": float64(2)}},
		{"overwritten ordinary overflow still errors", `{"type":"chunked-embeddings","threshold":1e999999,"threshold":0.25,"embedding_batch_size":1}`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var cfg latest.RAGStrategyConfig
			err := json.Unmarshal([]byte(tt.input), &cfg)
			if tt.want == nil {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, cfg.Params)
		})
	}
}

func TestLoad_RAGEmbeddingExactNumericTokens(t *testing.T) {
	t.Parallel()
	tests := []struct {
		token string
		want  int
	}{
		{"0.99999999999999999", 0},
		{"1.0000000000000001", 0},
		{"1.000e+0", 1},
		{"10e-1", 1},
		{"1e999999999999999999999", 0},
		{"1e-999999999999999999999", 0},
		{strconv.Itoa(math.MaxInt) + ".0", math.MaxInt},
		{strconv.Itoa(math.MaxInt) + "0e-1", math.MaxInt},
		{strconv.Itoa(math.MaxInt) + ".1", 0},
	}
	for _, tt := range tests {
		for _, format := range []string{"yaml", "json"} {
			t.Run(format+"/"+tt.token, func(t *testing.T) {
				t.Parallel()
				var input string
				if format == "json" {
					input = fmt.Sprintf(`{"agents":{"root":{"model":"openai/gpt-4o","toolsets":[{"type":"rag","rag_config":{"docs":["./docs"],"strategies":[{"type":"chunked-embeddings","embedding_batch_size":%s}]}}]}}}`, tt.token)
				} else {
					input = fmt.Sprintf(`agents:
  root:
    model: openai/gpt-4o
    toolsets:
      - type: rag
        rag_config:
          docs: [./docs]
          strategies:
            - type: chunked-embeddings
              embedding_batch_size: %s
`, tt.token)
				}
				cfg, err := Load(t.Context(), NewBytesSource("config."+format, []byte(input)))
				if tt.want == 0 {
					require.ErrorContains(t, err, "embedding_batch_size")
					return
				}
				require.NoError(t, err)
				v := cfg.Agents[0].Toolsets[0].RAGConfig.Strategies[0].Params["embedding_batch_size"]
				requireEmbeddingInt(t, tt.want, v)
			})
		}
	}
}

func TestRAGEmbeddingYAMLAnchorsKeepDecodedValues(t *testing.T) {
	t.Parallel()
	input := `strategies:
  - type: chunked-embeddings
    embedding_batch_size: &batch 1.0
  - type: bm25
    k1: *batch
`
	var cfg latest.RAGConfig
	require.NoError(t, yaml.Unmarshal([]byte(input), &cfg))
	require.Equal(t, map[string]any{"embedding_batch_size": float64(1)}, cfg.Strategies[0].Params)
	require.Equal(t, map[string]any{"k1": float64(1)}, cfg.Strategies[1].Params)
}

func TestRAGEmbeddingYAMLScalarSpellings(t *testing.T) {
	t.Parallel()
	tests := []struct{ token, want string }{
		{"!!float 1_000.0", "1000"},
		{"!!float \"0x1p0\"", "1"},
		{"!!float 0x10", "16"},
		{"+01.0", "1"},
		{".100e1", "1"},
		{"1.0_0", "1"},
		{"!!int 1.0", "1"},
		{"!!float \"1.0000000000000001\"", ""},
		{"!!float \"++1\"", ""},
		{"!!float \"1__0.0\"", ""},
		{"!!int 1.0000000000000001", ""},
		{"\"1.0\"", ""},
		{"'1.0'", ""},
	}
	for _, tt := range tests {
		t.Run(tt.token, func(t *testing.T) {
			t.Parallel()
			var cfg latest.RAGStrategyConfig
			err := yaml.Unmarshal([]byte("type: chunked-embeddings\nembedding_batch_size: "+tt.token+"\n"), &cfg)
			if tt.want == "" {
				require.ErrorContains(t, err, "embedding_batch_size")
				return
			}
			require.NoError(t, err)
			requireEmbeddingIntString(t, tt.want, cfg.Params["embedding_batch_size"])
		})
	}
}

func TestRAGEmbeddingLargeDecodedIntegerRoundTrips(t *testing.T) {
	t.Parallel()
	if strconv.IntSize != 64 {
		t.Skip("large exactly representable integers are only valid on 64-bit")
	}
	for _, token := range []string{"9007199254740994", "1000000000000000128", "9223372036854774784"} {
		want, err := strconv.Atoi(token)
		require.NoError(t, err)
		for _, format := range []string{"yaml", "json"} {
			t.Run(format+"/"+token, func(t *testing.T) {
				t.Parallel()
				src := latest.RAGStrategyConfig{Type: "chunked-embeddings", Params: map[string]any{"embedding_batch_size": float64(want), "threshold": float64(0.25)}}
				var dst latest.RAGStrategyConfig
				if format == "json" {
					require.NoError(t, types.TryCloneThroughJSON(src, &dst))
				} else {
					b, err := yaml.Marshal(src)
					require.NoError(t, err)
					require.NoError(t, yaml.Unmarshal(b, &dst))
				}
				requireEmbeddingIntString(t, token, dst.Params["embedding_batch_size"])
				require.IsType(t, float64(0), src.Params["embedding_batch_size"])
				require.InEpsilon(t, 0.25, dst.Params["threshold"], 0.001)
			})
		}
	}
}

func TestLoad_RAGEmbeddingLargeDecodedIntegerTransforms(t *testing.T) {
	t.Parallel()
	if strconv.IntSize != 64 {
		t.Skip("large exactly representable integers are only valid on 64-bit")
	}
	for _, token := range []string{"9007199254740994", "1000000000000000128", "9223372036854774784"} {
		for _, tc := range []struct {
			name, prefix, suffix string
			opts                 []LoadOption
		}{
			{"latest with flavor", "", "flavors:\n  chosen:\n    agents:\n      root:\n        instruction: hi\n", []LoadOption{WithFlavors("chosen")}},
			{"v15", "version: \"15\"\n", "", []LoadOption{WithVersions(legacy.Register)}},
		} {
			t.Run(tc.name+"/"+token, func(t *testing.T) {
				t.Parallel()
				input := tc.prefix + fmt.Sprintf(`agents:
  root:
    model: openai/gpt-4o
    toolsets:
      - type: rag
        rag_config:
          docs: [./docs]
          strategies:
            - type: chunked-embeddings
              embedding_batch_size: %s.0
`, token) + tc.suffix
				cfg, err := Load(t.Context(), NewBytesSource("config.yaml", []byte(input)), tc.opts...)
				require.NoError(t, err)
				requireEmbeddingIntString(t, token, cfg.Agents[0].Toolsets[0].RAGConfig.Strategies[0].Params["embedding_batch_size"])
			})
		}
	}
}

func TestLoad_RAGEmbeddingInlineAliasAndInstructionList(t *testing.T) {
	t.Parallel()
	input := `agents:
  root:
    model: openai/gpt-4o
    instruction: [first, second]
    toolsets:
      - type: rag
        rag_config:
          docs: [./docs]
          strategies:
            - &base
              type: chunked-embeddings
              embedding_batch_size: &batch 1.0
            - <<: *base
              embedding_batch_size: 2.0
            - type: bm25
              k1: *batch
`
	cfg, err := Load(t.Context(), NewBytesSource("config.yaml", []byte(input)))
	require.NoError(t, err)
	require.Equal(t, "first\n\nsecond", cfg.Agents[0].Instruction)
	strategies := cfg.Agents[0].Toolsets[0].RAGConfig.Strategies
	require.Equal(t, "1", fmt.Sprint(strategies[0].Params["embedding_batch_size"]))
	require.Equal(t, "2", fmt.Sprint(strategies[1].Params["embedding_batch_size"]))
	require.Equal(t, "1", fmt.Sprint(strategies[2].Params["k1"]))
}

func TestLoad_RAGEmbeddingReboundAliasOrder(t *testing.T) {
	t.Parallel()
	input := `agents:
  seed:
    model: openai/gpt-4o
    toolsets:
      - type: rag
        rag_config:
          docs: [./docs]
          strategies:
            - type: bm25
              k1: &reused 1.0
  root:
    model: openai/gpt-4o
    toolsets:
      - type: rag
        rag_config:
          docs: [./docs]
          strategies:
            - type: chunked-embeddings
              embedding_batch_size: *reused
  last:
    model: openai/gpt-4o
    toolsets:
      - type: rag
        rag_config:
          docs: [./docs]
          strategies:
            - type: bm25
              k1: &reused 2.0
`
	cfg, err := Load(t.Context(), NewBytesSource("config.yaml", []byte(input)))
	require.NoError(t, err)
	require.Equal(t, "root", cfg.Agents[1].Name)
	require.Equal(t, "1", fmt.Sprint(cfg.Agents[1].Toolsets[0].RAGConfig.Strategies[0].Params["embedding_batch_size"]))
	require.Equal(t, "2", fmt.Sprint(cfg.Agents[2].Toolsets[0].RAGConfig.Strategies[0].Params["k1"]))
}

func TestRAGEmbeddingYAMLQuotedMergeKeyIsOrdinaryParameter(t *testing.T) {
	t.Parallel()
	var cfg latest.RAGStrategyConfig
	input := "type: chunked-embeddings\nembedding_batch_size: 0.99999999999999999\n\"<<\": ordinary\n"
	require.ErrorContains(t, yaml.Unmarshal([]byte(input), &cfg), "embedding_batch_size")
}

func TestRAGEmbeddingYAMLUnrelatedLiteralMerge(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ token, want string }{
		{"0.99999999999999999", ""},
		{strconv.Itoa(math.MaxInt) + ".0", strconv.Itoa(math.MaxInt)},
	} {
		for _, mergeFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mergeFirst=%t", tc.token, mergeFirst), func(t *testing.T) {
				t.Parallel()
				integer := "embedding_batch_size: " + tc.token + "\n"
				merge := "<<: {threshold: 0.4}\n"
				if mergeFirst {
					integer, merge = merge, integer
				}
				input := "type: chunked-embeddings\n" + integer + merge
				var cfg latest.RAGStrategyConfig
				err := yaml.Unmarshal([]byte(input), &cfg)
				if tc.want == "" {
					require.ErrorContains(t, err, "embedding_batch_size")
					return
				}
				require.NoError(t, err)
				requireEmbeddingIntString(t, tc.want, cfg.Params["embedding_batch_size"])
			})
		}
	}
}

// The public callback is also used by YAML decoders without goccy's AST hook.
func TestRAGEmbeddingYAMLGenericDecoderCallback(t *testing.T) {
	t.Parallel()
	var cfg latest.RAGStrategyConfig
	err := cfg.UnmarshalYAML(func(dst any) error {
		raw, ok := dst.(*map[string]any)
		if !ok {
			return errors.New("decoder supports only generic mappings")
		}
		*raw = map[string]any{"type": "chunked-embeddings", "embedding_batch_size": float64(3)}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"embedding_batch_size": float64(3)}, cfg.Params)
}

func TestRAGEmbeddingYAMLExplicitAndTaggedKeys(t *testing.T) {
	t.Parallel()
	maxToken := strconv.Itoa(math.MaxInt)
	tests := []struct{ name, fields, want string }{
		{"explicit key max", "? embedding_batch_size\n: " + maxToken + ".0\n", maxToken},
		{"tagged key max", "!!str embedding_batch_size: " + maxToken + ".0\n", maxToken},
		{"explicit key fractional", "? embedding_batch_size\n: 0.99999999999999999\n", ""},
		{"explicit key merge override", "embedding_batch_size: 0.99999999999999999\n<<:\n  ? embedding_batch_size\n  : 1\n", "1"},
		{"tagged key merge override", "embedding_batch_size: 0.99999999999999999\n<<:\n  !!str embedding_batch_size: 1\n", "1"},
	}
	for _, tt := range tests {
		for _, direct := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/direct=%t", tt.name, direct), func(t *testing.T) {
				t.Parallel()
				input := "type: chunked-embeddings\n" + tt.fields
				var cfg latest.RAGStrategyConfig
				var err error
				if direct {
					err = yaml.Unmarshal([]byte(input), &cfg)
				} else {
					source := `agents:
  root:
    model: openai/gpt-4o
    toolsets:
      - type: rag
        rag_config:
          docs: [./docs]
          strategies:
            - ` + strings.ReplaceAll(strings.TrimSuffix(input, "\n"), "\n", "\n              ") + "\n"
					loaded, loadErr := Load(t.Context(), NewBytesSource("config.yaml", []byte(source)))
					err = loadErr
					if err == nil {
						cfg = loaded.Agents[0].Toolsets[0].RAGConfig.Strategies[0]
					}
				}
				if tt.want == "" {
					require.ErrorContains(t, err, "embedding_batch_size")
					return
				}
				require.NoError(t, err)
				requireEmbeddingIntString(t, tt.want, cfg.Params["embedding_batch_size"])
			})
		}
	}
}
