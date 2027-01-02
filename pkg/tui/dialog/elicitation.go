package dialog

import (
	"slices"
	"strings"
	"unicode"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tui/components/markdown"
	messagecomponents "github.com/docker/docker-agent/pkg/tui/components/messages"
	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
	"github.com/docker/docker-agent/pkg/tui/core/input"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/dialog/common"
	"github.com/docker/docker-agent/pkg/tui/elicitform"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

// ElicitationDialog implements Dialog for MCP elicitation requests.
//
// When a schema is provided, fields are rendered as a form.
// When no schema is provided, a single free-form text input
// is shown so the user can type an answer.
//
// The body region (message + fields, or message + free-form input) is
// rendered inside a scrollview so long content remains accessible when it
// would otherwise overflow the terminal.
type ElicitationDialog struct {
	BaseDialog

	title         string
	message       string
	elicitationID string
	form          elicitationForm
	keyMap        elicitationKeyMap

	scrollview *scrollview.Model
	// fieldStarts[i] is the line offset of field i's label inside the
	// scrollable body. Populated by View() / Position().
	fieldStarts []int
	// fieldGeoms[i] describes field i's wrapped row layout (label height and
	// per-option row ranges) relative to fieldStarts[i]. Populated together
	// with fieldStarts by View().
	fieldGeoms []fieldGeometry
	// Geometry for copy-label hit-testing, populated by View().
	codeBlocks    []markdown.CodeBlock
	bodyLines     []string
	scrollableCol int
	// scrollableRow is the absolute screen row of the first scrollable line.
	scrollableRow int
	// reanchorFocus asks the next View() to scroll the focused control back
	// into view. Set on real resizes: rewrapping at the new width can move
	// the focused rows far from the current scroll offset, and only View()
	// knows the fresh geometry. Consumed one-shot so ordinary renders never
	// override the user's scroll position.
	reanchorFocus bool
}

// fieldGeometry records the row layout of a single rendered field, relative
// to the field's first line. Long labels and options wrap over several rows,
// so focus and mouse hit-testing consult these offsets instead of assuming
// one row per label/option.
type fieldGeometry struct {
	labelHeight   int   // rows used by the wrapped label
	optionStarts  []int // first row of each enum/boolean option, relative to the field start
	optionHeights []int // rows used by each option, parallel to optionStarts
}

// optionAt maps a row offset (relative to the field's first line) to the
// index of the enum/boolean option rendered on that row, or -1 when the
// offset falls outside every option (label rows, error line, trailing blank).
func (g fieldGeometry) optionAt(offset int) int {
	for j, start := range g.optionStarts {
		if offset >= start && offset < start+g.optionHeights[j] {
			return j
		}
	}
	return -1
}

type elicitationKeyMap struct {
	Up, Down, Tab, ShiftTab, Enter, Escape, Space, Copy key.Binding
}

// firstElicitationID extracts the (at most one meaningful) elicitation ID
// from a variadic parameter. Shared by the elicitation dialog constructors
// in this package, whose elicitationID parameter is variadic rather than a
// required positional string purely so pre-#3584 3-arg call sites keep
// compiling unchanged (mirrors pkg/runtime.firstElicitationID).
func firstElicitationID(elicitationID []string) string {
	if len(elicitationID) == 0 {
		return ""
	}
	return elicitationID[0]
}

// NewElicitationDialog creates a new elicitation dialog. elicitationID is
// variadic purely so pre-existing 3-arg callers keep compiling unchanged
// (see firstElicitationID for the same #3584 precedent); at most the first
// value is meaningful.
func NewElicitationDialog(message string, schema any, meta map[string]any, elicitationID ...string) Dialog {
	fields := elicitform.ParseSchema(schema)
	id := firstElicitationID(elicitationID)

	// Determine dialog title from meta, defaulting to "Question"
	title := "Question"
	if meta != nil {
		if t, ok := meta["cagent/title"].(string); ok && t != "" {
			title = t
		}
	}

	return &ElicitationDialog{
		title:         title,
		message:       message,
		elicitationID: id,
		form:          newElicitationForm(fields),
		keyMap: elicitationKeyMap{
			Up:       key.NewBinding(key.WithKeys("up")),
			Down:     key.NewBinding(key.WithKeys("down")),
			Tab:      key.NewBinding(key.WithKeys("tab")),
			ShiftTab: key.NewBinding(key.WithKeys("shift+tab")),
			Enter:    key.NewBinding(key.WithKeys("enter")),
			Escape:   key.NewBinding(key.WithKeys("esc")),
			Space:    key.NewBinding(key.WithKeys("space")),
			Copy:     key.NewBinding(key.WithKeys("ctrl+o")),
		},
		// Up/Down stay reserved for selection inside enum/boolean fields;
		// the scrollview consumes mouse wheel/scrollbar plus PgUp/PgDn/Home/End.
		scrollview: scrollview.New(scrollview.WithReserveScrollbarSpace(true)),
	}
}

func (d *ElicitationDialog) Init() tea.Cmd { return nil }

func (d *ElicitationDialog) CursorInput() input.Cursor {
	return d.form.ActiveCursorInput()
}

func (d *ElicitationDialog) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	// Let the scrollview consume mouse wheel/scrollbar drag and the
	// PgUp/PgDn/Home/End keys before falling through to dialog handling.
	if handled, cmd := d.scrollview.Update(msg); handled {
		return d, cmd
	}

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		// A real resize rewraps the body, which can strand the focused
		// control far from the current scroll offset; have the next View()
		// reanchor it once fresh geometry exists. Skip the initial sizing at
		// open so the dialog still opens scrolled to the top.
		if d.Width() > 0 && (msg.Width != d.Width() || msg.Height != d.Height()) {
			d.reanchorFocus = true
		}
		cmd := d.SetSize(msg.Width, msg.Height)
		return d, cmd
	case messages.ThemeChangedMsg:
		d.form.RefreshStyles()
		return d, nil

	case tea.PasteMsg:
		cmd, reveal := d.form.UpdatePaste(msg)
		if reveal {
			d.ensureFocusVisible()
		}
		return d, cmd
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			return d.handleMouseClick(msg)
		}
		return d, nil
	case tea.KeyPressMsg:
		return d.handleKeyPress(msg)
	}
	return d, nil
}

