package dialog

import (
	"slices"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/dialog/common"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

// Shared types remain aliases so existing application message switches keep working.
type (
	Dialog             = common.Dialog
	OpenDialogMsg      = common.OpenDialogMsg
	CloseDialogMsg     = common.CloseDialogMsg
	CloseAllDialogsMsg = common.CloseAllDialogsMsg
	Broadcastable      = common.Broadcastable
)

// Manager manages the dialog stack and rendering
type Manager interface {
	layout.Model

	GetLayers() []*lipgloss.Layer
	Open() bool
	TopIsExitConfirmation() bool
	// TopIsBackground reports whether the topmost dialog is a background
	// dialog (i.e. it should not block tab navigation).
	TopIsBackground() bool
	ContainsTop(x, y int) bool
	// TopBackgroundEvent returns the originating event of the topmost
	// background dialog, or nil if the top dialog is not a background dialog
	// or the dialog stack is empty.
	TopBackgroundEvent() tea.Msg
	// TopDialog returns the topmost dialog instance, or nil if the dialog
	// stack is empty. Used by the app model to stash a background dialog's
	// live state when the user navigates away from the tab that opened it,
	// so the same instance (with any in-progress input) can be re-opened on
	// return.
	TopDialog() Dialog
	// HasDialog reports whether pred matches any dialog in the stack,
	// visiting bottom to top. Unlike TopDialog it also sees dialogs buried
	// under other dialogs, e.g. a plan browser under a help dialog.
	HasDialog(pred func(Dialog) bool) bool
	// TakeBackgroundDialogs removes matching attention dialogs in bottom-to-top order.
	TakeBackgroundDialogs(pred func(tea.Msg) bool) []OpenDialogMsg
}

// dialogEntry pairs a dialog with its drag offset so the two stay in sync.
type dialogEntry struct {
	dialog  Dialog
	offsetX int // accumulated horizontal drag displacement
	offsetY int // accumulated vertical drag displacement
	// originatingEvent is the runtime event that caused this dialog to open,
	// when applicable. A non-nil value marks the dialog as a background
	// dialog (see OpenDialogMsg.OriginatingEvent).
	originatingEvent tea.Msg
}

// dragState tracks an in-progress drag operation.
type dragState struct {
	active bool
	startX int // screen X where drag began
	startY int // screen Y where drag began
	origDX int // dialog offsetX at drag start
	origDY int // dialog offsetY at drag start
}

// manager implements Manager
type manager struct {
	clock         *animation.Runtime
	width, height int
	stack         []dialogEntry
	drag          dragState
}

// New creates a new dialog component manager
func New() Manager {
	return &manager{}
}

// NewWithAnimation creates a manager with the program-owned scrollbar clock.
func NewWithAnimation(clock *animation.Runtime) Manager {
	return &manager{clock: clock}
}

// Init initializes the dialog component
func (d *manager) Init() tea.Cmd {
	return nil
}

// Update handles messages and updates dialog state
func (d *manager) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case animation.TickMsg:
		cmd := d.updateTopAnimation(msg)
		return d, cmd

	case tea.WindowSizeMsg:
		d.width = msg.Width
		d.height = msg.Height
		cmd := d.broadcastToAll(msg)
		return d, cmd

	case messages.ThemeChangedMsg:
		cmd := d.broadcastToAll(msg)
		return d, cmd

	case OpenDialogMsg:
		return d.handleOpen(msg)

	case CloseDialogMsg:
		if msg.ElicitationID != "" {
			prompt, ok := d.TopBackgroundEvent().(*runtime.ElicitationRequestEvent)
			if !ok || prompt.ElicitationID != msg.ElicitationID {
				return d, nil
			}
		}
		return d.handleClose()

	case ClosePlanDetailMsg:
		return d.handleClosePlanDetail(msg)

	case CloseLoginDialogMsg:
		return d.handleCloseOwned(msg.Owner)

	case CloseLogoutDialogMsg:
		return d.handleCloseOwned(msg.Owner)

	case CloseAllDialogsMsg:
		return d.handleCloseAll()

	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft && d.handleDragStart(msg.X, msg.Y) {
			return d, nil
		}
		cmd := d.forwardToTop(d.adjustMouseMsg(msg))
		return d, cmd

	case tea.MouseMotionMsg:
		if d.drag.active {
			d.handleDragMotion(msg.X, msg.Y)
			return d, nil
		}
		cmd := d.forwardToTop(d.adjustMouseMsg(msg))
		return d, cmd

	case tea.MouseReleaseMsg:
		if d.drag.active {
			d.drag.active = false
			return d, nil
		}
		cmd := d.forwardToTop(d.adjustMouseMsg(msg))
		return d, cmd

	case tea.MouseWheelMsg, messages.WheelCoalescedMsg:
		cmd := d.forwardToTop(d.adjustMouseMsg(msg))
		return d, cmd
	}

	if _, ok := msg.(Broadcastable); ok {
		cmd := d.broadcastToAll(msg)
		return d, cmd
	}

	// Forward non-mouse messages to top dialog
	cmd := d.forwardToTop(msg)
	return d, cmd
}

