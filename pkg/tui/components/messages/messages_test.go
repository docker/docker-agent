package messages

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	transfertask "github.com/docker/docker-agent/pkg/tools/builtin/transfertask/types"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/message"
	"github.com/docker/docker-agent/pkg/tui/components/reasoningblock"
	"github.com/docker/docker-agent/pkg/tui/components/tool/defaults"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	tuimessages "github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/tui/types"
)

func TestThemeChangedRestylesExistingUserPrompt(t *testing.T) {
	original := styles.CurrentTheme()
	t.Cleanup(func() { styles.ApplyTheme(original) })
	styles.ApplyTheme(styles.DefaultTheme())

	const prompt = "Explain the code"
	newTranscript := func() Model {
		m := NewScrollableView(animation.NewRuntime(), 80, 24, &service.SessionState{})
		m.AddUserMessage(prompt)
		return m
	}
	existing := newTranscript()
	before := existing.View()
	require.Contains(t, ansi.Strip(before), prompt)

	theme := styles.DefaultTheme()
	theme.Colors.TextPrimary = "#123456"
	theme.Colors.BackgroundAlt = "#abcdef"
	theme.Colors.Accent = "#316497"
	styles.ApplyTheme(theme)

	updated, _ := existing.Update(tuimessages.ThemeChangedMsg{})
	want := newTranscript().View()
	require.NotEqual(t, want, before, "a fresh prompt should use the new colors")
	require.Equal(t, ansi.Strip(before), ansi.Strip(want), "only styles should change")
	assert.Equal(t, want, updated.View(), "an existing prompt should use the same colors as a fresh one")
}

func TestThemeChangedRestylesInlineEdit(t *testing.T) {
	original := styles.CurrentTheme()
	t.Cleanup(func() { styles.ApplyTheme(original) })
	styles.ApplyTheme(styles.DefaultTheme())

	newEditor := func(content string) *model {
		m := NewScrollableView(animation.NewRuntime(), 80, 24, &service.SessionState{}).(*model)
		m.AddUserMessage("original prompt")
		m.StartInlineEdit(0, 0, content)
		return m
	}
	m := newEditor("draft")
	_, _ = m.Update(tea.PasteMsg{Content: " text"})
	before := m.inlineEdit.textarea.View()

	theme := styles.DefaultTheme()
	theme.Colors.TextPrimary = "#123456"
	theme.Colors.BackgroundAlt = "#abcdef"
	styles.ApplyTheme(theme)
	_, _ = m.Update(tuimessages.ThemeChangedMsg{})

	require.Equal(t, "draft text", m.inlineEdit.textarea.Value())
	want := newEditor("draft text").inlineEdit.textarea.View()
	require.NotEqual(t, want, before)
	require.Equal(t, ansi.Strip(before), ansi.Strip(want))
	assert.Equal(t, want, m.inlineEdit.textarea.View())
}

func TestViewDoesNotWrapWideLines(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 20, 5, sessionState).(*model)
	m.SetSize(20, 5)

	msg := types.Agent(types.MessageTypeAssistant, "", strings.Repeat("x", 200))
	m.messages = append(m.messages, msg)
	m.views = append(m.views, m.createMessageView(msg))

	out := m.View()
	for line := range strings.SplitSeq(out, "\n") {
		assert.LessOrEqual(t, ansi.StringWidth(line), 20)
	}
}

func TestMouseClickOnURLOpensURL(t *testing.T) {
	t.Parallel()

	m := NewScrollableView(animation.NewRuntime(), 80, 24, &service.SessionState{}).(*model)
	m.render.lines = []string{"visit https://example.com for more"}
	m.render.totalHeight = len(m.render.lines)
	m.render.dirty = false

	_, cmd := m.handleMouseClick(tea.MouseClickMsg{X: 10, Y: 0, Button: tea.MouseLeft})
	require.NotNil(t, cmd)

	msg, ok := cmd().(tuimessages.OpenURLMsg)
	require.True(t, ok)
	assert.Equal(t, "https://example.com", msg.URL)
}

func TestMouseClickOnRetryLabelEmitsRetryMsg(t *testing.T) {
	t.Parallel()

	m := NewScrollableView(animation.NewRuntime(), 80, 24, &service.SessionState{}).(*model)
	m.SetSize(80, 24)

	// Add an error message which renders a clickable retry affordance.
	m.AddErrorMessage("boom")

	// Render to populate line offsets and item caches.
	m.View()

	// Locate the retry label within the rendered error message.
	var line, col int
	found := false
	for i, rendered := range m.render.lines {
		plain := ansi.Strip(rendered)
		if before, _, ok := strings.Cut(plain, types.ErrorRetryLabel); ok {
			line = i
			col = ansi.StringWidth(before)
			found = true
			break
		}
	}
	require.True(t, found, "retry label should be rendered")

	_, cmd := m.handleMouseClick(tea.MouseClickMsg{X: col, Y: line, Button: tea.MouseLeft})
	require.NotNil(t, cmd)

	_, ok := cmd().(tuimessages.RetryMsg)
	assert.True(t, ok, "clicking retry should emit RetryMsg")
}

func TestLoadFromSessionIncludesReasoningContent(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	sess := &session.Session{
		ID: "test-session",
		Messages: []session.Item{
			session.NewMessageItem(&session.Message{
				Message: chat.Message{
					Role:    chat.MessageRoleUser,
					Content: "Hello",
				},
			}),
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:             chat.MessageRoleAssistant,
					ReasoningContent: "Let me think about this...",
					Content:          "Hello back!",
				},
			}),
		},
	}

	m.LoadFromSession(sess, nil)

	// Expect: user message + reasoning block + assistant content = 3 messages
	require.Len(t, m.messages, 3)
	// User message first
	assert.Equal(t, types.MessageTypeUser, m.messages[0].Type)
	assert.Equal(t, "Hello", m.messages[0].Content)
	// Reasoning block second (contains reasoning content)
	assert.Equal(t, types.MessageTypeAssistantReasoningBlock, m.messages[1].Type)
	assert.Equal(t, "Let me think about this...", m.messages[1].Content)
	assert.Equal(t, "root", m.messages[1].Sender)
	// Verify the view is a reasoning block
	block, ok := m.views[1].(*reasoningblock.Model)
	require.True(t, ok, "view should be a reasoning block")
	assert.Equal(t, "Let me think about this...", block.Reasoning())
	// Assistant content third
	assert.Equal(t, types.MessageTypeAssistant, m.messages[2].Type)
	assert.Equal(t, "Hello back!", m.messages[2].Content)
	assert.Equal(t, "root", m.messages[2].Sender)
}

func TestLoadFromSessionReasoningOrderWithToolCalls(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	sess := &session.Session{
		ID: "test-session",
		Messages: []session.Item{
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:             chat.MessageRoleAssistant,
					ReasoningContent: "I should call a tool...",
					ToolCalls: []tools.ToolCall{
						{ID: "call-1", Function: tools.FunctionCall{Name: "test_tool", Arguments: "{}"}},
					},
					ToolDefinitions: []tools.Tool{
						{Name: "test_tool", Description: "A test tool"},
					},
					Content: "Tool result processed.",
				},
			}),
		},
	}

	m.LoadFromSession(sess, nil)

	// Expect: reasoning block (reasoning only) + assistant content + standalone tool call = 3 messages
	// The content breaks the reasoning block chain, so tool calls become standalone
	require.Len(t, m.messages, 3)
	// Reasoning block first (contains reasoning only, no tool calls)
	assert.Equal(t, types.MessageTypeAssistantReasoningBlock, m.messages[0].Type)
	assert.Equal(t, "I should call a tool...", m.messages[0].Content)
	// Verify the view is a reasoning block without tool calls
	block, ok := m.views[0].(*reasoningblock.Model)
	require.True(t, ok, "view should be a reasoning block")
	assert.Equal(t, "I should call a tool...", block.Reasoning())
	assert.Equal(t, 0, block.ToolCount(), "block should NOT contain tool calls (content broke the chain)")
	// Assistant content second
	assert.Equal(t, types.MessageTypeAssistant, m.messages[1].Type)
	assert.Equal(t, "Tool result processed.", m.messages[1].Content)
	// Tool call is standalone (after content broke the chain)
	assert.Equal(t, types.MessageTypeToolCall, m.messages[2].Type)
	assert.Equal(t, "test_tool", m.messages[2].ToolCall.Function.Name)
}

