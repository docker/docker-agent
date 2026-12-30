package chat

import (
	"context"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/messages"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
)

func TestInlineEditState(t *testing.T) {
	t.Parallel()

	t.Run("zero value commit is inactive", func(t *testing.T) {
		var s inlineEditState
		pos, atts, ok := s.commit()
		assert.False(t, ok)
		assert.Zero(t, pos)
		assert.Nil(t, atts)
	})

	t.Run("begin then commit returns values and resets", func(t *testing.T) {
		var s inlineEditState
		wantAtts := []msgtypes.Attachment{{Name: "a.txt", Content: "hello"}}
		s.begin(3, wantAtts)

		pos, atts, ok := s.commit()
		require.True(t, ok)
		assert.Equal(t, 3, pos)
		assert.Equal(t, wantAtts, atts)

		pos, atts, ok = s.commit()
		assert.False(t, ok)
		assert.Zero(t, pos)
		assert.Nil(t, atts)
	})

	t.Run("cancel clears active edit", func(t *testing.T) {
		var s inlineEditState
		s.begin(2, []msgtypes.Attachment{{Name: "a.txt", Content: "hello"}})
		s.cancel()

		pos, atts, ok := s.commit()
		assert.False(t, ok)
		assert.Zero(t, pos)
		assert.Nil(t, atts)
	})

	t.Run("consecutive begin replaces prior state", func(t *testing.T) {
		var s inlineEditState
		s.begin(1, []msgtypes.Attachment{{Name: "old.txt", Content: "old"}})
		wantAtts := []msgtypes.Attachment{{Name: "new.txt", Content: "new"}}
		s.begin(4, wantAtts)

		pos, atts, ok := s.commit()
		require.True(t, ok)
		assert.Equal(t, 4, pos)
		assert.Equal(t, wantAtts, atts)
	})
}

func TestInterruptGuard(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	t.Run("zero value and always and unknown require confirmation", func(t *testing.T) {
		for _, mode := range []msgtypes.InterruptMode{"", msgtypes.InterruptModeAlways, "unknown"} {
			var g interruptGuard
			if mode != "" {
				g.setMode(mode)
			}
			assert.Equal(t, interruptConfirm, g.onPress(now), "mode=%q", mode)
		}
	})

	t.Run("none cancels on every press", func(t *testing.T) {
		var g interruptGuard
		g.setMode(msgtypes.InterruptModeNone)
		assert.Equal(t, interruptCancel, g.onPress(now))
		assert.Equal(t, interruptCancel, g.onPress(now.Add(5*time.Second)))
	})

	t.Run("double-tap cancels within window including boundary and resets", func(t *testing.T) {
		var g interruptGuard
		g.setMode(msgtypes.InterruptModeDoubleTap)

		assert.Equal(t, interruptIgnore, g.onPress(now))
		assert.Equal(t, interruptCancel, g.onPress(now.Add(interruptDoubleTapWindow)))
		// After cancelling, the next press begins a fresh window.
		assert.Equal(t, interruptIgnore, g.onPress(now.Add(interruptDoubleTapWindow+100*time.Millisecond)))
	})

	t.Run("double-tap after window starts a new window", func(t *testing.T) {
		var g interruptGuard
		g.setMode(msgtypes.InterruptModeDoubleTap)

		assert.Equal(t, interruptIgnore, g.onPress(now))
		t2 := now.Add(interruptDoubleTapWindow + time.Millisecond)
		assert.Equal(t, interruptIgnore, g.onPress(t2))
		assert.Equal(t, interruptCancel, g.onPress(t2.Add(500*time.Millisecond)))
	})

	t.Run("setMode preserves pending tap for same mode and clears it on mode change", func(t *testing.T) {
		var g interruptGuard
		g.setMode(msgtypes.InterruptModeDoubleTap)
		assert.Equal(t, interruptIgnore, g.onPress(now))

		// Reapplying the same mode (e.g., saving an unrelated setting) keeps the pending tap.
		g.setMode(msgtypes.InterruptModeDoubleTap)
		assert.Equal(t, interruptCancel, g.onPress(now.Add(100*time.Millisecond)))

		// Switching away and back clears any pending tap.
		t2 := now.Add(2 * time.Second)
		assert.Equal(t, interruptIgnore, g.onPress(t2))
		g.setMode(msgtypes.InterruptModeAlways)
		g.setMode(msgtypes.InterruptModeDoubleTap)
		assert.Equal(t, interruptIgnore, g.onPress(t2.Add(100*time.Millisecond)))
	})
}

