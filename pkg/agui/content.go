package agui

import (
	"errors"
	"fmt"
	"mime"
	"slices"
	"strings"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/promptattach"
)

// AG-UI 1.0 part source types. The SDK has no constant for file.
const (
	sourceData = types.InputContentSourceTypeData
	sourceURL  = types.InputContentSourceTypeURL
	sourceFile = "file"
)

// unknownKind names a part of a type this version does not know, whose
// content is never read.
const unknownKind = "unknown"

var mediaKinds = []string{
	types.InputContentTypeImage, types.InputContentTypeAudio,
	types.InputContentTypeVideo, types.InputContentTypeDocument,
}

// maxMediaParts bounds the media parts a request adds to its thread: each one
// is materialized, an image resized, on the request path, then stored. The
// body limit bounds their bytes.
const maxMediaParts = 32

// countMedia returns the parts of parts that materialize processes: URL and
// file sources are skipped as they are.
func countMedia(parts []contentPart) int {
	n := 0
	for _, p := range parts {
		if p.isMedia() && p.skip == "" {
			n++
		}
	}
	return n
}

// contentPart is a validated content part. A media part holds its decoded
// bytes, or the reason it cannot be used.
type contentPart struct {
	kind string
	text string
	// mimeType is declared by the source, or by its data URI.
	mimeType string
	data     []byte
	// skip says why a media part is not used; its source is never kept.
	skip string
}

func (p contentPart) isMedia() bool { return p.kind != types.InputContentTypeText }

// decodeContent validates the content of a user or tool message: a string or
// a list of AG-UI 1.0 content parts. Parts' id, metadata and unknown fields
// are ignored. Errors never quote a source value.
func decodeContent(content any) ([]contentPart, error) {
	switch value := content.(type) {
	case nil:
		return nil, nil
	case string:
		return []contentPart{{kind: types.InputContentTypeText, text: value}}, nil
	case []any:
		parts := make([]contentPart, 0, len(value))
		for i, item := range value {
			part, err := decodePart(item)
			if err != nil {
				return nil, fmt.Errorf("content[%d]: %w", i, err)
			}
			parts = append(parts, part)
		}
		return parts, nil
	}
	return nil, errors.New("content must be a string or a list of content parts")
}

func decodePart(item any) (contentPart, error) {
	fields, ok := item.(map[string]any)
	if !ok {
		return contentPart{}, errors.New("must be an object")
	}
	kind, ok := fields["type"].(string)
	switch {
	case !ok:
		return contentPart{}, errors.New("type must be a string")
	case kind == types.InputContentTypeText:
		text, ok := fields["text"].(string)
		if !ok {
			return contentPart{}, errors.New("text must be a string")
		}
		return contentPart{kind: kind, text: text}, nil
	case kind == types.InputContentTypeBinary:
		return contentPart{kind: unknownKind, skip: `the "binary" part is retired in AG-UI 1.0`}, nil
	case !slices.Contains(mediaKinds, kind):
		// Skipped, as AG-UI has a reader strip a union member it does not
		// recognise. The type is the client's: bounded, quoted.
		return contentPart{kind: unknownKind, skip: fmt.Sprintf("type %.64q is unknown", kind)}, nil
	}

	source, ok := fields["source"].(map[string]any)
	if !ok {
		return contentPart{}, errors.New("source must be an object")
	}
	sourceType, _ := source["type"].(string)
	value, ok := source["value"].(string)
	if !ok {
		return contentPart{}, errors.New("source.value must be a string")
	}
	part := contentPart{kind: kind}
	// null is how some clients write an absent optional field.
	if raw := source["mimeType"]; raw != nil {
		mimeType, ok := raw.(string)
		if !ok {
			return contentPart{}, errors.New("source.mimeType must be a string")
		}
		if _, _, err := mime.ParseMediaType(mimeType); err != nil {
			return contentPart{}, errors.New("source.mimeType is not a valid MIME type")
		}
		part.mimeType = mimeType
	}

	switch sourceType {
	case sourceData:
		if part.mimeType == "" {
			return contentPart{}, errors.New("source.mimeType is required for a data source")
		}
		data, err := promptattach.DecodeBase64(value)
		if err != nil {
			part.skip = skipReason(err)
			return part, nil
		}
		part.data = data
	case sourceURL:
		if !hasPrefixFold(value, "data:") {
			part.skip = "URL sources are not fetched"
			return part, nil
		}
		mimeType, data, err := promptattach.DecodeDataURI(value)
		if err != nil {
			part.skip = skipReason(err)
			return part, nil
		}
		if part.mimeType == "" {
			part.mimeType = mimeType
		}
		part.data = data
	case sourceFile:
		// A handle is opaque: never fetched, parsed or echoed.
		part.skip = "file sources are not resolved"
	default:
		return contentPart{}, errors.New("source.type must be one of data, url, file")
	}
	return part, nil
}

