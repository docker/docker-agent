package bedrock

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/catalog"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/modelsdev/embedded"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestConvertMessages_UserText(t *testing.T) {
	t.Parallel()

	msgs := []chat.Message{{
		Role:    chat.MessageRoleUser,
		Content: "Hello, world!",
	}}

	bedrockMsgs, system := convertMessages(t.Context(), msgs, modelsdev.ID{}, modelsdev.NewDatabaseStore(&modelsdev.Database{}), nil, false, false)

	require.Len(t, bedrockMsgs, 1)
	assert.Empty(t, system)
	assert.Equal(t, types.ConversationRoleUser, bedrockMsgs[0].Role)
	require.Len(t, bedrockMsgs[0].Content, 1)

	textBlock, ok := bedrockMsgs[0].Content[0].(*types.ContentBlockMemberText)
	require.True(t, ok)
	assert.Equal(t, "Hello, world!", textBlock.Value)
}

func TestConvertMessages_SystemExtraction(t *testing.T) {
	t.Parallel()

	msgs := []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "Be helpful"},
		{Role: chat.MessageRoleUser, Content: "Hi"},
	}

	bedrockMsgs, system := convertMessages(t.Context(), msgs, modelsdev.ID{}, modelsdev.NewDatabaseStore(&modelsdev.Database{}), nil, false, false)

	require.Len(t, bedrockMsgs, 1) // Only user message
	require.Len(t, system, 1)      // System extracted

	systemBlock, ok := system[0].(*types.SystemContentBlockMemberText)
	require.True(t, ok)
	assert.Equal(t, "Be helpful", systemBlock.Value)
}

func TestConvertMessages_AssistantWithToolCalls(t *testing.T) {
	t.Parallel()

	msgs := []chat.Message{{
		Role: chat.MessageRoleAssistant,
		ToolCalls: []tools.ToolCall{{
			ID:   "tool-1",
			Type: "function",
			Function: tools.FunctionCall{
				Name:      "get_weather",
				Arguments: `{"location":"NYC"}`,
			},
		}},
	}}

	bedrockMsgs, _ := convertMessages(t.Context(), msgs, modelsdev.ID{}, modelsdev.NewDatabaseStore(&modelsdev.Database{}), nil, false, false)

	require.Len(t, bedrockMsgs, 1)
	require.Len(t, bedrockMsgs[0].Content, 1)

	// Verify tool use block
	toolUse, ok := bedrockMsgs[0].Content[0].(*types.ContentBlockMemberToolUse)
	require.True(t, ok)
	assert.Equal(t, "tool-1", *toolUse.Value.ToolUseId)
	assert.Equal(t, "get_weather", *toolUse.Value.Name)
	assert.Equal(t, map[string]any{"location": "NYC"}, decodeRequestFields(t, toolUse.Value.Input))
}

func TestConvertMessages_ToolResult(t *testing.T) {
	t.Parallel()

	msgs := []chat.Message{{
		Role:       chat.MessageRoleTool,
		ToolCallID: "tool-1",
		Content:    "Weather is sunny",
	}}

	bedrockMsgs, _ := convertMessages(t.Context(), msgs, modelsdev.ID{}, modelsdev.NewDatabaseStore(&modelsdev.Database{}), nil, false, false)

	require.Len(t, bedrockMsgs, 1)
	assert.Equal(t, types.ConversationRoleUser, bedrockMsgs[0].Role)

	// Verify tool result block
	toolResult, ok := bedrockMsgs[0].Content[0].(*types.ContentBlockMemberToolResult)
	require.True(t, ok)
	assert.Equal(t, "tool-1", *toolResult.Value.ToolUseId)
}

func TestConvertMessages_EmptyContent(t *testing.T) {
	t.Parallel()

	// Whitespace-only messages are filtered by session.normalizeMessageContent
	// before they reach the provider converter, so the converter itself no longer
	// needs to guard against them. This test documents that the converter passes
	// them through as-is (empty content blocks); it is the session layer's job
	// to ensure such messages never arrive here.
	msgs := []chat.Message{
		{Role: chat.MessageRoleUser, Content: ""},
		{Role: chat.MessageRoleUser, Content: "   "},
	}

	bedrockMsgs, _ := convertMessages(t.Context(), msgs, modelsdev.ID{}, modelsdev.NewDatabaseStore(&modelsdev.Database{}), nil, false, false)
	// Both messages now produce user turns with empty or whitespace content blocks.
	assert.Len(t, bedrockMsgs, 2)
}

func TestConvertToolConfig(t *testing.T) {
	t.Parallel()

	requestTools := []tools.Tool{{
		Name:        "test_tool",
		Description: "A test tool",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"arg1": map[string]any{"type": "string"},
			},
		},
	}}

	config := convertToolConfig(requestTools, false)

	require.NotNil(t, config)
	require.Len(t, config.Tools, 1)

	toolSpec, ok := config.Tools[0].(*types.ToolMemberToolSpec)
	require.True(t, ok)
	assert.Equal(t, "test_tool", *toolSpec.Value.Name)
	assert.Equal(t, "A test tool", *toolSpec.Value.Description)
}

func TestConvertToolConfig_Empty(t *testing.T) {
	t.Parallel()

	config := convertToolConfig(nil, false)
	assert.Nil(t, config)

	config = convertToolConfig([]tools.Tool{}, false)
	assert.Nil(t, config)
}

func TestGetProviderOpt(t *testing.T) {
	t.Parallel()

	opts := map[string]any{
		"region":   "us-west-2",
		"role_arn": "arn:aws:iam::123:role/Test",
		"number":   42,
	}

	assert.Equal(t, "us-west-2", getProviderOpt[string](opts, "region"))
	assert.Empty(t, getProviderOpt[string](opts, "nonexistent"))
	assert.Empty(t, getProviderOpt[string](nil, "region"))
	assert.Equal(t, 42, getProviderOpt[int](opts, "number"))
}

func TestConvertMessages_MultiContent(t *testing.T) {
	t.Parallel()

	msgs := []chat.Message{{
		Role: chat.MessageRoleUser,
		MultiContent: []chat.MessagePart{
			{Type: chat.MessagePartTypeText, Text: "First part"},
			{Type: chat.MessagePartTypeText, Text: "Second part"},
		},
	}}

	bedrockMsgs, _ := convertMessages(t.Context(), msgs, modelsdev.ID{}, modelsdev.NewDatabaseStore(&modelsdev.Database{}), nil, false, false)

	require.Len(t, bedrockMsgs, 1)
	require.Len(t, bedrockMsgs[0].Content, 2)
}

