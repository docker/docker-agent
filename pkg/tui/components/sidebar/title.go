package sidebar

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/core/input"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

type pendingTitleEdit struct {
	confirmedTitle     string
	confirmedGenerated bool
	confirmedOrder     session.TitleOrder
	latestID           uint64
}

// titleEditor owns the session title, inline editing state, optimistic edit
// rollback bookkeeping, double-click tracking, and title regeneration state.
type titleEditor struct {
	title         string
	order         session.TitleOrder
	pending       *pendingTitleEdit
	nextEditID    uint64
	regenerating  bool
	generated     bool
	editing       bool
	input         input.Text
	lastClickTime time.Time
}

func newTitleEditor(onCursorChange func()) titleEditor {
	ti := input.NewText()
	ti.Placeholder = "Session title"
	ti.CharLimit = 50
	ti.Prompt = "" // No prompt to maximize usable width in collapsed sidebar
	if onCursorChange != nil {
		ti.OnCursorChange(onCursorChange)
	}
	return titleEditor{
		title: "New session",
		input: ti,
	}
}

// handleClick records a click on the title area and returns true on double-click.
func (t *titleEditor) handleClick() bool {
	now := time.Now()
	if now.Sub(t.lastClickTime) < styles.DoubleClickThreshold {
		t.lastClickTime = time.Time{} // Reset to prevent triple-click
		return true
	}
	t.lastClickTime = now
	return false
}

// beginEdit starts inline editing of the session title.
func (t *titleEditor) beginEdit(contentWidth, starWidth int, collapsed bool) {
	t.editing = true
	t.input.SetValue(t.title)
	t.updateInputWidth(contentWidth, starWidth, collapsed)
	t.input.Focus()
	t.input.CursorEnd()
}

// commitEdit commits the current title edit and returns the resulting title.
func (t *titleEditor) commitEdit() string {
	newTitle := strings.TrimSpace(t.input.Value())
	if newTitle != "" {
		t.nextEditID++
		if t.pending == nil {
			t.pending = &pendingTitleEdit{
				confirmedTitle:     t.title,
				confirmedGenerated: t.generated,
				confirmedOrder:     t.order,
				latestID:           t.nextEditID,
			}
		} else {
			t.pending.latestID = t.nextEditID
		}
		t.title = newTitle
		t.order.RecordManual(newTitle, 0)
	}
	t.editing = false
	t.input.Blur()
	return t.title
}

// pendingEditID returns the monotonic ID of the latest pending inline title
// edit, or 0 when no optimistic edit is pending.
func (t *titleEditor) pendingEditID() uint64 {
	if t.pending == nil {
		return 0
	}
	return t.pending.latestID
}

// rollbackEdit restores the last confirmed title and ordering state when
// persisting the latest optimistic inline title edit fails.
func (t *titleEditor) rollbackEdit(editID uint64) bool {
	if t.pending == nil || t.pending.latestID != editID {
		return false
	}
	t.title = t.pending.confirmedTitle
	t.generated = t.pending.confirmedGenerated
	t.order = t.pending.confirmedOrder
	t.pending = nil
	return true
}

// cancelEdit cancels the current inline title edit.
func (t *titleEditor) cancelEdit() {
	t.editing = false
	t.input.Blur()
}

// updateInput passes a key message to the title input.
func (t *titleEditor) updateInput(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	t.input, cmd = t.input.Update(msg)
	return cmd
}

// updateInputWidth sets the title input viewport width. In vertical mode the
// input is wide enough to show the full text (lipgloss wraps it visually); in
// collapsed mode it is constrained to the single available line.
func (t *titleEditor) updateInputWidth(contentWidth, starWidth int, collapsed bool) {
	if collapsed {
		t.input.SetWidth(max(10, contentWidth-starWidth))
	} else {
		t.input.SetWidth(t.input.CharLimit)
	}
}

func (t *titleEditor) cursorInput() input.Cursor {
	if t.editing {
		return &t.input
	}
	return nil
}

func (t *titleEditor) canStartEdit() bool {
	return t.generated && !t.editing
}

// handleTitleEvent applies a SessionTitleEvent, returning whether rendered
// state changed and whether the spinner should be re-evaluated for stopping.
func (t *titleEditor) handleTitleEvent(msg *runtime.SessionTitleEvent) (changed, stopSpinner bool) {
	if msg.Title != "" && !t.order.Accept(msg.Title, msg.Version, msg.Source) {
		// Keep display pinned to the optimistic inline edit, but advance the
		// rollback target so a failed edit restores the latest confirmed title.
		if t.pending != nil && t.pending.confirmedOrder.Accept(msg.Title, msg.Version, msg.Source) {
			t.pending.confirmedTitle = msg.Title
			t.pending.confirmedGenerated = true
			if t.regenerating {
				t.regenerating = false
				return true, true
			}
		}
		return false, false
	}
	if t.regenerating {
		t.regenerating = false
		stopSpinner = true
	}
	if msg.Title != "" {
		t.title = msg.Title
		t.generated = true
		t.pending = nil
	}
	return true, stopSpinner
}

func (t *titleEditor) loadFromSession(sess *session.Session) {
	t.order = session.TitleOrder{}
	t.pending = nil
	if st := sess.TitleState(); st.Title != "" {
		t.title = st.Title
		t.generated = true
		t.order = session.TitleOrder{
			Version: st.Version,
			Source:  st.Source,
			Title:   st.Title,
		}
	}
}

// lineCount returns the number of lines the title occupies when rendered.
func (t *titleEditor) lineCount(contentWidth, starWidth int) int {
	if !t.generated || t.title == "" {
		return 1
	}
	if contentWidth <= 0 {
		return 1
	}
	totalWidth := starWidth + lipgloss.Width(t.title)
	return max(1, (totalWidth+contentWidth-1)/contentWidth)
}

// renderLine renders the star + title line shared by vertical and collapsed views.
func (t *titleEditor) renderLine(star, spinnerView string) string {
	switch {
	case t.editing:
		return star + t.input.View()
	case t.regenerating:
		return star + spinnerView + styles.MutedStyle.Render(" Generating title…")
	default:
		return star + t.title
	}
}
