package chat

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
)

func TestApproximateTokens(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want int
	}{
		{"empty", "", 0},
		{"shorter than divisor", "abc", 0},
		{"exact divisor", "abcd", 1},
		{"twice divisor", "abcdefgh", 2},
		{"rounds down", "abcdefg", 1},
		{"large input", strings.Repeat("x", 4000), 1000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ApproximateTokens(tt.in); got != tt.want {
				t.Errorf("ApproximateTokens(%d chars) = %d, want %d", len(tt.in), got, tt.want)
			}
		})
	}
}

func TestTruncateOldToolContent(t *testing.T) {
	t.Parallel()
	t.Run("keeps recent tool content within budget", func(t *testing.T) {
		t.Parallel()
		messages := []Message{
			{Role: MessageRoleUser, Content: "hello"},
			{
				Role: MessageRoleAssistant,
				ToolCalls: []tools.ToolCall{
					{ID: "1", Function: tools.FunctionCall{Name: "test", Arguments: `{"key":"value"}`}},
				},
			},
			{Role: MessageRoleTool, ToolCallID: "1", Content: "result"},
		}

		result := TruncateOldToolContent(messages, 1000)

		assert.JSONEq(t, `{"key":"value"}`, result[1].ToolCalls[0].Function.Arguments)
		assert.Equal(t, "result", result[2].Content)
	})

	t.Run("truncates oldest tool content when budget exceeded", func(t *testing.T) {
		t.Parallel()
		oldArgs := strings.Repeat("a", 400)   // 100 tokens
		oldResult := strings.Repeat("b", 400) // 100 tokens
		newArgs := strings.Repeat("c", 200)   // 50 tokens
		newResult := strings.Repeat("d", 200) // 50 tokens

		messages := []Message{
			{Role: MessageRoleUser, Content: "first"},
			{
				Role: MessageRoleAssistant,
				ToolCalls: []tools.ToolCall{
					{ID: "old", Function: tools.FunctionCall{Name: "test", Arguments: oldArgs}},
				},
			},
			{Role: MessageRoleTool, ToolCallID: "old", Content: oldResult},
			{Role: MessageRoleUser, Content: "second"},
			{
				Role: MessageRoleAssistant,
				ToolCalls: []tools.ToolCall{
					{ID: "new", Function: tools.FunctionCall{Name: "test", Arguments: newArgs}},
				},
			},
			{Role: MessageRoleTool, ToolCallID: "new", Content: newResult},
		}

		result := TruncateOldToolContent(messages, 60)

		assert.Equal(t, newResult, result[5].Content)
		assert.Equal(t, ToolContentPlaceholder, result[2].Content)
	})

	t.Run("does not modify non-tool messages", func(t *testing.T) {
		t.Parallel()
		messages := []Message{
			{Role: MessageRoleUser, Content: strings.Repeat("x", 1000)},
			{Role: MessageRoleAssistant, Content: strings.Repeat("y", 1000)},
			{Role: MessageRoleSystem, Content: strings.Repeat("z", 1000)},
		}

		result := TruncateOldToolContent(messages, 10)

		assert.Equal(t, messages[0].Content, result[0].Content)
		assert.Equal(t, messages[1].Content, result[1].Content)
		assert.Equal(t, messages[2].Content, result[2].Content)
	})

	t.Run("returns original messages when maxTokens is zero", func(t *testing.T) {
		t.Parallel()
		messages := []Message{
			{
				Role: MessageRoleAssistant,
				ToolCalls: []tools.ToolCall{
					{ID: "1", Function: tools.FunctionCall{Name: "test", Arguments: "args"}},
				},
			},
			{Role: MessageRoleTool, ToolCallID: "1", Content: "result"},
		}

		result := TruncateOldToolContent(messages, 0)

		assert.Equal(t, messages, result)
	})

	t.Run("returns original messages when maxTokens is negative", func(t *testing.T) {
		t.Parallel()
		messages := []Message{
			{
				Role: MessageRoleAssistant,
				ToolCalls: []tools.ToolCall{
					{ID: "1", Function: tools.FunctionCall{Name: "test", Arguments: "args"}},
				},
			},
			{Role: MessageRoleTool, ToolCallID: "1", Content: "result"},
		}

		result := TruncateOldToolContent(messages, -10)

		assert.Equal(t, messages, result)
	})

	t.Run("does not modify original slice", func(t *testing.T) {
		t.Parallel()
		originalContent := strings.Repeat("y", 400)
		messages := []Message{
			{
				Role: MessageRoleAssistant,
				ToolCalls: []tools.ToolCall{
					{ID: "1", Function: tools.FunctionCall{Name: "test", Arguments: `{"key":"value"}`}},
				},
			},
			{Role: MessageRoleTool, ToolCallID: "1", Content: originalContent},
		}

		result := TruncateOldToolContent(messages, 10)

		assert.Equal(t, ToolContentPlaceholder, result[1].Content)
		assert.Equal(t, originalContent, messages[1].Content)
	})

	t.Run("handles empty messages slice", func(t *testing.T) {
		t.Parallel()
		result := TruncateOldToolContent(nil, 1000)
		assert.Nil(t, result)

		result = TruncateOldToolContent([]Message{}, 1000)
		require.NotNil(t, result)
		assert.Empty(t, result)
	})
}