func TestConvertMessages_ConsecutiveToolResults(t *testing.T) {
	t.Parallel()

	// Simulates scenario where assistant calls multiple tools and gets multiple results
	msgs := []chat.Message{
		{Role: chat.MessageRoleUser, Content: "Do two things"},
		{
			Role: chat.MessageRoleAssistant,
			ToolCalls: []tools.ToolCall{
				{ID: "tool-1", Function: tools.FunctionCall{Name: "action1", Arguments: "{}"}},
				{ID: "tool-2", Function: tools.FunctionCall{Name: "action2", Arguments: "{}"}},
			},
		},
		{Role: chat.MessageRoleTool, ToolCallID: "tool-1", Content: "Result 1"},
		{Role: chat.MessageRoleTool, ToolCallID: "tool-2", Content: "Result 2"},
		{Role: chat.MessageRoleUser, Content: "Continue"},
	}

	bedrockMsgs, _ := convertMessages(t.Context(), msgs, modelsdev.ID{}, modelsdev.NewDatabaseStore(&modelsdev.Database{}), nil, false, false)

	// Expect: user, assistant, user (grouped tool results), user
	require.Len(t, bedrockMsgs, 4)

	// First message: user text
	assert.Equal(t, types.ConversationRoleUser, bedrockMsgs[0].Role)

	// Second message: assistant with tool calls
	assert.Equal(t, types.ConversationRoleAssistant, bedrockMsgs[1].Role)
	require.Len(t, bedrockMsgs[1].Content, 2) // Two tool use blocks

	// Third message: user with GROUPED tool results (critical fix!)
	assert.Equal(t, types.ConversationRoleUser, bedrockMsgs[2].Role)
	require.Len(t, bedrockMsgs[2].Content, 2) // Both tool results in single message

	// Verify both tool results are present
	toolResult1, ok := bedrockMsgs[2].Content[0].(*types.ContentBlockMemberToolResult)
	require.True(t, ok)
	assert.Equal(t, "tool-1", *toolResult1.Value.ToolUseId)

	toolResult2, ok := bedrockMsgs[2].Content[1].(*types.ContentBlockMemberToolResult)
	require.True(t, ok)
	assert.Equal(t, "tool-2", *toolResult2.Value.ToolUseId)

	// Fourth message: user text
	assert.Equal(t, types.ConversationRoleUser, bedrockMsgs[3].Role)
}

// The bearer token replaces SigV4: the SDK's bearer scheme sets the header
// and no signature is computed. Requests are intercepted at the transport.
func TestNewClient_BearerTokenRequest(t *testing.T) {
	t.Parallel()

	var got *http.Request
	cfg := &latest.ModelConfig{
		Provider:     "amazon-bedrock",
		Model:        "anthropic.claude-v2",
		TokenKey:     "BEDROCK_TOKEN",
		ProviderOpts: map[string]any{"region": "eu-west-1"},
	}
	client, err := NewClient(t.Context(), cfg, environment.NewMapEnvProvider(map[string]string{"BEDROCK_TOKEN": "test-api-key-12345"}),
		options.WithHTTPTransportWrapper(func(http.RoundTripper) http.RoundTripper {
			return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				got = req
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"message":"denied"}`)),
					Request:    req,
				}, nil
			})
		}))
	require.NoError(t, err)

	_, err = client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}}, nil)
	require.Error(t, err)
	require.NotNil(t, got, "request must reach the transport")
	assert.Equal(t, "bedrock-runtime.eu-west-1.amazonaws.com", got.URL.Host)
	assert.Equal(t, "Bearer test-api-key-12345", got.Header.Get("Authorization"))
	assert.Empty(t, got.Header.Get("X-Amz-Date"), "no SigV4 signing")
}

// Sequential on purpose: it swaps the default logger. A model hook's request
// can hold a hidden tool input, and Bedrock's error can quote it.
func TestCreateChatCompletionStream_ContentCaptureOffLogsTheErrorTypeAlone(t *testing.T) {
	const hiddenInput = "plain-sensitive-value-4821"
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	cfg := &latest.ModelConfig{Provider: "amazon-bedrock", Model: "anthropic.claude-v2", ProviderOpts: map[string]any{"region": "eu-west-1"}}
	client, err := NewClient(t.Context(), cfg, environment.NewMapEnvProvider(map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "test-token"}),
		options.WithHTTPTransportWrapper(func(http.RoundTripper) http.RoundTripper {
			return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{"Content-Type": []string{"application/json"}, "X-Amzn-Errortype": []string{"ValidationException"}},
					Body:       io.NopCloser(strings.NewReader(`{"message":"bad text: ` + hiddenInput + `"}`)), Request: req,
				}, nil
			})
		}))
	require.NoError(t, err)

	for _, off := range []bool{true, false} {
		logs.Reset()
		ctx := t.Context()
		if off {
			ctx = genai.WithoutContentCapture(ctx)
		}
		_, err := client.CreateChatCompletionStream(ctx, []chat.Message{{Role: chat.MessageRoleUser, Content: "review " + hiddenInput}}, nil)
		require.ErrorContains(t, err, hiddenInput, "the provider error quotes the request")

		logged := logs.String()
		assert.Contains(t, logged, "Bedrock ConverseStream failed")
		if off {
			assert.NotContains(t, logged, hiddenInput)
		} else {
			assert.Contains(t, logged, hiddenInput)
		}
	}
}

func TestNewClient_EndpointResolution(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, baseURL, endpointURL, wantHost string
	}{
		{"catalog default", catalog.Lookup("amazon-bedrock").BaseURL, "", "bedrock-runtime.eu-west-1.amazonaws.com"},
		{"custom base URL", "https://custom.example", "", "custom.example"},
		{"endpoint option wins", "https://custom.example", "https://vpc.example", "vpc.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got *http.Request
			cfg := &latest.ModelConfig{
				Provider: "amazon-bedrock", Model: "anthropic.claude-v2", BaseURL: tc.baseURL,
				ProviderOpts: map[string]any{"region": "eu-west-1", "endpoint_url": tc.endpointURL},
			}
			client, err := NewClient(t.Context(), cfg, environment.NewMapEnvProvider(map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "test-token"}),
				options.WithHTTPTransportWrapper(func(http.RoundTripper) http.RoundTripper {
					return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						got = req
						return &http.Response{
							StatusCode: http.StatusForbidden,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"message":"denied"}`)), Request: req,
						}, nil
					})
				}))
			require.NoError(t, err)
			_, err = client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}}, nil)
			require.Error(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tc.wantHost, got.URL.Host)
		})
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Image URL conversion tests

func TestConvertImageURL_NonDataURL(t *testing.T) {
	t.Parallel()

	imageURL := &chat.MessageImageURL{URL: "https://example.com/image.png"}
	result := convertImageURL(imageURL)
	assert.Nil(t, result)
}

func TestConvertImageURL_InvalidDataURLFormat(t *testing.T) {
	t.Parallel()

	// Missing comma separator
	imageURL := &chat.MessageImageURL{URL: "data:image/pngbase64invaliddata"}
	result := convertImageURL(imageURL)
	assert.Nil(t, result)
}

func TestConvertImageURL_InvalidBase64(t *testing.T) {
	t.Parallel()

	imageURL := &chat.MessageImageURL{URL: "data:image/png;base64,not-valid-base64!!!"}
	result := convertImageURL(imageURL)
	assert.Nil(t, result)
}

func TestConvertImageURL_AllFormats(t *testing.T) {
	t.Parallel()

	validBase64 := base64.StdEncoding.EncodeToString([]byte("fake image data"))

	testCases := []struct {
		name           string
		mimeType       string
		expectedFormat types.ImageFormat
	}{
		{"JPEG", "image/jpeg", types.ImageFormatJpeg},
		{"PNG", "image/png", types.ImageFormatPng},
		{"GIF", "image/gif", types.ImageFormatGif},
		{"WebP", "image/webp", types.ImageFormatWebp},
		{"Unknown defaults to JPEG", "image/bmp", types.ImageFormatJpeg},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			imageURL := &chat.MessageImageURL{
				URL: "data:" + tc.mimeType + ";base64," + validBase64,
			}
			result := convertImageURL(imageURL)
			require.NotNil(t, result)

			imageBlock, ok := result.(*types.ContentBlockMemberImage)
			require.True(t, ok)
			assert.Equal(t, tc.expectedFormat, imageBlock.Value.Format)
		})
	}
}

