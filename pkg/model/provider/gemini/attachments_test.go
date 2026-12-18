package gemini

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai/interactions/models/interactions"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/modelinfo"
)

// minJPEG is a minimal JPEG magic-byte header for use in tests.
var minJPEG = []byte{0xFF, 0xD8, 0xFF, 0xE0}

// TestConvertDocumentGemini_StrategyB64_Image verifies that an image document
// with InlineData and a vision-capable model produces a Blob part (not a text part).
func TestConvertDocumentGemini_StrategyB64_Image(t *testing.T) {
	t.Parallel()
	doc := chat.Document{
		Name:     "photo.jpg",
		MimeType: "image/jpeg",
		Source:   chat.DocumentSource{InlineData: minJPEG},
	}

	visionCaps := modelinfo.CapsWith(true, true, false, false)
	part, err := convertDocument(t.Context(), doc, visionCaps)
	require.NoError(t, err)
	require.NotNil(t, part, "expected a non-nil part for B64 image")
	require.NotNil(t, part.ImageContent, "expected image content, not text")
	assert.Equal(t, base64.StdEncoding.EncodeToString(minJPEG), *part.ImageContent.Data)
	assert.Equal(t, "image/jpeg", string(*part.ImageContent.MimeType))
}

// TestConvertDocumentGemini_StrategyB64_ImageDropped verifies that an image is
// dropped when the model does not support vision.
func TestConvertDocumentGemini_StrategyB64_ImageDropped(t *testing.T) {
	t.Parallel()
	doc := chat.Document{
		Name:     "photo.jpg",
		MimeType: "image/jpeg",
		Source:   chat.DocumentSource{InlineData: minJPEG},
	}

	textOnlyCaps := modelinfo.CapsWith(false, false, false, false)
	part, err := convertDocument(t.Context(), doc, textOnlyCaps)
	require.NoError(t, err)
	assert.Nil(t, part, "image should be dropped for text-only model")
}

func TestConvertDocumentGemini_StrategyTXT(t *testing.T) {
	t.Parallel()
	doc := chat.Document{
		Name:     "readme.md",
		MimeType: "text/markdown",
		Source:   chat.DocumentSource{InlineText: "# Read Me"},
	}

	part, err := convertDocument(t.Context(), doc, modelinfo.ModelCapabilities{})
	require.NoError(t, err)
	require.NotNil(t, part)
	require.NotNil(t, part.TextContent)
	assert.Contains(t, part.TextContent.Text, "readme-md")
	assert.Contains(t, part.TextContent.Text, "text-markdown")
	assert.Contains(t, part.TextContent.Text, "# Read Me")
}

func TestConvertDocumentGemini_StrategyTXT_Envelope(t *testing.T) {
	t.Parallel()
	doc := chat.Document{
		Name:     "data.csv",
		MimeType: "text/csv",
		Source:   chat.DocumentSource{InlineText: "col1,col2"},
	}

	part, err := convertDocument(t.Context(), doc, modelinfo.ModelCapabilities{})
	require.NoError(t, err)
	require.NotNil(t, part)
	require.NotNil(t, part.TextContent)
	assert.True(t, strings.HasPrefix(part.TextContent.Text, "<document"), "should be wrapped in envelope")
}

func TestConvertDocumentGemini_Drop_NoContent(t *testing.T) {
	t.Parallel()
	doc := chat.Document{
		Name:     "empty.txt",
		MimeType: "text/plain",
		Source:   chat.DocumentSource{},
	}

	part, err := convertDocument(t.Context(), doc, modelinfo.ModelCapabilities{})
	require.NoError(t, err)
	assert.Nil(t, part, "should be nil when no inline content")
}

func TestConvertDocument_JSONText(t *testing.T) {
	t.Parallel()
	doc := chat.Document{Name: "settings.json", MimeType: "application/json", Source: chat.DocumentSource{InlineText: `{"enabled":true}`}}
	part, err := convertDocument(t.Context(), doc, modelinfo.ModelCapabilities{})
	require.NoError(t, err)
	require.NotNil(t, part)
	require.NotNil(t, part.TextContent)
	assert.Contains(t, part.TextContent.Text, doc.Source.InlineText)
}

func TestConvertDocumentGeminiAudio(t *testing.T) {
	t.Parallel()
	for _, mime := range []string{"audio/wav", "audio/mpeg", "audio/ogg", "audio/pcm; rate=24000"} {
		doc := chat.Document{Name: "audio", MimeType: mime, Source: chat.DocumentSource{InlineData: []byte{0, 1, 255}}}
		part, err := convertDocument(t.Context(), doc, modelinfo.CapsWith(false, false, true, false))
		require.NoError(t, err)
		require.NotNil(t, part)
		require.NotNil(t, part.AudioContent)
		assert.Equal(t, mime, string(*part.AudioContent.MimeType))
		assert.Equal(t, base64.StdEncoding.EncodeToString(doc.Source.InlineData), *part.AudioContent.Data)
		part, err = convertDocument(t.Context(), doc, modelinfo.CapsWith(false, false, false, false))
		require.NoError(t, err)
		assert.Nil(t, part)
	}
}

func TestConvertDocument_MediaContentByMIMEType(t *testing.T) {
	t.Parallel()
	caps := modelinfo.CapsWith(true, true, true, true)
	for _, tc := range []struct {
		mime string
		kind interactions.ContentType
	}{
		{"image/png", interactions.ContentTypeImage},
		{"audio/wav", interactions.ContentTypeAudio},
		{"application/pdf", interactions.ContentTypeDocument},
	} {
		doc := chat.Document{Name: "file", MimeType: tc.mime, Source: chat.DocumentSource{InlineData: []byte{1, 2, 3}}}
		part, err := convertDocument(t.Context(), doc, caps)
		require.NoError(t, err)
		require.NotNil(t, part, tc.mime)
		assert.Equal(t, tc.kind, part.Type, tc.mime)
	}
}

func TestImageURLContent(t *testing.T) {
	t.Parallel()
	content, ok := imageURLContent(&chat.MessageImageURL{URL: "data:image/webp;base64,AQID"})
	require.True(t, ok)
	require.NotNil(t, content.ImageContent)
	assert.Equal(t, "AQID", *content.ImageContent.Data)
	assert.Equal(t, "image/webp", string(*content.ImageContent.MimeType))

	for _, url := range []string{"https://example.com/cat.png", "data:image/png,raw", "data:image/png;base64,", ""} {
		_, ok := imageURLContent(&chat.MessageImageURL{URL: url})
		assert.False(t, ok, url)
	}
}
