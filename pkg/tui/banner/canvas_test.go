package banner

import (
	"image"
	"testing"

	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCanvasCoverJoinsBraille(t *testing.T) {
	t.Parallel()

	white := lipgloss.Color("#FFFFFF")
	base := lipgloss.NewStyle().Foreground(lipgloss.Color("#FF0000")).Render("⣀x ")
	viewport := image.Rect(0, 0, 3, 1)

	dot := NewCanvas(base, viewport, nil)
	dot.Dot(0, 0, white)
	dot.Dot(2, 0, white)
	assert.Equal(t, "⣀x ", ansi.Strip(dot.Render()), "plain dots pass behind glyphs")

	cover := NewCanvas(base, viewport, nil)
	cover.Dot(0, 1, lipgloss.Color("#000000"))
	cover.Cover(0, 0, white)
	cover.Cover(2, 0, white)
	got := cover.Render()
	assert.Equal(t, "⣃x ", ansi.Strip(got), "cover joins braille but not text")
	cell := uv.NewStyledString(got).Lines(ansi.GraphemeWidth)[0][0]
	assert.Equal(t, white, cell.Style.Fg, "cover color wins the cell")
}

func TestCanvasPreservesWideEmojiAndBackground(t *testing.T) {
	t.Parallel()

	bg := lipgloss.Color("#112233")
	fg := lipgloss.Color("#FFFFFF")
	base := lipgloss.NewStyle().Background(bg).Render("🚀a👩‍💻 ")
	viewport := image.Rect(0, 0, 6, 1)

	c := NewCanvas(base, viewport, nil)
	// Paint over wide emoji leading cells (cols 0, 3), trailing placeholders (cols 1, 4),
	// and the trailing colored blank cell (col 5).
	c.Dot(0, 0, fg)
	c.Cover(2, 0, fg)
	c.Dot(6, 0, fg)
	c.Cover(8, 0, fg)
	c.Dot(10, 0, fg)

	got := c.Render()
	assert.Equal(t, "🚀a👩‍💻⠁", ansi.Strip(got))

	lines := uv.NewStyledString(got).Lines(ansi.GraphemeWidth)
	require.Len(t, lines, 1)
	require.Len(t, lines[0], 4)

	assert.Equal(t, "🚀", lines[0][0].Content)
	assert.Equal(t, 2, lines[0][0].Width)
	assert.Equal(t, bg, lines[0][0].Style.Bg)

	assert.Equal(t, "a", lines[0][1].Content)
	assert.Equal(t, 1, lines[0][1].Width)
	assert.Equal(t, bg, lines[0][1].Style.Bg)

	assert.Equal(t, "👩‍💻", lines[0][2].Content)
	assert.Equal(t, 2, lines[0][2].Width)
	assert.Equal(t, bg, lines[0][2].Style.Bg)

	assert.Equal(t, "⠁", lines[0][3].Content)
	assert.Equal(t, 1, lines[0][3].Width)
	assert.Equal(t, bg, lines[0][3].Style.Bg)
	assert.Equal(t, fg, lines[0][3].Style.Fg)
}