func (d *ElicitationDialog) handleKeyPress(msg tea.KeyPressMsg) (layout.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, d.keyMap.Copy) && d.message != "":
		return d, messagecomponents.CopyTextToClipboard(markdown.StripTerminalControls(d.message))
	case key.Matches(msg, d.keyMap.Space) && d.form.HandleSpace():
		d.ensureFocusVisible()
		return d, nil
	case key.Matches(msg, d.keyMap.Escape):
		cmd := d.close(tools.ElicitationActionCancel, nil)
		return d, cmd
	case key.Matches(msg, d.keyMap.Up):
		// Up/down navigate within selection fields (enum/boolean)
		d.moveSelection(-1)
		return d, nil
	case key.Matches(msg, d.keyMap.Down):
		d.moveSelection(1)
		return d, nil
	case key.Matches(msg, d.keyMap.ShiftTab):
		d.moveFocus(-1)
		return d, nil
	case key.Matches(msg, d.keyMap.Tab):
		d.moveFocus(1)
		return d, nil
	case key.Matches(msg, d.keyMap.Enter):
		return d.submit()
	default:
		cmd, reveal := d.form.UpdateKey(msg)
		if reveal {
			// If the field was below the fold (e.g. the dialog opened scrolled to
			// the top with a tall message), reveal it as soon as the user starts
			// typing so they can see what they're entering.
			d.ensureFocusVisible()
		}
		return d, cmd
	}
}

func (d *ElicitationDialog) moveSelection(delta int) {
	d.form.MoveSelection(delta)
	d.ensureFocusVisible()
}

