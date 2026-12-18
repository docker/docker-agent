package tui

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/history"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/components/editor"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

func TestClipboardResultTargetsOriginalEditor(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "example.png")
	require.NoError(t, os.WriteFile(path, []byte("image"), 0o600))
	for _, state := range []string{"dialog", "background", "closed"} {
		t.Run(state, func(t *testing.T) {
			root, active := newComposerRoot(t, "other draft")
			target := editor.New(nil, editor.WithClipboardReaders(nil, func(context.Context) ([]string, error) { return []string{path}, nil }))
			t.Cleanup(target.Cleanup)
			page := &effectRecordingPage{}
			target.SetValue("explain ")
			_, read := target.Update(tea.PasteMsg{})
			require.NotNil(t, read)
			_, sub, notice := editor.UpdateWithSubmission(target, tea.KeyPressMsg{Code: tea.KeyEnter})
			require.Nil(t, sub)
			require.NotNil(t, notice)
			switch state {
			case "dialog":
				root.activeTab.editor = target
				root.activeTab.chatPage = page
				_, _ = root.Update(dialog.OpenDialogMsg{Model: dialog.NewExitConfirmationDialog()})
				require.True(t, root.dialogMgr.Open())
			case "background":
				target.Blur()
				root.tabs["bg"] = &tabModel{editor: target, chatPage: page}
			}
			_, _ = root.Update(read())
			require.Empty(t, page.updates)
			require.Equal(t, "other draft", active.Value())
			if state == "closed" {
				require.Equal(t, "explain ", target.Value())
				return
			}
			require.Equal(t, "explain @"+path+" ", target.Value())
		})
	}
}

func TestPendingRestoreAcrossTabs(t *testing.T) {
	t.Parallel()
	m := newTabLifecycleModel(t)
	origin := m.activeTab
	first := m.supervisor.ActiveID()
	_, _ = origin.chatPage.Update(&runtime.StreamStartedEvent{SessionID: m.application.Session().ID})
	h, err := history.NewAtDir(t.TempDir())
	require.NoError(t, err)
	m.history = h
	image := messages.Attachment{Name: "image-1.png", Placeholder: "[image-1.png]", Data: []byte("sample"), MimeType: "image/png"}
	_, _ = m.Update(messages.SendMsg{Content: "original [image-1.png]", Queue: true, Attachments: []messages.Attachment{image}})
	require.Equal(t, "original [image-1.png unavailable, paste again]", h.Previous())
	path := filepath.Join(t.TempDir(), image.Name)
	require.NoError(t, os.WriteFile(path, []byte("file"), 0o600))
	file := messages.Attachment{Name: image.Name, Placeholder: "@image-1.png", FilePath: path}
	_, _ = m.Update(messages.SendMsg{Content: "file @image-1.png", Queue: true, Attachments: []messages.Attachment{file}})
	require.Equal(t, 2, origin.chatPage.QueueLength())
	_, cmd := origin.chatPage.Update(tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt})
	_, _ = m.handleSpawnSession("/other")
	m.activeTab.editor.SetValue("keep me")
	for _, msg := range collectMsgs(cmd) {
		_, _ = m.Update(msg)
	}
	require.Equal(t, "keep me", m.activeTab.editor.Value())
	require.Equal(t, "original [image-1.png]\nfile @image-1.png", origin.editor.Value())
	_, _ = m.handleSwitchTab(first)
	_, send, _ := editor.UpdateWithSubmission(origin.editor, tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, send)
	require.Equal(t, []messages.Attachment{image, file}, send.Attachments)
}
