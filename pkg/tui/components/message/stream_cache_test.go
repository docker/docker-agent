package message

import (
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/styles"
)

func TestAssistantStreamCacheStablePrefixReuse(t *testing.T) {
	var cache assistantStreamCache
	style := styles.AssistantMessageStyle
	const width = 80
	header := actionRow(width-style.GetHorizontalFrameSize(), false, "copy")

	first := "# Heading\n\n```go\nfmt.Println(1)\n```\n\nFirst tail"
	seg1, blocks1, ok := cache.RenderedSegments(first, style, width, header)
	require.True(t, ok)
	require.NotEmpty(t, seg1.Header)
	require.NotEmpty(t, seg1.Stable)
	require.Len(t, blocks1, 1)
	assert.True(t, cache.HasLiveState())

	// Code block line in segments must be shifted by header height.
	_, rawBlocks, err := cache.RenderMarkdown(first, width-style.GetHorizontalFrameSize(), true)
	require.NoError(t, err)
	require.Len(t, rawBlocks, 1)
	assert.Equal(t, rawBlocks[0].Line+len(seg1.Header), blocks1[0].Line)

	priorStable := slices.Clone(seg1.Stable)
	second := first + "\n\nSecond paragraph\n\nNew tail"
	seg2, blocks2, ok := cache.RenderedSegments(second, style, width, header)
	require.True(t, ok)
	require.Greater(t, len(seg2.Stable), len(priorStable))
	assert.Equal(t, priorStable, seg2.Stable[:len(priorStable)], "existing stable lines must be preserved verbatim")
	require.Len(t, blocks2, 1)
	assert.Equal(t, blocks1[0].Line, blocks2[0].Line)
}

func TestAssistantStreamCacheResetOnWidthAndSettings(t *testing.T) {
	var cache assistantStreamCache
	cache.SetWorkingDir("/tmp")
	assert.Equal(t, "/tmp", cache.WorkingDir())

	style := styles.AssistantMessageStyle
	md := "Visit [example](https://example.com)\n\n```go\nprintln(1)\n```\n\nTail"

	assert.False(t, cache.SetShowLinkURLs(false), "setting unchanged value must be a no-op")
	assert.False(t, cache.ShowLinkURLs())

	wideHeader := actionRow(80-style.GetHorizontalFrameSize(), false, "copy")
	wide, blocks, ok := cache.RenderedSegments(md, style, 80, wideHeader)
	require.True(t, ok)
	require.Len(t, blocks, 1)

	// Width change rebuilds header and stable lines for the new width.
	narrowHeader := actionRow(32-style.GetHorizontalFrameSize(), false, "copy")
	narrow, _, ok := cache.RenderedSegments(md, style, 32, narrowHeader)
	require.True(t, ok)
	assert.NotEqual(t, lineWidthsForMessage(wide.Header), lineWidthsForMessage(narrow.Header))
	for _, line := range narrow.Header {
		assert.LessOrEqual(t, ansi.StringWidth(line), 32)
	}

	// Enabling showLinkURLs invalidates cached lines and updates renderer output.
	assert.True(t, cache.SetShowLinkURLs(true))
	assert.True(t, cache.ShowLinkURLs())
	assert.Empty(t, cache.lines.stableLines)
	withURLs, _, ok := cache.RenderedSegments(md, style, 80, wideHeader)
	require.True(t, ok)
	combined := ansi.Strip(strings.Join(append(slices.Clone(withURLs.Stable), withURLs.Tail...), "\n"))
	assert.Contains(t, combined, "https://example.com")

	// Reset clears cached lines while keeping configuration intact.
	cache.Reset()
	assert.Empty(t, cache.lines.stableLines)
	assert.Equal(t, "/tmp", cache.WorkingDir())
	assert.True(t, cache.ShowLinkURLs())

	// Transformed mode suppresses code blocks in both RenderMarkdown and RenderedSegments.
	cache.SetTransformed(true)
	_, segBlocks, ok := cache.RenderedSegments(md, style, 80, wideHeader)
	require.True(t, ok)
	assert.Empty(t, segBlocks)
	_, mdBlocks, err := cache.RenderMarkdown(md, 80-style.GetHorizontalFrameSize(), true)
	require.NoError(t, err)
	assert.Empty(t, mdBlocks)
}

func TestAssistantStreamCacheFinalizeReleasesLiveState(t *testing.T) {
	var cache assistantStreamCache
	style := styles.AssistantMessageStyle
	const width = 80
	header := actionRow(width-style.GetHorizontalFrameSize(), false, "copy")
	md := "# Title\n\nParagraph\n\nTail"

	assert.False(t, cache.HasLiveState())

	rendered, _, err := cache.RenderMarkdown(md, width-style.GetHorizontalFrameSize(), false)
	require.NoError(t, err)
	require.NotEmpty(t, rendered)
	assert.True(t, cache.HasLiveState())

	_, _, ok := cache.RenderedSegments(md, style, width, header)
	require.True(t, ok)
	assert.True(t, cache.HasLiveState())

	cache.Finalize()
	assert.False(t, cache.HasLiveState())
	assert.Nil(t, cache.renderer)
	assert.Empty(t, cache.lines.stableLines)
	assert.Empty(t, cache.lines.headerLines)
	assert.Empty(t, cache.segmentCodeBlocks)

	// Finalized RenderMarkdown uses a transient renderer without retaining live state.
	finalizedOut, _, err := cache.RenderMarkdown(md, width-style.GetHorizontalFrameSize(), true)
	require.NoError(t, err)
	assert.NotEmpty(t, finalizedOut)
	assert.False(t, cache.HasLiveState())
}