func (d *ElicitationDialog) submit() (layout.Model, tea.Cmd) {
	content, ok := d.form.Validate()
	if !ok {
		d.ensureFocusVisible()
		return d, nil
	}
	cmd := d.close(tools.ElicitationActionAccept, content)
	return d, cmd
}

func (d *ElicitationDialog) moveFocus(delta int) {
	if delta < 0 {
		d.form.PrevField()
	} else {
		d.form.NextField()
	}
	d.ensureFocusVisible()
}

// ensureFocusVisible scrolls so that the focused field's active rows stay
// in view. No-op before the first View() populates fieldStarts.
func (d *ElicitationDialog) ensureFocusVisible() {
	if start, end := d.focusRange(); start >= 0 {
		d.scrollview.EnsureRangeVisible(start, end)
	}
}

// focusRange returns the first and last line offsets (within the scrollable
// body) of the focused field's active rows — the selected option for
// enums/booleans, the input line for text fields. Wrapping can spread an
// option over several rows, hence a range. Returns (-1, -1) if no field is
// focused or layouts haven't been computed yet.
func (d *ElicitationDialog) focusRange() (start, end int) {
	cur := d.form.CurrentField()
	if cur < 0 || cur >= len(d.fieldStarts) || len(d.fieldGeoms) != len(d.fieldStarts) {
		return -1, -1
	}
	fieldStart := d.fieldStarts[cur]
	geom := d.fieldGeoms[cur]

	idx := d.form.ActiveOptionIndex()
	if idx < 0 || idx >= len(geom.optionStarts) {
		line := fieldStart + geom.labelHeight // input line
		return line, line
	}
	start = fieldStart + geom.optionStarts[idx]
	return start, start + geom.optionHeights[idx] - 1
}

func (d *ElicitationDialog) close(action tools.ElicitationAction, content map[string]any) tea.Cmd {
	return CloseWithElicitationResponse(action, content, d.elicitationID)
}

// elicitationLayout captures the geometry computed once per render. View()
// and Position() share it so layout math lives in exactly one place.
type elicitationLayout struct {
	dialogWidth  int
	contentWidth int      // inside dialog frame
	viewport     int      // height of the scrollable region in lines
	bodyLines    []string // pre-rendered body, one entry per line
	codeBlocks   []markdown.CodeBlock
	helpLines    []string
	title        string
	fieldStarts  []int           // line offset of each field's label
	fieldGeoms   []fieldGeometry // wrapped row layout per field, relative to fieldStarts
}

// dialogHeight is the total rendered height of the dialog, including frame.
func (l elicitationLayout) dialogHeight() int {
	footer := 0
	if len(l.helpLines) > 0 {
		footer = 1 + len(l.helpLines)
	}
	return l.viewport + 4 + lipgloss.Height(l.title) + 1 + footer
}

func (d *ElicitationDialog) layout() elicitationLayout {
	dialogWidth := d.ComputeDialogWidth(70, 60, 90)
	contentWidth := d.ContentWidth(dialogWidth, 2)
	innerWidth := max(1, contentWidth-d.scrollview.ReservedCols())

	bodyLines, codeBlocks, fieldStarts, fieldGeoms := d.buildBody(innerWidth)
	maxHeight := min(d.Height(), max(8, min(d.Height()*80/100, 40)))
	titleLines := strings.Split(RenderTitle(d.title, contentWidth, styles.DialogTitleStyle), "\n")
	// Keep at least one body row visible when a server supplies a very long title.
	titleLines = titleLines[:min(len(titleLines), max(1, maxHeight-6))]
	title := strings.Join(titleLines, "\n")
	fixedHeight := 4 + len(titleLines) + 1
	helpLines := d.renderHelpLines(contentWidth, false)
	viewport := max(1, min(len(bodyLines), maxHeight-fixedHeight-1-len(helpLines)))
	if len(bodyLines) > viewport {
		helpLines = d.renderHelpLines(contentWidth, true)
	}
	// Help is secondary to the body; omit overflowing rows on short screens.
	maxHelp := max(0, maxHeight-fixedHeight-2)
	helpLines = helpLines[:min(len(helpLines), maxHelp)]
	footer := 0
	if len(helpLines) > 0 {
		footer = 1 + len(helpLines)
	}
	viewport = max(1, min(len(bodyLines), maxHeight-fixedHeight-footer))

	return elicitationLayout{
		dialogWidth:  dialogWidth,
		contentWidth: contentWidth,
		viewport:     viewport,
		bodyLines:    bodyLines,
		codeBlocks:   codeBlocks,
		helpLines:    helpLines,
		title:        title,
		fieldStarts:  fieldStarts,
		fieldGeoms:   fieldGeoms,
	}
}

