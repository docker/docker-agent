package dialog

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/fsx"
	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
	"github.com/docker/docker-agent/pkg/tui/components/toolcommon"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/input"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service/tuistate"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

// dirSection identifies which section of the picker is active.
type dirSection int

const (
	sectionBrowse dirSection = iota
	sectionRecent
	sectionPinned
	sectionCount
)

// truncatePath shortens a path to fit within maxWidth display columns, prefixing with "…" when truncated.
func truncatePath(path string, maxWidth int) string {
	return toolcommon.TruncateTextLeft(pathEscaper.Replace(path), maxWidth)
}

const (
	// Dialog chrome vertical offset (border 1 + vertical padding 1)
	dirPickerContentOffsetY = 2

	// Content rows above the list (pinned/recent sections):
	// title(1) + titleGap(1) + tabs(1) + space(1) = 4
	dirPickerHeaderRows = 4

	// Additional content rows for browse section:
	// filterInput(1) + space(1) = 2
	dirPickerBrowseFilterRows = 2

	// Content rows below the list: space(1) + helpKeys(1) = 2
	dirPickerFooterRows = 2

	// Total vertical overhead = chrome + header + footer + section-specific rows
	dirPickerOverheadSimple = dirPickerContentOffsetY*2 + dirPickerHeaderRows + dirPickerFooterRows
	dirPickerOverheadBrowse = dirPickerOverheadSimple + dirPickerBrowseFilterRows

	// Y offset from dialog top to the list area
	dirPickerListStartSimple = dirPickerContentOffsetY + dirPickerHeaderRows
	dirPickerListStartBrowse = dirPickerListStartSimple + dirPickerBrowseFilterRows

	// Entry rendering
	dirPickerStarPrefixWidth   = 2 // "★ " or "☆ " — star + space
	dirPickerIndentPrefixWidth = 2 // "  " — two-space indent for non-starred entries
	dirPickerFolderIconWidth   = 3 // "📁 " — emoji + space (occupies 2 cells + 1 space, but measured as 3)
	dirPickerTabGap            = 4 // spaces between tab labels

	dirPickerFilterCharLimit = 256
)

// tabRegion stores the X range of a rendered tab for mouse hit-testing.
type tabRegion struct {
	xStart, xEnd int
	section      dirSection
}

type workingDirPickerDialog struct {
	BaseDialog

	ctx func() context.Context

	textInput input.Text
	section   dirSection
	sections  [sectionCount]dirSectionList

	// Browse directory state
	currentDir    string
	browseEntries []dirEntry
	browseErr     error

	// Shared state
	favorites *dirFavorites
	keyMap    pickerKeyMap

	// Tab click regions (recomputed each render)
	tabRegions []tabRegion

	// Double-click detection
	lastClickTime  time.Time
	lastClickIndex int
}

// NewWorkingDirPickerDialog creates a new working directory picker dialog.
// recentDirs provides a list of recently used directories to show.
// favoriteDirs provides a list of pinned directories to show.
// store is used for persisting favorite directory changes (may be nil).
// sessionWorkingDir is the working directory of the active session; when non-empty
// it is used as the initial browse directory instead of the process working directory.
func NewWorkingDirPickerDialog(ctx context.Context, recentDirs, favoriteDirs []string, store *tuistate.Store, sessionWorkingDir string) Dialog {
	ti := input.NewText()
	ti.Placeholder = "Type to filter directories…"
	ti.Focus()
	ti.CharLimit = dirPickerFilterCharLimit
	ti.SetWidth(pickerMinWidth)

	cwd := sessionWorkingDir
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			cwd = "."
		}
	}

	var favStore dirFavoriteStore
	if store != nil {
		favStore = store
	}

	d := &workingDirPickerDialog{
		ctx:        func() context.Context { return context.WithoutCancel(ctx) },
		textInput:  ti,
		section:    sectionBrowse,
		currentDir: cwd,
		favorites:  newDirFavorites(recentDirs, favoriteDirs, cwd, favStore),
		keyMap:     defaultPickerKeyMap(),
	}
	for i := range d.sections {
		d.sections[i] = newDirSectionList()
	}

	d.sections[sectionPinned].SetEntries(d.favorites.PinnedEntries())
	d.sections[sectionRecent].SetEntries(d.favorites.RecentEntries(d.currentDir))
	d.loadBrowseDirectory()

	return d
}