func TestConvertImageURL_ValidImage(t *testing.T) {
	t.Parallel()

	// Create a valid base64-encoded "image"
	imageData := []byte{0x89, 0x50, 0x4E, 0x47} // PNG magic bytes
	validBase64 := base64.StdEncoding.EncodeToString(imageData)

	imageURL := &chat.MessageImageURL{
		URL: "data:image/png;base64," + validBase64,
	}

	result := convertImageURL(imageURL)
	require.NotNil(t, result)

	imageBlock, ok := result.(*types.ContentBlockMemberImage)
	require.True(t, ok)
	assert.Equal(t, types.ImageFormatPng, imageBlock.Value.Format)

	// Verify decoded data matches
	source, ok := imageBlock.Value.Source.(*types.ImageSourceMemberBytes)
	require.True(t, ok)
	assert.Equal(t, imageData, source.Value)
}

// NewClient validation tests

func TestNewClient_NilConfig(t *testing.T) {
	t.Parallel()

	_, err := NewClient(t.Context(), nil, environment.NewNoEnvProvider())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "model configuration is required")
}

func TestNewClient_WrongProvider(t *testing.T) {
	t.Parallel()

	cfg := &latest.ModelConfig{
		Provider: "openai",
		Model:    "gpt-4",
	}
	_, err := NewClient(t.Context(), cfg, environment.NewNoEnvProvider())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "model type must be 'amazon-bedrock'")
}

// Interface compliance assertion
var _ chat.MessageStream = (*streamAdapter)(nil)

// Additional getProviderOpt tests

func TestGetProviderOpt_TypeMismatch(t *testing.T) {
	t.Parallel()

	opts := map[string]any{
		"region": "us-west-2", // string
		"number": 42,          // int
		"float":  3.14,        // float64
		"bool":   true,        // bool
	}

	// Request wrong type - should return zero value
	t.Run("string as int returns zero", func(t *testing.T) {
		t.Parallel()
		result := getProviderOpt[int](opts, "region")
		assert.Equal(t, 0, result)
	})

	t.Run("int as string returns empty", func(t *testing.T) {
		t.Parallel()
		result := getProviderOpt[string](opts, "number")
		assert.Empty(t, result)
	})

	t.Run("bool as string returns empty", func(t *testing.T) {
		t.Parallel()
		result := getProviderOpt[string](opts, "bool")
		assert.Empty(t, result)
	})
}

// buildAWSConfig tests

func TestBuildAWSConfig_DefaultRegion(t *testing.T) {
	t.Parallel()

	cfg := &latest.ModelConfig{
		Provider:     "amazon-bedrock",
		Model:        "anthropic.claude-v2",
		ProviderOpts: map[string]any{},
	}

	env := environment.NewNoEnvProvider()

	awsCfg, err := buildAWSConfig(t.Context(), cfg, env)
	require.NoError(t, err)

	// Default region should be us-east-1
	assert.Equal(t, "us-east-1", awsCfg.Region)
}

func TestBuildAWSConfig_RegionFromProviderOpts(t *testing.T) {
	t.Parallel()

	cfg := &latest.ModelConfig{
		Provider: "amazon-bedrock",
		Model:    "anthropic.claude-v2",
		ProviderOpts: map[string]any{
			"region": "eu-west-1",
		},
	}

	env := environment.NewNoEnvProvider()

	awsCfg, err := buildAWSConfig(t.Context(), cfg, env)
	require.NoError(t, err)

	assert.Equal(t, "eu-west-1", awsCfg.Region)
}

func TestBuildAWSConfig_RegionFromEnv(t *testing.T) {
	t.Parallel()

	cfg := &latest.ModelConfig{
		Provider:     "amazon-bedrock",
		Model:        "anthropic.claude-v2",
		ProviderOpts: map[string]any{},
	}

	env := environment.NewMapEnvProvider(map[string]string{
		"AWS_REGION": "ap-northeast-1",
	})

	awsCfg, err := buildAWSConfig(t.Context(), cfg, env)
	require.NoError(t, err)

	assert.Equal(t, "ap-northeast-1", awsCfg.Region)
}

func TestBuildAWSConfig_ProviderOptsOverridesEnv(t *testing.T) {
	t.Parallel()

	cfg := &latest.ModelConfig{
		Provider: "amazon-bedrock",
		Model:    "anthropic.claude-v2",
		ProviderOpts: map[string]any{
			"region": "eu-central-1",
		},
	}

	env := environment.NewMapEnvProvider(map[string]string{
		"AWS_REGION": "us-west-2",
	})

	awsCfg, err := buildAWSConfig(t.Context(), cfg, env)
	require.NoError(t, err)

	// provider_opts should take precedence
	assert.Equal(t, "eu-central-1", awsCfg.Region)
}

func TestNewClient_WithBearerToken(t *testing.T) {
	t.Parallel()

	cfg := &latest.ModelConfig{
		Provider: "amazon-bedrock",
		Model:    "anthropic.claude-v2",
		TokenKey: "MY_BEDROCK_TOKEN",
		ProviderOpts: map[string]any{
			"region": "us-east-1",
		},
	}

	client, err := NewClient(t.Context(), cfg, environment.NewMapEnvProvider(map[string]string{
		"MY_BEDROCK_TOKEN": "test-bearer-token",
	}))
	require.NoError(t, err)
	require.NotNil(t, client)
}

func TestNewClient_WithBearerTokenFromEnv(t *testing.T) {
	t.Parallel()

	cfg := &latest.ModelConfig{
		Provider: "amazon-bedrock",
		Model:    "anthropic.claude-v2",
		ProviderOpts: map[string]any{
			"region": "us-east-1",
		},
	}

	client, err := NewClient(t.Context(), cfg, environment.NewMapEnvProvider(map[string]string{
		"AWS_BEARER_TOKEN_BEDROCK": "env-bearer-token",
	}))
	require.NoError(t, err)
	require.NotNil(t, client)
}

// Usage tracking tests

func TestDerefInt32(t *testing.T) {
	t.Parallel()

	t.Run("nil returns 0", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, int32(0), derefInt32(nil))
	})

	t.Run("non-nil returns value", func(t *testing.T) {
		t.Parallel()
		val := int32(42)
		assert.Equal(t, int32(42), derefInt32(&val))
	})

	t.Run("zero value returns 0", func(t *testing.T) {
		t.Parallel()
		val := int32(0)
		assert.Equal(t, int32(0), derefInt32(&val))
	})
}

func TestDerefString(t *testing.T) {
	t.Parallel()

	t.Run("nil returns empty", func(t *testing.T) {
		t.Parallel()
		assert.Empty(t, derefString(nil))
	})

	t.Run("non-nil returns value", func(t *testing.T) {
		t.Parallel()
		val := "hello"
		assert.Equal(t, "hello", derefString(&val))
	})
}

func TestBuildAdditionalModelRequestFields_Enabled(t *testing.T) {
	t.Parallel()

	maxTokens := int64(64000)
	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider:  "amazon-bedrock",
				Model:     "global.anthropic.claude-sonnet-4-6",
				MaxTokens: &maxTokens,
				ThinkingBudget: &latest.ThinkingBudget{
					Tokens: 16384,
				},
			},
		},
	}

	result := client.buildAdditionalModelRequestFields()

	require.NotNil(t, result, "expected document for valid thinking_budget")
}

func TestBuildAdditionalModelRequestFields_Nil(t *testing.T) {
	t.Parallel()

	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider:       "amazon-bedrock",
				Model:          "global.anthropic.claude-sonnet-4-6",
				ThinkingBudget: nil, // Not configured
			},
		},
	}

	result := client.buildAdditionalModelRequestFields()

	assert.Nil(t, result, "expected nil when ThinkingBudget is nil")
}

func TestBuildAdditionalModelRequestFields_BelowMinimum(t *testing.T) {
	t.Parallel()

	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider: "amazon-bedrock",
				Model:    "global.anthropic.claude-sonnet-4-6",
				ThinkingBudget: &latest.ThinkingBudget{
					Tokens: 500, // Below 1024 minimum
				},
			},
		},
	}

	result := client.buildAdditionalModelRequestFields()

	assert.Nil(t, result, "expected nil when ThinkingBudget.Tokens < 1024")
}

