package dialog

import (
	"testing"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/elicitform"
)

func TestElicitationForm_FreeFormMode(t *testing.T) {
	t.Parallel()

	f := newElicitationForm(nil)
	assert.True(t, f.IsFreeForm())
	assert.Empty(t, f.Fields())
	assert.False(t, f.IsTextInputField())
	assert.False(t, f.HasSelectionFields())
	assert.False(t, f.HasMultiSelectFields())
	assert.Equal(t, -1, f.ActiveOptionIndex())
	assert.NotNil(t, f.ActiveCursorInput())
	assert.True(t, f.responseInput.Focused())
	assert.False(t, f.HandleSpace())

	// Blank free-form input validates and collects as nil.
	values, ok := f.Validate()
	assert.True(t, ok)
	assert.Nil(t, values)

	// Typing and pasting update responseInput without requesting revealFocus.
	_, reveal := f.UpdateKey(tea.KeyPressMsg{Code: 'h', Text: "h"})
	assert.False(t, reveal)
	_, reveal = f.UpdatePaste(tea.PasteMsg{Content: "ello"})
	assert.False(t, reveal)
	assert.Equal(t, "hello", f.responseInput.Value())

	values, ok = f.Validate()
	assert.True(t, ok)
	assert.Equal(t, map[string]any{"response": "hello"}, values)

	// Focus navigation is a safe no-op in free-form mode.
	f.NextField()
	f.PrevField()
	assert.Equal(t, 0, f.CurrentField())
}

func TestElicitationForm_InitDefaultsAndMetadata(t *testing.T) {
	t.Parallel()

	fields := []elicitform.Field{
		{Name: "username", Type: elicitform.TypeString, Description: "Your handle", MaxLength: 20, Default: "alice"},
		{Name: "secret", Type: elicitform.TypeString, Format: "password", Default: "  pw  "},
		{Name: "age", Type: elicitform.TypeInteger, Description: "Years", Default: 30},
		{Name: "ratio", Type: elicitform.TypeNumber, Default: 1.5},
		{Name: "active", Type: elicitform.TypeBoolean, Default: true},
		{Name: "color", Type: elicitform.TypeEnum, EnumValues: []string{"red", "green", "blue"}, Default: "green"},
		{Name: "tags", Type: elicitform.TypeMultiSelect, EnumValues: []string{"a", "b", "c"}, Default: []any{"a", "c"}},
	}

	f := newElicitationForm(fields)
	assert.False(t, f.IsFreeForm())
	assert.Len(t, f.Fields(), len(fields))
	assert.True(t, f.HasSelectionFields())
	assert.True(t, f.HasMultiSelectFields())

	// Field 0 is focused because it is a text field.
	assert.Equal(t, 0, f.CurrentField())
	assert.True(t, f.inputs[0].Focused())
	assert.Equal(t, "Your handle", f.inputs[0].Placeholder)
	assert.Equal(t, 20, f.inputs[0].CharLimit)
	assert.Equal(t, "alice", f.inputs[0].Value())

	// Password field uses EchoPassword and preserves default whitespace.
	assert.Equal(t, textinput.EchoPassword, f.inputs[1].EchoMode)
	assert.Equal(t, "  pw  ", f.inputs[1].Value())

	// Number/integer fields use numberCharLimit and stringified defaults.
	assert.Equal(t, numberCharLimit, f.inputs[2].CharLimit)
	assert.Equal(t, "Years", f.inputs[2].Placeholder)
	assert.Equal(t, "30", f.inputs[2].Value())
	assert.Equal(t, numberCharLimit, f.inputs[3].CharLimit)
	assert.Equal(t, "1.5", f.inputs[3].Value())

	// Selection defaults.
	assert.True(t, f.BoolValue(4))
	assert.Equal(t, 1, f.EnumIndex(5))
	checked, cursor := f.MultiSelectState(6)
	assert.Equal(t, []bool{true, false, true}, checked)
	assert.Equal(t, 0, cursor)
}

