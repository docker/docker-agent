package completion

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/junegunn/fzf/src/algo"
	"github.com/junegunn/fzf/src/util"

	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

const maxItems = 10

// MatchMode defines how completion items are filtered
type MatchMode int

const (
	// MatchFuzzy uses fuzzy matching (matches anywhere in label)
	MatchFuzzy MatchMode = iota
	// MatchPrefix requires the query to match the start of the label
	MatchPrefix
)

type Item struct {
	Label       string
	Description string
	Value       string
	Execute     func() tea.Cmd
	Pinned      bool // Pinned items always appear at the top, in original order
	// Disabled marks an item that is shown for context but cannot be
	// submitted (e.g. a non-restartable toolset for /toolset-restart).
	// Enter/Tab are a no-op on it and it never drives the ghost-suggestion
	// preview; cursor movement over it is still allowed.
	Disabled bool
}

// Session belongs to one popup, even when editors share a completion manager.
type Session struct {
	query  string
	Load   func(context.Context, bool) []Item
	cancel context.CancelFunc
	closed bool
}

// Query remembers input typed before the open command reaches the manager.
func (s *Session) Query(text string) QueryMsg {
	s.query = text
	return QueryMsg{Session: s, Query: text}
}

// Close invalidates queued results as soon as the editor dismisses the popup.
func (s *Session) Close() {
	if s == nil {
		return
	}
	s.closed = true
	if s.cancel != nil {
		s.cancel()
	}
}

type loadedMsg struct {
	session *Session
	full    bool
	items   []Item
}

type OpenMsg struct {
	Session   *Session
	Items     []Item
	MatchMode MatchMode
}

type OpenedMsg struct{}

type CloseMsg struct{ Session *Session }

type ClosedMsg struct{ Session *Session }

type QueryMsg struct {
	Session *Session
	Query   string
}

type SelectedMsg struct {
	Session    *Session
	Value      string
	Execute    func() tea.Cmd
	AutoSubmit bool
}

// SelectionChangedMsg is sent when the selected item changes (for preview in editor)
type SelectionChangedMsg struct {
	Session *Session
	Value   string
}

// AppendItemsMsg appends items to the current completion list without closing the popup.
// Useful for async loading of completion items.
type AppendItemsMsg struct {
	Items []Item
}

// ReplaceItemsMsg replaces non-pinned items in the completion list.
// Pinned items (like "Browse files…") are preserved.
// Useful for full async load that supersedes initial results.
type ReplaceItemsMsg struct {
	Items []Item
}

// SetLoadingMsg sets the loading state for the completion popup.
type SetLoadingMsg struct {
	Loading bool
}

type matchResult struct {
	item  Item
	score int
}

type completionKeyMap struct {
	Up     key.Binding
	Down   key.Binding
	Enter  key.Binding
	Tab    key.Binding
	Escape key.Binding
}

// defaultCompletionKeyMap returns default key bindings
func defaultCompletionKeyMap() completionKeyMap {
	return completionKeyMap{
		Up: key.NewBinding(
			key.WithKeys("up"),
			key.WithHelp("↑", "up"),
		),
		Down: key.NewBinding(
			key.WithKeys("down"),
			key.WithHelp("↓", "down"),
		),
		Enter: key.NewBinding(
			key.WithKeys("enter"),
			key.WithHelp("enter", "select"),
		),
		Tab: key.NewBinding(
			key.WithKeys("tab"),
			key.WithHelp("tab", "autocomplete"),
		),
		Escape: key.NewBinding(
			key.WithKeys("esc"),
			key.WithHelp("esc", "cancel"),
		),
	}
}

// Manager manages the dialog stack and rendering
type Manager interface {
	layout.Model

	GetLayers() []*lipgloss.Layer
	Open() bool
	// SetEditorBottom sets the height from the bottom of the screen where the editor ends.
	// This is used to position the completion popup above the editor.
	SetEditorBottom(height int)
	SetAnchor(x, width, bottom int)
}

// manager represents an item completion component that manages completion state and UI
type manager struct {
	keyMap               completionKeyMap
	width                int
	height               int
	anchorX, anchorWidth int
	editorBottom         int // height from screen bottom where editor ends (for popup positioning)
	items                []Item
	filteredItems        []Item
	query                string
	selected             int
	scrollOffset         int
	visible              bool
	matchMode            MatchMode
	session              *Session
	full                 bool
	loading              bool // true when async loading is in progress
}