// buildBody renders the scrollable body using the existing Content-based
// helpers and records the line offset of every field's label plus each
// field's wrapped row geometry. Tracks line count incrementally to keep
// buildBody O(N) in the number of fields.
func (d *ElicitationDialog) buildBody(width int) (lines []string, codeBlocks []markdown.CodeBlock, fieldStarts []int, fieldGeoms []fieldGeometry) {
	body := NewContent(width)
	lineCount := 0

	if d.message != "" {
		msgRendered, blocks := renderMarkdownMessage(d.message, width)
		codeBlocks = blocks
		body.AddContent(msgRendered)
		lineCount += lipgloss.Height(msgRendered)
	}

	fields := d.form.Fields()
	switch {
	case len(fields) > 0:
		body.AddSeparator()
		lineCount++ // separator adds 1 line

		fieldStarts = make([]int, len(fields))
		fieldGeoms = make([]fieldGeometry, len(fields))
		for i, field := range fields {
			// Record the current line count as this field's start position.
			// This avoids O(N²) by tracking line count incrementally instead
			// of calling body.Build() in the loop.
			fieldStarts[i] = lineCount

			// Render the field into a temporary Content to measure its height
			// without rebuilding the entire body.
			tempContent := NewContent(width)
			fieldGeoms[i] = d.renderField(tempContent, i, field, width)
			fieldRendered := tempContent.Build()
			fieldHeight := lipgloss.Height(fieldRendered)

			// Add the pre-rendered field to the main body
			body.AddContent(fieldRendered)
			lineCount += fieldHeight

			if i < len(fields)-1 {
				body.AddSpace()
				lineCount++ // blank line separator
			}
		}

	case d.form.IsFreeForm():
		body.AddSeparator()
		body.AddContent(d.form.ViewFreeFormInput(width))
	}

	return strings.Split(body.Build(), "\n"), codeBlocks, fieldStarts, fieldGeoms
}

