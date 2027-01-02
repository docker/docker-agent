package markdown

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestTableRenderer(width int) tableRenderer {
	styles := getGlobalStyles()
	inline := &inlineRenderer{}
	inline.Reset(styles, "", false)
	return tableRenderer{
		styles: styles,
		width:  width,
		inline: inline,
	}
}

func TestTableRenderer_RejectsInvalidInput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		lines []string
	}{
		{
			name:  "empty",
			lines: nil,
		},
		{
			name:  "single line",
			lines: []string{"| A | B |"},
		},
		{
			name:  "no pipe on first line",
			lines: []string{"plain text", "| --- | --- |"},
		},
		{
			name:  "invalid separator characters",
			lines: []string{"| A | B |", "| not-a-sep | --- |"},
		},
		{
			name:  "second line has no pipe",
			lines: []string{"| A | B |", "plain text"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tr := newTestTableRenderer(80)
			var out strings.Builder
			out.WriteString("prefix\n")

			consumed, ok := tr.Render(&out, tc.lines)
			assert.False(t, ok)
			assert.Equal(t, 0, consumed)
			assert.Equal(t, "prefix\n", out.String())
		})
	}
}

func TestTableRenderer_FastPath(t *testing.T) {
	t.Parallel()

	tr := newTestTableRenderer(80)
	lines := []string{
		"| Name | Role |",
		"| --- | --- |",
		"| **Alice** | Engineer |",
		"| Bob | `Ops` |",
		"trailing paragraph",
	}

	var out strings.Builder
	consumed, ok := tr.Render(&out, lines)
	require.True(t, ok)
	assert.Equal(t, 4, consumed)

	rendered := out.String()
	plain := stripANSI(rendered)
	assert.Contains(t, plain, "Name")
	assert.Contains(t, plain, "─┼─")
	assert.Contains(t, plain, "Alice")
	assert.Contains(t, plain, "Engineer")
	assert.Contains(t, plain, "Bob")
	assert.Contains(t, plain, "Ops")
	assert.NotContains(t, plain, "trailing paragraph")
	assertTableColumnsAligned(t, rendered)

	// Header row must be bold.
	firstLine := strings.Split(rendered, "\n")[0]
	assert.Contains(t, firstLine, tr.styles.ansiBold.prefix)
}

func TestTableRenderer_WrappedPath(t *testing.T) {
	t.Parallel()

	tr := newTestTableRenderer(24)
	lines := []string{
		"| Column | Description |",
		"| --- | --- |",
		"| Alpha | This is a long description that must wrap across lines |",
		"| Beta | Short |",
	}

	var out strings.Builder
	consumed, ok := tr.Render(&out, lines)
	require.True(t, ok)
	assert.Equal(t, 4, consumed)

	rendered := out.String()
	plainLines := strings.Split(strings.TrimRight(stripANSI(rendered), "\n"), "\n")
	// Header + separator + wrapped Alpha row (>1 line) + blank row + Beta row
	assert.Greater(t, len(plainLines), 5)
	assert.Contains(t, stripANSI(rendered), "Alpha")
	assert.Contains(t, stripANSI(rendered), "Beta")
	assertTableColumnsAligned(t, rendered)
}
