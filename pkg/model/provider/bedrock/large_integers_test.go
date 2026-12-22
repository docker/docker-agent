package bedrock

import (
	"encoding/json"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/tools"
)

const largeIntArgs = `{"id":9007199254740993,"nested":{"ids":[1234567890123456789]},"ratio":1.5,"zero":0}`

func toolUseInputJSON(t *testing.T, blocks []types.ContentBlock) string {
	t.Helper()
	require.Len(t, blocks, 1)
	block, ok := blocks[0].(*types.ContentBlockMemberToolUse)
	require.True(t, ok)
	data, err := block.Value.Input.MarshalSmithyDocument()
	require.NoError(t, err)
	return string(data)
}

func TestToolUseInput_KeepsLargeIntegers(t *testing.T) {
	t.Parallel()

	msg := &chat.Message{
		Role: chat.MessageRoleAssistant,
		ToolCalls: []tools.ToolCall{{
			ID:       "call_1",
			Function: tools.FunctionCall{Name: "get", Arguments: largeIntArgs},
		}},
	}
	recorded := []nativeBlock{{Type: "tool_use", ID: "call_1", Name: "get", Input: json.RawMessage(largeIntArgs)}}

	t.Run("rebuilt from tool calls", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, largeIntArgs, toolUseInputJSON(t, convertAssistantContent(msg, true))) //nolint:testifylint // JSONEq converts numbers to float64.
	})

	t.Run("replayed from recorded blocks", func(t *testing.T) {
		t.Parallel()
		blocks, ok := toContentBlocks(recorded)
		require.True(t, ok)
		assert.Equal(t, largeIntArgs, toolUseInputJSON(t, blocks)) //nolint:testifylint // JSONEq converts numbers to float64.
	})

	t.Run("edited argument is detected", func(t *testing.T) {
		t.Parallel()
		assert.True(t, nativeBlocksDescribe(msg, recorded))
		assert.False(t, sameJSON(`{"id":9007199254740992}`, json.RawMessage(`{"id":9007199254740993}`)))
	})
}