// hasContent reports whether parts give the model something to answer.
func hasContent(parts []contentPart) bool {
	for _, p := range parts {
		if p.isMedia() || strings.TrimSpace(p.text) != "" {
			return true
		}
	}
	return false
}

// attachments is the content of messages, as stored: their text, and the
// parts the model gets when a media part is used. The runtime gives the hooks
// the text of both, text documents included.
type attachments struct {
	// texts is the text of each message: text parts, placeholders and notes.
	texts []string
	parts []chat.MessagePart
	used  bool
	// warnings name the skipped parts, never their content.
	warnings []string
	// offset numbers the parts of merged messages as one prompt.
	offset int
}

// add materializes the parts of the message at index msgIndex of the input.
// It returns the text of the message: text parts, placeholders and notes.
func (a *attachments) add(msgIndex int, parts []contentPart) string {
	var texts []string
	appendText := func(text string) {
		if text == "" {
			return
		}
		texts = append(texts, text)
		a.parts = append(a.parts, chat.MessagePart{Type: chat.MessagePartTypeText, Text: text})
	}
	var markers []string
	for i, p := range parts {
		if !p.isMedia() {
			appendText(p.text)
			continue
		}
		n := a.offset + i
		doc, note, reason := materialize(p)
		if reason != "" {
			appendText(fmt.Sprintf("[Attachment: %s %d (content unavailable)]", p.kind, n))
			a.warnings = append(a.warnings, fmt.Sprintf("messages[%d].content[%d]: %s part skipped: %s", msgIndex, i, p.kind, reason))
			continue
		}
		a.used = true
		a.parts = append(a.parts, chat.MessagePart{Type: chat.MessagePartTypeDocument, Document: doc})
		appendText(note)
		markers = append(markers, fmt.Sprintf("[Attachment: %s %d]", p.kind, n))
	}
	a.offset += len(parts)
	// A media-only message keeps some text: once the model's modalities strip
	// its parts, an empty message is refused, and replayed on every turn.
	if strings.TrimSpace(strings.Join(texts, "")) == "" {
		for _, marker := range markers {
			appendText(marker)
		}
	}
	text := strings.Join(texts, "\n")
	a.texts = append(a.texts, text)
	return text
}

// multiContent returns the parts to store, or nil when the messages are text
// only: the stored message then looks as it did before attachments.
func (a *attachments) multiContent() []chat.MessagePart {
	if !a.used {
		return nil
	}
	return a.parts
}

// materialize turns a media part into a document, or returns why it cannot.
func materialize(p contentPart) (*chat.Document, string, string) {
	if p.skip != "" {
		return nil, "", p.skip
	}
	mediaType, _, _ := mime.ParseMediaType(p.mimeType)
	kind := p.kind
	if kind == types.InputContentTypeDocument && strings.HasPrefix(mediaType, "audio/") {
		kind = types.InputContentTypeAudio
	}
	switch kind {
	case types.InputContentTypeImage, types.InputContentTypeVideo:
		if !strings.HasPrefix(mediaType, kind+"/") {
			return nil, "", "the MIME type does not match the part type"
		}
		// An SVG image is XML: it would reach the model as text.
		if promptattach.IsText(mediaType) {
			return nil, "", "the " + kind + " format is not supported"
		}
	case types.InputContentTypeAudio:
		canonical, ok := promptattach.AudioMIME(p.mimeType)
		if !ok {
			return nil, "", "the audio MIME type is not supported"
		}
		if len(p.data) == 0 {
			return nil, "", "the audio is empty"
		}
		doc := &chat.Document{Name: p.kind, MimeType: canonical, Size: int64(len(p.data)), Source: chat.DocumentSource{InlineData: p.data}}
		return doc, promptattach.AudioNote, ""
	}
	doc, note, err := promptattach.Document(p.kind, p.mimeType, chat.DocumentSource{InlineData: p.data})
	if err != nil {
		return nil, "", skipReason(err)
	}
	return doc, note, ""
}

func skipReason(err error) string {
	switch {
	case errors.Is(err, promptattach.ErrUndecodable):
		return "the image cannot be decoded"
	case errors.Is(err, promptattach.ErrTooManyPixels):
		return "the image has too many pixels"
	case errors.Is(err, promptattach.ErrInvalidText):
		return "the text is not valid UTF-8 or is too large"
	case errors.Is(err, promptattach.ErrTooLarge):
		return "the content is too large"
	case errors.Is(err, promptattach.ErrInvalidMIMEType):
		return "the MIME type is invalid"
	case errors.Is(err, promptattach.ErrInvalidEncoding):
		return "the data is not valid base64 or a valid data URI"
	}
	return "the content cannot be used"
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}