func TestElicitationForm_FocusCycling(t *testing.T) {
	t.Parallel()

	fields := []elicitform.Field{
		{Name: "name", Type: elicitform.TypeString},
		{Name: "confirm", Type: elicitform.TypeBoolean},
		{Name: "choice", Type: elicitform.TypeEnum, EnumValues: []string{"x", "y"}},
		{Name: "multi", Type: elicitform.TypeMultiSelect, EnumValues: []string{"a", "b"}},
	}

	f := newElicitationForm(fields)
	assert.Equal(t, 0, f.CurrentField())
	assert.True(t, f.inputs[0].Focused())
	assert.NotNil(t, f.ActiveCursorInput())
	assert.Equal(t, -1, f.ActiveOptionIndex())

	// Advance to boolean: field 0 blurs, cursor input is nil, active option is 1 ("No").
	f.NextField()
	assert.Equal(t, 1, f.CurrentField())
	assert.False(t, f.inputs[0].Focused())
	assert.Nil(t, f.ActiveCursorInput())
	assert.Equal(t, 1, f.ActiveOptionIndex())

	// Advance to enum and multiselect.
	f.NextField()
	assert.Equal(t, 2, f.CurrentField())
	assert.Nil(t, f.ActiveCursorInput())
	assert.Equal(t, 0, f.ActiveOptionIndex())

	f.NextField()
	assert.Equal(t, 3, f.CurrentField())
	assert.Nil(t, f.ActiveCursorInput())
	assert.Equal(t, 0, f.ActiveOptionIndex())

	// Wrap forward back to field 0.
	f.NextField()
	assert.Equal(t, 0, f.CurrentField())
	assert.True(t, f.inputs[0].Focused())
	assert.NotNil(t, f.ActiveCursorInput())

	// Wrap backward from 0 to last field.
	f.PrevField()
	assert.Equal(t, 3, f.CurrentField())
	assert.False(t, f.inputs[0].Focused())

	// Out-of-range FocusField is a no-op.
	f.FocusField(-1)
	f.FocusField(len(fields))
	assert.Equal(t, 3, f.CurrentField())
}

func TestElicitationForm_Mutations(t *testing.T) {
	t.Parallel()

	fields := []elicitform.Field{
		{Name: "name", Type: elicitform.TypeString, Required: true},
		{Name: "ok", Type: elicitform.TypeBoolean},
		{Name: "color", Type: elicitform.TypeEnum, EnumValues: []string{"red", "green", "blue"}},
		{Name: "pets", Type: elicitform.TypeMultiSelect, EnumValues: []string{"cat", "dog", "fish"}},
		{Name: "emptyEnum", Type: elicitform.TypeEnum},
		{Name: "emptyMulti", Type: elicitform.TypeMultiSelect},
	}

	f := newElicitationForm(fields)
	_, ok := f.Validate()
	require.False(t, ok)
	require.NotEmpty(t, f.Error(0))

	// UpdateKey on text field updates value, requests revealFocus, and clears error.
	_, reveal := f.UpdateKey(tea.KeyPressMsg{Code: 'a', Text: "a"})
	assert.True(t, reveal)
	assert.Equal(t, "a", f.inputs[0].Value())
	assert.Empty(t, f.Error(0))

	// UpdatePaste on text field appends value, requests revealFocus, and clears error.
	f.fieldErrors[0] = "stale error"
	_, reveal = f.UpdatePaste(tea.PasteMsg{Content: "bc"})
	assert.True(t, reveal)
	assert.Equal(t, "abc", f.inputs[0].Value())
	assert.Empty(t, f.Error(0))
	assert.False(t, f.HandleSpace(), "space is typed into text fields, not handled as selection toggle")

	// Boolean: MoveSelection, HandleSpace, SelectOption.
	f.FocusField(1)
	_, reveal = f.UpdateKey(tea.KeyPressMsg{Code: 'z', Text: "z"})
	assert.False(t, reveal, "non-text fields ignore typing")
	_, reveal = f.UpdatePaste(tea.PasteMsg{Content: "ignored"})
	assert.False(t, reveal, "non-text fields ignore paste")

	f.fieldErrors[1] = "err"
	f.MoveSelection(1)
	assert.True(t, f.BoolValue(1))
	assert.Equal(t, 0, f.ActiveOptionIndex())
	assert.Empty(t, f.Error(1))

	assert.True(t, f.HandleSpace())
	assert.False(t, f.BoolValue(1))
	f.SelectOption(1, 0)
	assert.True(t, f.BoolValue(1))
	f.SelectOption(1, 1)
	assert.False(t, f.BoolValue(1))

	// Enum: MoveSelection wrap-around, HandleSpace, SelectOption.
	f.FocusField(2)
	f.MoveSelection(-1)
	assert.Equal(t, 2, f.EnumIndex(2))
	f.MoveSelection(1)
	assert.Equal(t, 0, f.EnumIndex(2))
	assert.True(t, f.HandleSpace())
	assert.Equal(t, 1, f.EnumIndex(2))
	f.SelectOption(2, 2)
	assert.Equal(t, 2, f.EnumIndex(2))
	f.SelectOption(2, 99) // out of bounds is ignored
	assert.Equal(t, 2, f.EnumIndex(2))

	// MultiSelect: MoveSelection, HandleSpace, ToggleMultiSelect, SelectOption.
	f.FocusField(3)
	f.MoveSelection(-1)
	_, cursor := f.MultiSelectState(3)
	assert.Equal(t, 2, cursor)
	assert.True(t, f.HandleSpace())
	checked, cursor := f.MultiSelectState(3)
	assert.Equal(t, []bool{false, false, true}, checked)
	assert.Equal(t, 2, cursor)

	f.SelectOption(3, 0)
	checked, cursor = f.MultiSelectState(3)
	assert.Equal(t, []bool{true, false, true}, checked)
	assert.Equal(t, 0, cursor)

	// Empty enum and empty multiselect do not panic on MoveSelection.
	f.FocusField(4)
	f.MoveSelection(1)
	f.FocusField(5)
	f.MoveSelection(-1)
}

