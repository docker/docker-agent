//go:build !js || !wasm || !docker_agent_wasm_small

// Like chat's attach-time pipeline it builds on, left out of the small
// WebAssembly build.

package attachment

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"mime"
	"strings"
	"unicode/utf8"

	"github.com/docker/docker-agent/pkg/chat"
)

// maxImagePixels bounds the decoded size of an attached image.
const maxImagePixels = 16_000_000

// DecodeBase64 decodes attachment data, refusing more than chat.MaxInlineBinarySize.
func DecodeBase64(encoded string) ([]byte, error) {
	if len(encoded) > base64.StdEncoding.EncodedLen(chat.MaxInlineBinarySize) {
		return nil, errors.New("attachment too large")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) > chat.MaxInlineBinarySize {
		return nil, errors.New("invalid attachment data")
	}
	return data, nil
}

// Document validates attached content and turns it into a chat document:
// text stays text, images are checked and resized. The note, when set,
// tells the model what was changed.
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
		if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxImagePixels/cfg.Height {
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