func (d *workingDirPickerDialog) loadBrowseDirectory() {
	d.browseEntries = nil
	d.browseErr = nil

	// Current directory entry (select to use)
	d.browseEntries = append(d.browseEntries, dirEntry{
		name: d.currentDir,
		path: d.currentDir,
		kind: entryUseThisDir,
	})

	if filepath.Dir(d.currentDir) != d.currentDir {
		d.browseEntries = append(d.browseEntries, dirEntry{
			name: "..",
			path: filepath.Dir(d.currentDir),
			kind: entryParentDir,
		})
	}

	var shouldIgnore func(string) bool
	if vcsMatcher, err := fsx.NewVCSMatcher(d.currentDir); err == nil && vcsMatcher != nil {
		shouldIgnore = vcsMatcher.ShouldIgnore
	}

	dirEntries, err := os.ReadDir(d.currentDir)
	if err != nil {
		d.browseErr = err
		d.sections[sectionBrowse].ResetEntries(d.browseEntries)
		return
	}

	for _, entry := range dirEntries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if !entry.IsDir() {
			continue
		}
		fullPath := filepath.Join(d.currentDir, entry.Name())
		if shouldIgnore != nil && shouldIgnore(fullPath) {
			continue
		}
		d.browseEntries = append(d.browseEntries, dirEntry{
			name: entry.Name() + "/",
			path: fullPath,
			kind: entryDir,
		})
	}

	d.sections[sectionBrowse].ResetEntries(d.browseEntries)
}

func (d *workingDirPickerDialog) Init() tea.Cmd {
	return nil
}

func (d *workingDirPickerDialog) CursorInput() input.Cursor {
	return &d.textInput
}

func (d *workingDirPickerDialog) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	if handled, cmd := d.activeSection().Update(msg); handled {
		return d, cmd
	}

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		cmd := d.SetSize(msg.Width, msg.Height)
		return d, cmd

	case tea.PasteMsg:
		if d.section == sectionBrowse {
			var cmd tea.Cmd
			d.textInput, cmd = d.textInput.Update(msg)
			d.filterBrowseEntries()
			return d, cmd
		}
		return d, nil

	case tea.MouseClickMsg:
		return d.handleMouseClick(msg)

	case tea.KeyPressMsg:
		if cmd := HandleQuit(msg); cmd != nil {
			return d, cmd
		}

		switch {
		case key.Matches(msg, d.keyMap.Escape):
			return d, core.CmdHandler(CloseDialogMsg{})

		case key.Matches(msg, key.NewBinding(key.WithKeys("tab"))):
			d.cycleSectionForward()
			return d, nil

		case key.Matches(msg, key.NewBinding(key.WithKeys("shift+tab"))):
			d.cycleSectionBackward()
			return d, nil

		case key.Matches(msg, d.keyMap.Up):
			d.activeSection().MoveUp()
			return d, nil

		case key.Matches(msg, d.keyMap.Down):
			d.activeSection().MoveDown()
			return d, nil

		case key.Matches(msg, key.NewBinding(key.WithKeys("pgup"))):
			d.activeSection().PageUp(d.pageSize())
			return d, nil

		case key.Matches(msg, key.NewBinding(key.WithKeys("pgdown"))):
			d.activeSection().PageDown(d.pageSize())
			return d, nil

		case key.Matches(msg, d.keyMap.Enter):
			cmd := d.handleSelection()
			return d, cmd

		case key.Matches(msg, key.NewBinding(key.WithKeys("ctrl+p"))):
			if d.pinHelpLabel() != "" {
				d.toggleFavorite()
			}
			return d, nil

		default:
			if d.section == sectionBrowse {
				var cmd tea.Cmd
				d.textInput, cmd = d.textInput.Update(msg)
				d.filterBrowseEntries()
				return d, cmd
			}
			return d, nil
		}
	}

	return d, nil
}

func (d *workingDirPickerDialog) activeScrollview() *scrollview.Model {
	return d.activeSection().Scrollview()
}

func (d *workingDirPickerDialog) activeSection() *dirSectionList {
	return &d.sections[d.section]
}

// dirPickerSectionOrder is the cycle order used by tab and shift-tab.
var dirPickerSectionOrder = []dirSection{sectionBrowse, sectionRecent, sectionPinned}

func (d *workingDirPickerDialog) cycleSectionForward()  { d.cycleSection(+1) }
func (d *workingDirPickerDialog) cycleSectionBackward() { d.cycleSection(-1) }