// View renders all dialogs (used for debugging, actual rendering uses GetLayers)
func (d *manager) View() string {
	if len(d.stack) == 0 {
		return ""
	}
	return d.stack[len(d.stack)-1].dialog.View()
}

// broadcastToAll sends a message to every dialog in the stack and batches the resulting commands.
func (d *manager) broadcastToAll(msg tea.Msg) tea.Cmd {
	var cmds []tea.Cmd
	for i := range d.stack {
		u, cmd := d.stack[i].dialog.Update(msg)
		d.stack[i].dialog = u.(Dialog)
		cmds = append(cmds, cmd)
	}
	if len(d.stack) > 0 && isFixedPosition(d.stack[len(d.stack)-1].dialog) {
		d.drag.active = false
	}
	return tea.Batch(cmds...)
}

// forwardToTop forwards a message to the topmost dialog and returns the resulting command.
func (d *manager) forwardToTop(msg tea.Msg) tea.Cmd {
	if len(d.stack) == 0 {
		return nil
	}
	top := len(d.stack) - 1
	view := dialogScrollview(d.stack[top].dialog)
	var pointerCmd tea.Cmd
	before := 0
	if view != nil {
		before = view.ScrollOffset()
		// Observe hover even when the dialog declines the motion event, and
		// keep the tick command even when the event remains unconsumed.
		switch event := msg.(type) {
		case tea.MouseMsg:
			mouse := event.Mouse()
			pointerCmd = view.SetScrollbarPointer(mouse.X, mouse.Y)
		case messages.WheelCoalescedMsg:
			pointerCmd = view.SetScrollbarPointer(event.X, event.Y)
		}
	}
	u, cmd := d.stack[top].dialog.Update(msg)
	d.stack[top].dialog = u.(Dialog)
	if isFixedPosition(d.stack[top].dialog) {
		d.drag.active = false
	}
	current := dialogScrollview(d.stack[top].dialog)
	if current != view {
		if view != nil {
			view.ClearScrollbarPointer()
		}
		if current != nil {
			current.SetAnimationRuntime(d.clock)
		}
	} else if _, key := msg.(tea.KeyPressMsg); key && view != nil && view.ScrollOffset() != before {
		cmd = tea.Batch(cmd, view.RevealScrollbar())
	}
	return tea.Batch(pointerCmd, cmd)
}

// titleZoneHeight is the number of rows from the top of a dialog that form
// the draggable title zone: border top + padding top + title line + separator.
const titleZoneHeight = 4

// UsesNativeTextSelection reports whether d is currently showing a borderless
// plain-text copy surface that requires terminal mouse reporting to be
// disabled so ordinary drag-to-select copies the text cleanly.
func UsesNativeTextSelection(d Dialog) bool {
	if d == nil {
		return false
	}
	sel, ok := d.(interface{ UsesNativeTextSelection() bool })
	return ok && sel.UsesNativeTextSelection()
}

// fixedPositioner is optionally implemented by dialogs whose current view must
// stay anchored at Position() with no drag offset (e.g. a borderless full-width
// plain-text copy view at column 0).
type fixedPositioner interface {
	FixedPosition() bool
}

func isFixedPosition(d Dialog) bool {
	fp, ok := d.(fixedPositioner)
	return ok && fp.FixedPosition()
}

func dialogOffset(e dialogEntry) (int, int) {
	if isFixedPosition(e.dialog) {
		return 0, 0
	}
	return e.offsetX, e.offsetY
}

