package banner

import (
	"image"
	"image/color"
	"slices"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

type ink struct {
	bits byte
	fg   color.Color
	// cover lets the dots join braille already in the frame.
	cover bool
}

// Canvas collects braille dots in terminal dot coordinates (2×4 per cell) and
// paints them into blank cells of a rendered frame in a single pass.
type Canvas struct {
	base     string
	viewport image.Rectangle
	masks    []image.Rectangle
	cells    map[image.Point]ink
}

// NewCanvas paints over base, clipped to viewport and outside masks.
func NewCanvas(base string, viewport image.Rectangle, masks []image.Rectangle) *Canvas {
	return &Canvas{base: base, viewport: viewport, masks: masks, cells: map[image.Point]ink{}}
}

// Dot adds one braille dot; the first color painted into a cell wins.
func (c *Canvas) Dot(x, y int, fg color.Color) { c.add(x, y, fg, false) }

// Cover adds a dot resting on other dots: it joins braille already in the
// frame and its color wins the cell.
func (c *Canvas) Cover(x, y int, fg color.Color) { c.add(x, y, fg, true) }

func (c *Canvas) add(x, y int, fg color.Color, cover bool) {
	if x < 0 || y < 0 {
		return
	}
	at := image.Pt(x/2, y/4)
	if !at.In(c.viewport) || slices.ContainsFunc(c.masks, at.In) {
		return
	}
	cell := c.cells[at]
	if cell.fg == nil || (cover && !cell.cover) {
		cell.fg = fg
	}
	cell.cover = cell.cover || cover
	cell.bits |= brailleBits[x%2][y%4]
	c.cells[at] = cell
}

// Render returns the frame with dots painted in.
func (c *Canvas) Render() string {
	if len(c.cells) == 0 || c.viewport.Empty() {
		return c.base
	}
	screen := uv.NewScreenBuffer(c.viewport.Dx(), c.viewport.Dy())
	screen.Method = ansi.GraphemeWidth
	uv.NewStyledString(c.base).Draw(&screen, screen.Bounds())
	for at, ink := range c.cells {
		under := screen.CellAt(at.X, at.Y)
		if under == nil || under.Width != 1 {
			continue
		}
		bits := ink.bits
		if under.Content != "" && under.Content != " " {
			// Let dots pass behind text and controls rather than erase them.
			glyph, ok := brailleGlyph(under.Content)
			if !ok || !ink.cover {
				continue
			}
			bits |= glyph
		}
		cell := under.Clone()
		cell.Content = string('⠀' + rune(bits))
		cell.Width = 1
		cell.Style.Fg = ink.fg
		screen.SetCell(at.X, at.Y, cell)
	}
	return screen.Render()
}

func brailleGlyph(s string) (byte, bool) {
	r := []rune(s)
	if len(r) != 1 || r[0] < '⠀' || r[0] > '⣿' {
		return 0, false
	}
	return byte(r[0] - '⠀'), true //nolint:gosec // Range-checked braille offset.
}
