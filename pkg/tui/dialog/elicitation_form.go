package dialog

import (
	"cmp"
	"slices"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/core/input"
	"github.com/docker/docker-agent/pkg/tui/elicitform"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

const (
	defaultCharLimit = 500
	numberCharLimit  = 50
	defaultWidth     = 50
)

// elicitationForm owns the interactive field state, focus, validation, and
// value collection for an ElicitationDialog. When fields is empty, it operates
// in free-form mode backed by a single responseInput.
type elicitationForm struct {
	fields        []elicitform.Field
	inputs        []input.Text
	boolValues    map[int]bool
	enumIndexes   map[int]int
	multiChecked  map[int][]bool
	multiCursor   map[int]int
	currentField  int
	fieldErrors   map[int]string
	responseInput input.Text
}

func newElicitationForm(fields []elicitform.Field) elicitationForm {
	f := elicitationForm{
		fields:       fields,
		inputs:       make([]input.Text, len(fields)),
		boolValues:   make(map[int]bool),
		enumIndexes:  make(map[int]int),
		multiChecked: make(map[int][]bool),
		multiCursor:  make(map[int]int),
		fieldErrors:  make(map[int]string),
	}

	if len(fields) == 0 {
		ti := input.NewText()
		ti.SetStyles(styles.DialogInputStyle)
		ti.SetWidth(defaultWidth)
		ti.Prompt = ""
		ti.Placeholder = "Type your response"
		ti.CharLimit = defaultCharLimit
		ti.Focus()
		f.responseInput = ti
		return f
	}

	for i, field := range fields {
		f.inputs[i] = f.createInput(field, i)
	}
	if f.IsTextInputField() {
		f.inputs[0].Focus()
	}
	return f
}

func (f *elicitationForm) createInput(field elicitform.Field, idx int) input.Text {
	ti := input.NewText()
	ti.SetStyles(styles.DialogInputStyle)
	ti.SetWidth(defaultWidth)
	ti.Prompt = ""

	answer := elicitform.DefaultAnswer(field)
	switch field.Type {
	case elicitform.TypeBoolean:
		f.boolValues[idx] = answer.Bool
		return ti
	case elicitform.TypeEnum:
		f.enumIndexes[idx] = answer.Choice
		return ti
	case elicitform.TypeMultiSelect:
		f.multiChecked[idx] = answer.Checked
		return ti
	case elicitform.TypeNumber, elicitform.TypeInteger:
		ti.Placeholder = cmp.Or(field.Description, "Enter a number")
		ti.CharLimit = numberCharLimit
	default:
		ti.Placeholder = cmp.Or(field.Description, "Enter value")
		ti.CharLimit = cmp.Or(field.MaxLength, defaultCharLimit)
		if field.IsSecret() {
			ti.EchoMode = textinput.EchoPassword
		}
	}
	ti.SetValue(answer.Text)
	return ti
}

func (f *elicitationForm) IsFreeForm() bool {
	return len(f.fields) == 0
}

func (f *elicitationForm) Fields() []elicitform.Field {
	return f.fields
}

func (f *elicitationForm) CurrentField() int {
	return f.currentField
}

func (f *elicitationForm) IsTextInputField() bool {
	if f.currentField < 0 || f.currentField >= len(f.fields) || len(f.inputs) == 0 {
		return false
	}
	return f.fields[f.currentField].IsText()
}

func (f *elicitationForm) HasSelectionFields() bool {
	for _, field := range f.fields {
		if !field.IsText() {
			return true
		}
	}
	return false
}

func (f *elicitationForm) HasMultiSelectFields() bool {
	return slices.ContainsFunc(f.fields, func(field elicitform.Field) bool {
		return field.Type == elicitform.TypeMultiSelect
	})
}

func (f *elicitationForm) BoolValue(idx int) bool {
	return f.boolValues[idx]
}

func (f *elicitationForm) EnumIndex(idx int) int {
	return f.enumIndexes[idx]
}

func (f *elicitationForm) MultiSelectState(idx int) (checked []bool, cursor int) {
	return f.multiChecked[idx], f.multiCursor[idx]
}

// ActiveOptionIndex returns the active option row index for the focused field,
// or -1 for text fields or out-of-range focus.
func (f *elicitationForm) ActiveOptionIndex() int {
	if f.currentField < 0 || f.currentField >= len(f.fields) {
		return -1
	}
	switch field := f.fields[f.currentField]; field.Type {
	case elicitform.TypeBoolean:
		if f.boolValues[f.currentField] {
			return 0
		}
		return 1
	case elicitform.TypeEnum:
		return max(0, min(f.enumIndexes[f.currentField], len(field.EnumValues)-1))
	case elicitform.TypeMultiSelect:
		return f.multiCursor[f.currentField]
	default:
		return -1
	}
}

func (f *elicitationForm) Error(idx int) string {
	return f.fieldErrors[idx]
}

func (f *elicitationForm) ActiveCursorInput() input.Cursor {
	switch {
	case f.IsFreeForm():
		return &f.responseInput
	case f.IsTextInputField():
		return &f.inputs[f.currentField]
	default:
		return nil
	}
}

func (f *elicitationForm) ViewFieldInput(idx, width int) string {
	f.inputs[idx].SetWidth(width)
	return f.inputs[idx].View()
}

func (f *elicitationForm) ViewFreeFormInput(width int) string {
	f.responseInput.SetWidth(width)
	return f.responseInput.View()
}

func (f *elicitationForm) NextField() {
	if len(f.fields) == 0 {
		return
	}
	f.FocusField((f.currentField + 1) % len(f.fields))
}

func (f *elicitationForm) PrevField() {
	if len(f.fields) == 0 {
		return
	}
	f.FocusField((f.currentField - 1 + len(f.fields)) % len(f.fields))
}

func (f *elicitationForm) FocusField(idx int) {
	if idx < 0 || idx >= len(f.fields) {
		return
	}
	if len(f.inputs) > 0 && f.currentField >= 0 && f.currentField < len(f.inputs) {
		f.inputs[f.currentField].Blur()
	}
	f.currentField = idx
	if f.IsTextInputField() {
		f.inputs[f.currentField].Focus()
	}
}

func (f *elicitationForm) RefreshStyles() {
	f.responseInput.SetStyles(styles.DialogInputStyle)
	for i := range f.inputs {
		f.inputs[i].SetStyles(styles.DialogInputStyle)
	}
}

func (f *elicitationForm) UpdatePaste(msg tea.PasteMsg) (tea.Cmd, bool) {
	return f.updateTextInput(msg)
}

func (f *elicitationForm) UpdateKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	return f.updateTextInput(msg)
}