func (d *workingDirPickerDialog) cycleSection(delta int) {
	n := len(dirPickerSectionOrder)
	if i := slices.Index(dirPickerSectionOrder, d.section); i >= 0 {
		d.section = dirPickerSectionOrder[(i+delta+n)%n]
	}
	d.updateSectionFocus()
}

func (d *workingDirPickerDialog) updateSectionFocus() {
	if d.section == sectionBrowse {
		d.textInput.Focus()
	} else {
		d.textInput.Blur()
	}
}

func (d *workingDirPickerDialog) handleSelection() tea.Cmd {
	entry, ok := d.activeSection().SelectedEntry()
	if !ok {
		return nil
	}

	// Browsing into directories doesn't close the dialog.
	if d.section == sectionBrowse {
		switch entry.kind {
		case entryParentDir, entryDir:
			d.currentDir = entry.path
			d.textInput.SetValue("")
			d.loadBrowseDirectory()
			return nil
		}
	}

	return tea.Sequence(
		core.CmdHandler(CloseDialogMsg{}),
		core.CmdHandler(messages.SpawnSessionMsg{WorkingDir: entry.path}),
	)
}

func (d *workingDirPickerDialog) toggleFavorite() {
	togglePath, ok := d.selectedTogglePath()
	if !ok {
		return
	}

	if _, changed := d.favorites.Toggle(d.ctx(), togglePath); !changed {
		return
	}

	d.sections[sectionPinned].SetEntriesPreservePath(d.favorites.PinnedEntries())
	d.sections[sectionRecent].SetEntries(d.favorites.RecentEntries(d.currentDir))
}

// selectedTogglePath returns the currently selected entry's path if it can
// be pinned/unpinned (false otherwise).
func (d *workingDirPickerDialog) selectedTogglePath() (string, bool) {
	entry, ok := d.activeSection().SelectedEntry()
	if !ok {
		return "", false
	}
	if d.section == sectionBrowse && entry.kind == entryParentDir {
		return "", false
	}
	return entry.path, true
}

func (d *workingDirPickerDialog) handleMouseClick(msg tea.MouseClickMsg) (layout.Model, tea.Cmd) {
	if msg.Button != tea.MouseLeft {
		return d, nil
	}

	// Check tab clicks
	if clicked := d.tabClickTarget(msg.X, msg.Y); clicked >= 0 {
		d.setSection(dirSection(clicked))
		return d, nil
	}

	entryIdx := d.mouseYToEntryIndex(msg.Y)
	if entryIdx < 0 {
		return d, nil
	}

	// Check if the click lands on the star/pin column
	if d.isStarClick(msg.X, entryIdx) {
		d.activeSection().Select(entryIdx)
		if d.pinHelpLabel() != "" {
			d.toggleFavorite()
		}
		return d, nil
	}

	now := time.Now()
	if entryIdx == d.lastClickIndex && now.Sub(d.lastClickTime) < styles.DoubleClickThreshold {
		d.activeSection().Select(entryIdx)
		d.lastClickTime = time.Time{}
		cmd := d.handleSelection()
		return d, cmd
	}

	d.activeSection().Select(entryIdx)
	d.lastClickTime = now
	d.lastClickIndex = entryIdx

	return d, nil
}

// isStarClick returns true if the click X coordinate falls within the star prefix
// column for the given entry index, and the entry supports pinning.
func (d *workingDirPickerDialog) isStarClick(x, entryIdx int) bool {
	_, dialogCol := d.Position()
	starStartX := dialogCol + pickerContentStartX
	starEndX := starStartX + dirPickerStarPrefixWidth

	if x < starStartX || x >= starEndX {
		return false
	}

	switch d.section {
	case sectionPinned:
		return true
	case sectionBrowse:
		if entry, ok := d.sections[sectionBrowse].EntryAt(entryIdx); ok {
			return entry.kind == entryUseThisDir || entry.kind == entryDir
		}
	}
	return false
}

func (d *workingDirPickerDialog) setSection(s dirSection) {
	d.section = s
	d.updateSectionFocus()
}

// tabClickTarget returns the section index if the click is on a tab, or -1.
func (d *workingDirPickerDialog) tabClickTarget(x, y int) int {
	dialogRow, dialogCol := d.Position()
	const rowsBeforeTabs = 2 // title(1) + titleGap(1)
	tabY := dialogRow + dirPickerContentOffsetY + rowsBeforeTabs
	if y != tabY {
		return -1
	}

	contentX := x - (dialogCol + pickerContentStartX)

	for _, r := range d.tabRegions {
		if contentX >= r.xStart && contentX < r.xEnd {
			return int(r.section)
		}
	}
	return -1
}