func TestLoadFromSessionReasoningOnlyNoContent(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	sess := &session.Session{
		ID: "test-session",
		Messages: []session.Item{
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:             chat.MessageRoleAssistant,
					ReasoningContent: "Thinking deeply...",
					Content:          "", // No visible content, only reasoning
				},
			}),
		},
	}

	m.LoadFromSession(sess, nil)

	// Expect: just the reasoning block (no assistant content)
	require.Len(t, m.messages, 1)
	assert.Equal(t, types.MessageTypeAssistantReasoningBlock, m.messages[0].Type)
	assert.Equal(t, "Thinking deeply...", m.messages[0].Content)
	// Verify the view is a reasoning block
	block, ok := m.views[0].(*reasoningblock.Model)
	require.True(t, ok, "view should be a reasoning block")
	assert.Equal(t, "Thinking deeply...", block.Reasoning())
}

func TestLoadFromSessionToolCallsOnlyNoReasoning(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	sess := &session.Session{
		ID: "test-session",
		Messages: []session.Item{
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:             chat.MessageRoleAssistant,
					ReasoningContent: "", // No reasoning
					ToolCalls: []tools.ToolCall{
						{ID: "call-1", Function: tools.FunctionCall{Name: "test_tool", Arguments: "{}"}},
					},
					ToolDefinitions: []tools.Tool{
						{Name: "test_tool", Description: "A test tool"},
					},
					Content: "Done.",
				},
			}),
		},
	}

	m.LoadFromSession(sess, nil)

	// Expect: assistant content + standalone tool call = 2 messages
	// Tool calls without reasoning should NOT go into a reasoning block
	require.Len(t, m.messages, 2)
	// Assistant content first (content is rendered before tool calls)
	assert.Equal(t, types.MessageTypeAssistant, m.messages[0].Type)
	assert.Equal(t, "Done.", m.messages[0].Content)
	// Tool call is standalone (not in a reasoning block)
	assert.Equal(t, types.MessageTypeToolCall, m.messages[1].Type)
	assert.Equal(t, "test_tool", m.messages[1].ToolCall.Function.Name)
}

func TestLoadFromSessionWithToolResults(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	sess := &session.Session{
		ID: "test-session",
		Messages: []session.Item{
			// Assistant message with tool calls
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:             chat.MessageRoleAssistant,
					ReasoningContent: "Let me check this...",
					ToolCalls: []tools.ToolCall{
						{ID: "call-1", Function: tools.FunctionCall{Name: "read_file", Arguments: `{"path": "test.txt"}`}},
						{ID: "call-2", Function: tools.FunctionCall{Name: "list_dir", Arguments: `{"path": "."}`}},
					},
					ToolDefinitions: []tools.Tool{
						{Name: "read_file", Description: "Read a file"},
						{Name: "list_dir", Description: "List directory"},
					},
				},
			}),
			// Tool result for call-1
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:       chat.MessageRoleTool,
					ToolCallID: "call-1",
					Content:    "File content here",
				},
			}),
			// Tool result for call-2
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:       chat.MessageRoleTool,
					ToolCallID: "call-2",
					Content:    "file1.txt\nfile2.txt",
				},
			}),
			// Final assistant response
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:    chat.MessageRoleAssistant,
					Content: "I found the files.",
				},
			}),
		},
	}

	m.LoadFromSession(sess, nil)

	// Expect: reasoning block (reasoning + 2 tool calls with results) + assistant content = 2 messages
	require.Len(t, m.messages, 2)

	// First message should be reasoning block
	assert.Equal(t, types.MessageTypeAssistantReasoningBlock, m.messages[0].Type)
	block, ok := m.views[0].(*reasoningblock.Model)
	require.True(t, ok, "view should be a reasoning block")
	assert.Equal(t, "Let me check this...", block.Reasoning())
	assert.Equal(t, 2, block.ToolCount(), "block should contain 2 tool calls")

	// Expand the block to see tool calls (completed tools are hidden when collapsed)
	block.SetExpanded(true)
	view := block.View()
	assert.Contains(t, view, "read_file", "expanded view should show read_file tool")
	assert.Contains(t, view, "list_dir", "expanded view should show list_dir tool")

	// Second message should be assistant content
	assert.Equal(t, types.MessageTypeAssistant, m.messages[1].Type)
	assert.Equal(t, "I found the files.", m.messages[1].Content)
}

func TestLoadFromSessionCombinesConsecutiveReasoningBlocks(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	sess := &session.Session{
		ID: "test-session",
		Messages: []session.Item{
			// First assistant message with reasoning and tool call
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:             chat.MessageRoleAssistant,
					ReasoningContent: "First reasoning chunk.",
					ToolCalls: []tools.ToolCall{
						{ID: "call-1", Function: tools.FunctionCall{Name: "tool1", Arguments: "{}"}},
					},
					ToolDefinitions: []tools.Tool{
						{Name: "tool1", Description: "First tool"},
					},
				},
			}),
			// Tool result for call-1
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:       chat.MessageRoleTool,
					ToolCallID: "call-1",
					Content:    "Result 1",
				},
			}),
			// Second assistant message with more reasoning and another tool call (consecutive, no content between)
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:             chat.MessageRoleAssistant,
					ReasoningContent: "Second reasoning chunk.",
					ToolCalls: []tools.ToolCall{
						{ID: "call-2", Function: tools.FunctionCall{Name: "tool2", Arguments: "{}"}},
					},
					ToolDefinitions: []tools.Tool{
						{Name: "tool2", Description: "Second tool"},
					},
				},
			}),
			// Tool result for call-2
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:       chat.MessageRoleTool,
					ToolCallID: "call-2",
					Content:    "Result 2",
				},
			}),
			// Third consecutive reasoning block
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:             chat.MessageRoleAssistant,
					ReasoningContent: "Third reasoning chunk.",
					ToolCalls: []tools.ToolCall{
						{ID: "call-3", Function: tools.FunctionCall{Name: "tool3", Arguments: "{}"}},
					},
					ToolDefinitions: []tools.Tool{
						{Name: "tool3", Description: "Third tool"},
					},
				},
			}),
			// Tool result for call-3
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:       chat.MessageRoleTool,
					ToolCallID: "call-3",
					Content:    "Result 3",
				},
			}),
			// Final assistant response (this breaks the chain)
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:    chat.MessageRoleAssistant,
					Content: "All done!",
				},
			}),
		},
	}

	m.LoadFromSession(sess, nil)

	// Should have: 1 combined reasoning block + 1 assistant content = 2 messages
	require.Len(t, m.messages, 2, "consecutive reasoning blocks should be combined into one")

	// First message should be the combined reasoning block
	assert.Equal(t, types.MessageTypeAssistantReasoningBlock, m.messages[0].Type)
	block, ok := m.views[0].(*reasoningblock.Model)
	require.True(t, ok, "view should be a reasoning block")

	// Block should contain all 3 tool calls
	assert.Equal(t, 3, block.ToolCount(), "combined block should contain all 3 tool calls")

	// Reasoning should contain all three chunks
	reasoning := block.Reasoning()
	assert.Contains(t, reasoning, "First reasoning chunk", "should contain first reasoning")
	assert.Contains(t, reasoning, "Second reasoning chunk", "should contain second reasoning")
	assert.Contains(t, reasoning, "Third reasoning chunk", "should contain third reasoning")

	// Expand to verify tools are present
	block.SetExpanded(true)
	view := block.View()
	assert.Contains(t, view, "tool1", "should contain tool1")
	assert.Contains(t, view, "tool2", "should contain tool2")
	assert.Contains(t, view, "tool3", "should contain tool3")

	// Second message should be assistant content
	assert.Equal(t, types.MessageTypeAssistant, m.messages[1].Type)
	assert.Equal(t, "All done!", m.messages[1].Content)
}

func TestLoadFromSessionStandaloneToolCallsWithResults(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	sess := &session.Session{
		ID: "test-session",
		Messages: []session.Item{
			// Assistant message with tool calls only (no reasoning, no content)
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role: chat.MessageRoleAssistant,
					ToolCalls: []tools.ToolCall{
						{ID: "call-1", Function: tools.FunctionCall{Name: "test_tool", Arguments: `{"arg": "value"}`}},
					},
					ToolDefinitions: []tools.Tool{
						{Name: "test_tool", Description: "A test tool"},
					},
				},
			}),
			// Tool result
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:       chat.MessageRoleTool,
					ToolCallID: "call-1",
					Content:    "Tool execution result",
				},
			}),
		},
	}

	m.LoadFromSession(sess, nil)

	// Expect: standalone tool call (not in reasoning block)
	require.Len(t, m.messages, 1)

	// Tool call should be standalone with result applied
	assert.Equal(t, types.MessageTypeToolCall, m.messages[0].Type)
	assert.Equal(t, "test_tool", m.messages[0].ToolCall.Function.Name)
	assert.Equal(t, "Tool execution result", m.messages[0].Content, "tool result should be applied to standalone tool call")
	assert.Equal(t, types.ToolStatusCompleted, m.messages[0].ToolStatus)
}