func TestBuildAdditionalModelRequestFields_ExceedsMaxTokens(t *testing.T) {
	t.Parallel()

	maxTokens := int64(32000)
	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider:  "amazon-bedrock",
				Model:     "global.anthropic.claude-sonnet-4-6",
				MaxTokens: &maxTokens,
				ThinkingBudget: &latest.ThinkingBudget{
					Tokens: 64000, // Exceeds max_tokens
				},
			},
		},
	}

	result := client.buildAdditionalModelRequestFields()

	assert.Nil(t, result, "expected nil when ThinkingBudget.Tokens >= MaxTokens")
}

func TestBuildAdditionalModelRequestFields_NoMaxTokensSet(t *testing.T) {
	t.Parallel()

	// When MaxTokens is nil, we shouldn't validate against it
	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider:  "amazon-bedrock",
				Model:     "global.anthropic.claude-sonnet-4-6",
				MaxTokens: nil, // Not set
				ThinkingBudget: &latest.ThinkingBudget{
					Tokens: 16384,
				},
			},
		},
	}

	result := client.buildAdditionalModelRequestFields()

	require.NotNil(t, result, "expected document when MaxTokens is nil")
}

// decodeRequestFields unmarshals a lazy smithy document back into a map for
// assertions on its contents.
func decodeRequestFields(t *testing.T, doc document.Interface) map[string]any {
	t.Helper()
	raw, err := doc.MarshalSmithyDocument()
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	return fields
}

func bedrockThinkingClient(model string, budget *latest.ThinkingBudget) *Client {
	maxTokens := int64(64000)
	return &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider:       "amazon-bedrock",
				Model:          model,
				MaxTokens:      &maxTokens,
				ThinkingBudget: budget,
			},
		},
	}
}

func TestBuildAdditionalModelRequestFields_Adaptive(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		model      string
		budget     latest.ThinkingBudget
		wantEffort string
	}{
		{
			name:       "explicit adaptive defaults to high",
			model:      "global.anthropic.claude-opus-4-8-20260601-v1:0",
			budget:     latest.ThinkingBudget{Effort: "adaptive"},
			wantEffort: "high",
		},
		{
			name:       "adaptive with explicit effort",
			model:      "global.anthropic.claude-opus-4-8-20260601-v1:0",
			budget:     latest.ThinkingBudget{Effort: "adaptive/low"},
			wantEffort: "low",
		},
		{
			name:       "token budget coerced on adaptive-only model",
			model:      "global.anthropic.claude-opus-4-8-20260601-v1:0",
			budget:     latest.ThinkingBudget{Tokens: 32768},
			wantEffort: "high",
		},
		{
			name:       "effort level coerced on adaptive-only model",
			model:      "anthropic.claude-opus-4-6-v1:0",
			budget:     latest.ThinkingBudget{Effort: "medium"},
			wantEffort: "medium",
		},
		{
			name:       "minimal maps to low on adaptive-only model",
			model:      "global.anthropic.claude-opus-4-8",
			budget:     latest.ThinkingBudget{Effort: "minimal"},
			wantEffort: "low",
		},
		{
			// Explicit adaptive is forwarded as-is even on models that still
			// use token-based thinking; Bedrock rejects it with a clear API
			// error instead of docker-agent silently dropping it.
			name:       "explicit adaptive forwarded on token-thinking model",
			model:      "global.anthropic.claude-sonnet-4-6",
			budget:     latest.ThinkingBudget{Effort: "adaptive"},
			wantEffort: "high",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := bedrockThinkingClient(tc.model, &tc.budget)

			result := client.buildAdditionalModelRequestFields()
			require.NotNil(t, result)

			fields := decodeRequestFields(t, result)
			assert.Equal(t, map[string]any{"type": "adaptive"}, fields["thinking"])
			assert.Equal(t, map[string]any{"effort": tc.wantEffort}, fields["output_config"])
			assert.NotContains(t, fields, "anthropic_beta", "adaptive thinking needs no interleaved beta")
			assert.True(t, client.isThinkingEnabled(), "adaptive thinking must suppress temperature/top_p")
		})
	}
}

func TestBuildAdditionalModelRequestFields_EffortMapsToTokens(t *testing.T) {
	t.Parallel()

	// On models that still support token-based thinking, effort levels map
	// to token budgets instead of adaptive thinking.
	client := bedrockThinkingClient(
		"global.anthropic.claude-sonnet-4-6",
		&latest.ThinkingBudget{Effort: "high"},
	)

	result := client.buildAdditionalModelRequestFields()
	require.NotNil(t, result)

	fields := decodeRequestFields(t, result)
	assert.Equal(t, map[string]any{"type": "enabled", "budget_tokens": float64(16384)}, fields["thinking"])
	assert.NotContains(t, fields, "output_config")
}

func TestBuildAdditionalModelRequestFields_DisabledOnAdaptiveOnlyModel(t *testing.T) {
	t.Parallel()

	// Disabled budgets must stay disabled, never coerced to adaptive.
	for name, budget := range map[string]latest.ThinkingBudget{
		"zero tokens": {Tokens: 0},
		"none":        {Effort: "none"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := bedrockThinkingClient("global.anthropic.claude-opus-4-8", &budget)

			assert.Nil(t, client.buildAdditionalModelRequestFields())
			assert.False(t, client.isThinkingEnabled())
		})
	}
}

func TestBuildAdditionalModelRequestFields_AdaptiveWithInterleavedThinking(t *testing.T) {
	t.Parallel()

	// interleaved_thinking is auto-enabled for Claude thinking budgets, but
	// the token-thinking beta header must not leak into adaptive requests.
	client := bedrockThinkingClient("global.anthropic.claude-opus-4-8", &latest.ThinkingBudget{Effort: "adaptive"})
	client.ModelConfig.ProviderOpts = map[string]any{"interleaved_thinking": true}

	result := client.buildAdditionalModelRequestFields()
	require.NotNil(t, result)

	fields := decodeRequestFields(t, result)
	assert.Equal(t, map[string]any{"type": "adaptive"}, fields["thinking"])
	assert.NotContains(t, fields, "anthropic_beta")
}

func TestBuildInferenceConfig_DisablesTempTopPWhenThinkingEnabled(t *testing.T) {
	t.Parallel()

	temp := 0.7
	topP := 0.9
	maxTokens := int64(64000)

	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider:    "amazon-bedrock",
				Model:       "global.anthropic.claude-sonnet-4-6",
				MaxTokens:   &maxTokens,
				Temperature: &temp,
				TopP:        &topP,
				ThinkingBudget: &latest.ThinkingBudget{
					Tokens: 16384, // Valid thinking budget
				},
			},
		},
	}

	cfg := client.buildInferenceConfig(true)
	assert.Nil(t, cfg.Temperature, "temperature should be nil when thinking is enabled")
	assert.Nil(t, cfg.TopP, "topP should be nil when thinking is enabled")
	assert.NotNil(t, cfg.MaxTokens)
	assert.Equal(t, int32(64000), *cfg.MaxTokens)
}

func TestBuildInferenceConfig_SetsTempTopPWhenThinkingNotConfigured(t *testing.T) {
	t.Parallel()

	temp := 0.7
	topP := 0.9
	maxTokens := int64(64000)

	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider:    "amazon-bedrock",
				Model:       "global.anthropic.claude-sonnet-4-6",
				MaxTokens:   &maxTokens,
				Temperature: &temp,
				TopP:        &topP,
				// No ThinkingBudget set
			},
		},
	}

	cfg := client.buildInferenceConfig(false)

	require.NotNil(t, cfg.Temperature)
	assert.InDelta(t, 0.7, *cfg.Temperature, 0.01)
	require.NotNil(t, cfg.TopP)
	assert.InDelta(t, 0.9, *cfg.TopP, 0.01)
}