func (d *ElicitationDialog) View() string {
	l := d.layout()
	// Cache the per-field row offsets and the dialog's screen-space top row
	// so mouse-click handling in Update() can hit-test against the geometry
	// produced by this render. View() is the only place that knows the final
	// layout, so we accept the mutation as a render-cache compromise.
	d.fieldStarts = l.fieldStarts //rubocop:disable Lint/TUIViewPurity // click-zone cache consumed by Update()
	d.fieldGeoms = l.fieldGeoms   //rubocop:disable Lint/TUIViewPurity // click-zone cache consumed by Update()
	d.codeBlocks = l.codeBlocks   //rubocop:disable Lint/TUIViewPurity // click-zone cache consumed by Update()
	d.bodyLines = l.bodyLines     //rubocop:disable Lint/TUIViewPurity // click-zone cache consumed by Update()

	// Configure the scrollview viewport and give it the body. Scroll position
	// is intentionally not adjusted here: the dialog opens scrolled to the top
	// (so the user can read the full question/message from the start), and
	// only changes when the user interacts (focus moves, selection changes,
	// or scroll keys/wheel). Auto-scrolling on every render would prevent the
	// user from scrolling back up to see the question header above the
	// initially focused option/field.
	d.scrollview.SetSize(l.contentWidth, l.viewport)
	d.scrollview.SetContent(l.bodyLines, len(l.bodyLines))

	// One-shot exception to the no-auto-scroll rule above: right after a
	// resize the rewrapped geometry can leave the focused control outside
	// the old scroll offset, so reanchor it now that fieldStarts/fieldGeoms
	// and the scrollview dimensions are fresh. Free-form dialogs have no
	// field rows, so this is a no-op for them.
	if d.reanchorFocus {
		d.reanchorFocus = false //rubocop:disable Lint/TUIViewPurity // one-shot resize flag consumed by the first render at the new size
		d.ensureFocusVisible()
	}

	// Tell the scrollview where it lives on screen (for scrollbar drag) and
	// remember the body's top row for our own mouse click hit-testing.
	row, col := CenterPosition(d.Width(), d.Height(), l.dialogWidth, l.dialogHeight())
	frameTop := styles.DialogStyle.GetBorderTopSize() + styles.DialogStyle.GetPaddingTop()
	frameLeft := styles.DialogStyle.GetBorderLeftSize() + styles.DialogStyle.GetPaddingLeft()
	d.scrollableRow = row + frameTop + lipgloss.Height(l.title) + 1 //rubocop:disable Lint/TUIViewPurity // click-zone cache consumed by Update()
	d.scrollableCol = col + frameLeft                               //rubocop:disable Lint/TUIViewPurity // click-zone cache consumed by Update()
	d.scrollview.SetPosition(d.scrollableCol, d.scrollableRow)

	parts := []string{
		l.title,
		RenderSeparator(l.contentWidth),
	}
	parts = append(parts, strings.Split(d.scrollview.View(), "\n")...)
	if len(l.helpLines) > 0 {
		parts = append(parts, "")
		parts = append(parts, l.helpLines...)
	}

	return styles.DialogStyle.Width(l.dialogWidth).Render(lipgloss.JoinVertical(lipgloss.Left, parts...))
}

// helpPairs returns key/description pairs for the dialog's bottom help line,
// in left-to-right display order.
func (d *ElicitationDialog) helpPairs(scrollable bool) []string {
	var pairs []string
	if d.form.HasSelectionFields() {
		pairs = append(pairs, "↑/↓", "select")
	}
	if d.form.HasMultiSelectFields() {
		pairs = append(pairs, "space", "toggle")
	}
	if !d.form.IsFreeForm() {
		pairs = append(pairs, "tab", "next field")
	}
	if d.message != "" {
		pairs = append(pairs, "ctrl+o", "copy message")
	}
	pairs = append(pairs, "enter", "submit", "esc", "cancel")
	if scrollable {
		pairs = append(pairs, "pgup/pgdn", "scroll")
	}
	return pairs
}

func (d *ElicitationDialog) renderHelpLines(width int, scrollable bool) []string {
	pairs := d.helpPairs(scrollable)
	var lines []string
	start := 0
	for i := 2; i <= len(pairs); i += 2 {
		if i > start+2 && common.HelpKeysWidth(pairs[start:i]...) > width {
			lines = append(lines, strings.Split(RenderHelpKeys(width, pairs[start:i-2]...), "\n")...)
			start = i - 2
		}
	}
	return append(lines, strings.Split(RenderHelpKeys(width, pairs[start:]...), "\n")...)
}

