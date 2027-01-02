package dialog

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/styles"
)

// loginPlainCopy manages the borderless full-width plain-text authorization URL
// overlay used when the user toggles plain copy view in /login.
type loginPlainCopy struct {
	active bool
	offset int
}

type plainCopyLayout struct {
	width    int
	urlLines []string
	offset   int
	visible  int
}

func (p *loginPlainCopy) setActive(on bool) bool {
	if p.active == on {
		return false
	}
	p.active, p.offset = on, 0
	return true
}

func (p *loginPlainCopy) layout(authURL string, screenW, screenH int) plainCopyLayout {
	width := authDialogMaxWidth
	if screenW > 0 {
		width = screenW
	}
	width = max(1, width)
	urlLines := strings.Split(wrapHard(authURL, width), "\n")
	visible := len(urlLines)
	if screenH > 0 {
		visible = min(visible, max(1, screenH-1))
	}
	offset := min(max(0, p.offset), max(0, len(urlLines)-visible))
	return plainCopyLayout{width: width, urlLines: urlLines, offset: offset, visible: visible}
}

func (p *loginPlainCopy) clampOffset(authURL string, screenW, screenH int) {
	p.offset = p.layout(authURL, screenW, screenH).offset
}

func (p *loginPlainCopy) handleScrollKey(msg tea.KeyPressMsg, authURL string, screenW, screenH int) {
	l := p.layout(authURL, screenW, screenH)
	maxOffset := max(0, len(l.urlLines)-l.visible)
	if maxOffset == 0 {
		p.offset = 0
		return
	}
	switch {
	case key.Matches(msg, loginDialogKeys.Up):
		p.offset = max(0, l.offset-1)
	case key.Matches(msg, loginDialogKeys.Down):
		p.offset = min(maxOffset, l.offset+1)
	case key.Matches(msg, loginDialogKeys.PgUp):
		p.offset = max(0, l.offset-l.visible)
	case key.Matches(msg, loginDialogKeys.PgDown):
		p.offset = min(maxOffset, l.offset+l.visible)
	case key.Matches(msg, loginDialogKeys.Home):
		p.offset = 0
	case key.Matches(msg, loginDialogKeys.End):
		p.offset = maxOffset
	}
}

func (p *loginPlainCopy) position(authURL string, screenW, screenH int) (row, col int) {
	height := p.layout(authURL, screenW, screenH).visible + 1
	return max(0, (screenH-height)/2), 0
}

func (p *loginPlainCopy) render(authURL string, screenW, screenH int, copyPending, copyFailed, copied bool) string {
	l := p.layout(authURL, screenW, screenH)
	total := len(l.urlLines)
	rows := make([]string, 0, l.visible+1)
	for _, seg := range l.urlLines[l.offset : l.offset+l.visible] {
		pad := strings.Repeat(" ", max(0, l.width-ansi.StringWidth(seg)))
		rows = append(rows,
			ansi.SetHyperlink(authURL, loginAuthURLHyperlinkID)+
				styles.InfoStyle.Render(seg)+
				ansi.ResetHyperlink()+
				styles.BaseStyle.Render(pad),
		)
	}

	var prefix string
	switch {
	case copyPending:
		prefix = styles.MutedStyle.Render("Copying…") + "  "
	case copyFailed:
		prefix = styles.WarningStyle.Render("Copy failed") + "  "
	case copied:
		prefix = styles.SuccessStyle.Render("Copied") + "  "
	case total > l.visible:
		prefix = styles.MutedStyle.Render(fmt.Sprintf("%d-%d/%d", l.offset+1, l.offset+l.visible, total)) + "  "
	default:
		prefix = styles.MutedStyle.Render("Select URL") + "  "
	}

	keys := []string{"s", "save", "p", "dialog", "Esc", "cancel", "o", "open", "c", "copy"}
	if total > l.visible {
		keys = []string{"s", "save", "↑/↓", "", "p", "dialog", "Esc", "cancel"}
	}
	parts := make([]string, 0, len(keys)/2)
	for i := 0; i < len(keys); i += 2 {
		part := styles.HighlightWhiteStyle.Render(keys[i])
		if keys[i+1] != "" {
			part += " " + styles.SecondaryStyle.Render(keys[i+1])
		}
		parts = append(parts, part)
	}
	line := ansi.Truncate(prefix+strings.Join(parts, " "), l.width, "…")
	pad := strings.Repeat(" ", max(0, l.width-ansi.StringWidth(line)))
	rows = append(rows, line+styles.BaseStyle.Render(pad))
	return strings.Join(rows, "\n")
}