func (d *workingDirPickerDialog) mouseYToEntryIndex(y int) int {
	dialogRow, _ := d.Position()
	_, maxHeight, _ := d.dialogSize()

	listStartY := dialogRow + d.listStartOffset()
	visibleHeight := maxHeight - d.sectionOverhead()
	return d.activeSection().EntryAtY(y, listStartY, visibleHeight)
}

// listStartOffset is the Y offset (relative to the dialog's top) at which
// the active section's list begins.
func (d *workingDirPickerDialog) listStartOffset() int {
	if d.section == sectionBrowse {
		return dirPickerListStartBrowse
	}
	return dirPickerListStartSimple
}

// sectionOverhead is the total non-list chrome (header + footer + filter row
// for browse) of the active section.
func (d *workingDirPickerDialog) sectionOverhead() int {
	if d.section == sectionBrowse {
		return dirPickerOverheadBrowse
	}
	return dirPickerOverheadSimple
}

func (d *workingDirPickerDialog) filterBrowseEntries() {
	query := strings.ToLower(strings.TrimSpace(d.textInput.Value()))
	if query == "" {
		d.sections[sectionBrowse].ResetEntries(d.browseEntries)
		return
	}

	var filtered []dirEntry
	for _, entry := range d.browseEntries {
		// Always include current dir and parent
		if entry.kind == entryUseThisDir || entry.kind == entryParentDir {
			filtered = append(filtered, entry)
			continue
		}
		if strings.Contains(strings.ToLower(entry.name), query) ||
			strings.Contains(strings.ToLower(entry.path), query) {
			filtered = append(filtered, entry)
		}
	}

	d.sections[sectionBrowse].SetFilteredEntries(filtered)
}

func (d *workingDirPickerDialog) dialogSize() (dialogWidth, maxHeight, contentWidth int) {
	dialogWidth = max(min(d.Width()*pickerWidthPercent/100, pickerMaxWidth), pickerMinWidth)
	maxHeight = min(d.Height()*pickerHeightPercent/100, pickerMaxHeight)
	contentWidth = dialogWidth - pickerHorizontalChrome - d.sections[sectionPinned].ReservedCols()
	return dialogWidth, maxHeight, contentWidth
}

func (d *workingDirPickerDialog) View() string {
	dialogWidth, _, contentWidth := d.dialogSize()
	d.textInput.SetWidth(contentWidth)
	regionWidth := contentWidth + d.sections[sectionPinned].ReservedCols()

	builder := NewContent(regionWidth).
		AddTitle("New Session: Select Working Directory").
		AddSpace().
		AddContent(d.renderTabs(regionWidth)).
		AddSpace()

	if d.section == sectionBrowse {
		builder.AddContent(d.textInput.View()).AddSpace()
	}

	builder.
		AddContent(d.renderActiveList(contentWidth)).
		AddSpace().
		AddHelpKeys(d.helpKeys()...)

	return styles.DialogStyle.Width(dialogWidth).Render(builder.Build())
}

// renderActiveList renders the list area for the currently active section.
func (d *workingDirPickerDialog) renderActiveList(contentWidth int) string {
	switch d.section {
	case sectionPinned:
		return d.renderPinnedList(contentWidth)
	case sectionRecent:
		return d.renderRecentList(contentWidth)
	default:
		return d.renderBrowseList(contentWidth)
	}
}

// helpKeys returns the key/label pairs displayed at the bottom of the dialog.
func (d *workingDirPickerDialog) helpKeys() []string {
	keys := []string{"↑/↓", "navigate", "tab/shift+tab", "section", "enter", "select"}
	if label := d.pinHelpLabel(); label != "" {
		keys = append(keys, "ctrl+p", label)
	}
	return append(keys, "esc", "cancel")
}

