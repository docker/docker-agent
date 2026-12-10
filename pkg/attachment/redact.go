package attachment

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"strings"
)

// Redacted replaces attachment content in diagnostics.
const Redacted = "[redacted]"

// envelopeOpenRe matches the opening line of a TXTEnvelope.
var envelopeOpenRe = regexp.MustCompile(`<(document-[^\s<>/]+)>\n`)

type plainTextKey struct{}

// WithPlainText marks ctx for model requests that may carry attachment text
// outside any envelope, such as a model hook's rendered prompt.
func WithPlainText(ctx context.Context) context.Context {
	return context.WithValue(ctx, plainTextKey{}, true)
}

// RedactRequest returns a provider request, as JSON, for logging: with its
// attachment payloads redacted, or omitted whole when ctx is marked by
// [WithPlainText].
func RedactRequest(ctx context.Context, data []byte) []byte {
	if marked, _ := ctx.Value(plainTextKey{}).(bool); marked {
		return []byte(Redacted)
	}
	return RedactPayloads(data)
}

// RedactPayloads returns a provider request, as JSON, with the content of its
// attachments replaced, for logging: data URIs, base64 sources, input audio
// and the bodies of text envelopes. The request sent to the model is unchanged.
func RedactPayloads(data []byte) []byte {
	if !bytes.Contains(data, []byte("data:")) && !bytes.Contains(data, []byte(`"base64"`)) &&
		!bytes.Contains(data, []byte(`"input_audio"`)) && !bytes.Contains(data, []byte("document-")) {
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
	if !strings.Contains(s, "<document-") {
		return s
	}
	var b strings.Builder
	for {
		loc := envelopeOpenRe.FindStringSubmatchIndex(s)
		if loc == nil {
			break
		}
		end := strings.Index(s[loc[1]:], "\n</"+s[loc[2]:loc[3]]+">")
		if end < 0 {
			break
		}
		b.WriteString(s[:loc[1]])
		b.WriteString(Redacted)
		s = s[loc[1]+end:]
	}
	b.WriteString(s)
	return b.String()
}
