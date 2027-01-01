package dialog

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/animation"
)

func TestRenderWrappedHelpLines(t *testing.T) {
	t.Parallel()

	assert.Nil(t, renderWrappedHelpLines(40))

	single := renderWrappedHelpLines(60, "o", "open", "Esc", "cancel")
	require.Len(t, single, 1)
	assert.Contains(t, ansi.Strip(single[0]), "open")
	assert.Contains(t, ansi.Strip(single[0]), "cancel")

	wrapped := renderWrappedHelpLines(22, "o", "open", "c", "copy", "s", "save", "Esc", "cancel")
	assert.Greater(t, len(wrapped), 1)
	joined := ansi.Strip(strings.Join(wrapped, " "))
	for _, want := range []string{"open", "copy", "save", "cancel"} {
		assert.Contains(t, joined, want)
	}
}

func TestSanitizeTerminalText(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "plain text", sanitizeTerminalText("plain text"))
	assert.Equal(t, "hello world", sanitizeTerminalText("\x1b[31mhello\x1b[0m world"))
	assert.Equal(t, "a b c d", sanitizeTerminalText("a\nb\tc\x7fd"))
	assert.Equal(t, "café — 日本語", sanitizeTerminalText("café — 日本語"))
}

func TestWrapHard(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "abcdef", wrapHard("abcdef", 0))
	assert.Equal(t, "abcdef", wrapHard("abcdef", -3))
	assert.Equal(t, "abc", wrapHard("abc", 5))
	assert.Equal(t, "abc", wrapHard("abc", 3))
	assert.Equal(t, "abc\ndef\ng", wrapHard("abcdefg", 3))
	assert.Equal(t, "αβ\nγδ\nε", wrapHard("αβγδε", 2))
}

func TestAuthDialogChromeHelpers(t *testing.T) {
	t.Parallel()

	unnamed := newAuthDialogChrome(t.Context(), LoginProvider{})
	assert.Equal(t, "Provider", unnamed.providerDisplayName())
	assert.Equal(t, "Sign In", unnamed.formatTitle("Sign In"))

	named := newAuthDialogChrome(t.Context(), LoginProvider{Name: "ChatGPT"})
	assert.Equal(t, "ChatGPT", named.providerDisplayName())
	assert.Equal(t, "Sign Out — ChatGPT", named.formatTitle("Sign Out"))

	now := time.Unix(1000, 0)
	named.now = func() time.Time { return now }
	named.resetSpinner()
	assert.Equal(t, 0, named.frame)
	frames := animation.Chat.Frames()
	require.NotEmpty(t, frames)
	assert.Equal(t, frames[0], named.spinnerGlyph(frames))
	assert.Equal(t, "⠋", named.spinnerGlyph(nil))

	now = now.Add(2 * loginSpinnerFrameDuration)
	named.advanceSpinner()
	assert.Equal(t, 2, named.frame)
	assert.Equal(t, frames[2%len(frames)], named.spinnerGlyph(frames))

	now = now.Add(2 * loginSpinnerFrameDuration)
	named.advanceSpinner()
	assert.Equal(t, 4, named.frame)
	assert.Equal(t, "⠋", named.spinnerGlyph(logoutSpinnerFrames), "logout spinner must wrap after 4 frames")
	assert.Equal(t, frames[4%len(frames)], named.spinnerGlyph(frames))
}

