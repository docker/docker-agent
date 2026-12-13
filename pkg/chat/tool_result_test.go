package chat

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
)

func TestToolDocumentPartValidData(t *testing.T) {
	t.Parallel()
	part, ok := ToolDocumentPart(tools.DocumentContent{
		Name:     "doc.txt",
		MimeType: "text/plain",
		Data:     "Zm9v",
	})
	require.True(t, ok)
	require.NotNil(t, part.Document)
	assert.Equal(t, "doc.txt", part.Document.Name)
	assert.Equal(t, "text/plain", part.Document.MimeType)
	assert.Equal(t, []byte("foo"), part.Document.Source.InlineData)
	assert.Equal(t, int64(3), part.Document.Size)
}

func TestToolDocumentPartInvalidBase64Dropped(t *testing.T) {
	t.Parallel()
	part, ok := ToolDocumentPart(tools.DocumentContent{
		Name:     "doc.txt",
		MimeType: "text/plain",
		Data:     "!!!",
	})
	assert.False(t, ok)
	assert.Nil(t, part.Document)
}

func TestToolDocumentPartEmptyDropped(t *testing.T) {
	t.Parallel()
	part, ok := ToolDocumentPart(tools.DocumentContent{
		Name:     "doc.txt",
		MimeType: "text/plain",
	})
	assert.False(t, ok)
	assert.Nil(t, part.Document)
}

func TestToolDocumentPartOversizePayloadRejected(t *testing.T) {
	t.Parallel()
	encoded := strings.Repeat("A", base64.StdEncoding.EncodedLen(MaxInlineBinarySize)+1)
	part, ok := ToolDocumentPart(tools.DocumentContent{
		Name:     "doc.txt",
		MimeType: "text/plain",
		Data:     encoded,
	})
	assert.False(t, ok)
	assert.Zero(t, part)
}

func TestToolDocumentPartWellFormedOversizePayloadRejected(t *testing.T) {
	t.Parallel()
	encoded := strings.Repeat("A", base64.StdEncoding.EncodedLen(MaxInlineBinarySize+3))
	part, ok := ToolDocumentPart(tools.DocumentContent{
		Name:     "doc.txt",
		MimeType: "text/plain",
		Data:     encoded,
	})
	assert.False(t, ok)
	assert.Zero(t, part)
}
