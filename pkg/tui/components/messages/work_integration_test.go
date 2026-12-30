package messages

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/markdown"
	"github.com/docker/docker-agent/pkg/tui/components/message"
	"github.com/docker/docker-agent/pkg/tui/components/reasoningblock"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/types"
)

// workFixture is one human exchange: a reasoning block, a tool call, then the answer.
func workFixture(t *testing.T) *model {
	t.Helper()
	m, _ := workFixtureWith(t, "final answer")
	return m
}

// workFixtureWith builds the same exchange with the given answer text and returns its runtime.
func workFixtureWith(t *testing.T, answer string) (*model, *animation.Runtime) {
	t.Helper()
	ar := animation.NewRuntime()
	t.Cleanup(ar.Stop)
	m := newModel(ar, 80, 40, &service.SessionState{})
	m.addMessage(&types.Message{Type: types.MessageTypeUser, Content: "ask about it"})
	reasoning := reasoningblock.New(ar, "thinking", "root", m.sessionState)
	reasoning.SetReasoning("considering the options")
	reasoning.AddToolCall(types.ToolCallMessage("root", tools.ToolCall{ID: "nested", Function: tools.FunctionCall{Name: "read_file", Arguments: "{}"}}, tools.Tool{Name: "read_file"}, types.ToolStatusCompleted))
	m.messages = append(m.messages, &types.Message{Type: types.MessageTypeAssistantReasoningBlock, Content: "considering the options"})
	m.views = append(m.views, reasoning)
	m.addMessage(types.ToolCallMessage("root", tools.ToolCall{ID: "t1", Function: tools.FunctionCall{Name: "write_file", Arguments: "{}"}}, tools.Tool{Name: "write_file"}, types.ToolStatusCompleted))
	m.addMessage(&types.Message{Type: types.MessageTypeAssistant, Sender: "root", Content: answer})
	return m, ar
}

// thinkingLine returns the global transcript line of the first rendered reasoning line.
// Hosted reasoning has no header of its own, so the line is its content.
func thinkingLine(t *testing.T, m *model) int {
	t.Helper()
	for i, line := range strings.Split(ansi.Strip(m.View()), "\n") {
		if strings.Contains(line, "considering the options") {
			return m.scrollOffset + i
		}
	}
	t.Fatal("the reasoning line is not rendered")
	return -1
}

// expandWork settles the first Work block open, as a reader's header click would.
func expandWork(t *testing.T, m *model) {
	t.Helper()
	m.View()
	require.NotEmpty(t, m.work.ranges)
	m.work.ranges[0].block.SetExpandedImmediately(true)
	m.renderDirty = true
	m.invalidateView()
	m.View()
}

func clickAt(m *model, global int) {
	m.handleMouseClick(tea.MouseClickMsg{X: 2, Y: global - m.scrollOffset, Button: tea.MouseLeft})
}

func TestCompactWorkIsOffByDefaultAndTranscriptStaysUngrouped(t *testing.T) {
	t.Parallel()
	m := workFixture(t)
	require.False(t, m.CompactWorkLog())
	view := ansi.Strip(m.View())
	require.NotContains(t, view, "Work [")
	require.Contains(t, view, "final answer")
	require.Empty(t, m.work.ranges)
}

func TestCompactWorkGroupsActivityIntoOneBlockBeforeTheAnswer(t *testing.T) {
	t.Parallel()
	m := workFixture(t)
	require.Nil(t, m.SetCompactWorkLog(true))
	view := ansi.Strip(m.View())
	require.Contains(t, view, "Work [")
	require.Len(t, m.work.ranges, 1)
	require.Equal(t, 1, m.work.ranges[0].anchor, "the reasoning block is the first Work row")
	require.Len(t, m.work.ranges[0].block.Items(), 2, "reasoning and its tool call are grouped")
	require.Less(t, strings.Index(view, "Work ["), strings.Index(view, "final answer"), "the answer stays after Work")
	require.NotContains(t, view, "Thinking", "a collapsed Work block hides its children")

	expandWork(t, m)
	view = ansi.Strip(m.View())
	require.Equal(t, 0, strings.Count(view, "Thinking"), "hosted reasoning has no nested header inside Work")
	require.Equal(t, 1, strings.Count(view, "considering the options"), "the grouped reasoning renders once, inside Work")
}