func TestChatPageInlineEditHandlers(t *testing.T) {
	t.Parallel()

	t.Run("ignores negative indices", func(t *testing.T) {
		sess := session.New()
		p := New(animation.NewRuntime(), t.Context(), app.New(t.Context(), queueTestRuntime{}, sess), service.NewSessionState(sess)).(*chatPage)

		_, cmd := p.handleEditUserMessage(msgtypes.EditUserMessageMsg{SessionPosition: -1, MsgIndex: 0})
		assert.Nil(t, cmd)
		assert.False(t, p.inlineEdit.active)

		_, cmd = p.handleEditUserMessage(msgtypes.EditUserMessageMsg{SessionPosition: 0, MsgIndex: -1})
		assert.Nil(t, cmd)
		assert.False(t, p.inlineEdit.active)
	})

	t.Run("commit emits branch with attachments, cancels stream, and ignores duplicate", func(t *testing.T) {
		sess := session.New()
		sess.Messages = append(sess.Messages, session.Item{
			Message: &session.Message{
				Message: chat.Message{
					Role: chat.MessageRoleUser,
					MultiContent: []chat.MessagePart{
						{Type: chat.MessagePartTypeText, Text: "original"},
						{
							Type: chat.MessagePartTypeDocument,
							Document: &chat.Document{
								Name:   "note.txt",
								Source: chat.DocumentSource{InlineText: "attached"},
							},
						},
					},
				},
			},
		})
		p := New(animation.NewRuntime(), t.Context(), app.New(t.Context(), queueTestRuntime{}, sess), service.NewSessionState(sess)).(*chatPage)

		cancelled := false
		p.run.msgCancel = func() { cancelled = true }
		p.queue.queued = []queuedMessage{{content: "queued"}}

		_, beginCmd := p.handleEditUserMessage(msgtypes.EditUserMessageMsg{
			MsgIndex:        0,
			SessionPosition: 0,
			OriginalContent: "original",
		})
		require.NotNil(t, beginCmd)
		require.True(t, p.inlineEdit.active)

		_, commitCmd := p.handleInlineEditCommitted(messages.InlineEditCommittedMsg{Content: "edited"})
		require.NotNil(t, commitCmd)
		assert.True(t, cancelled, "active stream should be cancelled on commit")
		assert.Nil(t, p.run.msgCancel)
		assert.Empty(t, p.queue.queued)

		var branchMsg *msgtypes.BranchFromEditMsg
		for _, m := range collectCmdMsgs(commitCmd) {
			if bm, ok := m.(msgtypes.BranchFromEditMsg); ok {
				branchMsg = &bm
			}
		}
		require.NotNil(t, branchMsg, "expected BranchFromEditMsg")
		assert.Equal(t, sess.ID, branchMsg.ParentSessionID)
		assert.Equal(t, 0, branchMsg.BranchAtPosition)
		assert.Equal(t, "edited", branchMsg.Content)
		require.Len(t, branchMsg.Attachments, 1)
		assert.Equal(t, "note.txt", branchMsg.Attachments[0].Name)
		assert.Equal(t, "attached", branchMsg.Attachments[0].Content)

		_, dupCmd := p.handleInlineEditCommitted(messages.InlineEditCommittedMsg{Content: "duplicate"})
		assert.Nil(t, dupCmd)
	})

	t.Run("cancel restores focus and clears state", func(t *testing.T) {
		sess := session.New()
		p := New(animation.NewRuntime(), t.Context(), app.New(t.Context(), queueTestRuntime{}, sess), service.NewSessionState(sess)).(*chatPage)

		p.inlineEdit.begin(0, nil)
		_, cmd := p.handleInlineEditCancelled(messages.InlineEditCancelledMsg{WasInSelectionMode: true})
		require.NotNil(t, cmd)
		assert.Equal(t, msgtypes.RequestFocusMsg{Target: msgtypes.PanelMessages}, cmd())
		assert.False(t, p.inlineEdit.active)

		p.inlineEdit.begin(0, nil)
		_, cmd = p.handleInlineEditCancelled(messages.InlineEditCancelledMsg{WasInSelectionMode: false})
		require.NotNil(t, cmd)
		assert.Equal(t, msgtypes.RequestFocusMsg{Target: msgtypes.PanelEditor}, cmd())
		assert.False(t, p.inlineEdit.active)
	})
}