// New creates a new  completion component
func New() Manager {
	return &manager{
		keyMap: defaultCompletionKeyMap(),
	}
}

func (c *manager) Init() tea.Cmd {
	return nil
}

func (c *manager) Open() bool {
	return c.visible
}

func (c *manager) close() {
	c.session.Close()
	c.session = nil
	c.loading = false
	c.visible = false
}

func (c *manager) startLoad(full bool) tea.Cmd {
	l := c.session
	if l == nil || l.closed || l.Load == nil {
		return nil
	}
	if l.cancel != nil {
		l.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	l.cancel = cancel
	c.loading = true
	c.full = full
	return func() tea.Msg {
		return loadedMsg{session: l, full: full, items: l.Load(ctx, full)}
	}
}

func (c *manager) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		c.width = msg.Width
		c.height = msg.Height
		return c, nil

	case QueryMsg:
		if s := msg.Session; s != nil && (s != c.session || s.closed || msg.Query != s.query) {
			return c, nil
		}
		c.query = msg.Query
		c.filterItems(c.query)
		// Keep the popup visible even with no results - user can backspace to broaden the query
		cmd := c.notifySelectionChanged()
		if msg.Query != "" && c.session != nil && !c.full {
			return c, tea.Batch(cmd, c.startLoad(true))
		}
		return c, cmd

	case OpenMsg:
		if msg.Session != nil && msg.Session.closed {
			return c, nil
		}
		c.close()
		c.session = msg.Session
		c.items = msg.Items
		c.matchMode = msg.MatchMode
		c.selected = 0
		c.scrollOffset = 0
		c.query = ""
		if c.session != nil {
			c.query = c.session.query
		}
		c.filterItems(c.query)
		c.visible = len(c.items) > 0
		load := c.startLoad(c.query != "")
		if !c.visible {
			return c, load
		}
		return c, tea.Batch(
			load,
			core.CmdHandler(OpenedMsg{}),
			c.notifySelectionChanged(),
		)

	case CloseMsg:
		if msg.Session == nil || msg.Session == c.session {
			c.close()
		}
		return c, nil

	case loadedMsg:
		if msg.session != c.session || msg.session.closed || msg.full != c.full {
			return c, nil
		}
		c.loading = false
		if msg.items == nil {
			return c, nil
		}
		// Apply synchronously so a close cannot race a queued item update.
		if msg.full {
			return c.Update(ReplaceItemsMsg{Items: msg.items})
		}
		return c.Update(AppendItemsMsg{Items: msg.items})

	case SetLoadingMsg:
		c.loading = msg.Loading
		return c, nil

	case AppendItemsMsg:
		// Append new items to the existing list
		c.items = append(c.items, msg.Items...)
		// Re-filter with current query
		c.filterItems(c.query)
		// Make popup visible if we now have items
		if len(c.filteredItems) > 0 && !c.visible {
			c.visible = true
		}
		cmd := c.notifySelectionChanged()
		return c, cmd

	case ReplaceItemsMsg:
		// Keep pinned items, replace everything else
		var pinnedItems []Item
		for _, item := range c.items {
			if item.Pinned {
				pinnedItems = append(pinnedItems, item)
			}
		}
		// Combine pinned items with new items
		c.items = append(pinnedItems, msg.Items...)
		// Re-filter with current query
		c.filterItems(c.query)
		// Make popup visible if we have items
		if len(c.filteredItems) > 0 && !c.visible {
			c.visible = true
		}
		cmd := c.notifySelectionChanged()
		return c, cmd

	case tea.KeyPressMsg:
		session := c.session
		switch {
		case key.Matches(msg, c.keyMap.Up):
			if c.selected > 0 {
				c.selected--
			} else if len(c.filteredItems) > 0 {
				c.selected = len(c.filteredItems) - 1
			}
			if c.selected < c.scrollOffset {
				c.scrollOffset = c.selected
			}
			if c.selected >= c.scrollOffset+maxItems {
				c.scrollOffset = c.selected - maxItems + 1
			}
			cmd := c.notifySelectionChanged()
			return c, cmd

		case key.Matches(msg, c.keyMap.Down):
			if c.selected < len(c.filteredItems)-1 {
				c.selected++
			} else if len(c.filteredItems) > 0 {
				c.selected = 0
				c.scrollOffset = 0
			}
			if c.selected >= c.scrollOffset+maxItems {
				c.scrollOffset = c.selected - maxItems + 1
			}
			cmd := c.notifySelectionChanged()
			return c, cmd

		case key.Matches(msg, c.keyMap.Enter):
			if len(c.filteredItems) == 0 || c.selected >= len(c.filteredItems) {
				c.close()
				return c, core.CmdHandler(ClosedMsg{Session: session})
			}
			selectedItem := c.filteredItems[c.selected]
			if selectedItem.Disabled {
				// No-op: the dimmed style already signals why this entry
				// can't be submitted. Keep the popup open.
				return c, nil
			}
			c.close()
			return c, tea.Sequence(
				core.CmdHandler(SelectedMsg{
					Session:    session,
					Value:      selectedItem.Value,
					Execute:    selectedItem.Execute,
					AutoSubmit: true,
				}),
				core.CmdHandler(ClosedMsg{Session: session}),
			)
		case key.Matches(msg, c.keyMap.Tab):
			if len(c.filteredItems) == 0 || c.selected >= len(c.filteredItems) {
				c.close()
				return c, core.CmdHandler(ClosedMsg{Session: session})
			}
			selectedItem := c.filteredItems[c.selected]
			if selectedItem.Disabled {
				return c, nil
			}
			c.close()
			return c, tea.Sequence(
				core.CmdHandler(SelectedMsg{
					Session:    session,
					Value:      selectedItem.Value,
					Execute:    selectedItem.Execute,
					AutoSubmit: false,
				}),
				core.CmdHandler(ClosedMsg{Session: session}),
			)
		case key.Matches(msg, c.keyMap.Escape):
			c.close()
			return c, core.CmdHandler(ClosedMsg{Session: session})
		}
	}

	return c, nil
}

