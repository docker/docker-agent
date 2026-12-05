// Package promptattach turns attachments a protocol client sends inline with a
// prompt into session documents, with bounded decoding.
package promptattach

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"mime"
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

// DecodeBase64 decodes standard base64 of at most chat.MaxInlineBinarySize
// decoded bytes.
func DecodeBase64(encoded string) ([]byte, error) {
	data, err := chat.DecodeBase64Bounded(encoded, chat.MaxInlineBinarySize)
	if err != nil {
		if errors.Is(err, chat.ErrInlineDataTooLarge) {
			return nil, errors.New("attachment too large")
		}
		return nil, errors.New("invalid attachment data")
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
		return nil, "", err
	}
	if len(source.InlineData) > chat.MaxInlineBinarySize {
		return nil, "", errors.New("attachment too large")
	}
	if source.InlineData != nil && (strings.HasPrefix(mediaType, "text/") || mediaType == "application/json" || mediaType == "application/xml" || strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml")) {
		if !utf8.Valid(source.InlineData) {
			return nil, "", errors.New("invalid text attachment")
		}
		source.InlineText = string(source.InlineData)
		source.InlineData = nil
	}
	if source.InlineData == nil && (len(source.InlineText) > chat.MaxInlineFileSize || !utf8.ValidString(source.InlineText)) {
		return nil, "", errors.New("invalid text attachment")
	}
	doc := &chat.Document{Name: name, MimeType: mediaType, Source: source, Size: int64(len(source.InlineText) + len(source.InlineData))}
	if source.InlineData != nil && strings.HasPrefix(mediaType, "image/") {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(source.InlineData))
		if err != nil {
			return nil, "", err
		}
		if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > MaxImagePixels/cfg.Height {
			return nil, "", errors.New("image dimensions too large")
		}
		doc.MimeType = chat.DetectMimeTypeByContent(source.InlineData)
		processed, resized, err := chat.ProcessAttachmentWithMetadata(chat.MessagePart{Type: chat.MessagePartTypeDocument, Document: doc})
		if err != nil {
			return nil, "", err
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