func TestLoadFromSessionToolCallsDuringReasoningNoContent(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	sess := &session.Session{
		ID: "test-session",
		Messages: []session.Item{
			// Assistant message with reasoning and tool calls but NO content
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:             chat.MessageRoleAssistant,
					ReasoningContent: "Let me think and use a tool...",
					ToolCalls: []tools.ToolCall{
						{ID: "call-1", Function: tools.FunctionCall{Name: "think_tool", Arguments: "{}"}},
					},
					ToolDefinitions: []tools.Tool{
						{Name: "think_tool", Description: "A thinking tool"},
					},
					// No Content - tool calls should stay in reasoning block
				},
			}),
			// Tool result
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:       chat.MessageRoleTool,
					ToolCallID: "call-1",
					Content:    "Thought result",
				},
			}),
		},
	}

	m.LoadFromSession(sess, nil)

	// Expect: reasoning block only (tool call inside it)
	require.Len(t, m.messages, 1)

	// Should be a reasoning block with the tool call inside
	assert.Equal(t, types.MessageTypeAssistantReasoningBlock, m.messages[0].Type)
	block, ok := m.views[0].(*reasoningblock.Model)
	require.True(t, ok, "view should be a reasoning block")
	assert.Equal(t, "Let me think and use a tool...", block.Reasoning())
	assert.Equal(t, 1, block.ToolCount(), "tool call should be inside reasoning block when no content breaks the chain")
}

func TestLoadFromSessionReasoningWithContentToolResultsStandalone(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	sess := &session.Session{
		ID: "test-session",
		Messages: []session.Item{
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:             chat.MessageRoleAssistant,
					ReasoningContent: "Need to call a tool...",
					ToolCalls: []tools.ToolCall{
						{ID: "call-1", Function: tools.FunctionCall{Name: "test_tool", Arguments: "{}"}},
					},
					ToolDefinitions: []tools.Tool{
						{Name: "test_tool", Description: "A test tool"},
					},
					Content: "Done.",
				},
			}),
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:       chat.MessageRoleTool,
					ToolCallID: "call-1",
					Content:    "Result\tvalue",
				},
			}),
		},
	}

	m.LoadFromSession(sess, nil)

	require.Len(t, m.messages, 3)

	// Reasoning block should NOT contain tool calls
	assert.Equal(t, types.MessageTypeAssistantReasoningBlock, m.messages[0].Type)
	block, ok := m.views[0].(*reasoningblock.Model)
	require.True(t, ok, "view should be a reasoning block")
	assert.Equal(t, 0, block.ToolCount(), "tool calls should be standalone after content breaks the chain")

	// Assistant content second
	assert.Equal(t, types.MessageTypeAssistant, m.messages[1].Type)
	assert.Equal(t, "Done.", m.messages[1].Content)

	// Tool call is standalone with result applied
	assert.Equal(t, types.MessageTypeToolCall, m.messages[2].Type)
	assert.Equal(t, "test_tool", m.messages[2].ToolCall.Function.Name)
	assert.Equal(t, "Result    value", m.messages[2].Content)
	assert.Equal(t, types.ToolStatusCompleted, m.messages[2].ToolStatus)
}

func TestLoadFromSessionMultipleStandaloneToolCallsWithContentAndResults(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	sess := &session.Session{
		ID: "test-session",
		Messages: []session.Item{
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:    chat.MessageRoleAssistant,
					Content: "Here you go.",
					ToolCalls: []tools.ToolCall{
						{ID: "call-1", Function: tools.FunctionCall{Name: "tool1", Arguments: "{}"}},
						{ID: "call-2", Function: tools.FunctionCall{Name: "tool2", Arguments: "{}"}},
					},
					ToolDefinitions: []tools.Tool{
						{Name: "tool1", Description: "First tool"},
						{Name: "tool2", Description: "Second tool"},
					},
				},
			}),
			// Tool results (order shouldn't matter)
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:       chat.MessageRoleTool,
					ToolCallID: "call-2",
					Content:    "Second\tresult",
				},
			}),
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:       chat.MessageRoleTool,
					ToolCallID: "call-1",
					Content:    "First result",
				},
			}),
		},
	}

	m.LoadFromSession(sess, nil)

	require.Len(t, m.messages, 3)

	// Assistant content first
	assert.Equal(t, types.MessageTypeAssistant, m.messages[0].Type)
	assert.Equal(t, "Here you go.", m.messages[0].Content)

	// Tool calls are standalone and in the original tool call order
	assert.Equal(t, types.MessageTypeToolCall, m.messages[1].Type)
	assert.Equal(t, "tool1", m.messages[1].ToolCall.Function.Name)
	assert.Equal(t, "First result", m.messages[1].Content)
	assert.Equal(t, types.ToolStatusCompleted, m.messages[1].ToolStatus)

	assert.Equal(t, types.MessageTypeToolCall, m.messages[2].Type)
	assert.Equal(t, "tool2", m.messages[2].ToolCall.Function.Name)
	assert.Equal(t, "Second    result", m.messages[2].Content)
	assert.Equal(t, types.ToolStatusCompleted, m.messages[2].ToolStatus)
}

// dynamicView is a stub layout.Model that changes its View output on Update
// and returns a non-nil command (simulating spinner tick behavior).
type dynamicView struct {
	frame int
}

func (d *dynamicView) Init() tea.Cmd { return nil }
func (d *dynamicView) Update(tea.Msg) (layout.Model, tea.Cmd) {
	d.frame++
	// Return a non-nil command to signal state change (like spinner.Tick)
	return d, func() tea.Msg { return nil }
}

func (d *dynamicView) View() string {
	return "frame-" + strconv.Itoa(d.frame)
}
func (d *dynamicView) SetSize(_, _ int) tea.Cmd { return nil }

func TestRenderCacheInvalidatesOnChildUpdate(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	// Insert a dynamic view that changes on each Update
	msg := types.Spinner()
	m.messages = append(m.messages, msg)
	m.views = append(m.views, &dynamicView{frame: 0})
	m.render.dirty = true

	// First render - should show frame-0
	view1 := m.View()
	assert.Contains(t, view1, "frame-0")

	// Update with any message - dynamic view will increment frame and return a cmd
	m.Update(struct{}{})

	// Second render - cache should be invalidated, showing frame-1
	view2 := m.View()
	assert.Contains(t, view2, "frame-1")
	assert.NotEqual(t, view1, view2, "View should change after Update with non-nil child cmd")
}

func TestRenderCacheInvalidatesOnAnimationTickWithAnimatedContent(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	// Add a running tool call which has a spinner (animated content)
	toolMsg := types.ToolCallMessage("root", tools.ToolCall{
		ID:       "call-1",
		Function: tools.FunctionCall{Name: "running_tool", Arguments: `{}`},
	}, tools.Tool{Name: "running_tool", Description: "A running tool"}, types.ToolStatusRunning)
	m.messages = append(m.messages, toolMsg)
	m.views = append(m.views, m.createToolCallView(toolMsg))
	m.render.dirty = true

	// First render populates the cache.
	require.Contains(t, m.View(), "running_tool")
	m.render.dirty = false

	// An animation tick must refresh the cache so the spinner frame advances.
	// onAnimationTick now re-renders eagerly inside Update, so the resulting
	// View() output stays consistent with the latest tick.
	m.Update(animation.TickMsg{})

	require.NotEmpty(t, m.render.lines)
	require.Contains(t, m.View(), "running_tool")
}

