package attachment

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRedactPayloads(t *testing.T) {
	t.Parallel()

	envelope := TXTEnvelope("notes.txt", "text/plain", "secret notes")
	for name, tc := range map[string]struct{ in, want string }{
		"no attachment":     {`{"messages":[{"content":"hello"}]}`, `{"messages":[{"content":"hello"}]}`},
		"image data URI":    {`{"image_url":{"url":"data:image/png;base64,c2VjcmV0"}}`, `{"image_url":{"url":"data:image/png;base64,[redacted]"}}`},
		"data URI no comma": {`{"file_data":"data:secret"}`, `{"file_data":"data:[redacted]"}`},
		"base64 source":     {`{"source":{"type":"base64","media_type":"image/png","data":"c2VjcmV0"}}`, `{"source":{"data":"[redacted]","media_type":"image/png","type":"base64"}}`},
		"input audio":       {`{"type":"input_audio","input_audio":{"data":"c2VjcmV0","format":"wav"}}`, `{"input_audio":{"data":"[redacted]","format":"wav"},"type":"input_audio"}`},
		"text envelope":     {`{"text":` + quote("before\n"+envelope+"\nafter") + `}`, `{"text":` + quote("before\n<document-notes-txt-text-plain>\n[redacted]\n</document-notes-txt-text-plain>\nafter") + `}`},
		"two envelopes":     {`{"text":` + quote(envelope+envelope) + `}`, `{"text":` + quote("<document-notes-txt-text-plain>\n[redacted]\n</document-notes-txt-text-plain><document-notes-txt-text-plain>\n[redacted]\n</document-notes-txt-text-plain>") + `}`},
		"unclosed envelope": {`{"text":"<document-x>\nhello"}`, `{"text":"<document-x>\nhello"}`},
		"large number kept": {`{"n":9007199254740993,"u":"data:,x"}`, `{"n":9007199254740993,"u":"data:,[redacted]"}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.JSONEq(t, tc.want, string(RedactPayloads([]byte(tc.in))))
		})
	}
	assert.Equal(t, "<invalid JSON>", string(RedactPayloads([]byte(`{"url":"data:secret`))))
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestRedactRequest(t *testing.T) {
	t.Parallel()

	request := []byte(`{"messages":[{"content":"secret notes","url":"data:,x"}]}`)
	assert.JSONEq(t, `{"messages":[{"content":"secret notes","url":"data:,[redacted]"}]}`, string(RedactRequest(t.Context(), request)))
	assert.Equal(t, Redacted, string(RedactRequest(WithPlainText(t.Context()), request)))
}
