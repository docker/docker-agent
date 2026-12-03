package dialog

import (
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

// ExitConfirmedMsg is sent when the user confirms they want to exit.
type ExitConfirmedMsg struct{}

type confirmationKeyMap struct {
	Yes key.Binding
	No  key.Binding
	Esc key.Binding
}

func newConfirmationKeyMap(yesKeys ...string) confirmationKeyMap {
	return confirmationKeyMap{
		Yes: key.NewBinding(key.WithKeys(yesKeys...), key.WithHelp("Y", "yes")),
		No:  key.NewBinding(key.WithKeys("n", "N"), key.WithHelp("N", "no")),
		Esc: key.NewBinding(key.WithKeys("esc"), key.WithHelp("Esc", "cancel")),
	}
}

type exitConfirmationDialog struct {
	BaseDialog

	keyMap confirmationKeyMap
}

// NewExitConfirmationDialog creates a new exit confirmation dialog.
func NewExitConfirmationDialog() Dialog {
	// Pressing the quit key again confirms exit.
	yesKeys := append([]string{"y", "Y"}, core.GetKeys().Quit.Keys()...)
	return &exitConfirmationDialog{keyMap: newConfirmationKeyMap(yesKeys...)}
}

// Init initializes the exit confirmation dialog.
func (d *exitConfirmationDialog) Init() tea.Cmd {
	return nil
}

// Update handles messages for the exit confirmation dialog.
func (d *exitConfirmationDialog) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	return d, updateConfirmation(&d.BaseDialog, d.keyMap, msg, ExitConfirmedMsg{})
}

func updateConfirmation(d *BaseDialog, keys confirmationKeyMap, msg, confirmed tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		return d.SetSize(msg.Width, msg.Height)
	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, keys.Yes):
			return tea.Sequence(core.CmdHandler(CloseDialogMsg{}), core.CmdHandler(confirmed))
		case key.Matches(msg, keys.No), key.Matches(msg, keys.Esc):
			return core.CmdHandler(CloseDialogMsg{})
		}
	}
	return nil
}

// Position returns the dialog position (centered).
func (d *exitConfirmationDialog) Position() (row, col int) {
	return d.CenterDialog(d.View())
}

// View renders the exit confirmation dialog.
func (d *exitConfirmationDialog) View() string {
	return viewConfirmation(&d.BaseDialog, "Exit", "Do you want to exit?")
}

func viewConfirmation(d *BaseDialog, title, question string) string {
	dialogWidth := d.ComputeDialogWidth(50, 30, 50)
	contentWidth := d.ContentWidth(dialogWidth, 2)

	content := NewContent(contentWidth).
		AddTitle(title).
		AddSeparator().
		AddSpace().
		AddQuestion(question).
		AddSpace().
		AddHelpKeys("Y", "yes", "N", "no").
		Build()

	return styles.DialogStyle.
		Padding(1, 2).
		Width(dialogWidth).
		Render(content)
}