func TestCompactWorkHeaderClickTogglesBlockAndChildClickDoesNotToggleHostedReasoning(t *testing.T) {
	t.Parallel()
	m := workFixture(t)
	m.SetCompactWorkLog(true)
	m.View()
	block := m.work.ranges[0].block
	initial := block.IsExpanded()

	clickAt(m, m.work.ranges[0].start)
	require.NotEqual(t, initial, block.IsExpanded(), "a header click toggles the Work block")
	block.StopAnimation()
	m.renderDirty = true
	m.invalidateView()
	m.View()

	child := m.views[1].(*reasoningblock.Model)
	childBefore := child.IsExpanded()
	clickAt(m, thinkingLine(t, m))
	require.Equal(t, childBefore, child.IsExpanded(), "hosted reasoning has no disclosure, so a content click leaves it alone")
}

func TestCompactWorkRowsRouteToTheirOwnChildWithoutHoveringTheAnchor(t *testing.T) {
	t.Parallel()
	m := workFixture(t)
	m.SetCompactWorkLog(true)
	expandWork(t, m)
	block := m.work.ranges[0].block

	headerRow, ok := m.compactWorkRowAt(m.work.ranges[0].start)
	require.True(t, ok)
	require.Equal(t, -1, headerRow.source, "the header row belongs to the block, not a child")

	childLine := thinkingLine(t, m)
	row, ok := m.compactWorkRowAt(childLine)
	require.True(t, ok)
	require.Equal(t, 1, row.source, "the child row maps to the reasoning source")

	m.handleMouseMotion(tea.MouseMotionMsg{X: 4, Y: childLine - m.scrollOffset})
	require.Equal(t, -1, m.hoveredMessageIndex, "grouped rows never hover-reveal the anchor's actions")
	require.Same(t, block, m.work.hoverBlock)
}

func TestCompactWorkToolLifecycleKeepsHistoricalBlockRender(t *testing.T) {
	t.Parallel()
	m := workFixture(t)
	m.SetCompactWorkLog(true)
	expandWork(t, m)
	history := firstWorkBlock(m)
	before := history.TranscriptLines()
	generation := history.VisualGeneration()

	m.AddUserMessage("another question")
	m.SetWorkStatus(true, 0)
	call := tools.ToolCall{ID: "active", Function: tools.FunctionCall{Name: "read_file", Arguments: "{}"}}
	m.AddOrUpdateToolCall("root", call, tools.Tool{Name: "read_file"}, types.ToolStatusRunning)
	require.Contains(t, ansi.Strip(m.View()), "Working")
	m.AddToolResult(&runtime.ToolCallResponseEvent{ToolCallID: call.ID, Response: "done"}, types.ToolStatusCompleted)
	require.Contains(t, ansi.Strip(m.View()), "(1 tool)")

	require.Same(t, history, m.work.blocks[1])
	require.Equal(t, generation, history.VisualGeneration(), "unrelated projection rebuilds do not invalidate history")
	require.Equal(t, before, history.TranscriptLines())
}

func TestCompactWorkStatusHeaderShowsWorkingAndSettledDuration(t *testing.T) {
	t.Parallel()
	m := workFixture(t)
	m.SetCompactWorkLog(true)
	m.SetWorkStatus(true, 0)
	require.Contains(t, ansi.Strip(m.View()), "Working")
	m.SetWorkStatus(false, 3*time.Second)
	view := ansi.Strip(m.View())
	require.NotContains(t, view, "Working")
	require.Contains(t, view, "3s")
	require.Contains(t, view, "tool")
}

func TestCompactWorkDisablingRestoresTheUngroupedTranscript(t *testing.T) {
	t.Parallel()
	m := workFixture(t)
	before := ansi.Strip(m.View())
	m.SetCompactWorkLog(true)
	m.View()
	m.SetCompactWorkLog(false)
	require.Equal(t, before, ansi.Strip(m.View()))
	require.Empty(t, m.work.ranges)
	require.Empty(t, m.work.blocks)
}

