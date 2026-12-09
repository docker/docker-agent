package promptattach

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
)

func TestDecodeDataURI(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		uri      string
		mimeType string
		data     string
	}{
		"base64":             {"data:image/png;base64,aGVsbG8=", "image/png", "hello"},
		"case-insensitive":   {"DATA:image/png;BASE64,aGVsbG8=", "image/png", "hello"},
		"parameters":         {"data:text/plain;charset=utf-8;base64,aGVsbG8=", "text/plain;charset=utf-8", "hello"},
		"percent-encoded":    {"data:text/plain,hello%20world", "text/plain", "hello world"},
		"escaped padding":    {"data:text/plain;base64,SGVsbG8%3D", "text/plain", "Hello"},
		"escaped base64":     {"data:image/png;base64,aGVs%62G8%3d", "image/png", "hello"},
		"default media":      {"data:,hi", "text/plain", "hi"},
		"default with param": {"data:;charset=utf-8,hi", "text/plain;charset=utf-8", "hi"},
		"empty":              {"data:,", "text/plain", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			mimeType, data, err := DecodeDataURI(tc.uri)
			require.NoError(t, err)
			assert.Equal(t, tc.mimeType, mimeType)
			assert.Equal(t, tc.data, string(data))
		})
	}
}

func TestDecodeDataURIRejects(t *testing.T) {
	t.Parallel()

	tooBig := "data:image/png;base64," + strings.Repeat("A", base64.StdEncoding.EncodedLen(chat.MaxInlineBinarySize)+4)
	for name, tc := range map[string]struct {
		uri  string
		want error
	}{
		"not a data URI":     {"https://example.com/a.png?token=secret", ErrInvalidEncoding},
		"no comma":           {"data:image/png;base64", ErrInvalidEncoding},
		"bad MIME":           {"data:image/;base64,aGVsbG8=", ErrInvalidMIMEType},
		"bad base64":         {"data:image/png;base64,@@secret@@", ErrInvalidEncoding},
		"bad percent escape": {"data:text/plain,%zz-secret", ErrInvalidEncoding},
		"too large base64":   {tooBig, ErrTooLarge},
		"too large escaped":  {"data:image/png;base64," + strings.Repeat("%41", base64.StdEncoding.EncodedLen(chat.MaxInlineBinarySize)+4), ErrTooLarge},
		"bad escape base64":  {"data:image/png;base64,%zz-secret", ErrInvalidEncoding},
		"too large text":     {"data:," + strings.Repeat("x", chat.MaxInlineBinarySize+1), ErrTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, _, err := DecodeDataURI(tc.uri)
			require.ErrorIs(t, err, tc.want)
			assert.NotContains(t, err.Error(), "secret")
		})
	}
}

func TestDocumentErrorCategories(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		mimeType string
		data     []byte
		want     error
	}{
		"bad MIME":    {"image/", []byte("x"), ErrInvalidMIMEType},
		"undecodable": {"image/png", []byte("not an image"), ErrUndecodable},
		"bad text":    {"text/plain", []byte{0xff}, ErrInvalidText},
		"too large":   {"application/pdf", make([]byte, chat.MaxInlineBinarySize+1), ErrTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, _, err := Document("doc", tc.mimeType, chat.DocumentSource{InlineData: tc.data})
			require.ErrorIs(t, err, tc.want)
		})
	}
}