func TestAuthModalLayout(t *testing.T) {
	t.Parallel()

	t.Run("normal fit without scroll", func(t *testing.T) {
		t.Parallel()
		c := newAuthDialogChrome(t.Context(), LoginProvider{Name: "ChatGPT"})
		c.SetSize(100, 30)

		var sawScrollable []bool
		l := c.computeModalLayout(authModalSpec{
			title:      c.formatTitle("Sign In"),
			renderBody: func(int) string { return "line 1\nline 2" },
			renderFooter: func(width int, scrollable bool) []string {
				sawScrollable = append(sawScrollable, scrollable)
				return renderWrappedHelpLines(width, "Esc", "cancel")
			},
		})

		assert.Equal(t, []bool{false}, sawScrollable)
		assert.Equal(t, 2, l.viewport)
		assert.Empty(t, l.compact)
		assert.Len(t, l.footerLines, 1)
	})

	t.Run("scrollable footer and trimFooterToFit on short screen", func(t *testing.T) {
		t.Parallel()
		c := newAuthDialogChrome(t.Context(), LoginProvider{Name: "ChatGPT"})
		c.SetSize(80, 9)

		var sawScrollable []bool
		body := strings.Repeat("body line\n", 15)
		l := c.computeModalLayout(authModalSpec{
			title:      c.formatTitle("Sign In"),
			renderBody: func(int) string { return body },
			renderFooter: func(_ int, scrollable bool) []string {
				sawScrollable = append(sawScrollable, scrollable)
				return []string{"first row", "second row", "Esc cancel"}
			},
			trimFooterToFit: true,
		})

		assert.Equal(t, []bool{false, true}, sawScrollable)
		require.NotEmpty(t, l.footerLines)
		assert.Equal(t, "Esc cancel", l.footerLines[len(l.footerLines)-1])
		assert.Less(t, len(l.footerLines), 3)
	})

	t.Run("compact fallback on narrow screen", func(t *testing.T) {
		t.Parallel()
		c := newAuthDialogChrome(t.Context(), LoginProvider{Name: "ChatGPT"})
		c.SetSize(16, 24)

		l := c.computeModalLayout(authModalSpec{
			title:         c.formatTitle("Sign Out"),
			renderBody:    func(int) string { return "body" },
			renderFooter:  func(width int, _ bool) []string { return renderWrappedHelpLines(width, "Esc", "cancel") },
			renderCompact: func() string { return "compact view" },
		})

		assert.Equal(t, "compact view", l.compact)
		assert.Equal(t, "compact view", c.renderModal(l))
		assert.Equal(t, 1, l.dialogHeight())
	})

	t.Run("compact fallback on minViewport violation", func(t *testing.T) {
		t.Parallel()
		c := newAuthDialogChrome(t.Context(), LoginProvider{Name: "ChatGPT"})
		c.SetSize(80, 10)

		l := c.computeModalLayout(authModalSpec{
			title:         c.formatTitle("Sign Out"),
			renderBody:    func(int) string { return "status\nwarn" },
			renderFooter:  func(width int, _ bool) []string { return renderWrappedHelpLines(width, "y", "remove", "Esc", "cancel") },
			minViewport:   func(int) int { return 6 },
			renderCompact: func() string { return "resize to confirm" },
		})

		assert.Equal(t, "resize to confirm", l.compact)
	})
}

func TestLoginPlainCopy(t *testing.T) {
	t.Parallel()

	var p loginPlainCopy
	assert.False(t, p.active)
	assert.True(t, p.setActive(true))
	assert.False(t, p.setActive(true))
	assert.True(t, p.active)

	url := "https://example.com/" + strings.Repeat("a", 100)
	// Width 20 -> 6 wrapped lines; height 4 -> 3 visible URL lines, maxOffset = 3.
	p.handleScrollKey(tea.KeyPressMsg{Code: tea.KeyDown}, url, 20, 4)
	assert.Equal(t, 1, p.offset)

	p.handleScrollKey(tea.KeyPressMsg{Code: tea.KeyPgDown}, url, 20, 4)
	assert.Equal(t, 3, p.offset)

	p.handleScrollKey(tea.KeyPressMsg{Code: tea.KeyUp}, url, 20, 4)
	assert.Equal(t, 2, p.offset)

	p.handleScrollKey(tea.KeyPressMsg{Code: tea.KeyHome}, url, 20, 4)
	assert.Equal(t, 0, p.offset)

	p.handleScrollKey(tea.KeyPressMsg{Code: tea.KeyEnd}, url, 20, 4)
	assert.Equal(t, 3, p.offset)

	// Growing the viewport clamps offset back to 0 when all lines fit.
	p.clampOffset(url, 200, 10)
	assert.Equal(t, 0, p.offset)

	row, col := p.position(url, 20, 4)
	assert.Equal(t, 0, row)
	assert.Equal(t, 0, col)

	view := ansi.Strip(p.render(url, 40, 6, false, false, true))
	assert.Contains(t, view, "Copied")

	viewPending := ansi.Strip(p.render(url, 40, 6, true, false, false))
	assert.Contains(t, viewPending, "Copying…")

	viewFailed := ansi.Strip(p.render(url, 40, 6, false, true, false))
	assert.Contains(t, viewFailed, "Copy failed")

	p = loginPlainCopy{}
	assert.False(t, p.active)
	assert.Equal(t, 0, p.offset)
}
