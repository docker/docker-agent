package markdown

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInlineRenderer_RenderAndWidth(t *testing.T) {
	t.Parallel()

	styles := getGlobalStyles()
	var r inlineRenderer
	r.Reset(styles, "", false)

	tests := []struct {
		name      string
		input     string
		wantPlain string
		wantWidth int
	}{
		{
			name:      "empty",
			input:     "",
			wantPlain: "",
			wantWidth: 0,
		},
		{
			name:      "plain text fast path",
			input:     "hello world",
			wantPlain: "hello world",
			wantWidth: 11,
		},
		{
			name:      "bold italic strikethrough and code",
			input:     "**bold** *italic* **_both_** ~~gone~~ `code`",
			wantPlain: "bold italic both gone code",
			wantWidth: 26,
		},
		{
			name:      "escaped markers",
			input:     `\*literal\* and \` + "`backtick`",
			wantPlain: "*literal* and `backtick`",
			wantWidth: 24,
		},
		{
			name:      "footnote reference",
			input:     "see note[^1]",
			wantPlain: "see note[^1]",
			wantWidth: 12,
		},
		{
			name:      "inline latex",
			input:     `value $\alpha$`,
			wantPlain: "value α",
			wantWidth: 7,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var rr inlineRenderer
			rr.Reset(styles, "", false)

			rendered, width := rr.RenderWithWidth(tc.input)
			assert.Equal(t, tc.wantPlain, stripANSI(rendered))
			assert.Equal(t, tc.wantWidth, width)
			assert.Equal(t, rendered, rr.Render(tc.input))
		})
	}
}

func TestInlineRenderer_RenderWithStyleRestoresContext(t *testing.T) {
	t.Parallel()

	styles := getGlobalStyles()
	var r inlineRenderer
	r.Reset(styles, "", false)

	headingStyle := styles.ansiHeadings[0]
	rendered := r.RenderWithStyle("Heading `code` *ital* **bold**", headingStyle)

	assert.Equal(t, "Heading code ital bold", stripANSI(rendered))
	// Inline code resets SGR, so the renderer must restore headingStyle.prefix immediately after it.
	codeEnd := strings.Index(rendered, "code")
	require.Positive(t, codeEnd)
	afterCode := rendered[codeEnd+len("code"):]
	assert.Contains(t, afterCode, headingStyle.prefix)
	// Italic inside heading preserves italic SGR.
	assert.Contains(t, rendered, "\x1b[3m")
}

func TestInlineRenderer_LinksAndOptions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "guide.md"), []byte("# hi\n"), 0o600))

	styles := getGlobalStyles()
	var r inlineRenderer

	// Clickable HTTP link without showLinkURLs
	r.Reset(styles, dir, false)
	out, w := r.RenderWithWidth("[Docs](https://example.com)")
	assert.Equal(t, "Docs", stripANSI(out))
	assert.Equal(t, 4, w)
	assert.Contains(t, out, "\x1b]8;;https://example.com\a")

	// Relative file link with workingDir and showLinkURLs enabled
	r.Reset(styles, dir, true)
	out, w = r.RenderWithWidth("[Guide](guide.md)")
	assert.Equal(t, "Guide (guide.md)", stripANSI(out))
	assert.Equal(t, len("Guide (guide.md)"), w)
	assert.Contains(t, out, "\x1b]8;;file://")

	// Non-clickable link (e.g., javascript: scheme) falls back to plain text + target
	out, w = r.RenderWithWidth("[Click](javascript:alert(1))")
	assert.Equal(t, "Click (javascript:alert(1))", stripANSI(out))
	assert.Equal(t, len("Click (javascript:alert(1))"), w)
	assert.NotContains(t, out, "\x1b]8;;")

	// Auto-linked bare URL
	out, w = r.RenderWithWidth("visit https://example.com/a_(b) now")
	assert.Equal(t, "visit https://example.com/a_(b) now", stripANSI(out))
	assert.Equal(t, len("visit https://example.com/a_(b) now"), w)
	assert.Contains(t, out, "\x1b]8;;https://example.com/a_(b)\a")
}

func TestInlineRenderer_ResetClearsState(t *testing.T) {
	t.Parallel()

	styles := getGlobalStyles()
	var r inlineRenderer
	r.Reset(styles, "/nonexistent", true)

	// Render text with an unclosed SGR sequence via RenderWithStyleTo so r.sgr is populated.
	var sb strings.Builder
	r.RenderWithStyleTo(&sb, "\x1b[31mred text", styles.ansiText)
	assert.NotEqual(t, sgrState{}, r.sgr)

	// Reset must clear sgr, workingDir, and showLinkURLs.
	r.Reset(styles, "", false)
	assert.Equal(t, sgrState{}, r.sgr)
	assert.Empty(t, r.workingDir)
	assert.False(t, r.showLinkURLs)

	out := r.Render("[Docs](https://example.com)")
	assert.Equal(t, "Docs", stripANSI(out))
	assert.NotContains(t, out, "\x1b[31m")
}