func (c *manager) SetSize(width, height int) tea.Cmd {
	c.width = width
	c.height = height
	return nil
}

func (c *manager) SetEditorBottom(height int) {
	c.editorBottom = height
}

// SetAnchor pins the completion popup to the top of the composer dock.
func (c *manager) SetAnchor(x, width, bottom int) {
	c.anchorX, c.anchorWidth, c.editorBottom = x, width, bottom
}

func (c *manager) View() string {
	if !c.visible {
		return ""
	}

	var lines []string

	if len(c.filteredItems) == 0 {
		if c.loading {
			lines = append(lines, styles.CompletionNoResultsStyle.Render("Loading…"))
		} else {
			lines = append(lines, styles.CompletionNoResultsStyle.Render("No results"))
		}
	} else {
		visibleStart := c.scrollOffset
		visibleEnd := min(c.scrollOffset+maxItems, len(c.filteredItems))

		maxLabelLen := c.labelColumnWidth()

		for i := visibleStart; i < visibleEnd; i++ {
			item := c.filteredItems[i]
			isSelected := i == c.selected

			itemStyle := styles.CompletionNormalStyle
			descStyle := styles.CompletionDescStyle
			switch {
			case item.Disabled && isSelected:
				itemStyle = styles.CompletionDisabledSelectedStyle
				descStyle = styles.CompletionDisabledDescStyle
			case item.Disabled:
				itemStyle = styles.CompletionDisabledStyle
				descStyle = styles.CompletionDisabledDescStyle
			case isSelected:
				itemStyle = styles.CompletionSelectedStyle
				descStyle = styles.CompletionSelectedDescStyle
			}

			// Pad label to maxLabelLen so descriptions align
			paddedLabel := item.Label + strings.Repeat(" ", maxLabelLen+1-lipgloss.Width(item.Label))
			// Render the label and description as separate segments and join them
			// rather than re-Render()-ing the whole line through itemStyle: that
			// outer re-wrap mangles the ANSI reset already embedded by descStyle's
			// inner Render (most visibly with CompletionDisabledSelectedStyle's
			// Underline, which leaks the raw escape code as literal text).
			line := itemStyle.Render(paddedLabel)
			if item.Description != "" {
				line = lipgloss.JoinHorizontal(lipgloss.Top, line, " ", descStyle.Render(item.Description))
			}
			if pad := (min(c.width, cmp.Or(c.anchorWidth, c.width)) - 6) - lipgloss.Width(line); pad > 0 {
				line += itemStyle.Render(strings.Repeat(" ", pad))
			}

			lines = append(lines, line)
		}
	}

	content := lipgloss.JoinVertical(lipgloss.Left, lines...)
	return styles.CompletionBoxStyle.Render(content)
}