func (d *workingDirPickerDialog) renderTabs(width int) string {
	activeStyle := styles.HighlightWhiteStyle.Underline(true)
	inactiveStyle := styles.MutedStyle
	countStyle := styles.MutedStyle
	activeCountStyle := styles.SecondaryStyle

	type tabInfo struct {
		visualWidth int
		rendered    string
		section     dirSection
	}

	renderTab := func(label string, count int, active bool, section dirSection) tabInfo {
		style := inactiveStyle
		cStyle := countStyle
		if active {
			style = activeStyle
			cStyle = activeCountStyle
		}
		s := style.Render(label)
		vw := lipgloss.Width(s)
		if count > 0 {
			countStr := " " + cStyle.Render("("+strconv.Itoa(count)+")")
			s += countStr
			vw += lipgloss.Width(countStr)
		}
		return tabInfo{visualWidth: vw, rendered: s, section: section}
	}

	tabs := []tabInfo{
		renderTab("Browse", 0, d.section == sectionBrowse, sectionBrowse),
		renderTab("Recent", d.sections[sectionRecent].Len(), d.section == sectionRecent, sectionRecent),
		renderTab("Pinned", d.sections[sectionPinned].Len(), d.section == sectionPinned, sectionPinned),
	}

	totalWidth := 0
	for i, t := range tabs {
		totalWidth += t.visualWidth
		if i < len(tabs)-1 {
			totalWidth += dirPickerTabGap
		}
	}

	padLeft := max(0, (width-totalWidth)/2)

	d.tabRegions = d.tabRegions[:0]
	xPos := padLeft
	for i, t := range tabs {
		d.tabRegions = append(d.tabRegions, tabRegion{
			xStart:  xPos,
			xEnd:    xPos + t.visualWidth,
			section: t.section,
		})
		xPos += t.visualWidth
		if i < len(tabs)-1 {
			xPos += dirPickerTabGap
		}
	}

	var parts []string
	for i, t := range tabs {
		parts = append(parts, t.rendered)
		if i < len(tabs)-1 {
			parts = append(parts, strings.Repeat(" ", dirPickerTabGap))
		}
	}

	line := strings.Join(parts, "")
	return styles.BaseStyle.Width(width).Align(lipgloss.Center).Render(line)
}

func (d *workingDirPickerDialog) renderPinnedList(contentWidth int) string {
	sec := &d.sections[sectionPinned]
	entries := sec.Entries()
	lines := make([]string, 0, len(entries))
	for i, entry := range entries {
		lines = append(lines, d.renderPinnedEntry(entry, i == sec.SelectedIndex(), contentWidth))
	}
	d.placeSection(sec, dirPickerListStartSimple)
	sec.SetContent(lines)

	if len(entries) == 0 {
		return sec.ViewPlaceholder([]string{
			"",
			centeredItalic("No pinned directories", contentWidth),
			"",
			centeredMuted("Use ctrl+p in Browse to pin directories", contentWidth),
		})
	}
	return sec.View()
}

func (d *workingDirPickerDialog) renderBrowseList(contentWidth int) string {
	sec := &d.sections[sectionBrowse]
	entries := sec.Entries()
	lines := make([]string, 0, len(entries))
	for i, entry := range entries {
		lines = append(lines, d.renderBrowseEntry(entry, i == sec.SelectedIndex(), contentWidth))
	}
	d.placeSection(sec, dirPickerListStartBrowse)
	sec.SetContent(lines)

	switch {
	case d.browseErr != nil:
		return sec.ViewPlaceholder([]string{
			"",
			centeredError(d.browseErr.Error(), contentWidth),
		})
	case len(entries) == 0:
		return sec.ViewPlaceholder([]string{
			"",
			centeredItalic("No directories found", contentWidth),
		})
	default:
		return sec.View()
	}
}

func (d *workingDirPickerDialog) renderPinnedEntry(entry dirEntry, selected bool, maxWidth int) string {
	nameStyle := styles.PaletteUnselectedActionStyle
	if selected {
		nameStyle = styles.PaletteSelectedActionStyle
	}

	prefix := styles.StarredStyle.Render("★") + " "
	availableWidth := maxWidth - dirPickerStarPrefixWidth
	displayPath := truncatePath(entry.path, availableWidth)

	return prefix + nameStyle.Render(displayPath)
}

func (d *workingDirPickerDialog) renderBrowseEntry(entry dirEntry, selected bool, maxWidth int) string {
	nameStyle := styles.PaletteUnselectedActionStyle
	if selected {
		nameStyle = styles.PaletteSelectedActionStyle
	}

	availableWidth := maxWidth - dirPickerStarPrefixWidth

	switch entry.kind {
	case entryUseThisDir:
		prefix := styles.StarIndicator(d.favorites.IsFavorite(entry.path))
		suffixText := "  (use this dir)"
		suffix := styles.MutedStyle.Render(suffixText)
		name := truncatePath(entry.path, availableWidth-len(suffixText))
		return prefix + nameStyle.Render(name) + suffix

	case entryParentDir:
		indent := strings.Repeat(" ", dirPickerIndentPrefixWidth)
		return indent + nameStyle.Render("..")

	case entryDir:
		prefix := styles.StarIndicator(d.favorites.IsFavorite(entry.path))
		icon := "📁 "
		name := entry.name
		nameLimit := availableWidth - dirPickerFolderIconWidth
		if r := []rune(name); len(r) > nameLimit {
			name = string(r[:nameLimit-1]) + "…"
		}
		return prefix + nameStyle.Render(icon+name)
	}

	return ""
}