func TestCompactWorkKeepsEachExchangeDurationOnItsOwnHeader(t *testing.T) {
	t.Parallel()
	m := workFixture(t)
	m.SetCompactWorkLog(true)
	m.SetWorkStatus(false, 3*time.Second)
	require.Contains(t, ansi.Strip(m.View()), "· 3s", "the first exchange shows its settled duration")

	m.addMessage(&types.Message{Type: types.MessageTypeUser, Content: "second question"})
	m.addMessage(types.ToolCallMessage("root", tools.ToolCall{ID: "t2", Function: tools.FunctionCall{Name: "list_dir", Arguments: "{}"}}, tools.Tool{Name: "list_dir"}, types.ToolStatusCompleted))
	m.addMessage(&types.Message{Type: types.MessageTypeAssistant, Sender: "root", Content: "second answer"})
	m.SetWorkStatus(false, 5*time.Second)

	view := ansi.Strip(m.View())
	require.Len(t, m.work.ranges, 2, "each exchange renders its own Work block")
	require.Contains(t, view, "· 3s", "the earlier exchange keeps its duration")
	require.Contains(t, view, "· 5s", "the settled exchange shows its own duration")
}

func TestCompactWorkWheelOnGroupedChildBodyScrollsBodyAndHeaderScrollsTranscript(t *testing.T) {
	t.Parallel()
	m, child := newDragWorkFixture(t)
	require.Positive(t, m.totalHeight-m.height, "the transcript is scrollable around the child body")
	x, y := workScreen(m, 4, 6)
	row, ok := m.compactWorkRowAt(m.work.ranges[0].start + 4)
	require.True(t, ok)
	require.Equal(t, 1, row.source, "the body row belongs to the scrollable child (source 1)")

	before, _, ok := child.BodyScrollState()
	require.True(t, ok)
	transcript := m.scrollOffset
	m.Update(messages.WheelCoalescedMsg{X: x, Y: y, Delta: 1})
	after, _, _ := child.BodyScrollState()
	require.Greater(t, after, before, "wheel over the grouped child body moves the body")
	require.Equal(t, transcript, m.scrollOffset, "the transcript does not scroll under the body")

	for range 500 {
		_, atBottom, _ := child.BodyScrollState()
		if atBottom {
			break
		}
		m.Update(messages.WheelCoalescedMsg{X: x, Y: y, Delta: 1})
	}
	_, atBottom, _ := child.BodyScrollState()
	require.True(t, atBottom, "repeated wheel reaches the end of the body")
	end, _, _ := child.BodyScrollState()
	transcript = m.scrollOffset
	// The child consumes wheel input even at its body boundary.
	m.Update(messages.WheelCoalescedMsg{X: x, Y: y, Delta: 1})
	afterEnd, _, _ := child.BodyScrollState()
	require.Equal(t, end, afterEnd, "a wheel past the body end does not move the body further")
	require.Equal(t, transcript, m.scrollOffset, "the card keeps wheel input at its boundary instead of scrolling the transcript")

	// The Work header row is outside the card, so the same wheel scrolls the transcript.
	headerX, headerY := workScreen(m, 0, 6)
	m.Update(messages.WheelCoalescedMsg{X: headerX, Y: headerY, Delta: 1})
	require.Greater(t, m.scrollOffset, transcript, "a wheel over the Work header scrolls the transcript")
}

func TestCompactWorkStartsAnimatingWhenActivityArrivesAfterTurnStart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ar := animation.NewRuntime()
		t.Cleanup(ar.Stop)
		m := newModel(ar, 80, 40, &service.SessionState{})
		t.Cleanup(m.StopAnimations)
		m.SetCompactWorkLog(true)
		m.AddUserMessage("question")
		cmd := m.SetWorkStatus(true, 0)
		require.NotNil(t, cmd, "the tick loop starts even before the first Work row")
		m.AppendReasoning("root", "reasoning")
		require.Contains(t, ansi.Strip(m.View()), "Working")
		tick, ok := ar.Accept(cmd().(animation.TickMsg))
		require.True(t, ok)
		m.Update(tick)
		require.NotNil(t, ar.Continue(), "the late Work header joins the tick loop")
		m.StopAnimations()
		require.False(t, ar.HasActive(), "discarding the transcript releases Work animations")
	})
}

