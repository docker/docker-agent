package markdown

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCodeBlockRenderer_EmptyCode(t *testing.T) {
	t.Parallel()

	var r codeBlockRenderer
	r.Reset(getGlobalStyles(), false)

	var out strings.Builder
	r.Render(&out, "", "go", 60)

	assert.Equal(t, "\n", out.String())
	assert.Empty(t, r.Blocks())
}

func TestCodeBlockRenderer_RecordsLineCoordinatesAndCopyIcon(t *testing.T) {
	t.Parallel()

	var r codeBlockRenderer
	r.Reset(getGlobalStyles(), false)

	var out strings.Builder
	out.WriteString("intro line 0\nintro line 1\n")

	code := "fmt.Println(\"hi\")"
	r.Render(&out, code, "go", 60)

	require.Len(t, r.Blocks(), 1)
	assert.Equal(t, code, r.Blocks()[0].Content)
	assert.Equal(t, 2, r.Blocks()[0].Line)

	lines := strings.Split(out.String(), "\n")
	require.Greater(t, len(lines), 3)
	assert.Contains(t, stripANSI(lines[2]), CodeBlockCopyIcon)
	assert.Contains(t, stripANSI(lines[3]), `fmt.Println("hi")`)
}

func TestCodeBlockRenderer_HideCopyIconAndNarrowWidths(t *testing.T) {
	t.Parallel()

	t.Run("hideCopyIcon suppresses icon and block entry", func(t *testing.T) {
		t.Parallel()

		var r codeBlockRenderer
		r.Reset(getGlobalStyles(), true)

		var out strings.Builder
		r.Render(&out, "x := 1", "go", 60)

		assert.Empty(t, r.Blocks())
		assert.NotContains(t, stripANSI(out.String()), CodeBlockCopyIcon)
		assert.Contains(t, stripANSI(out.String()), "x := 1")
	})

	t.Run("width below padding threshold drops padding and still shows icon when it fits", func(t *testing.T) {
		t.Parallel()

		var r codeBlockRenderer
		r.Reset(getGlobalStyles(), false)

		var out strings.Builder
		r.Render(&out, "x := 1", "go", 20)

		require.Len(t, r.Blocks(), 1)
		lines := strings.Split(out.String(), "\n")
		assert.Contains(t, stripANSI(lines[0]), CodeBlockCopyIcon)
		// With padding disabled (< 24), code starts at column 0.
		assert.True(t, strings.HasPrefix(stripANSI(lines[1]), "x := 1"))
	})

	t.Run("width narrower than icon suppresses icon and block entry", func(t *testing.T) {
		t.Parallel()

		var r codeBlockRenderer
		r.Reset(getGlobalStyles(), false)

		var out strings.Builder
		r.Render(&out, "abc", "text", 2)

		assert.Empty(t, r.Blocks())
		assert.NotContains(t, stripANSI(out.String()), CodeBlockCopyIcon)
	})
}

func TestCodeBlockRenderer_IndentWrappingSGRAndAutoLinks(t *testing.T) {
	t.Parallel()

	var r codeBlockRenderer
	r.Reset(getGlobalStyles(), false)

	var out strings.Builder
	code := "\x1b[32malpha beta gamma\x1b[0m\nhttps://example.com/docs"
	r.RenderWithIndent(&out, code, "text", "    ", 20)

	require.Len(t, r.Blocks(), 1)
	rendered := out.String()
	assert.Contains(t, rendered, "\x1b]8;;https://example.com/docs\a")

	// Every non-empty rendered line must start with the requested indent.
	lines := strings.Split(strings.TrimRight(rendered, "\n"), "\n")
	require.GreaterOrEqual(t, len(lines), 4)
	for _, line := range lines {
		assert.True(t, strings.HasPrefix(line, "    "), "line missing indent: %q", line)
	}
}

func TestCodeBlockRenderer_MermaidDoesNotRecordCopyBlock(t *testing.T) {
	t.Parallel()

	var r codeBlockRenderer
	r.Reset(getGlobalStyles(), false)

	var out strings.Builder
	r.Render(&out, "graph LR\n  A --> B", "mermaid", 80)

	assert.Empty(t, r.Blocks())
	plain := stripANSI(out.String())
	assert.Contains(t, plain, "A")
	assert.Contains(t, plain, "B")
}

func TestCodeBlockRenderer_ResetReusesSliceCapacity(t *testing.T) {
	t.Parallel()

	var r codeBlockRenderer
	r.Reset(getGlobalStyles(), false)

	var out strings.Builder
	r.Render(&out, "first", "text", 40)
	r.Render(&out, "second", "text", 40)
	require.Len(t, r.Blocks(), 2)
	prevCap := cap(r.Blocks())

	r.Reset(getGlobalStyles(), true)
	assert.Empty(t, r.Blocks())
	assert.Equal(t, prevCap, cap(r.Blocks()))
	assert.True(t, r.hideCopyIcon)
}
