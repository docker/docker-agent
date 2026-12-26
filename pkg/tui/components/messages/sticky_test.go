package messages

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/service"
)

func newStickyModel(t *testing.T) *model {
	t.Helper()
	m := NewScrollableView(animation.NewRuntime(), 60, 10, &service.SessionState{}).(*model)
	t.Cleanup(m.ar.Stop)
	return m
}

func addTurn(m *model, prompt string, lines int) {
	m.AddUserMessage(prompt)
	m.AddAssistantMessage("root", "")
	m.AppendToLastMessage("root", strings.Repeat("answer line\n\n", lines))
}

func TestStickyUserMessagePinsFirstLineWhenScrolledAway(t *testing.T) {
	m := newStickyModel(t)
	addTurn(m, "first question\nsecond line", 40)
	m.View()

	require.Empty(t, m.stickyUserMessageRow(0), "nothing to pin at the top")

	m.setScrollOffset(m.totalScrollableHeight())
	view := m.View()
	first := ansi.Strip(strings.Split(view, "\n")[0])

	assert.Contains(t, first, "↑ first question")
	assert.NotContains(t, first, "second line")
	assert.Equal(t, m.contentWidth(), ansi.StringWidth(m.stickyUserMessageRow(m.viewport.scrollOffset)))
}

func TestStickyUserMessageTruncatesLongFirstLine(t *testing.T) {
	m := newStickyModel(t)
	addTurn(m, strings.Repeat("word ", 40), 40)
	m.View()
	m.setScrollOffset(m.totalScrollableHeight())
	m.View()

	row := m.stickyUserMessageRow(m.viewport.scrollOffset)
	require.NotEmpty(t, row)
	assert.Equal(t, m.contentWidth(), ansi.StringWidth(row))
	assert.Contains(t, ansi.Strip(row), stickyEllipsis)
}

func TestStickyUserMessageHiddenWhileUserMessageStillVisible(t *testing.T) {
	m := newStickyModel(t)
	addTurn(m, "question", 40)
	m.View()

	m.setScrollOffset(1)
	m.View()
	assert.Empty(t, m.stickyUserMessageRow(m.viewport.scrollOffset), "a partially visible user message is not pinned")
}

func TestStickyUserMessageFollowsLatestTurn(t *testing.T) {
	m := newStickyModel(t)
	addTurn(m, "old question", 30)
	addTurn(m, "new question", 40)
	m.View()

	m.setScrollOffset(m.totalScrollableHeight())
	m.View()
	row := ansi.Strip(m.stickyUserMessageRow(m.viewport.scrollOffset))
	assert.Contains(t, row, "new question")
	assert.NotContains(t, row, "old question")
}

func TestStickyUserMessageYieldsToNextUserMessageAtTop(t *testing.T) {
	m := newStickyModel(t)
	addTurn(m, "old question", 30)
	addTurn(m, "new question", 40)
	m.View()

	next := -1
	for i := 1; i < len(m.messages); i++ {
		if m.messages[i].Content == "new question" {
			next = i
		}
	}
	require.Positive(t, next)

	startLine := m.render.lineOffsets[next]
	assert.Contains(t, ansi.Strip(m.stickyUserMessageRow(startLine-3)), "old question")
	assert.Empty(t, m.stickyUserMessageRow(startLine), "incoming user message takes over the top")
}

func TestStickyUserMessageCanBeDisabled(t *testing.T) {
	SetStickyUserMessageEnabled(false)
	t.Cleanup(func() { SetStickyUserMessageEnabled(true) })

	m := newStickyModel(t)
	addTurn(m, "question", 40)
	m.View()
	m.setScrollOffset(m.totalScrollableHeight())
	view := m.View()

	assert.Empty(t, m.stickyUserMessageRow(m.viewport.scrollOffset))
	assert.NotContains(t, ansi.Strip(strings.Split(view, "\n")[0]), "↑ question")
}

func TestStickyUserMessageClickJumpsToMessage(t *testing.T) {
	m := newStickyModel(t)
	addTurn(m, "old question", 30)
	addTurn(m, "new question", 40)
	m.View()
	m.setScrollOffset(m.totalScrollableHeight())
	m.View()
	require.Contains(t, ansi.Strip(m.stickyUserMessageRow(m.viewport.scrollOffset)), "new question")

	target := -1
	for i, msg := range m.messages {
		if msg.Content == "new question" {
			target = i
		}
	}
	require.GreaterOrEqual(t, target, 0)

	_, _ = m.Update(tea.MouseClickMsg{X: 5, Y: m.yPos + 1, Button: tea.MouseLeft})
	assert.Equal(t, m.totalScrollableHeight()-m.height, m.viewport.scrollOffset, "clicking below the pinned row must not jump")

	_, _ = m.Update(tea.MouseClickMsg{X: 5, Y: m.yPos, Button: tea.MouseLeft})
	assert.Equal(t, m.render.lineOffsets[target], m.viewport.scrollOffset)
	assert.True(t, m.viewport.userHasScrolled)

	m.View()
	assert.Empty(t, m.stickyUserMessageRow(m.viewport.scrollOffset), "pin disappears once the message is on screen")
}

func TestStickyUserMessageClickIgnoredWithoutPin(t *testing.T) {
	m := newStickyModel(t)
	addTurn(m, "question", 40)
	m.View()
	m.setScrollOffset(0)

	require.False(t, m.jumpToStickyUserMessage(5, m.yPos))
}