// handleDragStart checks if a mouse click is in the title zone of the topmost
// dialog (border, padding, title text, and separator). If so, it initiates a
// drag operation and returns true.
func (d *manager) handleDragStart(x, y int) bool {
	if len(d.stack) == 0 {
		return false
	}
	top := len(d.stack) - 1
	e := &d.stack[top]
	if isFixedPosition(e.dialog) {
		return false
	}

	row, col := e.dialog.Position()
	ox, oy := dialogOffset(*e)
	row += oy
	col += ox
	w := lipgloss.Width(e.dialog.View())

	// Check horizontal bounds
	if x < col || x >= col+w {
		return false
	}
	zoneHeight := titleZoneHeight
	if sized, ok := e.dialog.(interface{ TitleZoneHeight() int }); ok {
		zoneHeight = sized.TitleZoneHeight()
	}
	// Check vertical bounds: click must be within the title zone
	if y < row || y >= row+zoneHeight {
		return false
	}

	d.drag = dragState{
		active: true,
		startX: x,
		startY: y,
		origDX: e.offsetX,
		origDY: e.offsetY,
	}
	return true
}

// handleDragMotion updates the drag offset during a drag operation.
func (d *manager) handleDragMotion(x, y int) {
	if len(d.stack) == 0 {
		return
	}
	e := &d.stack[len(d.stack)-1]
	if isFixedPosition(e.dialog) {
		d.drag.active = false
		return
	}
	e.offsetX = d.drag.origDX + (x - d.drag.startX)
	e.offsetY = d.drag.origDY + (y - d.drag.startY)
}

// adjustMouseMsg adjusts mouse coordinates in a message to account for the drag offset
// of the top dialog, so that the dialog's internal hit-testing works correctly.
func (d *manager) adjustMouseMsg(msg tea.Msg) tea.Msg {
	if len(d.stack) == 0 {
		return msg
	}
	e := d.stack[len(d.stack)-1]
	ox, oy := dialogOffset(e)
	return messages.LocalMouse(msg, ox, oy)
}

// handleOpen processes dialog opening requests and adds to stack
func (d *manager) handleOpen(msg OpenDialogMsg) (layout.Model, tea.Cmd) {
	if (IsLoginDialog(msg.Model) && d.HasDialog(IsLogoutDialog)) ||
		(IsLogoutDialog(msg.Model) && d.HasDialog(IsLoginDialog)) {
		discardDialog(msg.Model)
		return d, nil
	}
	d.ClearScrollbarPointer()
	d.stack = append(d.stack, dialogEntry{
		dialog:           msg.Model,
		originatingEvent: msg.OriginatingEvent,
	})

	var cmds []tea.Cmd
	cmd := msg.Model.Init()
	cmds = append(cmds, cmd)

	_, cmd = msg.Model.Update(tea.WindowSizeMsg{
		Width:  d.width,
		Height: d.height,
	})
	cmds = append(cmds, cmd)
	d.bindTopScrollbar()

	return d, tea.Batch(cmds...)
}

// discardDialog releases a permanently removed dialog, not one parked for replay.
func discardDialog(model Dialog) {
	if closer, ok := model.(interface{ Close() }); ok {
		closer.Close()
	}
	animation.StopView(model)
}

// handleClose processes dialog closing requests (pops top dialog from stack)
func (d *manager) handleClose() (layout.Model, tea.Cmd) {
	d.ClearScrollbarPointer()
	if len(d.stack) > 0 {
		discardDialog(d.stack[len(d.stack)-1].dialog)
		d.stack = d.stack[:len(d.stack)-1]
	}
	d.bindTopScrollbar()
	d.drag.active = false
	return d, nil
}

// handleClosePlanDetail pops the top dialog only when it is a plan detail
// viewer showing exactly msg.Ref; anything else (another dialog on top, a
// detail for a different plan, an empty stack) is left untouched. Checking
// at apply time makes the close idempotent: duplicates for the same vanished
// plan cannot pop a second dialog.
func (d *manager) handleClosePlanDetail(msg ClosePlanDetailMsg) (layout.Model, tea.Cmd) {
	if viewer, ok := d.TopDialog().(PlanDetailViewer); ok && viewer.PlanRef() == msg.Ref {
		return d.handleClose()
	}
	return d, nil
}

// handleCloseOwned removes only the matching dialog instance from the stack
// (at any depth), so a queued /login or /logout dismissal never pops a tool
// prompt or other dialog that stacked on top before the message was delivered.
func (d *manager) handleCloseOwned(owner Dialog) (layout.Model, tea.Cmd) {
	if owner == nil {
		return d, nil
	}
	idx := -1
	for i, entry := range slices.Backward(d.stack) {
		if entry.dialog == owner {
			idx = i
			break
		}
	}
	if idx < 0 {
		return d, nil
	}
	wasTop := idx == len(d.stack)-1
	if wasTop {
		d.ClearScrollbarPointer()
		d.drag.active = false
	}
	discardDialog(d.stack[idx].dialog)
	d.stack = slices.Delete(d.stack, idx, idx+1)
	if wasTop {
		d.bindTopScrollbar()
	}
	return d, nil
}