func (c *manager) labelColumnWidth() int {
	width := 0
	for _, item := range c.items {
		width = max(width, lipgloss.Width(item.Label))
	}
	return width
}

func (c *manager) GetLayers() []*lipgloss.Layer {
	if !c.visible {
		return nil
	}

	view := c.View()
	viewHeight := lipgloss.Height(view)

	// Use actual editor height if set, otherwise fall back to reasonable default
	editorHeight := cmp.Or(c.editorBottom, 4)
	yPos := max(c.height-viewHeight-editorHeight, 0)
	x := c.anchorX
	if c.anchorWidth == 0 {
		x = styles.AppPadding
	}
	if available := c.width - x; available > 0 {
		view = lipgloss.NewStyle().MaxWidth(min(available, cmp.Or(c.anchorWidth, available))).Render(view)
	}

	return []*lipgloss.Layer{
		lipgloss.NewLayer(view).X(x).Y(yPos),
	}
}

// notifySelectionChanged sends a SelectionChangedMsg with the currently selected item's value.
// Disabled items report an empty value so the editor's ghost-suggestion
// preview shows nothing for entries that can't be submitted.
func (c *manager) notifySelectionChanged() tea.Cmd {
	if len(c.filteredItems) == 0 || c.selected >= len(c.filteredItems) {
		return core.CmdHandler(SelectionChangedMsg{Session: c.session, Value: ""})
	}
	selectedItem := c.filteredItems[c.selected]
	if selectedItem.Disabled {
		return core.CmdHandler(SelectionChangedMsg{Session: c.session, Value: ""})
	}
	return core.CmdHandler(SelectionChangedMsg{Session: c.session, Value: selectedItem.Value})
}

// FilterItems filters and ranks completion items using the same matching logic
// as the popup manager.
func FilterItems(items []Item, query string, matchMode MatchMode) []Item {
	if query == "" {
		return slices.Clone(items)
	}

	filtered := make([]Item, 0, len(items))
	for _, item := range items {
		if item.Pinned {
			filtered = append(filtered, item)
		}
	}

	lowerQuery := strings.ToLower(query)
	var matches []matchResult
	for _, item := range items {
		if item.Pinned {
			continue
		}

		var matched bool
		var score int
		if matchMode == MatchPrefix {
			if strings.HasPrefix(strings.ToLower(item.Label), lowerQuery) ||
				strings.HasPrefix(strings.ToLower(strings.TrimPrefix(item.Value, "/")), lowerQuery) {
				matched = true
				score = 1000 - len(item.Label)
			}
		} else {
			pattern := []rune(lowerQuery)
			chars := util.ToChars([]byte(item.Label))
			result, _ := algo.FuzzyMatchV1(false, false, true, &chars, pattern, true, nil)
			if result.Start >= 0 {
				matched = true
				score = result.Score
			}
		}
		if matched {
			matches = append(matches, matchResult{item: item, score: score})
		}
	}

	slices.SortFunc(matches, func(a, b matchResult) int {
		return cmp.Compare(b.score, a.score)
	})
	for _, match := range matches {
		filtered = append(filtered, match.item)
	}
	return filtered
}

func (c *manager) filterItems(query string) {
	c.filteredItems = FilterItems(c.items, query, c.matchMode)

	if query == "" {
		// Reset selection when clearing the query
		if c.selected >= len(c.filteredItems) {
			c.selected = max(0, len(c.filteredItems)-1)
		}
		return
	}

	// Adjust selection if it's beyond the filtered list
	if c.selected >= len(c.filteredItems) {
		c.selected = max(0, len(c.filteredItems)-1)
	}

	// Adjust scroll offset to ensure selected item is visible
	if c.selected < c.scrollOffset {
		c.scrollOffset = c.selected
	} else if c.selected >= c.scrollOffset+maxItems {
		c.scrollOffset = max(0, c.selected-maxItems+1)
	}
}
