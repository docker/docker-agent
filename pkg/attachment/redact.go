package attachment

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"github.com/docker/docker-agent/pkg/chat"
)

// Redacted replaces attachment content in diagnostics.
const Redacted = "[redacted]"

type plainTextKey struct{}

// WithPlainText marks ctx for model requests that may carry attachment text
// outside any envelope, such as a model hook's rendered prompt.
func WithPlainText(ctx context.Context) context.Context {
	return context.WithValue(ctx, plainTextKey{}, true)
}

// RedactRequest returns a provider request built from messages, as JSON, for
// logging: with its binary attachment payloads redacted, or omitted whole when
// ctx is marked by [WithPlainText] or messages hold a text document.
func RedactRequest(ctx context.Context, data []byte, messages []chat.Message) []byte {
	if marked, _ := ctx.Value(plainTextKey{}).(bool); marked || hasTextDocument(messages) {
		return []byte(Redacted)
	}
	return RedactPayloads(data)
}

// hasTextDocument reports whether messages carry document text. Its envelope
// delimiters can't locate the body: a body may hold a delimiter the envelope
// failed to defuse.
func hasTextDocument(messages []chat.Message) bool {
	for i := range messages {
		for _, part := range messages[i].MultiContent {
			if part.Document != nil && part.Document.Source.InlineText != "" {
				return true
			}
		}
	}
	return false
}

// RedactPayloads returns a provider request, as JSON, with the content of its
// binary attachments replaced, for logging: data URIs, base64 sources and
// input audio. The request sent to the model is unchanged.
func RedactPayloads(data []byte) []byte {
	if !bytes.Contains(data, []byte("data:")) && !bytes.Contains(data, []byte(`"base64"`)) &&
		!bytes.Contains(data, []byte(`"input_audio"`)) {
		return data
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return []byte("<invalid JSON>")
	}
	redacted, err := json.Marshal(redactValue(value))
	if err != nil {
		return []byte("<invalid JSON>")
	}
	return redacted
}

func redactValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		if _, ok := v["data"].(string); ok && v["type"] == "base64" {
			v["data"] = Redacted
		}
		if audio, ok := v["input_audio"].(map[string]any); ok {
			if _, ok := audio["data"].(string); ok {
				audio["data"] = Redacted
			}
		}
		for key, field := range v {
			v[key] = redactValue(field)
		}
	case []any:
		for i, field := range v {
			v[i] = redactValue(field)
		}
	case string:
		return redactString(v)
	}
	return value
}

func redactString(s string) string {
	if len(s) >= len("data:") && strings.EqualFold(s[:len("data:")], "data:") {
		header, _, ok := strings.Cut(s, ",")
		if !ok {
			return "data:" + Redacted
		}
		return header + "," + Redacted
	}
	return s
}