// handleCloseAll closes all dialogs in the stack
func (d *manager) handleCloseAll() (layout.Model, tea.Cmd) {
	d.ClearScrollbarPointer()
	for _, entry := range d.stack {
		discardDialog(entry.dialog)
	}
	d.stack = nil
	d.drag.active = false
	return d, nil
}

// Open returns true if there is at least one active dialog
func (d *manager) Open() bool {
	return len(d.stack) > 0
}

// ContainsTop reports whether a screen coordinate is covered by the top dialog.
func (d *manager) ContainsTop(x, y int) bool {
	if len(d.stack) == 0 {
		return false
	}
	e := d.stack[len(d.stack)-1]
	row, col := e.dialog.Position()
	ox, oy := dialogOffset(e)
	view := e.dialog.View()
	return x >= col+ox && x < col+ox+lipgloss.Width(view) &&
		y >= row+oy && y < row+oy+lipgloss.Height(view)
}

// TopIsExitConfirmation returns true if the topmost dialog is the exit
// confirmation dialog. Used by the top-level key handler to route ctrl+c to
// the exit confirmation (which exits the program) instead of stacking another
// exit confirmation on top.
func (d *manager) TopIsExitConfirmation() bool {
	if len(d.stack) == 0 {
		return false
	}
	_, ok := d.stack[len(d.stack)-1].dialog.(*exitConfirmationDialog)
	return ok
}

// TopIsBackground returns true if the topmost dialog is a background dialog
// (opened with a non-nil OriginatingEvent). See OpenDialogMsg for semantics.
func (d *manager) TopIsBackground() bool {
	if len(d.stack) == 0 {
		return false
	}
	return d.stack[len(d.stack)-1].originatingEvent != nil
}

// TopBackgroundEvent returns the originating event of the topmost background
// dialog, or nil if the top dialog is not a background dialog or the dialog
// stack is empty.
func (d *manager) TopBackgroundEvent() tea.Msg {
	if len(d.stack) == 0 {
		return nil
	}
	return d.stack[len(d.stack)-1].originatingEvent
}

// TopDialog returns the topmost dialog instance, or nil if the dialog stack
// is empty.
func (d *manager) TopDialog() Dialog {
	if len(d.stack) == 0 {
		return nil
	}
	return d.stack[len(d.stack)-1].dialog
}

// HasDialog reports whether pred matches any dialog in the stack, bottom to
// top.
func (d *manager) HasDialog(pred func(Dialog) bool) bool {
	for i := range d.stack {
		if pred(d.stack[i].dialog) {
			return true
		}
	}
	return false
}

func (d *manager) SetSize(width, height int) tea.Cmd {
	d.width = width
	d.height = height
	return nil
}

// GetLayers returns lipgloss layers for rendering all dialogs in the stack
// Dialogs are returned in order from bottom to top (index 0 is bottom-most)
func (d *manager) GetLayers() []*lipgloss.Layer {
	if len(d.stack) == 0 {
		return nil
	}

	layers := make([]*lipgloss.Layer, 0, len(d.stack))
	for _, e := range d.stack {
		view := e.dialog.View()
		row, col := e.dialog.Position()
		ox, oy := dialogOffset(e)
		layer := lipgloss.NewLayer(view).X(col + ox).Y(row + oy)
		if _, ok := e.dialog.(*attachmentPreviewDialog); ok {
			layer.ID(AttachmentPreviewLayerID)
		}
		layers = append(layers, layer)
	}

	return layers
}

func (d *manager) TakeBackgroundDialogs(pred func(tea.Msg) bool) []OpenDialogMsg {
	var removed []OpenDialogMsg
	d.stack = slices.DeleteFunc(d.stack, func(entry dialogEntry) bool {
		if entry.originatingEvent == nil || !pred(entry.originatingEvent) {
			return false
		}
		clearDialogScrollbar(entry.dialog)
		removed = append(removed, OpenDialogMsg{Model: entry.dialog, OriginatingEvent: entry.originatingEvent})
		return true
	})
	if len(removed) > 0 {
		d.drag.active = false
	}
	return removed
}