func TestTerminalReasoningFadeTickInvalidatesTranscript(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ar := animation.NewRuntime()
		m := NewScrollableView(ar, 80, 24, &service.SessionState{}).(*model)
		m.SetSize(80, 24)

		m.AppendReasoning("root", "Thinking...")
		toolCall := tools.ToolCall{
			ID:       "call-1",
			Function: tools.FunctionCall{Name: "fading_tool", Arguments: `{}`},
		}
		toolDef := tools.Tool{Name: "fading_tool"}
		m.AddOrUpdateToolCall("root", toolCall, toolDef, types.ToolStatusRunning)
		m.AddToolResult(&runtime.ToolCallResponseEvent{
			ToolCallID:     toolCall.ID,
			ToolDefinition: toolDef,
			Response:       "done",
			Result:         &tools.ToolCallResult{Output: "done"},
		}, types.ToolStatusCompleted)

		require.Contains(t, ansi.Strip(m.View()), "fading_tool")
		time.Sleep(2600 * time.Millisecond) //nolint:forbidigo // Advances the synctest fake clock.

		cmd := ar.EnsureRunning()
		require.NotNil(t, cmd)
		tick, ok := cmd().(animation.TickMsg)
		require.True(t, ok)
		tick, ok = ar.Accept(tick)
		require.True(t, ok)

		_, _ = m.Update(tick)
		assert.NotContains(t, ansi.Strip(m.View()), "fading_tool",
			"the terminal fade tick must remove the tool without another event")
	})
}

func TestRenderCacheNotInvalidatedOnAnimationTickWithoutAnimatedContent(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	ar := animation.NewRuntime()
	m := NewScrollableView(ar, 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	// Add a completed tool call (no spinner - not animated)
	toolMsg := types.ToolCallMessage("root", tools.ToolCall{
		ID:       "call-1",
		Function: tools.FunctionCall{Name: "completed_tool", Arguments: `{}`},
	}, tools.Tool{Name: "completed_tool", Description: "A completed tool"}, types.ToolStatusCompleted)
	m.messages = append(m.messages, toolMsg)
	m.views = append(m.views, m.createToolCallView(toolMsg))
	m.render.dirty = true

	// First render
	view1 := m.View()
	require.Contains(t, view1, "completed_tool")

	// Clear the dirty flag to simulate cached state
	m.render.dirty = false

	// An unrelated component may dirty the shared tick. Settled message content
	// must still retain its cached transcript.
	sub := ar.Subscribe()
	cmd := sub.Start()
	require.NotNil(t, cmd)
	tick, ok := cmd().(animation.TickMsg)
	require.True(t, ok)
	tick, ok = ar.Accept(tick)
	require.True(t, ok)
	tick.MarkDirty()
	m.Update(tick)

	// Cache should still be clean (not dirty)
	assert.False(t, m.render.dirty, "renderDirty should remain false after animation tick without animated content")
}

func TestHasAnimatedContent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		setupFunc    func(m *model)
		wantAnimated bool
	}{
		{
			name:         "empty model",
			setupFunc:    func(_ *model) {},
			wantAnimated: false,
		},
		{
			name: "spinner message",
			setupFunc: func(m *model) {
				msg := types.Spinner()
				m.messages = append(m.messages, msg)
				m.views = append(m.views, m.createMessageView(msg))
			},
			wantAnimated: true,
		},
		{
			name: "loading message",
			setupFunc: func(m *model) {
				msg := types.Loading("Loading...")
				m.messages = append(m.messages, msg)
				m.views = append(m.views, m.createMessageView(msg))
			},
			wantAnimated: true,
		},
		{
			name: "pending tool call",
			setupFunc: func(m *model) {
				toolMsg := types.ToolCallMessage("root", tools.ToolCall{
					ID:       "call-1",
					Function: tools.FunctionCall{Name: "pending_tool", Arguments: `{}`},
				}, tools.Tool{Name: "pending_tool"}, types.ToolStatusPending)
				m.messages = append(m.messages, toolMsg)
				m.views = append(m.views, m.createToolCallView(toolMsg))
			},
			wantAnimated: true,
		},
		{
			name: "running tool call",
			setupFunc: func(m *model) {
				toolMsg := types.ToolCallMessage("root", tools.ToolCall{
					ID:       "call-1",
					Function: tools.FunctionCall{Name: "running_tool", Arguments: `{}`},
				}, tools.Tool{Name: "running_tool"}, types.ToolStatusRunning)
				m.messages = append(m.messages, toolMsg)
				m.views = append(m.views, m.createToolCallView(toolMsg))
			},
			wantAnimated: true,
		},
		{
			name: "completed tool call",
			setupFunc: func(m *model) {
				toolMsg := types.ToolCallMessage("root", tools.ToolCall{
					ID:       "call-1",
					Function: tools.FunctionCall{Name: "completed_tool", Arguments: `{}`},
				}, tools.Tool{Name: "completed_tool"}, types.ToolStatusCompleted)
				m.messages = append(m.messages, toolMsg)
				m.views = append(m.views, m.createToolCallView(toolMsg))
			},
			wantAnimated: false,
		},
		{
			name: "assistant message",
			setupFunc: func(m *model) {
				msg := types.Agent(types.MessageTypeAssistant, "root", "Hello")
				m.messages = append(m.messages, msg)
				m.views = append(m.views, m.createMessageView(msg))
			},
			wantAnimated: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sessionState := &service.SessionState{}
			m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
			m.SetSize(80, 24)
			tt.setupFunc(m)
			got := m.hasAnimatedContent()
			assert.Equal(t, tt.wantAnimated, got)
		})
	}
}

// BenchmarkMessagesView_RenderWhileScrolling benchmarks View() with scroll offset changes.
// This measures render cost only (no input handling or coalescing).
func BenchmarkMessagesView_RenderWhileScrolling(b *testing.B) {
	// Create a model with many messages to simulate a long conversation
	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 120, 40, sessionState).(*model)
	m.SetSize(120, 40)

	// Add 100 messages to create substantial history
	for range 100 {
		msg := types.Agent(types.MessageTypeAssistant, "root", strings.Repeat("This is a test message with some content. ", 10))
		m.messages = append(m.messages, msg)
		m.views = append(m.views, m.createMessageView(msg))
	}

	// Initial render to populate cache
	m.View()

	b.ResetTimer()
	b.ReportAllocs()

	// Simulate scrolling by varying scroll offset
	for i := range b.N {
		// Vary scroll position to simulate wheel scrolling
		m.viewport.scrollOffset = (i % 50) * 2
		m.viewport.scrollview.SetScrollOffset(m.viewport.scrollOffset)
		_ = m.View()
	}
}

// BenchmarkMessagesView_LargeHistory benchmarks View() with a very large message history.
func BenchmarkMessagesView_LargeHistory(b *testing.B) {
	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 120, 40, sessionState).(*model)
	m.SetSize(120, 40)

	// Add 500 messages
	for i := range 500 {
		content := "Message " + strconv.Itoa(i) + ": " + strings.Repeat("content ", 20)
		msg := types.Agent(types.MessageTypeAssistant, "root", content)
		m.messages = append(m.messages, msg)
		m.views = append(m.views, m.createMessageView(msg))
	}

	// Initial render to populate cache
	m.View()

	b.ResetTimer()
	b.ReportAllocs()

	for i := range b.N {
		m.viewport.scrollOffset = (i % 100) * 5
		m.viewport.scrollview.SetScrollOffset(m.viewport.scrollOffset)
		_ = m.View()
	}
}

// BenchmarkMessagesView_StreamingLargeHistory benchmarks the dirty-rebuild
// path: each streamed chunk invalidates the last message and forces
// ensureAllItemsRendered to rebuild the line buffer on the next View().
// The streaming message is reset periodically so the per-op cost reflects a
// steady-state medium message rather than one unbounded message.
func BenchmarkMessagesView_StreamingLargeHistory(b *testing.B) {
	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 120, 40, sessionState).(*model)
	m.SetSize(120, 40)

	for i := range 500 {
		content := "Message " + strconv.Itoa(i) + ": " + strings.Repeat("content ", 20)
		msg := types.Agent(types.MessageTypeAssistant, "root", content)
		m.messages = append(m.messages, msg)
		m.views = append(m.views, m.createMessageView(msg))
	}
	m.View()

	b.ResetTimer()
	b.ReportAllocs()

	for i := range b.N {
		if i%200 == 0 {
			last := m.messages[len(m.messages)-1]
			last.Content = "restart: "
			m.views[len(m.views)-1].(message.Model).SetMessage(last)
			m.invalidateItem(len(m.messages) - 1)
		}
		_ = m.AppendToLastMessage("root", "chunk "+strconv.Itoa(i%10)+" ")
		_ = m.View()
	}
}