func TestChatPageHandleInterrupt(t *testing.T) {
	t.Parallel()

	newWorkingPage := func(t *testing.T, opts ...PageOption) (*chatPage, *bool) {
		t.Helper()
		sess := session.New()
		p := New(animation.NewRuntime(), t.Context(), app.New(t.Context(), queueTestRuntime{}, sess), service.NewSessionState(sess), opts...).(*chatPage)
		cancelled := false
		_, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		p.run.msgCancel = func() {
			cancelled = true
			cancel()
		}
		p.run.working = true
		return p, &cancelled
	}

	t.Run("always opens confirmation dialog", func(t *testing.T) {
		p, cancelled := newWorkingPage(t, WithInterruptMode(msgtypes.InterruptModeAlways))
		cmd := p.handleInterrupt()
		require.NotNil(t, cmd)
		_, isDialog := cmd().(dialog.OpenDialogMsg)
		assert.True(t, isDialog)
		assert.False(t, *cancelled)
	})

	t.Run("none cancels immediately", func(t *testing.T) {
		p, cancelled := newWorkingPage(t, WithInterruptMode(msgtypes.InterruptModeNone))
		cmd := p.handleInterrupt()
		require.NotNil(t, cmd)
		assert.True(t, *cancelled)
		assert.Nil(t, p.run.msgCancel)
	})

	t.Run("double-tap cancels on second press", func(t *testing.T) {
		p, cancelled := newWorkingPage(t, WithInterruptMode(msgtypes.InterruptModeDoubleTap))
		assert.Nil(t, p.handleInterrupt())
		assert.False(t, *cancelled)

		cmd := p.handleInterrupt()
		require.NotNil(t, cmd)
		assert.True(t, *cancelled)
		assert.Nil(t, p.run.msgCancel)
	})
}

func TestResetStreamState(t *testing.T) {
	t.Parallel()

	sess := session.New()
	p := New(animation.NewRuntime(), t.Context(), app.New(t.Context(), queueTestRuntime{}, sess), service.NewSessionState(sess)).(*chatPage)

	p.stream.depth = 2
	p.stream.agentStack = []string{"root", "child"}
	p.stream.sessionStreams.Start("s1", "stream-1")
	p.stream.sessionStreams.Start("s1", "stream-2")
	beforeReset := p.stream.resolveContent("s1", "stream-1", "")

	p.stream.reset()

	assert.Zero(t, p.stream.depth)
	assert.Nil(t, p.stream.agentStack)
	finished, _ := p.stream.sessionStreams.Stop("s1", "stream-1")
	assert.True(t, finished, "reset should clear active session streams")
	afterReset := p.stream.resolveContent("s1", "stream-1", "")
	assert.NotEqual(t, beforeReset.MessageID, afterReset.MessageID)
}

func collectCmdMsgs(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if msg == nil {
		return nil
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, sub := range batch {
			out = append(out, collectCmdMsgs(sub)...)
		}
		return out
	}
	return []tea.Msg{msg}
}
