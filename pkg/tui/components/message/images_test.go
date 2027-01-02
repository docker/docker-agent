package message

import (
	"image/color"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/components/markdown"
	tuiimage "github.com/docker/docker-agent/pkg/tui/image"
)

func TestMarkdownImageStorePlaceholdersAndCodeBlockShift(t *testing.T) {
	tuiimage.SetRenderingEnabled(true)

	source := "https://example.com/chart.png"
	inline := testInlineImage(t, "fallback.png")
	store := newMarkdownImageStore()
	applied := store.ApplyLoaded(markdownImagesLoadedMsg{
		requested: []tuiimage.MarkdownReference{{Source: source}},
		images:    map[string]tuiimage.Inline{source: inline},
	})
	require.True(t, applied)

	content := "Before\n\n![chart\x1bD\x07](" + source + ")\n\nAfter"
	replaced, placeholders := store.Placeholders(content, 80)
	require.Len(t, placeholders, 1)
	assert.Contains(t, replaced, placeholders[0].token)
	assert.NotContains(t, replaced, source)

	joined := strings.Join(placeholders[0].lines, "\n")
	assert.Contains(t, joined, "cagent-image")
	assert.Contains(t, ansi.Strip(joined), "chart")
	assert.NotContains(t, joined, "\x07")
	assert.NotContains(t, joined, "\x1bD")

	rendered := strings.Join([]string{
		"line 0",
		"code before",
		placeholders[0].token,
		"line 3",
		"code after",
	}, "\n")
	blocks := []markdown.CodeBlock{
		{Content: "before", Line: 1},
		{Content: "after", Line: 4},
	}
	out, adjusted := replaceMarkdownImagePlaceholders(rendered, blocks, placeholders)
	assert.Contains(t, out, "cagent-image")
	assert.NotContains(t, out, placeholders[0].token)
	require.Len(t, adjusted, 2)
	assert.Equal(t, 1, adjusted[0].Line, "code block before placeholder must not shift")
	assert.Equal(t, 4+len(placeholders[0].lines)-1, adjusted[1].Line, "code block after placeholder must shift by added lines")
}

func TestMarkdownImageStoreApplyLoadedRetryAndVersion(t *testing.T) {
	t.Parallel()

	source := "https://example.com/missing.png"
	content := "![img](" + source + ")"
	store := newMarkdownImageStore()
	assert.Equal(t, 0, store.Version())
	assert.False(t, store.HasImages())

	cmd := store.SetContent(nil, content)
	require.NotNil(t, cmd)
	assert.True(t, store.loading[source])
	assert.Nil(t, store.LoadContent(nil, content), "in-flight source must not be scheduled twice")

	// Failed load clears loading state without bumping version so retry is allowed.
	applied := store.ApplyLoaded(markdownImagesLoadedMsg{
		requested: []tuiimage.MarkdownReference{{Source: source}},
		images:    map[string]tuiimage.Inline{},
	})
	assert.False(t, applied)
	assert.Equal(t, 0, store.Version())
	assert.False(t, store.HasImages())
	assert.Empty(t, store.loading)

	// Retry is now scheduled.
	cmd = store.LoadContent(nil, content)
	require.NotNil(t, cmd)

	// Successful load stores the image and bumps version.
	inline := testInlineImage(t, "img.png")
	applied = store.ApplyLoaded(markdownImagesLoadedMsg{
		requested: []tuiimage.MarkdownReference{{Source: source}},
		images:    map[string]tuiimage.Inline{source: inline},
	})
	assert.True(t, applied)
	assert.Equal(t, 1, store.Version())
	assert.True(t, store.HasImages())
	assert.Nil(t, store.LoadContent(nil, content), "already loaded source must not be scheduled again")
}

func TestMarkdownImageStoreIncrementalScanOffset(t *testing.T) {
	t.Parallel()

	first := testImageURI(t, color.RGBA{R: 255, A: 255})
	second := testImageURI(t, color.RGBA{B: 255, A: 255})

	store := newMarkdownImageStore()
	assert.Equal(t, -1, store.scanOffset)

	store.InitScan("plain text")
	assert.Equal(t, -1, store.scanOffset)

	store.InitScan("prefix ![unclosed")
	assert.Equal(t, len("prefix "), store.scanOffset)

	store.ClearScan()
	assert.Equal(t, -1, store.scanOffset)

	// Split "![" across chunks triggers the 1-byte lookback.
	content := "hello !"
	assert.Nil(t, store.ScanAppended(nil, content, 0))
	assert.Equal(t, -1, store.scanOffset)

	oldLen := len(content)
	content += "[one](" + first + ") ![two"
	cmd := store.ScanAppended(nil, content, oldLen)
	require.NotNil(t, cmd)
	assert.GreaterOrEqual(t, store.scanOffset, 0, "incomplete second opener must remain tracked")

	oldLen = len(content)
	content += "](" + second + ")"
	cmd = store.ScanAppended(nil, content, oldLen)
	require.NotNil(t, cmd)
	assert.Equal(t, -1, store.scanOffset, "resolved image clears scanOffset")
}