func TestIsSelectableMessage(t *testing.T) {
	t.Parallel()

	sessionPos := 1

	tests := []struct {
		name     string
		msg      *types.Message
		expected bool
	}{
		{
			name:     "assistant message is selectable",
			msg:      types.Agent(types.MessageTypeAssistant, "root", "Hello"),
			expected: true,
		},
		{
			name:     "reasoning block is selectable",
			msg:      types.Agent(types.MessageTypeAssistantReasoningBlock, "root", "Thinking..."),
			expected: true,
		},
		{
			name: "user message with session position is selectable",
			msg: &types.Message{
				Type:            types.MessageTypeUser,
				Content:         "Hello",
				SessionPosition: &sessionPos,
			},
			expected: true,
		},
		{
			name: "user message without session position is not selectable",
			msg: &types.Message{
				Type:            types.MessageTypeUser,
				Content:         "Hello",
				SessionPosition: nil,
			},
			expected: false,
		},
		{
			name:     "tool call is not selectable",
			msg:      types.ToolCallMessage("root", tools.ToolCall{ID: "call-1", Function: tools.FunctionCall{Name: "test", Arguments: "{}"}}, tools.Tool{Name: "test"}, types.ToolStatusCompleted),
			expected: false,
		},
		{
			name:     "spinner is not selectable",
			msg:      types.Spinner(),
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sessionState := &service.SessionState{}
			m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
			m.SetSize(80, 24)

			m.messages = append(m.messages, tt.msg)
			m.views = append(m.views, m.createMessageView(tt.msg))

			got := m.isSelectableMessage(0)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestKeyEEmitsEditUserMessageMsg(t *testing.T) {
	t.Parallel()

	sessionPos := 1
	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	// Add a user message with session position
	userMsg := &types.Message{
		Type:            types.MessageTypeUser,
		Content:         "Hello world",
		SessionPosition: &sessionPos,
	}
	m.messages = append(m.messages, userMsg)
	m.views = append(m.views, m.createMessageView(userMsg))

	// Focus and select the message
	m.Focus()
	m.focus.selectedIndex = 0

	// Press 'e' key
	keyMsg := tea.KeyPressMsg{Code: 101} // 'e'
	_, cmd := m.Update(keyMsg)

	// Verify a command was returned
	require.NotNil(t, cmd, "expected a command to be returned")

	// Execute the command to get the message
	msg := cmd()
	editMsg, ok := msg.(tuimessages.EditUserMessageMsg)
	require.True(t, ok, "expected EditUserMessageMsg, got %T", msg)

	assert.Equal(t, 0, editMsg.MsgIndex)
	assert.Equal(t, 1, editMsg.SessionPosition)
	assert.Equal(t, "Hello world", editMsg.OriginalContent)
}

func TestKeyENoOpForNonEditableUserMessage(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	// Add a user message WITHOUT session position (not editable)
	userMsg := &types.Message{
		Type:            types.MessageTypeUser,
		Content:         "Hello world",
		SessionPosition: nil,
	}
	m.messages = append(m.messages, userMsg)
	m.views = append(m.views, m.createMessageView(userMsg))

	// Focus and select the message
	m.Focus()
	m.focus.selectedIndex = 0

	// Press 'e' key
	keyMsg := tea.KeyPressMsg{Code: 101} // 'e'
	_, cmd := m.Update(keyMsg)

	// Should return nil command since message is not editable
	assert.Nil(t, cmd, "expected no command for non-editable user message")
}

func TestKeyENoOpForAssistantMessage(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	// Add an assistant message
	assistantMsg := types.Agent(types.MessageTypeAssistant, "root", "Hello")
	m.messages = append(m.messages, assistantMsg)
	m.views = append(m.views, m.createMessageView(assistantMsg))

	// Focus and select the message
	m.Focus()
	m.focus.selectedIndex = 0

	// Press 'e' key
	keyMsg := tea.KeyPressMsg{Code: 101} // 'e'
	_, cmd := m.Update(keyMsg)

	// Should return nil command since it's an assistant message
	assert.Nil(t, cmd, "expected no command for assistant message")
}

func TestUserMessageNavigationWithArrowKeys(t *testing.T) {
	t.Parallel()

	sessionPos1 := 1
	sessionPos2 := 2

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	// Add messages: user (editable), assistant, user (editable)
	userMsg1 := &types.Message{
		Type:            types.MessageTypeUser,
		Content:         "First user message",
		SessionPosition: &sessionPos1,
	}
	assistantMsg := types.Agent(types.MessageTypeAssistant, "root", "Response")
	userMsg2 := &types.Message{
		Type:            types.MessageTypeUser,
		Content:         "Second user message",
		SessionPosition: &sessionPos2,
	}

	m.messages = append(m.messages, userMsg1, assistantMsg, userMsg2)
	for _, msg := range m.messages {
		m.views = append(m.views, m.createMessageView(msg))
	}

	// Focus the component - this auto-selects the last assistant message
	m.Focus()

	// Focus() selects the last assistant message (index 1)
	assert.Equal(t, 1, m.focus.selectedIndex, "Focus should select last assistant message")

	// Press up to go back to first user message
	upMsg := tea.KeyPressMsg{Code: tea.KeyUp}
	m.Update(upMsg)
	assert.Equal(t, 0, m.focus.selectedIndex, "should select first user message after up")

	// Press down to go back to assistant message
	downMsg := tea.KeyPressMsg{Code: tea.KeyDown}
	m.Update(downMsg)
	assert.Equal(t, 1, m.focus.selectedIndex, "should select assistant message after down")

	// Press down to go to second user message
	m.Update(downMsg)
	assert.Equal(t, 2, m.focus.selectedIndex, "should select second user message after down")
}

func TestBindingsIncludesEditKeyWhenUserMessageSelected(t *testing.T) {
	t.Parallel()

	sessionPos := 1
	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	// Add a user message with session position
	userMsg := &types.Message{
		Type:            types.MessageTypeUser,
		Content:         "Hello world",
		SessionPosition: &sessionPos,
	}
	m.messages = append(m.messages, userMsg)
	m.views = append(m.views, m.createMessageView(userMsg))

	// Focus and select the user message
	m.Focus()

	bindings := m.Bindings()

	// Find the 'e' binding - should be present when user message is selected
	var foundE bool
	for _, b := range bindings {
		if slices.Contains(b.Keys(), "e") {
			foundE = true
		}
	}
	assert.True(t, foundE, "Bindings should include 'e' key when user message is selected")
}

func TestAddOrUpdateToolCallFindsToolInNonActiveReasoningBlock(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	agentName := "root"
	toolCall := tools.ToolCall{
		ID:       "call_1",
		Function: tools.FunctionCall{Name: "go_workspace", Arguments: `{}`},
	}
	toolDef := tools.Tool{Name: "go_workspace"}

	// Step 1: Add a reasoning block and a tool call inside it (simulates PartialToolCallEvent)
	m.AppendReasoning(agentName, "Thinking...")
	require.Len(t, m.messages, 1)
	assert.Equal(t, types.MessageTypeAssistantReasoningBlock, m.messages[0].Type)

	m.AddOrUpdateToolCall(agentName, toolCall, toolDef, types.ToolStatusPending)
	block, ok := m.views[0].(*reasoningblock.Model)
	require.True(t, ok)
	require.True(t, block.HasToolCall("call_1"))

	// Step 2: Append an assistant message so the reasoning block is no longer the last message
	m.AppendToLastMessage(agentName, "Here is the answer.")
	require.Len(t, m.messages, 2)
	assert.Equal(t, types.MessageTypeAssistant, m.messages[1].Type)

	// Step 3: Update the tool call to Running (simulates ToolCallEvent)
	// Before the fix, this would not find the tool in the old reasoning block
	// and would create a duplicate standalone entry.
	m.AddOrUpdateToolCall(agentName, toolCall, toolDef, types.ToolStatusRunning)

	// Verify: still only 2 messages (no duplicate tool call created)
	assert.Len(t, m.messages, 2, "should not create a duplicate tool call message")

	// Verify the tool call in the reasoning block was updated (not duplicated)
	block, ok = m.views[0].(*reasoningblock.Model)
	require.True(t, ok)
	assert.True(t, block.HasToolCall("call_1"))
	assert.Equal(t, 1, block.ToolCount(), "reasoning block should still have exactly one tool call")
}

// flatten collapses badge padding and line breaks so assertions can match
// "root calls developer" regardless of styling.
func flatten(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// TestRepliesHaveNoAgentBadge covers ordinary replies: neither reasoning nor
// assistant text renders an agent badge, even when the agent changes after a
// transfer_task. The transfer card is the agent boundary.
func TestRepliesHaveNoAgentBadge(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState, WithToolRenderers(defaults.NewRegistry())).(*model)
	m.SetSize(80, 24)

	m.AddUserMessage("hi")
	m.AppendToLastMessage("root", "Let me delegate.")
	transferCall := tools.ToolCall{
		ID:       "call_transfer",
		Function: tools.FunctionCall{Name: transfertask.ToolNameTransferTask, Arguments: `{"agent":"developer","task":"fix it"}`},
	}
	m.AddOrUpdateToolCall("root", transferCall, tools.Tool{Name: transfertask.ToolNameTransferTask}, types.ToolStatusRunning)
	m.AppendReasoning("developer", "Analyzing the request...")
	m.AppendToLastMessage("developer", "Fixed it.")

	require.Equal(t, 1, m.MessageTypeCount(types.MessageTypeAssistantReasoningBlock))
	require.Equal(t, 1, m.MessageTypeCount(types.MessageTypeToolCall))
	assert.NotContains(t, ansi.Strip(m.View()), "─►")
	var block *reasoningblock.Model
	for i, msg := range m.messages {
		view := ansi.Strip(m.views[i].View())
		switch msg.Type {
		case types.MessageTypeAssistant, types.MessageTypeAssistantReasoningBlock:
			if msg.Type == types.MessageTypeAssistantReasoningBlock {
				block = m.views[i].(*reasoningblock.Model)
			}
			assert.NotContains(t, view, msg.Sender, "reply from %s must not render an agent badge", msg.Sender)
		case types.MessageTypeToolCall:
			assert.Contains(t, flatten(view), "root calls developer", "the transfer keeps its agent badges")
		}
	}
	require.NotNil(t, block)
	assert.True(t, strings.HasPrefix(strings.TrimSpace(ansi.Strip(block.View())), "Thinking"))
}

// TestTransferInsideCollapsedReasoningStaysVisible covers a transfer_task
// that joins the parent's collapsed reasoning block: once completed it must
// still render, since the sub-agent's reply below carries no badge.
func TestTransferInsideCollapsedReasoningStaysVisible(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState, WithToolRenderers(defaults.NewRegistry())).(*model)
	m.SetSize(80, 24)

	m.AppendReasoning("root", "I should delegate this.")
	transferCall := tools.ToolCall{
		ID:       "call_transfer",
		Function: tools.FunctionCall{Name: transfertask.ToolNameTransferTask, Arguments: `{"agent":"developer","task":"fix it"}`},
	}
	m.AddOrUpdateToolCall("root", transferCall, tools.Tool{Name: transfertask.ToolNameTransferTask}, types.ToolStatusRunning)
	m.AppendToLastMessage("developer", "Fixed it.")
	m.AddToolResult(&runtime.ToolCallResponseEvent{ToolCallID: "call_transfer", Response: "done"}, types.ToolStatusCompleted)

	require.Equal(t, 1, m.MessageTypeCount(types.MessageTypeAssistantReasoningBlock))
	require.Equal(t, 1, m.MessageTypeCount(types.MessageTypeAssistant))
	assert.NotContains(t, ansi.Strip(m.View()), "─►")
	block, ok := m.views[0].(*reasoningblock.Model)
	require.True(t, ok)
	block.SetExpanded(false)
	require.True(t, block.HasToolCall("call_transfer"))
	assert.Contains(t, flatten(ansi.Strip(block.View())), "root calls developer")
	assert.NotContains(t, ansi.Strip(m.views[m.lastOrdinarySource()].View()), "developer", "the sub-agent reply has no badge")
}

func TestLoadFromSessionRepliesHaveNoAgentBadge(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState, WithToolRenderers(defaults.NewRegistry())).(*model)
	m.SetSize(80, 24)

	sess := &session.Session{
		ID: "test-session",
		Messages: []session.Item{
			session.NewMessageItem(&session.Message{
				Message: chat.Message{Role: chat.MessageRoleUser, Content: "Hello"},
			}),
			// root reasons, then delegates to developer from inside its
			// reasoning block...
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:             chat.MessageRoleAssistant,
					ReasoningContent: "I should delegate.",
					ToolCalls: []tools.ToolCall{
						{ID: "call_transfer", Function: tools.FunctionCall{Name: transfertask.ToolNameTransferTask, Arguments: `{"agent":"developer","task":"fix it"}`}},
					},
					ToolDefinitions: []tools.Tool{
						{Name: transfertask.ToolNameTransferTask},
					},
				},
			}),
			// ...and replies after the sub-session.
			session.NewMessageItem(&session.Message{
				AgentName: "root",
				Message: chat.Message{
					Role:    chat.MessageRoleAssistant,
					Content: "Fixed it.",
				},
			}),
		},
	}

	m.LoadFromSession(sess, nil)

	// user + root reasoning block (with transfer) + root reply
	require.Len(t, m.messages, 3)
	rootBlock, ok := m.views[1].(*reasoningblock.Model)
	require.True(t, ok)
	rootBlock.SetExpanded(false)
	assert.NotContains(t, rootBlock.View(), "root ─►")
	assert.Contains(t, flatten(ansi.Strip(rootBlock.View())), "root calls developer",
		"the restored transfer stays visible in a collapsed block")

	assert.NotContains(t, ansi.Strip(m.views[2].View()), "root")
}