func TestBuildAdditionalModelRequestFields_TopKOnlyWithThinkingOff(t *testing.T) {
	t.Parallel()

	for name, budget := range map[string]*latest.ThinkingBudget{
		"thinking off": nil,
		"thinking on":  {Tokens: 16384},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := bedrockThinkingClient("global.anthropic.claude-sonnet-4-6", budget)
			client.ModelConfig.ProviderOpts = map[string]any{"top_k": 5}

			fields := decodeRequestFields(t, client.buildAdditionalModelRequestFields())
			if budget == nil {
				assert.InDelta(t, 5, fields["top_k"], 0)
			} else {
				assert.Contains(t, fields, "thinking")
				assert.NotContains(t, fields, "top_k")
			}
		})
	}
}

func TestBuildInferenceConfig_SetsTempTopPWhenThinkingBudgetInvalid(t *testing.T) {
	t.Parallel()

	temp := 0.7
	topP := 0.9
	maxTokens := int64(64000)

	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider:    "amazon-bedrock",
				Model:       "global.anthropic.claude-sonnet-4-6",
				MaxTokens:   &maxTokens,
				Temperature: &temp,
				TopP:        &topP,
				ThinkingBudget: &latest.ThinkingBudget{
					Tokens: 500, // Below minimum - thinking won't be enabled
				},
			},
		},
	}

	cfg := client.buildInferenceConfig(false) // thinking not enabled (budget below minimum)

	require.NotNil(t, cfg.Temperature)
	assert.InDelta(t, 0.7, *cfg.Temperature, 0.01)
	require.NotNil(t, cfg.TopP)
	assert.InDelta(t, 0.9, *cfg.TopP, 0.01)
}

func TestInterleavedThinkingEnabled_True(t *testing.T) {
	t.Parallel()

	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider: "amazon-bedrock",
				Model:    "anthropic.claude-sonnet-4-20250514-v1:0",
				ProviderOpts: map[string]any{
					"interleaved_thinking": true,
				},
			},
		},
	}

	assert.True(t, client.interleavedThinkingEnabled())
}

func TestInterleavedThinkingEnabled_False(t *testing.T) {
	t.Parallel()

	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider: "amazon-bedrock",
				Model:    "anthropic.claude-sonnet-4-20250514-v1:0",
				ProviderOpts: map[string]any{
					"interleaved_thinking": false,
				},
			},
		},
	}

	assert.False(t, client.interleavedThinkingEnabled())
}

func TestInterleavedThinkingEnabled_NotSet(t *testing.T) {
	t.Parallel()

	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider:     "amazon-bedrock",
				Model:        "anthropic.claude-sonnet-4-20250514-v1:0",
				ProviderOpts: map[string]any{},
			},
		},
	}

	assert.True(t, client.interleavedThinkingEnabled())
}

func TestInterleavedThinkingEnabled_NilProviderOpts(t *testing.T) {
	t.Parallel()

	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider:     "amazon-bedrock",
				Model:        "anthropic.claude-sonnet-4-20250514-v1:0",
				ProviderOpts: nil,
			},
		},
	}

	assert.True(t, client.interleavedThinkingEnabled())
}

func TestBuildAdditionalModelRequestFields_WithInterleavedThinking(t *testing.T) {
	t.Parallel()

	maxTokens := int64(64000)
	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider:  "amazon-bedrock",
				Model:     "anthropic.claude-sonnet-4-20250514-v1:0",
				MaxTokens: &maxTokens,
				ThinkingBudget: &latest.ThinkingBudget{
					Tokens: 16384,
				},
				ProviderOpts: map[string]any{
					"interleaved_thinking": true,
				},
			},
		},
	}

	result := client.buildAdditionalModelRequestFields()

	require.NotNil(t, result, "expected document for valid thinking_budget with interleaved thinking")
	// The document contains anthropic_beta when interleaved thinking is enabled
	// We can't easily inspect the lazy document contents, but we verify it's not nil
}

func TestBuildAdditionalModelRequestFields_WithoutInterleavedThinking(t *testing.T) {
	t.Parallel()

	maxTokens := int64(64000)
	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Provider:  "amazon-bedrock",
				Model:     "anthropic.claude-sonnet-4-20250514-v1:0",
				MaxTokens: &maxTokens,
				ThinkingBudget: &latest.ThinkingBudget{
					Tokens: 16384,
				},
				// No interleaved_thinking in provider_opts
				ProviderOpts: map[string]any{},
			},
		},
	}

	result := client.buildAdditionalModelRequestFields()

	require.NotNil(t, result, "expected document for valid thinking_budget")
	// Without interleaved thinking, no anthropic_beta header should be added
	// Basic thinking still works - this tests backward compatibility
}

func TestConvertAssistantContent_WithThinkingBlocks(t *testing.T) {
	t.Parallel()

	msg := &chat.Message{
		Role:              chat.MessageRoleAssistant,
		Content:           "Here's my answer",
		ReasoningContent:  "Let me think about this...",
		ThinkingSignature: "sig_abc123",
	}

	blocks := convertAssistantContent(msg, false)

	// Should have thinking block first, then text block
	require.Len(t, blocks, 2)

	// First block should be reasoning content
	reasoningBlock, ok := blocks[0].(*types.ContentBlockMemberReasoningContent)
	require.True(t, ok, "first block should be reasoning content")

	// Verify the reasoning content structure
	reasoningText, ok := reasoningBlock.Value.(*types.ReasoningContentBlockMemberReasoningText)
	require.True(t, ok, "reasoning value should be ReasoningText")
	assert.Equal(t, "Let me think about this...", *reasoningText.Value.Text)
	assert.Equal(t, "sig_abc123", *reasoningText.Value.Signature)

	// Second block should be text content
	textBlock, ok := blocks[1].(*types.ContentBlockMemberText)
	require.True(t, ok, "second block should be text content")
	assert.Equal(t, "Here's my answer", textBlock.Value)
}

func TestConvertAssistantContent_WithoutThinkingBlocks(t *testing.T) {
	t.Parallel()

	msg := &chat.Message{
		Role:    chat.MessageRoleAssistant,
		Content: "Here's my answer",
		// No ReasoningContent or ThinkingSignature
	}

	blocks := convertAssistantContent(msg, false)

	// Should only have text block
	require.Len(t, blocks, 1)

	textBlock, ok := blocks[0].(*types.ContentBlockMemberText)
	require.True(t, ok)
	assert.Equal(t, "Here's my answer", textBlock.Value)
}

func TestConvertAssistantContent_MissingSignature(t *testing.T) {
	t.Parallel()

	// When only ReasoningContent is present but no signature,
	// thinking block should NOT be included (signature required for multi-turn)
	msg := &chat.Message{
		Role:              chat.MessageRoleAssistant,
		Content:           "Here's my answer",
		ReasoningContent:  "Let me think...",
		ThinkingSignature: "", // Missing signature
	}

	blocks := convertAssistantContent(msg, false)

	// Should only have text block (no thinking block without signature)
	require.Len(t, blocks, 1)

	textBlock, ok := blocks[0].(*types.ContentBlockMemberText)
	require.True(t, ok)
	assert.Equal(t, "Here's my answer", textBlock.Value)
}

