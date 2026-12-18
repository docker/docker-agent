package attachment

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"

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

// Redaction is application data that request logs keep out, as they keep
// attachments out: the bodies of <Envelope>\n…\n</Envelope> envelopes, and the
// arguments of calls to Tools.
type Redaction struct {
	Envelope string
	Tools    []string
}

var (
	redactionsMu sync.RWMutex
	redactions   []Redaction
)

// RegisterRedaction adds r to what RedactPayloads replaces.
func RegisterRedaction(r Redaction) {
	redactionsMu.Lock()
	defer redactionsMu.Unlock()
	redactions = append(redactions, r)
}

func registered() []Redaction {
	redactionsMu.RLock()
	defer redactionsMu.RUnlock()
	return redactions
}

// RedactPayloads returns a provider request, as JSON, with the content of its
// binary attachments replaced, for logging: data URIs, base64 sources, input
// audio, and what RegisterRedaction added. The request sent to the model is
// unchanged.
func RedactPayloads(data []byte) []byte {
	if !bytes.Contains(data, []byte("data:")) && !bytes.Contains(data, []byte(`"base64"`)) &&
		!bytes.Contains(data, []byte(`"input_audio"`)) &&
		!slices.ContainsFunc(registered(), func(r Redaction) bool { return mentions(data, r) }) {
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

// mentions reports whether data may hold what r redacts. Names are matched
// unquoted: encoders may escape "<".
func mentions(data []byte, r Redaction) bool {
	if r.Envelope != "" && bytes.Contains(data, []byte(r.Envelope)) {
		return true
	}
	return slices.ContainsFunc(r.Tools, func(name string) bool { return bytes.Contains(data, []byte(name)) })
}

// redactsArguments reports whether calls to the tool name are redacted.
func redactsArguments(name string) bool {
	return slices.ContainsFunc(registered(), func(r Redaction) bool { return slices.Contains(r.Tools, name) })
}

func redactValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		// A tool call: {"name", "arguments"} (OpenAI) or {"name", "input"}
		// (Anthropic). A tool definition has neither.
		if name, ok := v["name"].(string); ok && redactsArguments(name) {
			for _, key := range []string{"arguments", "input"} {
				if _, ok := v[key]; ok {
					v[key] = Redacted
				}
			}
		}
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
	for _, r := range registered() {
		if r.Envelope != "" {
			s = redactEnvelope(s, r.Envelope)
		}
	}
	return s
}

// redactEnvelope replaces the bodies of the <tag> envelopes of s.
func redactEnvelope(s, tag string) string {
	open, closing := "<"+tag+">\n", "\n</"+tag+">"
	var b strings.Builder
	for {
		start := strings.Index(s, open)
		if start < 0 {
			break
		}
		body := start + len(open)
		end := strings.Index(s[body:], closing)
		if end < 0 {
			break
		}
		b.WriteString(s[:body])
		b.WriteString(Redacted)
		s = s[body+end:]
	}
	b.WriteString(s)
	return b.String()
}