func TestCompactWorkProjectionDropsRemovedToolTail(t *testing.T) {
	t.Parallel()
	m := workFixture(t)
	m.SetCompactWorkLog(true)
	m.AddOrUpdateToolCall("root", tools.ToolCall{ID: "orphan", Function: tools.FunctionCall{Name: "probe"}}, tools.Tool{Name: "probe"}, types.ToolStatusPending)
	tail := len(m.messages) - 1
	m.View()
	_, grouped := m.compactWorkAnchor(tail)
	require.True(t, grouped)
	m.Update(messages.StreamCancelledMsg{})
	require.Len(t, m.messages, tail)
	require.NotPanics(t, func() { m.SetWorkStatus(false, 2*time.Second); m.View() })
	_, grouped = m.compactWorkAnchor(tail)
	require.False(t, grouped)
}

func TestCompactWorkReplayCanToggleWithoutReplacingSources(t *testing.T) {
	t.Parallel()
	m := workFixture(t)
	m.SetCompactWorkLog(true)
	m.SetWorkStatus(true, 0)
	m.View()
	sess := session.New()
	sess.AddMessage(session.UserMessage("historical request"))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, ReasoningContent: "historical reasoning", Content: "historical answer"}))
	m.LoadFromSession(sess, nil)
	view := ansi.Strip(m.View())
	require.Contains(t, view, "Work [+]")
	require.Contains(t, view, "historical answer")
	require.NotContains(t, view, "Working")
	require.NotContains(t, view, "final answer")
	original := slices.Clone(m.messages)
	m.SetCompactWorkLog(false)
	require.NotContains(t, ansi.Strip(m.View()), "Work [+]")
	m.SetCompactWorkLog(true)
	require.Equal(t, view, ansi.Strip(m.View()))
	for i, msg := range original {
		require.Same(t, msg, m.messages[i])
	}
}

func TestCompactWorkVisibleRepliesPreservesRetainedReplyAnchor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		from, to messages.VisibleReplies
	}{
		{"preview", messages.VisibleRepliesAll, messages.VisibleRepliesLatest},
		{"cancel preview", messages.VisibleRepliesLatest, messages.VisibleRepliesAll},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, _ := workFixtureWith(t, strings.Repeat("Earlier answer paragraph.\n\n", 20))
			m.addMessage(&types.Message{Type: types.MessageTypeAssistant, Sender: "root", MessageID: "retained", Content: strings.Repeat("Retained answer paragraph.\n\n", 40)})
			m.SetSize(80, 10)
			m.SetCompactWorkLog(true)
			m.SetVisibleReplies(tc.from)
			m.View()
			source := assistantIndex(m)
			const local = 7
			m.userHasScrolled = true
			m.setScrollOffset(m.lineOffsets[source] + local)
			before := m.scrollOffset
			require.Equal(t, local, before-m.lineOffsets[source])
			require.Contains(t, ansi.Strip(m.renderedLine(before)), "Retained answer")

			m.SetVisibleReplies(tc.to)
			m.View()

			require.NotEqual(t, before, m.lineOffsets[source]+local, "the fixture must move the retained reply")
			require.Equal(t, m.lineOffsets[source]+local, m.scrollOffset, "keep the same row of the retained reply at the top")
		})
	}
}