func TestConvertAssistantContent_SignedEmptyIsNotRedacted(t *testing.T) {
	t.Parallel()

	// Without native blocks, a signature with no text is signed thinking whose
	// display was omitted (the Claude 5 default), not redacted content.
	msg := &chat.Message{
		Role:              chat.MessageRoleAssistant,
		Content:           "Here's my answer",
		ThinkingSignature: "sig_abc123",
	}

	blocks := convertAssistantContent(msg, false)

	require.Len(t, blocks, 2)
	reasoningBlock, ok := blocks[0].(*types.ContentBlockMemberReasoningContent)
	require.True(t, ok, "first block should be ContentBlockMemberReasoningContent")
	text, ok := reasoningBlock.Value.(*types.ReasoningContentBlockMemberReasoningText)
	require.True(t, ok, "signed-empty thinking replays as reasoning text")
	assert.Empty(t, *text.Value.Text)
	assert.Equal(t, "sig_abc123", *text.Value.Signature)

	textBlock, ok := blocks[1].(*types.ContentBlockMemberText)
	require.True(t, ok)
	assert.Equal(t, "Here's my answer", textBlock.Value)
}

// Prompt Caching Tests

func TestPromptCachingEnabled_SupportedModel(t *testing.T) {
	t.Parallel()

	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Model: "anthropic.claude-3-5-sonnet-20241022-v2:0",
			},
		},
		cachingSupported: true, // Detected at init time
	}

	assert.True(t, client.promptCachingEnabled())
}

func TestPromptCachingEnabled_UnsupportedModel(t *testing.T) {
	t.Parallel()

	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Model: "meta.llama3-8b-instruct-v1:0",
			},
		},
		cachingSupported: false, // Model doesn't support caching
	}

	assert.False(t, client.promptCachingEnabled())
}

func TestPromptCachingEnabled_Disabled(t *testing.T) {
	t.Parallel()

	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Model: "anthropic.claude-3-5-sonnet-20241022-v2:0",
				ProviderOpts: map[string]any{
					"disable_prompt_caching": true,
				},
			},
		},
		cachingSupported: true, // Model supports it, but user disabled
	}

	assert.False(t, client.promptCachingEnabled())
}

func TestPromptCachingEnabled_CachingNotSupported(t *testing.T) {
	t.Parallel()

	// Simulates scenario where detectCachingSupport returned false at init
	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Model: "anthropic.claude-3-5-sonnet-20241022-v2:0",
			},
		},
		cachingSupported: false,
	}

	assert.False(t, client.promptCachingEnabled())
}

func TestConvertMessages_WithCaching(t *testing.T) {
	t.Parallel()

	msgs := []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "You are helpful"},
		{Role: chat.MessageRoleUser, Content: "Hello"},
		{Role: chat.MessageRoleAssistant, Content: "Hi there"},
		{Role: chat.MessageRoleUser, Content: "How are you?"},
	}

	bedrockMsgs, system := convertMessages(t.Context(), msgs, modelsdev.ID{}, modelsdev.NewDatabaseStore(&modelsdev.Database{}), nil, true, false)

	// System should have text block + cache point
	require.Len(t, system, 2)
	_, isCachePoint := system[1].(*types.SystemContentBlockMemberCachePoint)
	assert.True(t, isCachePoint)

	// Last 2 messages should have cache points appended
	require.Len(t, bedrockMsgs, 3)

	// Last message (user) should have cache point
	lastMsg := bedrockMsgs[2]
	require.Len(t, lastMsg.Content, 2) // text + cache point
	_, isCachePoint = lastMsg.Content[1].(*types.ContentBlockMemberCachePoint)
	assert.True(t, isCachePoint)

	// Second to last message (assistant) should have cache point
	secondLastMsg := bedrockMsgs[1]
	require.Len(t, secondLastMsg.Content, 2) // text + cache point
	_, isCachePoint = secondLastMsg.Content[1].(*types.ContentBlockMemberCachePoint)
	assert.True(t, isCachePoint)
}

func TestConvertMessages_WithoutCaching(t *testing.T) {
	t.Parallel()

	msgs := []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "You are helpful"},
		{Role: chat.MessageRoleUser, Content: "Hello"},
	}

	bedrockMsgs, system := convertMessages(t.Context(), msgs, modelsdev.ID{}, modelsdev.NewDatabaseStore(&modelsdev.Database{}), nil, false, false)

	// System should only have text block, no cache point
	require.Len(t, system, 1)
	_, isText := system[0].(*types.SystemContentBlockMemberText)
	assert.True(t, isText)

	// Message should not have cache point
	require.Len(t, bedrockMsgs, 1)
	require.Len(t, bedrockMsgs[0].Content, 1) // just text, no cache point
}

func TestConvertToolConfig_WithCaching(t *testing.T) {
	t.Parallel()

	requestTools := []tools.Tool{{
		Name:        "test_tool",
		Description: "A test tool",
	}}

	config := convertToolConfig(requestTools, true)

	require.NotNil(t, config)
	require.Len(t, config.Tools, 2) // tool spec + cache point

	// Last tool should be cache point
	_, isCachePoint := config.Tools[1].(*types.ToolMemberCachePoint)
	assert.True(t, isCachePoint)
}

func TestConvertToolConfig_WithoutCaching(t *testing.T) {
	t.Parallel()

	requestTools := []tools.Tool{{
		Name:        "test_tool",
		Description: "A test tool",
	}}

	config := convertToolConfig(requestTools, false)

	require.NotNil(t, config)
	require.Len(t, config.Tools, 1) // just tool spec, no cache point
}

func TestPromptCachingEnabled_TypeMismatch(t *testing.T) {
	t.Parallel()

	client := &Client{
		Config: base.Config{
			ModelConfig: latest.ModelConfig{
				Model: "anthropic.claude-3-5-sonnet-20241022-v2:0",
				ProviderOpts: map[string]any{
					"disable_prompt_caching": "true", // string instead of bool
				},
			},
		},
		cachingSupported: true,
	}

	// Type mismatch returns zero value (false), so caching stays enabled
	assert.True(t, client.promptCachingEnabled())
}

func TestDetectCachingSupport_SupportedModel(t *testing.T) {
	t.Parallel()

	store := modelsdev.NewDatabaseStore(embedded.Snapshot())

	// Uses the committed models.dev snapshot to verify Claude models support caching
	supported := detectCachingSupport(t.Context(), "anthropic.claude-opus-4-7", store)
	assert.True(t, supported)
}

func TestDetectCachingSupport_UnsupportedModel(t *testing.T) {
	t.Parallel()

	store := modelsdev.NewDatabaseStore(embedded.Snapshot())

	// Llama doesn't have cache pricing in models.dev
	supported := detectCachingSupport(t.Context(), "meta.llama3-8b-instruct-v1:0", store)
	assert.False(t, supported)
}

func TestDetectCachingSupport_UnknownModel(t *testing.T) {
	t.Parallel()

	store := modelsdev.NewDatabaseStore(embedded.Snapshot())

	// Unknown model should gracefully return false, not panic
	supported := detectCachingSupport(t.Context(), "nonexistent.model.that.does.not.exist:v1", store)
	assert.False(t, supported)
}

func TestConvertMessages_EmptyWithCaching(t *testing.T) {
	t.Parallel()

	// Empty message list should not panic with caching enabled
	bedrockMsgs, system := convertMessages(t.Context(), []chat.Message{}, modelsdev.ID{}, modelsdev.NewDatabaseStore(&modelsdev.Database{}), nil, true, false)

	assert.Empty(t, bedrockMsgs)
	assert.Empty(t, system)
}

