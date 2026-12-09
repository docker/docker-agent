// Package promptattach turns attachments a protocol client sends inline with a
// prompt into session documents, with bounded decoding.
package promptattach

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"mime"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/docker/docker-agent/pkg/chat"
)

// MaxImagePixels bounds pixel allocation of prompt images, which are decoded
// locally, as well as their encoded bytes.
const MaxImagePixels = 16_000_000

// AudioNote keeps audio-only turns meaningful when a model or provider drops
// the bytes.
const AudioNote = "[Audio attachment supplied; not a transcript. Audio access depends on the selected model/provider.]"

// Categories of attachments Document refuses.
var (
	ErrTooLarge        = errors.New("attachment too large")
	ErrInvalidText     = errors.New("invalid text attachment")
	ErrUndecodable     = errors.New("image cannot be decoded")
	ErrTooManyPixels   = errors.New("image dimensions too large")
	ErrInvalidMIMEType = errors.New("invalid MIME type")
	ErrInvalidEncoding = errors.New("invalid attachment data")
)

// IsText reports whether a media type is sent to the model as text.
func IsText(mediaType string) bool {
	return strings.HasPrefix(mediaType, "text/") || mediaType == "application/json" || mediaType == "application/xml" || strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml")
}

// DecodeBase64 decodes standard base64 of at most chat.MaxInlineBinarySize
// decoded bytes.
func DecodeBase64(encoded string) ([]byte, error) {
	data, err := chat.DecodeBase64Bounded(encoded, chat.MaxInlineBinarySize)
	if err != nil {
		if errors.Is(err, chat.ErrInlineDataTooLarge) {
			return nil, ErrTooLarge
		}
		return nil, ErrInvalidEncoding
	}
	return data, nil
}

// Document builds the document of an attachment. Text-like inline data
// becomes inline text; images are bounded, then resized and transcoded. The
// note, when not empty, describes a change to tell the model about.
func Document(name, mimeType string, source chat.DocumentSource) (*chat.Document, string, error) {
	if mimeType == "" {
		if source.InlineData == nil {
			mimeType = "text/plain"
		} else {
			mimeType = chat.DetectMimeTypeByContent(source.InlineData)
		}
	}
	mediaType, _, err := mime.ParseMediaType(mimeType)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrInvalidMIMEType, err)
	}
	if len(source.InlineData) > chat.MaxInlineBinarySize {
		return nil, "", ErrTooLarge
	}
	if source.InlineData != nil && IsText(mediaType) {
		if !utf8.Valid(source.InlineData) {
			return nil, "", ErrInvalidText
		}
		source.InlineText = string(source.InlineData)
		source.InlineData = nil
	}
	if source.InlineData == nil && (len(source.InlineText) > chat.MaxInlineFileSize || !utf8.ValidString(source.InlineText)) {
		return nil, "", ErrInvalidText
	}
	doc := &chat.Document{Name: name, MimeType: mediaType, Source: source, Size: int64(len(source.InlineText) + len(source.InlineData))}
	if source.InlineData != nil && strings.HasPrefix(mediaType, "image/") {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(source.InlineData))
		if err != nil {
			return nil, "", fmt.Errorf("%w: %w", ErrUndecodable, err)
		}
		if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > MaxImagePixels/cfg.Height {
			return nil, "", ErrTooManyPixels
		}
		doc.MimeType = chat.DetectMimeTypeByContent(source.InlineData)
		processed, resized, err := chat.ProcessAttachmentWithMetadata(chat.MessagePart{Type: chat.MessagePartTypeDocument, Document: doc})
		if err != nil {
			return nil, "", fmt.Errorf("%w: %w", ErrUndecodable, err)
		}
		if resized != nil {
			return &processed, chat.FormatDimensionNote(resized), nil
		}
		return &processed, "", nil
	}
	if len(source.InlineData) == 0 && source.InlineText == "" {
		return doc, fmt.Sprintf("[Attachment: %s (empty)]", name), nil
	}
	return doc, "", nil
}

// AudioMIME returns the canonical form of an audio MIME type, or false when
// value is not one.
func AudioMIME(value string) (string, bool) {
	if len(value) > 256 {
		return "", false
	}
	mediaType, params, err := mime.ParseMediaType(value)
	if err != nil || !strings.HasPrefix(mediaType, "audio/") || strings.Contains(mediaType, "*") {
		return "", false
	}
	canonical := mime.FormatMediaType(mediaType, params)
	return canonical, canonical != "" && len(canonical) <= 256
}

// DecodeDataURI decodes a data URI (RFC 2397), base64 or percent-encoded, of
// at most chat.MaxInlineBinarySize decoded bytes. Errors never quote the URI.
func DecodeDataURI(uri string) (mimeType string, data []byte, err error) {
	rest, ok := cutPrefixFold(uri, "data:")
	if !ok {
		return "", nil, fmt.Errorf("%w: not a data URI", ErrInvalidEncoding)
	}
	header, payload, ok := strings.Cut(rest, ",")
	if !ok {
		return "", nil, fmt.Errorf("%w: data URI has no comma", ErrInvalidEncoding)
	}
	mediaType, isBase64 := header, false
	if i := strings.LastIndexByte(header, ';'); i >= 0 && strings.EqualFold(strings.TrimSpace(header[i+1:]), "base64") {
		mediaType, isBase64 = header[:i], true
	}
	if strings.TrimSpace(mediaType) == "" || strings.HasPrefix(strings.TrimSpace(mediaType), ";") {
		mediaType = "text/plain" + strings.TrimSpace(mediaType)
	}
	if _, _, err := mime.ParseMediaType(mediaType); err != nil {
		return "", nil, ErrInvalidMIMEType
	}
	// The payload is URL-encoded even when base64 (e.g. %3D padding); an
	// escape takes 3 bytes.
	limit := chat.MaxInlineBinarySize
	if isBase64 {
		limit = base64.StdEncoding.EncodedLen(chat.MaxInlineBinarySize)
	}
	if len(payload) > 3*limit {
		return "", nil, ErrTooLarge
	}
	decoded, err := url.PathUnescape(payload)
	if err != nil {
		return "", nil, fmt.Errorf("%w: invalid percent-encoding in data URI", ErrInvalidEncoding)
	}
	if isBase64 {
		data, err = DecodeBase64(decoded)
		return mediaType, data, err
	}
	if len(decoded) > chat.MaxInlineBinarySize {
		return "", nil, ErrTooLarge
	}
	return mediaType, []byte(decoded), nil
}

func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) < len(prefix) || !strings.EqualFold(s[:len(prefix)], prefix) {
		return s, false
	}
	return s[len(prefix):], true
}