func TestCompactWorkVisibleRepliesPreviewCancelRoundTrip(t *testing.T) {
	t.Parallel()
	t.Run("retained reply round-trip without intermediate render", func(t *testing.T) {
		t.Parallel()
		m, _ := workFixtureWith(t, strings.Repeat("Earlier answer paragraph.\n\n", 20))
		m.addMessage(&types.Message{Type: types.MessageTypeAssistant, Sender: "root", MessageID: "retained", Content: strings.Repeat("Retained answer paragraph.\n\n", 40)})
		m.SetSize(80, 10)
		m.SetCompactWorkLog(true)
		m.SetVisibleReplies(messages.VisibleRepliesAll)
		m.View()

		source := assistantIndex(m)
		const local = 7
		m.userHasScrolled = true
		m.setScrollOffset(m.lineOffsets[source] + local)
		originalOffset := m.scrollOffset

		// Preview Latest, then cancel back to All without calling View in between.
		m.SetVisibleReplies(messages.VisibleRepliesLatest)
		require.NotEqual(t, originalOffset, m.scrollOffset, "preview must shift the retained reply")
		require.Equal(t, m.lineOffsets[source]+local, m.scrollOffset, "preview keeps the same local row")

		m.SetVisibleReplies(messages.VisibleRepliesAll)
		m.View()
		require.Equal(t, originalOffset, m.scrollOffset, "cancel restores the original offset")
		require.Equal(t, m.lineOffsets[source]+local, m.scrollOffset, "cancel keeps the same local row")
	})

	t.Run("expanded work folds and unfolds anchored reply", func(t *testing.T) {
		t.Parallel()
		m, _ := workFixtureWith(t, strings.Repeat("Earlier answer paragraph.\n\n", 20))
		const earlierSource = 3
		m.addMessage(&types.Message{Type: types.MessageTypeAssistant, Sender: "root", MessageID: "retained", Content: strings.Repeat("Retained answer paragraph.\n\n", 40)})
		m.SetSize(80, 10)
		m.SetCompactWorkLog(true)
		m.SetVisibleReplies(messages.VisibleRepliesAll)
		expandWork(t, m)

		const local = 5
		m.userHasScrolled = true
		m.setScrollOffset(m.lineOffsets[earlierSource] + local)
		originalOffset := m.scrollOffset

		m.SetVisibleReplies(messages.VisibleRepliesLatest)
		m.View()
		row, ok := m.compactWorkRowAt(m.scrollOffset)
		require.True(t, ok, "earlier reply should fold into the expanded Work block")
		require.Equal(t, earlierSource, row.source)
		require.Equal(t, local, row.childLocal)

		m.SetVisibleReplies(messages.VisibleRepliesAll)
		m.View()
		require.Equal(t, originalOffset, m.scrollOffset, "cancel unfolds back to the original source/local row")
	})

	t.Run("bottom follow stays at bottom across preview and cancel", func(t *testing.T) {
		t.Parallel()
		m, _ := workFixtureWith(t, strings.Repeat("Earlier answer paragraph.\n\n", 20))
		m.addMessage(&types.Message{Type: types.MessageTypeAssistant, Sender: "root", MessageID: "retained", Content: strings.Repeat("Retained answer paragraph.\n\n", 40)})
		m.SetSize(80, 10)
		m.SetCompactWorkLog(true)
		m.SetVisibleReplies(messages.VisibleRepliesAll)
		m.View()
		require.False(t, m.userHasScrolled)
		require.True(t, m.isAtBottom())

		m.SetVisibleReplies(messages.VisibleRepliesLatest)
		m.View()
		require.False(t, m.userHasScrolled)
		require.True(t, m.isAtBottom())

		m.SetVisibleReplies(messages.VisibleRepliesAll)
		m.View()
		require.False(t, m.userHasScrolled)
		require.True(t, m.isAtBottom())
	})
}

func TestCompactWorkCopyCodeInFoldedReply(t *testing.T) {
	m, _ := workFixtureWith(t, "Earlier reply with an example:\n\n```go\nfmt.Println(42)\n```\n")
	const foldedSource = 3
	m.addMessage(&types.Message{Type: types.MessageTypeAssistant, Sender: "root", MessageID: "retained", Content: "Final reply"})
	m.SetCompactWorkLog(true)
	m.SetVisibleReplies(messages.VisibleRepliesLatest)
	expandWork(t, m)

	line, col := findLabel(t, m, markdown.CodeBlockCopyIcon)
	row, ok := m.compactWorkRowAt(line)
	require.True(t, ok)
	require.Equal(t, foldedSource, row.source)

	// Click the right edge of the icon so forgetting the Work inset misses it.
	col += ansi.StringWidth(markdown.CodeBlockCopyIcon) - 1
	y := line - m.scrollOffset + m.stickyWorkInset()
	_, cmd := m.handleMouseClick(tea.MouseClickMsg{X: col, Y: y, Button: tea.MouseLeft})
	require.False(t, m.selection.mouseButtonDown, "copying code must not start selection")
	require.NotNil(t, cmd, "the copy icon must issue a clipboard command")
	var copied string
	t.Cleanup(SetClipboardWriterForTest(func(text string) error {
		copied = text
		return nil
	}))
	batch, ok := cmd().(tea.BatchMsg)
	require.True(t, ok)
	require.Len(t, batch, 2)
	// Bubble Tea wraps clipboard writes in an unexported sequence type.
	sequence := reflect.ValueOf(batch[0]())
	require.Equal(t, reflect.Slice, sequence.Kind())
	require.Len(t, sequence.Interface(), 2)
	write, ok := reflect.TypeAssert[tea.Cmd](sequence.Index(0))
	require.True(t, ok)
	write()
	require.Equal(t, "fmt.Println(42)", strings.TrimSuffix(copied, "\n"))
	after := strings.Split(ansi.Strip(m.View()), "\n")
	require.Contains(t, after[y], types.CopiedFeedbackLabel)
	m.Update(copiedFlashExpiredMsg{Seq: m.copiedFlashSeq})
	require.Contains(t, strings.Split(ansi.Strip(m.View()), "\n")[y], markdown.CodeBlockCopyIcon)
}