func TestConvertMessages_SingleMessageWithCaching(t *testing.T) {
	t.Parallel()

	msgs := []chat.Message{
		{Role: chat.MessageRoleUser, Content: "Hello"},
	}

	bedrockMsgs, _ := convertMessages(t.Context(), msgs, modelsdev.ID{}, modelsdev.NewDatabaseStore(&modelsdev.Database{}), nil, true, false)

	require.Len(t, bedrockMsgs, 1)
	// Single message should get a cache point appended
	require.Len(t, bedrockMsgs[0].Content, 2) // text + cache point
	_, isCachePoint := bedrockMsgs[0].Content[1].(*types.ContentBlockMemberCachePoint)
	assert.True(t, isCachePoint)
}

func TestConvertMessages_MultiContentWithCaching(t *testing.T) {
	t.Parallel()

	msgs := []chat.Message{{
		Role: chat.MessageRoleUser,
		MultiContent: []chat.MessagePart{
			{Type: chat.MessagePartTypeText, Text: "First part"},
			{Type: chat.MessagePartTypeText, Text: "Second part"},
		},
	}}

	bedrockMsgs, _ := convertMessages(t.Context(), msgs, modelsdev.ID{}, modelsdev.NewDatabaseStore(&modelsdev.Database{}), nil, true, false)

	require.Len(t, bedrockMsgs, 1)
	// 2 text blocks + cache point = 3 content blocks
	require.Len(t, bedrockMsgs[0].Content, 3)
	_, isCachePoint := bedrockMsgs[0].Content[2].(*types.ContentBlockMemberCachePoint)
	assert.True(t, isCachePoint)
}

func TestConvertMessages_ToolResultWithCaching(t *testing.T) {
	t.Parallel()

	msgs := []chat.Message{
		{Role: chat.MessageRoleUser, Content: "Call a tool"},
		{
			Role: chat.MessageRoleAssistant,
			ToolCalls: []tools.ToolCall{
				{ID: "tool-1", Function: tools.FunctionCall{Name: "test", Arguments: "{}"}},
			},
		},
		{Role: chat.MessageRoleTool, ToolCallID: "tool-1", Content: "Result"},
	}

	bedrockMsgs, _ := convertMessages(t.Context(), msgs, modelsdev.ID{}, modelsdev.NewDatabaseStore(&modelsdev.Database{}), nil, true, false)

	// Expect: user, assistant, user (tool result)
	require.Len(t, bedrockMsgs, 3)

	// Last message (tool result as user) should have cache point
	lastMsg := bedrockMsgs[len(bedrockMsgs)-1]
	lastContent := lastMsg.Content[len(lastMsg.Content)-1]
	_, isCachePoint := lastContent.(*types.ContentBlockMemberCachePoint)
	assert.True(t, isCachePoint, "tool result message should have cache point")

	// Second to last (assistant with tool call) should also have cache point
	secondLastMsg := bedrockMsgs[len(bedrockMsgs)-2]
	secondLastContent := secondLastMsg.Content[len(secondLastMsg.Content)-1]
	_, isCachePoint = secondLastContent.(*types.ContentBlockMemberCachePoint)
	assert.True(t, isCachePoint, "assistant tool call message should have cache point")
}

func TestBuildRequest_Claude5(t *testing.T) {
	t.Parallel()

	adaptive := map[string]any{"type": "adaptive"}
	bound := map[string]any{"type": "adaptive", "block_binding": map[string]any{"prefix_mismatch_behavior": "drop_block"}}
	cases := []struct {
		name             string
		model            string
		budget           *latest.ThinkingBudget
		wantThinking     any
		wantOutputConfig any
		wantBindingBeta  bool
	}{
		{name: "no budget uses binding", model: "us.anthropic.claude-sonnet-5-5-v1:0", wantThinking: bound, wantBindingBeta: true},
		{name: "effort is adaptive", model: "anthropic.claude-haiku-5-5", budget: &latest.ThinkingBudget{Effort: "high"}, wantThinking: bound, wantOutputConfig: map[string]any{"effort": "high"}, wantBindingBeta: true},
		{name: "token budget uses model default effort", model: "anthropic.claude-sonnet-5", budget: &latest.ThinkingBudget{Tokens: 16000}, wantThinking: adaptive},
		{name: "none is disabled when supported", model: "anthropic.claude-sonnet-5", budget: &latest.ThinkingBudget{Effort: "none"}, wantThinking: map[string]any{"type": "disabled"}},
		{name: "none falls back to adaptive low", model: "anthropic.claude-fable-5", budget: &latest.ThinkingBudget{Effort: "none"}, wantThinking: adaptive, wantOutputConfig: map[string]any{"effort": "low"}},
		{name: "explicit adaptive keeps high", model: "anthropic.claude-mythos-5-1", budget: &latest.ThinkingBudget{Effort: "adaptive"}, wantThinking: adaptive, wantOutputConfig: map[string]any{"effort": "high"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := bedrockThinkingClient(tc.model, tc.budget)
			client.ModelConfig.Temperature = new(0.2)
			client.ModelConfig.TopP = new(0.9)
			client.ModelConfig.ProviderOpts = map[string]any{"top_k": 5}

			fields := map[string]any{}
			if result := client.buildAdditionalModelRequestFields(); result != nil {
				fields = decodeRequestFields(t, result)
			}
			assert.Equal(t, tc.wantThinking, fields["thinking"])
			assert.Equal(t, tc.wantOutputConfig, fields["output_config"])
			assert.NotContains(t, fields, "top_k")
			if tc.wantBindingBeta {
				assert.Equal(t, []any{"thinking-binding-controls-2026-08-01"}, fields["anthropic_beta"])
			} else {
				assert.NotContains(t, fields, "anthropic_beta")
			}

			cfg := client.buildInferenceConfig(client.isThinkingEnabled())
			assert.Nil(t, cfg.Temperature)
			assert.Nil(t, cfg.TopP)
		})
	}
}

func TestBuildRequest_RejectsSampling(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		model          string
		rejectSampling bool
	}{
		{name: "opus 4.7 regional", model: "us.anthropic.claude-opus-4-7-v1", rejectSampling: true},
		{name: "opus 4.7 dated", model: "anthropic.claude-opus-4-7-20260401-v1:0", rejectSampling: true},
		{name: "opus 4.8 global", model: "global.anthropic.claude-opus-4-8-v1:0", rejectSampling: true},
		{name: "opus 4.6 still accepts sampling", model: "us.anthropic.claude-opus-4-6-v1", rejectSampling: false},
		{name: "sonnet 4.6 still accepts sampling", model: "us.anthropic.claude-sonnet-4-6-v1", rejectSampling: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := bedrockThinkingClient(tc.model, nil)
			client.ModelConfig.Temperature = new(0.2)
			client.ModelConfig.TopP = new(0.9)
			client.ModelConfig.ProviderOpts = map[string]any{"top_k": 5}

			cfg := client.buildInferenceConfig(client.isThinkingEnabled())
			fields := map[string]any{}
			if result := client.buildAdditionalModelRequestFields(); result != nil {
				fields = decodeRequestFields(t, result)
			}

			if tc.rejectSampling {
				assert.Nil(t, cfg.Temperature)
				assert.Nil(t, cfg.TopP)
				assert.NotContains(t, fields, "top_k")
			} else {
				require.NotNil(t, cfg.Temperature)
				assert.InDelta(t, 0.2, *cfg.Temperature, 0.001)
				require.NotNil(t, cfg.TopP)
				assert.InDelta(t, 0.9, *cfg.TopP, 0.001)
				assert.InDelta(t, 5, fields["top_k"], 0)
			}
		})
	}
}

func TestCreateChatCompletionStream_Claude5RejectsFinalAssistantPrefill(t *testing.T) {
	t.Parallel()

	client := bedrockThinkingClient("us.anthropic.claude-opus-5-5", nil)
	_, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{
		{Role: chat.MessageRoleUser, Content: "hello"},
		{Role: chat.MessageRoleAssistant, Content: "Sure:"},
	}, nil)
	require.ErrorContains(t, err, "does not accept a final assistant message")
}