func TestElicitationForm_ValidationAndCollection(t *testing.T) {
	t.Parallel()

	fields := []elicitform.Field{
		{Name: "name", Type: elicitform.TypeString, Required: true},
		{Name: "secret", Type: elicitform.TypeString, Format: "password", Required: true},
		{Name: "count", Type: elicitform.TypeInteger, Required: true, Minimum: 1, HasMinimum: true, Maximum: 10, HasMaximum: true},
		{Name: "score", Type: elicitform.TypeNumber, Minimum: 0.5, HasMinimum: true},
		{Name: "code", Type: elicitform.TypeString, Pattern: "^[A-Z]{3}$"},
		{Name: "email", Type: elicitform.TypeString, Format: "email"},
		{Name: "pets", Type: elicitform.TypeMultiSelect, EnumValues: []string{"cat", "dog", "fish"}, MinItems: 2, MaxItems: 2},
	}

	f := newElicitationForm(fields)
	f.FocusField(6)

	// Populate invalid values across fields.
	f.inputs[1].SetValue("  keep spaces  ")
	f.inputs[2].SetValue("99")
	f.inputs[3].SetValue("0.1")
	f.inputs[4].SetValue("bad")
	f.inputs[5].SetValue("not-an-email")
	f.ToggleMultiSelect(6, 2) // only 1 checked, need 2

	values, ok := f.Validate()
	assert.False(t, ok)
	assert.Nil(t, values)
	assert.Equal(t, 0, f.CurrentField(), "Validate focuses the first invalid field")
	assert.NotEmpty(t, f.Error(0))
	assert.Empty(t, f.Error(1))
	assert.NotEmpty(t, f.Error(2))
	assert.NotEmpty(t, f.Error(3))
	assert.NotEmpty(t, f.Error(4))
	assert.NotEmpty(t, f.Error(5))
	assert.NotEmpty(t, f.Error(6))

	// Fix field 0 and re-validate: focus moves to next invalid field (index 2).
	f.inputs[0].SetValue("  Alice  ")
	f.ClearError(0)
	assert.Empty(t, f.Error(0))

	values, ok = f.Validate()
	assert.False(t, ok)
	assert.Nil(t, values)
	assert.Equal(t, 2, f.CurrentField())

	// Fix remaining fields.
	f.inputs[2].SetValue("5")
	f.inputs[3].SetValue("2.5")
	f.inputs[4].SetValue("XYZ")
	f.inputs[5].SetValue("alice@example.com")
	f.ToggleMultiSelect(6, 0) // now cat (0) and fish (2) are checked

	values, ok = f.Validate()
	assert.True(t, ok)
	for i := range fields {
		assert.Empty(t, f.Error(i), "field %d should have no error", i)
	}

	assert.Equal(t, map[string]any{
		"name":   "Alice",
		"secret": "  keep spaces  ",
		"count":  int64(5),
		"score":  2.5,
		"code":   "XYZ",
		"email":  "alice@example.com",
		"pets":   []any{"cat", "fish"},
	}, values)
}