func (d *ElicitationDialog) renderField(content *Content, i int, field elicitform.Field, contentWidth int) fieldGeometry {
	// Use Title if available, otherwise capitalize the property name
	label := field.Title
	if label == "" {
		label = capitalizeFirst(field.Name)
	}
	if field.Required {
		label += "*"
	}

	// Check if this field has an error
	errMsg := d.form.Error(i)
	hasError := errMsg != ""
	labelStyle := styles.DialogContentStyle.Bold(true)
	if hasError {
		labelStyle = labelStyle.Foreground(styles.Error)
	}
	// Wrap long agent-supplied labels to the content width; anything wider
	// would be silently clipped by the scrollview.
	renderedLabel := labelStyle.Width(contentWidth).Render(label)
	content.AddContent(renderedLabel)
	geom := fieldGeometry{labelHeight: lipgloss.Height(renderedLabel)}

	// Render field input based on type
	isFocused := i == d.form.CurrentField()
	switch field.Type {
	case elicitform.TypeBoolean:
		d.renderBooleanField(content, &geom, i, isFocused, contentWidth)
	case elicitform.TypeEnum:
		d.renderEnumField(content, &geom, i, field, isFocused, contentWidth)
	case elicitform.TypeMultiSelect:
		d.renderMultiSelectField(content, &geom, i, field, isFocused, contentWidth)
	default:
		content.AddContent(d.form.ViewFieldInput(i, contentWidth))
	}

	// Show error message if present
	if hasError {
		errorStyle := styles.DialogContentStyle.Foreground(styles.Error).Italic(true)
		content.AddContent(errorStyle.Render("  ⚠ " + errMsg))
	}
	return geom
}

func (d *ElicitationDialog) renderBooleanField(content *Content, geom *fieldGeometry, i int, isFocused bool, contentWidth int) {
	selectedIdx := 1
	if d.form.BoolValue(i) {
		selectedIdx = 0
	}
	d.renderSelectionField(content, geom, []string{"Yes", "No"}, nil, selectedIdx, isFocused, contentWidth)
}

func (d *ElicitationDialog) renderEnumField(content *Content, geom *fieldGeometry, i int, field elicitform.Field, isFocused bool, contentWidth int) {
	d.renderSelectionField(content, geom, field.OptionLabels(), field.EnumDescriptions, d.form.EnumIndex(i), isFocused, contentWidth)
}

func (d *ElicitationDialog) renderSelectionField(content *Content, geom *fieldGeometry, options, descriptions []string, selectedIdx int, isFocused bool, contentWidth int) {
	d.renderOptions(content, geom, options, descriptions, contentWidth, func(j int) (string, bool) {
		if j != selectedIdx {
			return "  ○ ", false
		}
		if isFocused {
			return "› ● ", true
		}
		return "  ● ", true
	})
}

func (d *ElicitationDialog) renderMultiSelectField(content *Content, geom *fieldGeometry, i int, field elicitform.Field, isFocused bool, contentWidth int) {
	checked, cursor := d.form.MultiSelectState(i)
	d.renderOptions(content, geom, field.OptionLabels(), field.EnumDescriptions, contentWidth, func(j int) (string, bool) {
		lead, box := "  ", "[ ] "
		if isFocused && j == cursor {
			lead = "› "
		}
		if checked[j] {
			box = "[x] "
		}
		return lead + box, checked[j]
	})
}

// renderOptions renders one row per option, with its description below in a
// muted style; marker gives each option's prefix and whether it stands out.
func (d *ElicitationDialog) renderOptions(content *Content, geom *fieldGeometry, options, descriptions []string, contentWidth int, marker func(j int) (prefix string, highlighted bool)) {
	selectedStyle := styles.DialogContentStyle.Foreground(styles.TextBright).Bold(true)
	unselectedStyle := styles.DialogContentStyle.Foreground(styles.TextMuted)
	descriptionStyle := styles.DialogContentStyle.Foreground(styles.TextMuted).Italic(true)

	row := geom.labelHeight
	for j, option := range options {
		prefix, highlighted := marker(j)
		style := unselectedStyle
		if highlighted {
			style = selectedStyle
		}
		// All prefixes of a field are equally wide, so option heights don't
		// change with focus/selection and wrapped rows hang-indent under the
		// option text.
		textWidth := max(1, contentWidth-lipgloss.Width(prefix))
		text := style.Width(textWidth).Render(option)
		if j < len(descriptions) && descriptions[j] != "" {
			text = lipgloss.JoinVertical(lipgloss.Left, text, descriptionStyle.Width(textWidth).Render(descriptions[j]))
		}
		// Wrap long agent-supplied options instead of letting the scrollview
		// clip them; JoinHorizontal keeps continuation rows aligned under the
		// first row's text column.
		rendered := lipgloss.JoinHorizontal(lipgloss.Top, style.Render(prefix), text)
		content.AddContent(rendered)
		height := lipgloss.Height(rendered)
		geom.optionStarts = append(geom.optionStarts, row)
		geom.optionHeights = append(geom.optionHeights, height)
		row += height
	}
}