func TestBindingsExcludesEditKeyWhenAssistantMessageSelected(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	// Add an assistant message
	assistantMsg := types.Agent(types.MessageTypeAssistant, "root", "Hello")
	m.messages = append(m.messages, assistantMsg)
	m.views = append(m.views, m.createMessageView(assistantMsg))

	// Focus and select the assistant message
	m.Focus()

	bindings := m.Bindings()

	// Find the 'e' binding - should NOT be present when assistant message is selected
	var foundE bool
	for _, b := range bindings {
		if slices.Contains(b.Keys(), "e") {
			foundE = true
		}
	}
	assert.False(t, foundE, "Bindings should NOT include 'e' key when assistant message is selected")
}

func TestKeyGAndShiftGScrollMessagesView(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 10, sessionState).(*model)
	m.SetSize(80, 10)

	// Add enough messages to require scrolling.
	for i := range 20 {
		content := "Message " + strconv.Itoa(i) + ": " + strings.Repeat("line\n", 5)
		msg := types.Agent(types.MessageTypeAssistant, "root", content)
		m.messages = append(m.messages, msg)
		m.views = append(m.views, m.createMessageView(msg))
	}

	// Select the messages view.
	m.Focus()

	// Render once to compute layout (auto-scrolls to the bottom).
	m.View()
	require.Positive(t, m.viewport.scrollOffset, "precondition: should not start at the top")

	// 'g' jumps to the very top of the view.
	m.Update(tea.KeyPressMsg{Code: 'g'})
	assert.Equal(t, 0, m.viewport.scrollOffset, "g should scroll to the top")

	// 'G' jumps back to the very bottom of the view.
	m.Update(tea.KeyPressMsg{Code: 'G'})
	m.View() // apply scroll clamp
	wantOffset := max(0, m.totalScrollableHeight()-m.height)
	assert.Equal(t, wantOffset, m.viewport.scrollOffset, "G should scroll to the bottom")
}

func TestKeyGAndGWithEmptyMessages(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 10, sessionState).(*model)
	m.SetSize(80, 10)

	// No messages - should not panic
	m.Update(tea.KeyPressMsg{Code: 'g'})
	assert.Equal(t, 0, m.viewport.scrollOffset, "g with empty messages should set offset to 0")

	m.Update(tea.KeyPressMsg{Code: 'G'})
	assert.Equal(t, 0, m.viewport.scrollOffset, "G with empty messages should set offset to 0")
}

func TestKeyGAndGDuringInlineEdit(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 10, sessionState).(*model)
	m.SetSize(80, 10)

	sessionPos := 0
	userMsg := &types.Message{
		Type:            types.MessageTypeUser,
		Content:         "test",
		SessionPosition: &sessionPos,
	}
	m.messages = append(m.messages, userMsg)
	m.views = append(m.views, m.createMessageView(userMsg))

	// Start inline edit
	m.StartInlineEdit(0, 0, "test")
	require.Equal(t, 0, m.inlineEdit.msgIndex, "should be in inline edit mode")

	initialValue := m.inlineEdit.textarea.Value()
	initialOffset := m.viewport.scrollOffset

	// 'g' should be forwarded to textarea, not trigger scroll
	m.Update(tea.KeyPressMsg(tea.Key{Code: 'g', Text: "g"}))
	assert.Contains(t, m.inlineEdit.textarea.Value(), "g", "g should be typed into textarea during inline edit")
	assert.NotEqual(t, initialValue, m.inlineEdit.textarea.Value(), "textarea value should change")

	// Scroll offset should not change
	assert.Equal(t, initialOffset, m.viewport.scrollOffset, "scroll offset should not change during inline edit")

	// 'G' should also be forwarded to textarea
	m.Update(tea.KeyPressMsg(tea.Key{Code: 'G', Text: "G"}))
	assert.Contains(t, m.inlineEdit.textarea.Value(), "G", "G should be typed into textarea during inline edit")
	assert.Equal(t, initialOffset, m.viewport.scrollOffset, "scroll offset should not change during inline edit")
}

