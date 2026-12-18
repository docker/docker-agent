package attachment

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/docker/docker-agent/pkg/chat"
)

func TestRedactPayloads(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ in, want string }{
		"no attachment":     {`{"messages":[{"content":"hello"}]}`, `{"messages":[{"content":"hello"}]}`},
		"image data URI":    {`{"image_url":{"url":"data:image/png;base64,c2VjcmV0"}}`, `{"image_url":{"url":"data:image/png;base64,[redacted]"}}`},
		"data URI no comma": {`{"file_data":"data:secret"}`, `{"file_data":"data:[redacted]"}`},
		"base64 source":     {`{"source":{"type":"base64","media_type":"image/png","data":"c2VjcmV0"}}`, `{"source":{"data":"[redacted]","media_type":"image/png","type":"base64"}}`},
		"input audio":       {`{"type":"input_audio","input_audio":{"data":"c2VjcmV0","format":"wav"}}`, `{"input_audio":{"data":"[redacted]","format":"wav"},"type":"input_audio"}`},
		"large number kept": {`{"n":9007199254740993,"u":"data:,x"}`, `{"n":9007199254740993,"u":"data:,[redacted]"}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.JSONEq(t, tc.want, string(RedactPayloads([]byte(tc.in))))
		})
	}
	assert.Equal(t, "<invalid JSON>", string(RedactPayloads([]byte(`{"url":"data:secret`))))
}

func TestRedactRequest(t *testing.T) {
	t.Parallel()

	request := []byte(`{"messages":[{"content":"secret notes","url":"data:,x"}]}`)
	image := []chat.Message{{Role: chat.MessageRoleUser, MultiContent: []chat.MessagePart{
		{Type: chat.MessagePartTypeDocument, Document: &chat.Document{Name: "a.png", MimeType: "image/png", Source: chat.DocumentSource{InlineData: []byte("x")}}},
	}}}
	assert.JSONEq(t, `{"messages":[{"content":"secret notes","url":"data:,[redacted]"}]}`, string(RedactRequest(t.Context(), request, image)))
	assert.Equal(t, Redacted, string(RedactRequest(WithPlainText(t.Context()), request, nil)))

	text := []chat.Message{
		{Role: chat.MessageRoleUser, Content: "hello"},
		{Role: chat.MessageRoleTool, MultiContent: []chat.MessagePart{
			{Type: chat.MessagePartTypeDocument, Document: &chat.Document{Name: "a.md", MimeType: "text/markdown", Source: chat.DocumentSource{InlineText: "secret notes"}}},
		}},
	}
	assert.Equal(t, Redacted, string(RedactRequest(t.Context(), request, text)))
}

func TestRedactPayloadsRegistered(t *testing.T) {
	t.Parallel()

	RegisterRedaction(Redaction{Envelope: "test_state", Tools: []string{"test_set_state"}})
	for name, tc := range map[string]struct{ in, want string }{
		"envelope":               {`{"content":` + quote("Shown:\n<test_state>\n{\"k\":\"secret\"}\n</test_state>\nDone") + `}`, `{"content":` + quote("Shown:\n<test_state>\n[redacted]\n</test_state>\nDone") + `}`},
		"escaped by the encoder": {`{"content":"\u003ctest_state\u003e\nsecret\n\u003c/test_state\u003e"}`, `{"content":` + quote("<test_state>\n[redacted]\n</test_state>") + `}`},
		"unclosed envelope":      {`{"content":` + quote("<test_state>\nsecret") + `}`, `{"content":` + quote("<test_state>\nsecret") + `}`},
		"OpenAI chat call":       {`{"tool_calls":[{"id":"c1","function":{"name":"test_set_state","arguments":"{\"state\":\"secret\"}"}}]}`, `{"tool_calls":[{"id":"c1","function":{"name":"test_set_state","arguments":"[redacted]"}}]}`},
		"OpenAI responses call":  {`{"input":[{"type":"function_call","name":"test_set_state","arguments":"secret"}]}`, `{"input":[{"type":"function_call","name":"test_set_state","arguments":"[redacted]"}]}`},
		"Anthropic call":         {`{"content":[{"type":"tool_use","name":"test_set_state","input":{"state":"secret"}}]}`, `{"content":[{"type":"tool_use","name":"test_set_state","input":"[redacted]"}]}`},
		"tool definition kept":   {`{"tools":[{"name":"test_set_state","input_schema":{"type":"object"}}]}`, `{"tools":[{"name":"test_set_state","input_schema":{"type":"object"}}]}`},
		"other tool kept":        {`{"input":[{"type":"function_call","name":"lookup","arguments":"visible"}],"x":"test_set_state"}`, `{"input":[{"type":"function_call","name":"lookup","arguments":"visible"}],"x":"test_set_state"}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.JSONEq(t, tc.want, string(RedactPayloads([]byte(tc.in))))
		})
	}
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