func TestCompactWorkKeyboardDisclosure(t *testing.T) {
	t.Parallel()
	for _, toolOnly := range []bool{false, true} {
		name := "reasoning"
		if toolOnly {
			name = "tool only"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := workFixture(t)
			m.addMessage(types.User("second request"))
			if !toolOnly {
				m.AppendReasoning("root", "second reasoning")
			}
			m.addMessage(types.ToolCallMessage("root", tools.ToolCall{ID: "tool-only", Function: tools.FunctionCall{Name: "probe"}}, tools.Tool{Name: "probe"}, types.ToolStatusCompleted))
			m.addMessage(&types.Message{Type: types.MessageTypeAssistant, Sender: "root", Content: "second answer"})
			m.SetCompactWorkLog(true)
			m.View()
			require.Len(t, m.work.ranges, 2)
			first, target := m.work.ranges[0].block, m.work.ranges[1].block
			require.False(t, target.Expanded())
			m.Focus()
			m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			require.False(t, target.Expanded(), "a retained answer is not a disclosure")
			m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
			m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			require.True(t, target.Expanded(), "Enter opens the Work block selected with Up")
			require.False(t, first.Expanded(), "the other block stays collapsed")
			m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			require.False(t, target.Expanded(), "Enter also closes the selected block")
		})
	}
}

func TestCompactWorkKeyboardFollowsDisplayOrder(t *testing.T) {
	t.Parallel()
	m := newCompactParityModel(t)
	m.SetCompactWorkLog(true)
	m.AddUserMessage("question")
	m.AppendToLastMessage("root", "reply before activity")
	m.AppendReasoning("root", "initial work")
	m.AppendReasoning("child", "delegated work")
	m.View()
	require.Len(t, m.work.ranges, 1)
	block := m.work.ranges[0].block
	m.Focus()
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.False(t, block.Expanded(), "focus starts on the retained reply, below Work")
	m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.True(t, block.Expanded())
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.True(t, block.Expanded(), "Down skips grouped sources and returns to the visible reply")
}

func TestCompactWorkFoldingReplyClearsStandaloneHoverAndSelection(t *testing.T) {
	t.Parallel()
	m := newCompactParityModel(t)
	m.SetCompactWorkLog(true)
	m.SetVisibleReplies(messages.VisibleRepliesThree)
	m.AddUserMessage("question")
	m.AppendReasoning("root", "step")
	m.AppendToLastMessage("root", "earlier reply")
	m.AppendReasoning("root", "step two")
	m.AppendToLastMessage("root", "latest reply")
	_ = m.View()

	earlierIdx := -1
	for i, msg := range m.messages {
		if msg.Type == types.MessageTypeAssistant && msg.Content == "earlier reply" {
			earlierIdx = i
			break
		}
	}
	require.NotEqual(t, -1, earlierIdx)
	earlierView := m.views[earlierIdx].(message.Model)
	earlierView.SetHovered(true)
	earlierView.SetSelected(true)
	before := ansi.Strip(earlierView.View())
	require.Contains(t, before, "⎘ copy", "standalone hovered reply paints its copy label")
	require.Contains(t, before, "│", "standalone selected reply paints its selection border")

	m.SetVisibleReplies(messages.VisibleRepliesLatest)
	expandWork(t, m)
	frame := ansi.Strip(m.View())
	require.Contains(t, frame, "earlier reply")
	require.NotContains(t, frame, "⎘ copy", "folding a hovered reply into Work clears its standalone copy label")
	require.NotContains(t, ansi.Strip(earlierView.View()), "│", "folding a selected reply into Work clears its standalone selection border")
}
