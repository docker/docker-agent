package gemini

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"strings"

	"google.golang.org/genai/interactions/models/interactions"

	"github.com/docker/docker-agent/pkg/attachment"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/modelinfo"
)

// convertDocument converts a chat.Document to Interactions content according
// to the model's capabilities. It returns nil for dropped documents.
func convertDocument(ctx context.Context, doc chat.Document, mc modelinfo.ModelCapabilities) (*interactions.Content, error) {
	strategy, reason := attachment.Decide(doc, mc)

	switch strategy {
	case attachment.StrategyDrop:
		slog.WarnContext(ctx, "attachment dropped", "reason", reason, "doc", doc.Name)
		return nil, nil

	case attachment.StrategyB64:
		return new(mediaContent(doc.MimeType, base64.StdEncoding.EncodeToString(doc.Source.InlineData))), nil

	case attachment.StrategyTXT:
		return new(textContent(attachment.TXTEnvelope(doc.Name, doc.MimeType, doc.Source.InlineText))), nil

	default:
		return nil, fmt.Errorf("unknown attachment strategy %d", strategy)
	}
}

func textContent(text string) interactions.Content {
	return interactions.NewContent(interactions.TextContent{Text: text})
}

// mediaContent wraps base64 data in the content type matching its MIME type.
func mediaContent(mimeType, data string) interactions.Content {
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		return interactions.NewContent(interactions.ImageContent{Data: &data, MimeType: new(interactions.ImageContentMimeType(mimeType))})
	case strings.HasPrefix(mimeType, "audio/"):
		return interactions.NewContent(interactions.AudioContent{Data: &data, MimeType: new(interactions.AudioContentMimeType(mimeType))})
	case strings.HasPrefix(mimeType, "video/"):
		return interactions.NewContent(interactions.VideoContent{Data: &data, MimeType: new(interactions.VideoContentMimeType(mimeType))})
	default:
		return interactions.NewContent(interactions.DocumentContent{Data: &data, MimeType: new(interactions.DocumentContentMimeType(mimeType))})
	}
}

// imageURLContent converts a base64 data URL to image content. Remote URLs
// are not supported.
func imageURLContent(imageURL *chat.MessageImageURL) (interactions.Content, bool) {
	if imageURL == nil {
		return interactions.Content{}, false
	}
	header, data, ok := strings.Cut(imageURL.URL, ",")
	if !ok || data == "" {
		return interactions.Content{}, false
	}
	mediaType, ok := strings.CutPrefix(header, "data:")
	if !ok {
		return interactions.Content{}, false
	}
	mimeType, isBase64 := strings.CutSuffix(mediaType, ";base64")
	if !isBase64 {
		return interactions.Content{}, false
	}
	if mimeType == "" {
		mimeType = "image/jpeg"
	}
	return mediaContent(mimeType, data), true
}

// functionResultSubcontent re-tags message content for a function result.
func functionResultSubcontent(content interactions.Content) (interactions.FunctionResultSubcontent, bool) {
	switch content.Type {
	case interactions.ContentTypeText:
		return interactions.NewFunctionResultSubcontent(*content.TextContent), true
	case interactions.ContentTypeImage:
		return interactions.NewFunctionResultSubcontent(*content.ImageContent), true
	case interactions.ContentTypeAudio:
		return interactions.NewFunctionResultSubcontent(*content.AudioContent), true
	case interactions.ContentTypeVideo:
		return interactions.NewFunctionResultSubcontent(*content.VideoContent), true
	case interactions.ContentTypeDocument:
		return interactions.NewFunctionResultSubcontent(*content.DocumentContent), true
	default:
		return interactions.FunctionResultSubcontent{}, false
	}
}