// Through the factory a configured none arrives as a nil budget plus
// WithNoThinking (see provider.applyModelDefaults).
func TestBuildAdditionalModelRequestFields_Claude5NoThinkingOption(t *testing.T) {
	t.Parallel()

	sonnet := bedrockThinkingClient("anthropic.claude-sonnet-5", nil)
	sonnet.ModelOptions = options.Apply(options.WithNoThinking())
	assert.Equal(t, map[string]any{"type": "disabled"}, decodeRequestFields(t, sonnet.buildAdditionalModelRequestFields())["thinking"])

	fable := bedrockThinkingClient("anthropic.claude-fable-5", nil)
	fable.ModelOptions = options.Apply(options.WithNoThinking())
	fields := decodeRequestFields(t, fable.buildAdditionalModelRequestFields())
	assert.Equal(t, map[string]any{"type": "adaptive"}, fields["thinking"])
	assert.Equal(t, map[string]any{"effort": "low"}, fields["output_config"])
}

// Sequential on purpose: it swaps the default logger to observe the warning.
func TestBuildAdditionalModelRequestFields_CoercedTokenBudgetWarnsCeilingIsLost(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	bedrockThinkingClient("anthropic.claude-sonnet-5", &latest.ThinkingBudget{Tokens: 16000}).buildAdditionalModelRequestFields()

	assert.Contains(t, logs.String(), "the token ceiling is not enforced")
}

func TestNewClient_RefusesMythos5(t *testing.T) {
	t.Parallel()

	env := environment.NewMapEnvProvider(map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "token", "AWS_REGION": "us-east-1"})

	_, err := NewClient(t.Context(), &latest.ModelConfig{Provider: "amazon-bedrock", Model: "us.anthropic.claude-mythos-5"}, env)
	require.EqualError(t, err, `amazon-bedrock: model "us.anthropic.claude-mythos-5" is only available on Bedrock Mantle, which docker-agent does not support`)

	client, err := NewClient(t.Context(), &latest.ModelConfig{Provider: "amazon-bedrock", Model: "anthropic.claude-mythos-5-1"}, env)
	require.NoError(t, err)
	assert.NotNil(t, client)
}

func TestNewClient_RejectsFallbacks(t *testing.T) {
	t.Parallel()

	env := environment.NewMapEnvProvider(map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "token", "AWS_REGION": "us-east-1"})
	for _, fallbacks := range []any{"default", []any{"anthropic.claude-sonnet-4-6"}} {
		_, err := NewClient(t.Context(), &latest.ModelConfig{Provider: "amazon-bedrock", Model: "anthropic.claude-opus-4-8", ProviderOpts: map[string]any{"fallbacks": fallbacks}}, env)
		require.ErrorContains(t, err, "requires the Claude API")
	}

	client, err := NewClient(t.Context(), &latest.ModelConfig{Provider: "amazon-bedrock", Model: "anthropic.claude-opus-4-8", ProviderOpts: map[string]any{"fallbacks": []any{}}}, env)
	require.NoError(t, err, "an empty list is no fallback")
	assert.NotNil(t, client)
}

func TestConverseStream_ThinkingBinding(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		model    string
		budget   *latest.ThinkingBudget
		option   string
		noThink  bool
		thinking any
		output   any
		beta     any
	}{
		{name: "fable default", model: "global.anthropic.claude-fable-5-2", thinking: "drop_block", beta: []any{"thinking-binding-controls-2026-08-01"}},
		{name: "mythos explicit error", model: "us.anthropic.claude-mythos-5-2", budget: &latest.ThinkingBudget{Effort: "high"}, option: "error", thinking: "error", output: map[string]any{"effort": "high"}, beta: []any{"thinking-binding-controls-2026-08-01"}},
		{name: "older checking model explicit drop", model: "anthropic.claude-opus-5-5", option: "drop_block", thinking: "drop_block", beta: []any{"thinking-binding-controls-2026-08-01"}},
		{name: "disabled budget", model: "anthropic.claude-haiku-5-5", budget: &latest.ThinkingBudget{Effort: "none"}, thinking: map[string]any{"type": "disabled"}},
		{name: "disabled option", model: "anthropic.claude-haiku-5-5", noThink: true, thinking: map[string]any{"type": "disabled"}},
		{name: "required thinking cannot be disabled", model: "anthropic.claude-mythos-5-2", noThink: true, thinking: "drop_block", output: map[string]any{"effort": "low"}, beta: []any{"thinking-binding-controls-2026-08-01"}},
		{name: "nonchecking registry model", model: "anthropic.claude-mythos-5-1", option: "error"},
		{name: "unlisted future model", model: "anthropic.claude-fable-5-3", option: "error"},
		{name: "older claude keeps interleaved beta", model: "anthropic.claude-sonnet-4-6", budget: &latest.ThinkingBudget{Tokens: 2048}, option: "error", thinking: map[string]any{"type": "enabled", "budget_tokens": float64(2048)}, beta: []any{"interleaved-thinking-2025-05-14"}},
		{name: "non claude", model: "amazon.nova-pro-v1:0", option: "error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var body []byte
			cfg := &latest.ModelConfig{Provider: "amazon-bedrock", Model: tc.model, ThinkingBudget: tc.budget}
			if tc.option != "" {
				cfg.ProviderOpts = map[string]any{"thinking_prefix_mismatch": tc.option}
			}
			opts := []options.Opt{options.WithHTTPTransportWrapper(func(http.RoundTripper) http.RoundTripper {
				return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					var err error
					body, err = io.ReadAll(req.Body)
					require.NoError(t, err)
					return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"message":"denied"}`)), Request: req}, nil
				})
			})}
			if tc.noThink {
				opts = append(opts, options.WithNoThinking())
			}
			env := environment.NewMapEnvProvider(map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "token", "AWS_REGION": "us-east-1"})
			client, err := NewClient(t.Context(), cfg, env, opts...)
			require.NoError(t, err)
			_, err = client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "hello"}}, nil)
			require.Error(t, err)
			require.NotEmpty(t, body)
			var request map[string]any
			require.NoError(t, json.Unmarshal(body, &request))
			fields, _ := request["additionalModelRequestFields"].(map[string]any)
			wantThinking := tc.thinking
			if behavior, ok := tc.thinking.(string); ok {
				wantThinking = map[string]any{"type": "adaptive", "block_binding": map[string]any{"prefix_mismatch_behavior": behavior}}
			}
			assert.Equal(t, wantThinking, fields["thinking"])
			assert.Equal(t, tc.output, fields["output_config"])
			assert.Equal(t, tc.beta, fields["anthropic_beta"])
		})
	}
}

func TestNewClient_ThinkingPrefixMismatchValidation(t *testing.T) {
	t.Parallel()
	env := environment.NewMapEnvProvider(map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "token", "AWS_REGION": "us-east-1"})
	for _, value := range []any{"invalid", "", 42, nil} {
		_, err := NewClient(t.Context(), &latest.ModelConfig{Provider: "amazon-bedrock", Model: "anthropic.claude-fable-5-2", ProviderOpts: map[string]any{"thinking_prefix_mismatch": value}}, env)
		require.ErrorContains(t, err, "thinking_prefix_mismatch must be error or drop_block")
	}
	for _, value := range []string{"error", "drop_block"} {
		_, err := NewClient(t.Context(), &latest.ModelConfig{Provider: "amazon-bedrock", Model: "anthropic.claude-fable-5-2", ProviderOpts: map[string]any{"thinking_prefix_mismatch": value}}, env)
		require.NoError(t, err)
	}
}
