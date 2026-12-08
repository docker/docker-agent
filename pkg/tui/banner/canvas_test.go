package banner

import (
	"image"
	"testing"

	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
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