func (f *elicitationForm) updateTextInput(msg tea.Msg) (cmd tea.Cmd, revealFocus bool) {
	if f.IsFreeForm() {
		f.responseInput, cmd = f.responseInput.Update(msg)
		return cmd, false
	}
	if f.IsTextInputField() {
		delete(f.fieldErrors, f.currentField)
		f.inputs[f.currentField], cmd = f.inputs[f.currentField].Update(msg)
		return cmd, true
	}
	return nil, false
}

func (f *elicitationForm) MoveSelection(delta int) {
	if f.currentField < 0 || f.currentField >= len(f.fields) {
		return
	}
	delete(f.fieldErrors, f.currentField)

	switch field := f.fields[f.currentField]; field.Type {
	case elicitform.TypeBoolean:
		f.boolValues[f.currentField] = !f.boolValues[f.currentField]
	case elicitform.TypeEnum:
		n := len(field.EnumValues)
		if n == 0 {
			return
		}
		f.enumIndexes[f.currentField] = ((f.enumIndexes[f.currentField]+delta)%n + n) % n
	case elicitform.TypeMultiSelect:
		n := len(field.EnumValues)
		if n == 0 {
			return
		}
		f.multiCursor[f.currentField] = ((f.multiCursor[f.currentField]+delta)%n + n) % n
	}
}

func (f *elicitationForm) ToggleMultiSelect(fieldIdx, optionIdx int) {
	checked := f.multiChecked[fieldIdx]
	if optionIdx < 0 || optionIdx >= len(checked) {
		return
	}
	delete(f.fieldErrors, fieldIdx)
	checked[optionIdx] = !checked[optionIdx]
	f.multiCursor[fieldIdx] = optionIdx
}

// HandleSpace handles a space key press on non-text fields: toggles the
// active multiselect option or cycles boolean/enum selection.
func (f *elicitationForm) HandleSpace() bool {
	if f.IsFreeForm() || f.IsTextInputField() {
		return false
	}
	if f.fields[f.currentField].Type == elicitform.TypeMultiSelect {
		f.ToggleMultiSelect(f.currentField, f.multiCursor[f.currentField])
		return true
	}
	f.MoveSelection(1)
	return true
}

func (f *elicitationForm) ClearError(idx int) {
	delete(f.fieldErrors, idx)
}

func (f *elicitationForm) SelectOption(fieldIdx, optionIdx int) {
	if fieldIdx < 0 || fieldIdx >= len(f.fields) || optionIdx < 0 {
		return
	}
	delete(f.fieldErrors, fieldIdx)
	switch field := f.fields[fieldIdx]; field.Type {
	case elicitform.TypeBoolean:
		f.boolValues[fieldIdx] = optionIdx == 0
	case elicitform.TypeEnum:
		if optionIdx < len(field.EnumValues) {
			f.enumIndexes[fieldIdx] = optionIdx
		}
	case elicitform.TypeMultiSelect:
		f.ToggleMultiSelect(fieldIdx, optionIdx)
	}
}

// CollectAndValidate validates all fields and returns the collected values
// along with the index of the first invalid field (-1 when valid).
func (f *elicitationForm) CollectAndValidate() (map[string]any, int) {
	if f.IsFreeForm() {
		return elicitform.FreeForm(f.responseInput.Value()), -1
	}
	content, errs, first := elicitform.Collect(f.fields, f.answerAt)
	f.fieldErrors = errs
	return content, first
}

// Validate validates all fields, stores per-field errors, and focuses the
// first invalid field when validation fails. On success it returns the
// collected values and true.
func (f *elicitationForm) Validate() (map[string]any, bool) {
	content, first := f.CollectAndValidate()
	if first >= 0 {
		f.FocusField(first)
		return nil, false
	}
	return content, true
}

func (f *elicitationForm) answerAt(i int) elicitform.Answer {
	return elicitform.Answer{
		Text:    f.inputs[i].Value(),
		Bool:    f.boolValues[i],
		Choice:  f.enumIndexes[i],
		Checked: f.multiChecked[i],
	}
}
