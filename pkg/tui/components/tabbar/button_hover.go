package tabbar

import (
	"image/color"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

const (
	buttonHoverDuration = animation.FastDuration
	buttonPulseDuration = 280 * time.Millisecond
)

type tabButton struct {
	sessionID string
	plus      bool
}

type rgb8 struct{ r, g, b uint8 }

type buttonRGB struct {
	bg, fg rgb8
}

func colorToRGB8(c color.Color) rgb8 {
	r, g, b, _ := c.RGBA()
	return rgb8{uint8((r >> 8) & 0xff), uint8((g >> 8) & 0xff), uint8((b >> 8) & 0xff)}
}

func buttonColors(bg, fg color.Color, hover, pulse float64) (color.Color, color.Color) {
	// These are the composer's semantic palette equivalents of the
	// reference tab-hover and tab-press surfaces.
	if hover > 0 {
		bg = styles.BlendColor(bg, styles.BackgroundAlt, 0.3*hover)
		fg = styles.BlendColor(fg, styles.TextBright, 0.3*hover)
	}
	if pulse > 0 {
		bg = styles.BlendColor(bg, styles.Selected, 0.7*pulse)
		fg = styles.BlendColor(fg, styles.TextBright, 0.7*pulse)
	}
	return bg, fg
}

func buttonRGBOf(bg, fg color.Color, hover, pulse float64) buttonRGB {
	b, f := buttonColors(bg, fg, hover, pulse)
	return buttonRGB{bg: colorToRGB8(b), fg: colorToRGB8(f)}
}

func (t *TabBar) hoverFraction(button tabButton) float64 {
	return t.buttonHover.Fraction(button)
}

func (t *TabBar) plusPulseFraction() float64 {
	if t.plusPulse.Running() {
		return 1 - t.plusPulse.Value()
	}
	return 0
}

func (t *TabBar) plusStyle() lipgloss.Style {
	return buttonStyle(styles.Background, styles.MutedContrastFg(styles.Background), t.hoverFraction(tabButton{plus: true}), t.plusPulseFraction())
}

func buttonStyle(bg, fg color.Color, hover, pulse float64) lipgloss.Style {
	bg, fg = buttonColors(bg, fg, hover, pulse)
	return lipgloss.NewStyle().Background(bg).Foreground(fg)
}

// syncHoverRGB updates the cached quantized 8-bit RGB state of the plus button
// and all hovered/fading close buttons without string allocations, reporting
// whether any visible button color changed.
func (t *TabBar) syncHoverRGB() bool {
	plusRGB := buttonRGBOf(styles.Background, styles.MutedContrastFg(styles.Background), t.hoverFraction(tabButton{plus: true}), t.plusPulseFraction())
	changed := !t.hoverRGBValid || plusRGB != t.lastPlusRGB
	t.lastPlusRGB = plusRGB

	activeKeys := 0
	for _, tab := range t.tabs {
		bg := styles.Background
		if tab.IsActive {
			bg = styles.TabActiveBg
		}
		fg := styles.MutedContrastFg(bg)
		h := t.hoverFraction(tabButton{sessionID: tab.SessionID})
		if h > 0 {
			activeKeys++
			rgb := buttonRGBOf(bg, fg, h, 0)
			prev, ok := t.lastCloseRGB[tab.SessionID]
			if !ok {
				prev = buttonRGBOf(bg, fg, 0, 0)
			}
			if prev != rgb {
				changed = true
			}
			if t.lastCloseRGB == nil {
				t.lastCloseRGB = make(map[string]buttonRGB)
			}
			t.lastCloseRGB[tab.SessionID] = rgb
		} else if prev, ok := t.lastCloseRGB[tab.SessionID]; ok {
			if prev != buttonRGBOf(bg, fg, 0, 0) {
				changed = true
			}
			delete(t.lastCloseRGB, tab.SessionID)
		}
	}

	if len(t.lastCloseRGB) > activeKeys {
		for id := range t.lastCloseRGB {
			if t.hoverFraction(tabButton{sessionID: id}) == 0 {
				delete(t.lastCloseRGB, id)
			}
		}
	}

	t.hoverRGBValid = true
	return changed
}

// UpdateHover handles tab-local pointer cells; a negative x leaves the strip.
func (t *TabBar) UpdateHover(x int) tea.Cmd {
	var target tabButton
	if !t.drag.active {
		for _, z := range t.zones {
			if x >= z.startX && x < z.endX {
				switch {
				case z.isPlus:
					target.plus = true
				case z.isClose && z.tabIdx >= 0 && z.tabIdx < len(t.tabs):
					target.sessionID = t.tabs[z.tabIdx].SessionID
				}
				break
			}
		}
	}
	if target == t.hoveredButton {
		return nil
	}
	t.hoveredButton = target
	cmd := t.buttonHover.Set(target)
	t.syncHoverRGB()
	return cmd
}

// TickHover advances button fades on the owner's clock and marks the tick dirty
// only when the quantized 8-bit RGB state of a button actually changes.
func (t *TabBar) TickHover(tick animation.TickMsg) {
	hoverActive := t.buttonHover.Tick()
	pulseActive := t.plusPulse.Running()
	if pulseActive {
		t.plusPulse.Tick()
	}
	if !hoverActive && !pulseActive {
		return
	}
	if t.syncHoverRGB() {
		tick.MarkDirty()
	}
}

// ClearHover immediately resets pointer hover fades while letting an in-flight
// click pulse finish.
func (t *TabBar) ClearHover() {
	if t.buttonHover.Clear() {
		t.visualGeneration++
	}
	t.hoveredButton = tabButton{}
	t.hoverRGBValid = false
	clear(t.lastCloseRGB)
}

// CancelHover immediately resets all hover and click-pulse feedback when the
// strip loses visibility or focus.
func (t *TabBar) CancelHover() {
	t.ClearHover()
	if t.plusPulse.Running() {
		t.visualGeneration++
		t.plusPulse.Cancel()
	}
}