// hoverActionModel builds a single-message model, renders it, and returns it.
func hoverActionModel(t *testing.T, msg *types.Message) *model {
	t.Helper()
	m := NewScrollableView(animation.NewRuntime(), 80, 24, &service.SessionState{}).(*model)
	m.SetSize(80, 24)
	m.messages = append(m.messages, msg)
	m.views = append(m.views, m.createMessageView(msg))
	m.render.dirty = true
	m.View()
	return m
}

// findLabel returns the (line, col) of the first occurrence of label in the
// rendered lines.
func findLabel(t *testing.T, m *model, label string) (line, col int) {
	t.Helper()
	for i, rendered := range m.render.lines {
		plain := ansi.Strip(rendered)
		if before, _, ok := strings.Cut(plain, label); ok {
			return i, ansi.StringWidth(before)
		}
	}
	t.Fatalf("label %q not found in rendered lines", label)
	return 0, 0
}

func TestHoverUserMessageShowsEditAndCopyLabels(t *testing.T) {
	t.Parallel()

	sessionPos := 0
	userMsg := &types.Message{
		Type:            types.MessageTypeUser,
		Content:         "do the thing",
		SessionPosition: &sessionPos,
	}
	m := hoverActionModel(t, userMsg)

	out := ansi.Strip(m.View())
	assert.NotContains(t, out, types.UserMessageEditLabel, "labels must be hidden until hover")
	assert.NotContains(t, out, types.MessageCopyLabel, "labels must be hidden until hover")

	m.handleMouseMotion(tea.MouseMotionMsg{X: 5, Y: 1})
	out = ansi.Strip(m.View())
	assert.Contains(t, out, types.UserMessageEditLabel+types.MessageActionSeparator+types.MessageCopyLabel,
		"hovered editable user message should show edit and copy labels")
}

func TestHoverNonEditableUserMessageShowsOnlyCopyLabel(t *testing.T) {
	t.Parallel()

	m := hoverActionModel(t, types.User("just text"))

	m.handleMouseMotion(tea.MouseMotionMsg{X: 5, Y: 1})
	out := ansi.Strip(m.View())
	assert.NotContains(t, out, types.UserMessageEditLabel)
	assert.Contains(t, out, types.MessageCopyLabel)
}

func TestClickEditLabelOnHoveredUserMessage(t *testing.T) {
	t.Parallel()

	sessionPos := 3
	userMsg := &types.Message{
		Type:            types.MessageTypeUser,
		Content:         "edit me",
		SessionPosition: &sessionPos,
	}
	m := hoverActionModel(t, userMsg)

	m.handleMouseMotion(tea.MouseMotionMsg{X: 5, Y: 1})
	m.View()

	line, col := findLabel(t, m, types.UserMessageEditLabel)
	_, cmd := m.handleMouseClick(tea.MouseClickMsg{X: col, Y: line, Button: tea.MouseLeft})
	require.NotNil(t, cmd, "edit label click should produce a command")

	editMsg, ok := cmd().(tuimessages.EditUserMessageMsg)
	require.True(t, ok, "expected EditUserMessageMsg")
	assert.Equal(t, 0, editMsg.MsgIndex)
	assert.Equal(t, 3, editMsg.SessionPosition)
	assert.Equal(t, "edit me", editMsg.OriginalContent)
}

func TestClickCopyLabelOnHoveredUserMessageFlashesCopied(t *testing.T) {
	t.Parallel()

	sessionPos := 0
	userMsg := &types.Message{
		Type:            types.MessageTypeUser,
		Content:         "copy me",
		SessionPosition: &sessionPos,
	}
	m := hoverActionModel(t, userMsg)

	m.handleMouseMotion(tea.MouseMotionMsg{X: 5, Y: 1})
	m.View()

	line, col := findLabel(t, m, types.MessageCopyLabel)
	_, cmd := m.handleMouseClick(tea.MouseClickMsg{X: col, Y: line, Button: tea.MouseLeft})
	require.NotNil(t, cmd, "copy label click should produce a command")
	require.NotNil(t, m.copyFeedback.flash, "copy label click should start the copied flash")

	out := ansi.Strip(m.View())
	assert.Contains(t, out, types.CopiedFeedbackLabel)
	assert.NotContains(t, out, types.MessageCopyLabel)
}

func TestEditLabelInContentIsNotClickable(t *testing.T) {
	t.Parallel()

	sessionPos := 0
	userMsg := &types.Message{
		Type:            types.MessageTypeUser,
		Content:         "please click " + types.UserMessageEditLabel + " now",
		SessionPosition: &sessionPos,
	}
	m := hoverActionModel(t, userMsg)

	// Not hovered: the action row is blank, only the content contains the
	// label text. Clicking it must not open inline edit.
	line, col := findLabel(t, m, types.UserMessageEditLabel)
	require.Positive(t, line, "label text should only be found in the content")
	_, cmd := m.handleMouseClick(tea.MouseClickMsg{X: col, Y: line, Button: tea.MouseLeft})
	assert.Nil(t, cmd, "content that mimics the edit label must not be clickable")

	// Hovered: the action row (line 0) shows the real label, but the content
	// occurrence still must not be a click target. Fresh model so the click
	// above doesn't turn this one into a double-click word selection.
	m = hoverActionModel(t, userMsg)
	m.handleMouseMotion(tea.MouseMotionMsg{X: 5, Y: 1})
	m.View()
	contentLine := 1 // line 0 is the action row
	plain := ansi.Strip(m.render.lines[contentLine])
	before, _, ok := strings.Cut(plain, types.UserMessageEditLabel)
	require.True(t, ok)
	_, cmd = m.handleMouseClick(tea.MouseClickMsg{X: ansi.StringWidth(before), Y: contentLine, Button: tea.MouseLeft})
	assert.Nil(t, cmd, "edit label text inside message content must not be clickable")
}

// TestAddAgentReturnKeepsSpinnerLast verifies the delegation-return transition
// slips in before a trailing pending-response spinner (whose label survives),
// preserving the "spinner is always last" invariant RemoveSpinner relies on.
func TestAddAgentReturnKeepsSpinnerLast(t *testing.T) {
	t.Parallel()

	m := NewScrollableView(animation.NewRuntime(), 80, 24, &service.SessionState{}).(*model)
	m.AddAssistantMessage("researcher", "root → researcher")
	require.Equal(t, types.MessageTypeSpinner, m.messages[len(m.messages)-1].Type)

	cmd := m.AddAgentReturn("researcher", "root")
	require.NotNil(t, cmd)

	require.Len(t, m.messages, 2)
	assert.Equal(t, types.MessageTypeAgentReturn, m.messages[0].Type)
	assert.Equal(t, "researcher", m.messages[0].Sender)
	assert.Equal(t, "root", m.messages[0].Content)
	last := m.messages[1]
	assert.Equal(t, types.MessageTypeSpinner, last.Type, "the spinner stays at the tail")
	assert.Equal(t, "researcher", last.Sender, "the re-added spinner keeps its sender")
	assert.Equal(t, "root → researcher", last.Content, "the re-added spinner keeps its label")

	m.RemoveSpinner()
	require.Len(t, m.messages, 1, "the tail spinner is still removable")
	assert.Equal(t, types.MessageTypeAgentReturn, m.messages[0].Type)
}

// TestAddAgentReturnWithoutSpinnerAppends verifies the transition simply
// appends when no spinner is pending, and that empty names are a no-op.
func TestAddAgentReturnWithoutSpinnerAppends(t *testing.T) {
	t.Parallel()

	m := NewScrollableView(animation.NewRuntime(), 80, 24, &service.SessionState{}).(*model)
	m.AddUserMessage("go")

	require.NotNil(t, m.AddAgentReturn("researcher", "root"))
	require.Len(t, m.messages, 2)
	assert.Equal(t, types.MessageTypeAgentReturn, m.messages[1].Type)

	assert.Nil(t, m.AddAgentReturn("", "root"))
	assert.Nil(t, m.AddAgentReturn("researcher", ""))
	assert.Len(t, m.messages, 2, "empty agent names add nothing")
}