// capitalizeFirst returns the string with its first letter capitalized.
func capitalizeFirst(s string) string {
	if s == "" {
		return s
	}
	runes := []rune(s)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

// handleMouseClick handles mouse click events for field focus and selection toggling.
func (d *ElicitationDialog) handleMouseClick(msg tea.MouseClickMsg) (layout.Model, tea.Cmd) {
	if text, ok := d.codeBlockAt(msg.X, msg.Y); ok {
		return d, messagecomponents.CopyTextToClipboard(text)
	}
	if len(d.fieldStarts) == 0 || len(d.fieldGeoms) != len(d.fieldStarts) || d.scrollableRow == 0 {
		return d, nil
	}
	relY := msg.Y - d.scrollableRow
	if relY < 0 || relY >= d.scrollview.VisibleHeight() {
		return d, nil
	}
	line := d.scrollview.ScrollOffset() + relY

	// Walk backwards: the field whose start is just at or above `line` owns it.
	// Clicks on the blank separator after a field still focus that field.
	for i := range slices.Backward(d.fieldStarts) {
		start := d.fieldStarts[i]
		if line < start {
			continue
		}
		d.form.FocusField(i)
		d.form.ClearError(i)
		// Any wrapped row of an option counts as a click on that option.
		if opt := d.fieldGeoms[i].optionAt(line - start); opt >= 0 {
			d.form.SelectOption(i, opt)
		}
		d.ensureFocusVisible()
		return d, nil
	}
	return d, nil
}

func (d *ElicitationDialog) TitleZoneHeight() int {
	return styles.DialogStyle.GetBorderTopSize() + styles.DialogStyle.GetPaddingTop() + lipgloss.Height(d.layout().title) + 1
}

func (d *ElicitationDialog) Position() (row, col int) {
	l := d.layout()
	return CenterPosition(d.Width(), d.Height(), l.dialogWidth, l.dialogHeight())
}

// codeBlockAt maps a visible copy label to the original, unwrapped code.
func (d *ElicitationDialog) codeBlockAt(x, y int) (string, bool) {
	relY := y - d.scrollableRow
	col := x - d.scrollableCol
	if relY < 0 || relY >= d.scrollview.VisibleHeight() || col < 0 || col >= d.scrollview.ContentWidth() {
		return "", false
	}
	line := d.scrollview.ScrollOffset() + relY
	if line < 0 || line >= len(d.bodyLines) {
		return "", false
	}
	for _, block := range d.codeBlocks {
		if block.Line != line {
			continue
		}
		before, _, found := strings.Cut(ansi.Strip(d.bodyLines[line]), markdown.CodeBlockCopyIcon)
		start := ansi.StringWidth(before)
		if found && col >= start && col < start+ansi.StringWidth(markdown.CodeBlockCopyIcon) {
			return block.Content, true
		}
	}
	return "", false
}

// renderMarkdownMessage falls back to plain text if the renderer fails.
func renderMarkdownMessage(message string, contentWidth int) (string, []markdown.CodeBlock) {
	rendered, blocks, err := markdown.NewFastRenderer(contentWidth).RenderWithSourceCodeBlocks(message)
	if err != nil {
		return styles.DialogContentStyle.Width(contentWidth).Render(message), nil
	}
	return strings.TrimRight(rendered, "\n"), blocks
}