func (d *workingDirPickerDialog) renderRecentList(contentWidth int) string {
	sec := &d.sections[sectionRecent]
	entries := sec.Entries()
	lines := make([]string, 0, len(entries))
	for i, entry := range entries {
		lines = append(lines, d.renderRecentEntry(entry, i == sec.SelectedIndex(), contentWidth))
	}
	d.placeSection(sec, dirPickerListStartSimple)
	sec.SetContent(lines)

	if len(entries) == 0 {
		return sec.ViewPlaceholder([]string{
			"",
			centeredItalic("No recent directories", contentWidth),
		})
	}
	return sec.View()
}

// placeSection anchors sec's scrollview to the dialog's content rectangle for
// accurate mouse hit-testing. listStartY is the Y offset from the dialog's top
// to the first row of the list area.
func (d *workingDirPickerDialog) placeSection(sec *dirSectionList, listStartY int) {
	dialogRow, dialogCol := d.Position()
	sec.SetPosition(dialogCol+pickerContentStartX, dialogRow+listStartY)
}

// centeredItalic formats msg as a centred italic placeholder of the given width.
func centeredItalic(msg string, width int) string {
	return styles.DialogContentStyle.Italic(true).Align(lipgloss.Center).Width(width).Render(msg)
}

// centeredMuted formats msg as a centred muted placeholder of the given width.
func centeredMuted(msg string, width int) string {
	return styles.MutedStyle.Align(lipgloss.Center).Width(width).Render(msg)
}

// centeredError formats msg as a centred error placeholder of the given width.
func centeredError(msg string, width int) string {
	return styles.ErrorStyle.Align(lipgloss.Center).Width(width).Render(msg)
}

func (d *workingDirPickerDialog) renderRecentEntry(entry dirEntry, selected bool, maxWidth int) string {
	nameStyle := styles.PaletteUnselectedActionStyle
	if selected {
		nameStyle = styles.PaletteSelectedActionStyle
	}

	availableWidth := maxWidth - dirPickerIndentPrefixWidth
	displayPath := truncatePath(entry.path, availableWidth)
	indent := strings.Repeat(" ", dirPickerIndentPrefixWidth)

	return indent + nameStyle.Render(displayPath)
}

func (d *workingDirPickerDialog) pinHelpLabel() string {
	switch d.section {
	case sectionPinned:
		return "unpin"
	case sectionBrowse:
		if entry, ok := d.sections[sectionBrowse].SelectedEntry(); ok {
			if entry.kind == entryParentDir {
				return ""
			}
			if d.favorites.IsFavorite(entry.path) {
				return "unpin"
			}
		}
	}
	return "pin"
}

func (d *workingDirPickerDialog) pageSize() int {
	_, maxHeight, _ := d.dialogSize()
	return max(1, maxHeight-d.sectionOverhead())
}

// SetSize sets the dialog dimensions and configures all section scrollview regions.
func (d *workingDirPickerDialog) SetSize(width, height int) tea.Cmd {
	cmd := d.BaseDialog.SetSize(width, height)
	_, maxHeight, contentWidth := d.dialogSize()
	regionWidth := contentWidth + d.sections[sectionPinned].ReservedCols()

	pinnedVis := max(1, maxHeight-dirPickerOverheadSimple)
	d.sections[sectionPinned].SetSize(regionWidth, pinnedVis)
	d.sections[sectionRecent].SetSize(regionWidth, pinnedVis)

	browseVis := max(1, maxHeight-dirPickerOverheadBrowse)
	d.sections[sectionBrowse].SetSize(regionWidth, browseVis)

	return cmd
}

func (d *workingDirPickerDialog) Position() (row, col int) {
	dialogWidth, maxHeight, _ := d.dialogSize()
	return CenterPosition(d.Width(), d.Height(), dialogWidth, maxHeight)
}