func TestAppendFirstAssistantChunkAfterSpinnerRemoval(t *testing.T) {
	t.Parallel()

	m := NewScrollableView(animation.NewRuntime(), 80, 24, &service.SessionState{}).(*model)
	m.addMessage(types.Agent(types.MessageTypeSpinner, "root", "working"))
	m.AppendToLastMessage("root", "first chunk")

	require.Len(t, m.messages, 1)
	assert.Equal(t, types.MessageTypeAssistant, m.messages[0].Type)
	assert.Equal(t, "first chunk", m.messages[0].Content)
}

// TestAgentReturnIsInertInList verifies the transition is neither selectable
// nor hoverable-for-copy nor animated: it must not be treated like assistant
// or tool content by the list machinery.
func TestAgentReturnIsInertInList(t *testing.T) {
	t.Parallel()

	m := NewScrollableView(animation.NewRuntime(), 80, 24, &service.SessionState{}).(*model)
	m.AddAgentReturn("researcher", "root")

	require.Len(t, m.messages, 1)
	assert.False(t, m.isSelectableMessage(0), "the transition is not selectable")
	assert.False(t, m.shouldCacheMessage(0))
	assert.False(t, m.hasAnimatedContent(), "the transition needs no animation ticks")
	assert.Equal(t, -1, m.findLastAssistantMessage(), "the transition is not assistant content")

	out := ansi.Strip(m.View())
	assert.Contains(t, out, "researcher")
	assert.Contains(t, out, types.AgentReturnLabel)
	assert.NotContains(t, out, types.MessageCopyLabel)
}

func TestMessageCacheBoundsHistoricalRerender(t *testing.T) {
	ar := animation.NewRuntime()
	m := NewScrollableView(ar, 120, 40, &service.SessionState{}).(*model)
	sess := &session.Session{ID: "work"}
	body := strings.Repeat("word ", 1000)
	for i := range 1000 {
		role := chat.MessageRoleUser
		if i%2 == 1 {
			role = chat.MessageRoleAssistant
		}
		sess.Messages = append(sess.Messages, session.NewMessageItem(&session.Message{AgentName: "root", Message: chat.Message{Role: role, Content: body}}))
	}
	_ = m.LoadFromSession(sess, nil)
	_ = m.View()
	require.False(t, m.render.dirty)
	before := m.render.items.Len()
	_, _ = m.Update(animation.TickMsg{})
	_ = m.View()
	require.Equal(t, before, m.render.items.Len(), "unchanged tick preserves bounded cache")
	_ = m.AppendToLastMessage("root", " small")
	_ = m.View()
	require.False(t, m.render.dirty)
	require.Equal(t, before, m.render.items.Len(), "single append does not trigger history-wide cache growth")
}

func assistantTestMedia(fallback string) []types.AssistantMedia {
	return []types.AssistantMedia{{Fallback: fallback}}
}

func TestAppendAssistantMediaJoinsSameAgentAssistantMessage(t *testing.T) {
	t.Parallel()

	m := NewScrollableView(animation.NewRuntime(), 80, 24, &service.SessionState{}).(*model)
	m.AddUserMessage("draw")
	m.AppendToLastMessage("root", "Here it is:")
	require.Equal(t, 1, m.MessageTypeCount(types.MessageTypeAssistant))

	// The join path returns SetMessage's follow-up command, which is nil
	// without markdown references — same contract as AppendToLastMessage —
	// so assert on list state, not the command.
	m.AppendAssistantMedia("root", assistantTestMedia("img-1"))

	require.Equal(t, 1, m.MessageTypeCount(types.MessageTypeAssistant),
		"media must join the agent's current assistant message, not start a new one")
	last := m.messages[len(m.messages)-1]
	assert.Equal(t, "Here it is:", last.Content)
	require.Len(t, last.AssistantMedia, 1)
	assert.Equal(t, "img-1", last.AssistantMedia[0].Fallback)

	m.AppendAssistantMedia("root", assistantTestMedia("img-2"))
	require.Len(t, last.AssistantMedia, 2, "subsequent media joins the same turn")
	assert.Equal(t, []string{"img-1", "img-2"}, []string{last.AssistantMedia[0].Fallback, last.AssistantMedia[1].Fallback},
		"media order must follow append order")
}

func TestAppendAssistantMediaStartsMediaOnlyMessageAndReplacesSpinner(t *testing.T) {
	t.Parallel()

	m := NewScrollableView(animation.NewRuntime(), 80, 24, &service.SessionState{}).(*model)
	m.AddAssistantMessage("root", "")
	require.Equal(t, 1, m.MessageTypeCount(types.MessageTypeSpinner))

	require.NotNil(t, m.AppendAssistantMedia("root", assistantTestMedia("img-1")))

	assert.Zero(t, m.MessageTypeCount(types.MessageTypeSpinner), "the pending spinner must be replaced by the media message")
	require.Equal(t, 1, m.MessageTypeCount(types.MessageTypeAssistant))
	last := m.messages[len(m.messages)-1]
	assert.Empty(t, last.Content)
	assert.Equal(t, "root", last.Sender)
	require.Len(t, last.AssistantMedia, 1)
}

func TestAppendAssistantMediaDifferentAgentStartsNewMessage(t *testing.T) {
	t.Parallel()

	m := NewScrollableView(animation.NewRuntime(), 80, 24, &service.SessionState{}).(*model)
	m.AddUserMessage("draw")
	m.AppendToLastMessage("root", "parent text")
	require.Equal(t, 1, m.MessageTypeCount(types.MessageTypeAssistant))

	require.NotNil(t, m.AppendAssistantMedia("researcher", assistantTestMedia("img-1")))

	require.Equal(t, 2, m.MessageTypeCount(types.MessageTypeAssistant),
		"another agent's media must not be attached to the previous agent's message")
	assert.Empty(t, m.messages[1].AssistantMedia)
	assert.Equal(t, "researcher", m.lastMessage().Sender)
}

func TestAppendAssistantMediaEmptyIsNoOp(t *testing.T) {
	t.Parallel()

	m := NewScrollableView(animation.NewRuntime(), 80, 24, &service.SessionState{}).(*model)
	m.AddAssistantMessage("root", "")

	assert.Nil(t, m.AppendAssistantMedia("root", nil))
	assert.Equal(t, 1, m.MessageTypeCount(types.MessageTypeSpinner), "empty media must not disturb the pending spinner")
}

func TestNestedToolResultsKeepInvocationOrder(t *testing.T) {
	t.Parallel()
	for _, reasoning := range []bool{false, true} {
		name := "standalone"
		if reasoning {
			name = "reasoning"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := NewScrollableView(animation.NewRuntime(), 120, 40, &service.SessionState{}).(*model)
			if reasoning {
				m.AppendReasoning("root", "Planning tools")
			}
			for _, name := range []string{"javascript_parent", "inner_first", "inner_second"} {
				m.AddOrUpdateToolCall("root", tools.ToolCall{ID: name, Function: tools.FunctionCall{Name: name, Arguments: `{"value":"test"}`}}, tools.Tool{Name: name}, types.ToolStatusRunning)
			}
			assertOrder := func() {
				t.Helper()
				var parts []string
				for _, view := range m.views {
					if block, ok := view.(*reasoningblock.Model); ok {
						block.SetExpanded(true)
					}
					parts = append(parts, ansi.Strip(view.View()))
				}
				text := strings.Join(parts, "\n")
				parent := strings.Index(text, "javascript_parent")
				first := strings.Index(text, "inner_first")
				second := strings.Index(text, "inner_second")
				require.NotEqual(t, -1, parent)
				require.NotEqual(t, -1, first)
				require.NotEqual(t, -1, second)
				assert.Less(t, parent, first)
				assert.Less(t, first, second)
			}
			assertOrder()
			for _, name := range []string{"inner_second", "inner_first", "javascript_parent"} {
				m.AddToolResult(&runtime.ToolCallResponseEvent{ToolCallID: name, Response: "done", Result: tools.ResultSuccess("done")}, types.ToolStatusCompleted)
				assertOrder()
			}
		})
	}
}
