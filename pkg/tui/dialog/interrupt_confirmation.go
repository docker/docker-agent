package dialog

import (
	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/core/layout"
)

// InterruptConfirmedMsg is sent when the user confirms they want to
// interrupt the current stream.
type InterruptConfirmedMsg struct{}

type interruptConfirmationDialog struct {
	BaseDialog

	keyMap confirmationKeyMap
}

// NewInterruptConfirmationDialog creates a new interrupt confirmation dialog.
func NewInterruptConfirmationDialog() Dialog {
	return &interruptConfirmationDialog{
		keyMap: newConfirmationKeyMap("y", "Y"),
	}
}

// Init initializes the interrupt confirmation dialog.
func (d *interruptConfirmationDialog) Init() tea.Cmd {
	return nil
}

// Update handles messages for the interrupt confirmation dialog.
func (d *interruptConfirmationDialog) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	return d, updateConfirmation(&d.BaseDialog, d.keyMap, msg, InterruptConfirmedMsg{})
}

// Position returns the dialog position (centered).
func (d *interruptConfirmationDialog) Position() (row, col int) {
	return d.CenterDialog(d.View())
}

// View renders the interrupt confirmation dialog.
func (d *interruptConfirmationDialog) View() string {
	return viewConfirmation(&d.BaseDialog, "Interrupt", "Stop the current response?")
}
