package editor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/history"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/tui/components/completion"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

func makeTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func clipboardEditor(t *testing.T) *editor {
	t.Helper()
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	paths.SetDataDir(t.TempDir())
	t.Cleanup(func() { paths.SetDataDir("") })
	e := New(nil, WithClipboardReaders(nil, nil)).(*editor)
	t.Cleanup(e.Cleanup)
	return e
}

func startTextPaste(e *editor, text string) tea.Cmd {
	_, cmd := e.handleClipboardPaste(func(context.Context) (string, error) { return text, nil })
	return cmd
}

func startImagePaste(e *editor, data []byte) tea.Cmd {
	e.readClipboardImage = func(context.Context) ([]byte, error) { return data, nil }
	_, cmd := e.Update(tea.PasteMsg{})
	return cmd
}

func startFilePaste(e *editor, text string, files ...string) tea.Cmd {
	e.readClipboardFiles = func(context.Context) ([]string, error) { return files, nil }
	_, cmd := e.Update(tea.PasteMsg{Content: text})
	return cmd
}

func finishPaste(t *testing.T, e *editor, cmd tea.Cmd) tea.Cmd {
	t.Helper()
	require.NotNil(t, cmd)
	_, sub, next := UpdateWithSubmission(e, cmd())
	require.Nil(t, sub, "finishing a paste must never send a message")
	return next
}

func TestClipboardImageLifecycle(t *testing.T) {
	e := clipboardEditor(t)
	data := makeTestPNG(t)
	finishPaste(t, e, startImagePaste(e, data))
	require.Equal(t, "[image-1.png] ", e.Value())
	require.Len(t, e.attachments, 1)
	att := e.attachments[0]
	require.Empty(t, att.path)
	preview, ok := e.previewBannerItem(bannerItem{label: att.label, placeholder: att.placeholder})
	require.True(t, ok)
	require.True(t, preview.IsImage)
	require.Equal(t, data, preview.ImageData)

	_, _ = e.EnterHistorySearch()
	_, _ = e.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	require.Len(t, e.attachments, 1)
	sent := e.prepareSend(e.Value(), false)
	require.Equal(t, []messages.Attachment{{Name: "image-1.png", Placeholder: "[image-1.png]", MimeType: "image/png", Data: data}}, sent.Attachments)
	require.Empty(t, e.attachments)

	require.NoError(t, os.WriteFile(filepath.Join(paths.GetDataDir(), "pastes"), nil, 0o600))
	_, _ = e.Update(messages.RestorePendingMessagesMsg{Content: sent.Content, Attachments: sent.Attachments})
	require.Len(t, e.attachments, 1)
	require.Equal(t, data, e.attachments[0].image.Data)
	require.Equal(t, sent.Attachments, e.prepareSend(e.Value(), false).Attachments)
}

func TestClipboardImageCleanup(t *testing.T) {
	e := clipboardEditor(t)
	data := makeTestPNG(t)
	e.SetValue("existing [image-1.png] ")
	finishPaste(t, e, startImagePaste(e, data))
	finishPaste(t, e, startImagePaste(e, data))
	require.Equal(t, "existing [image-1.png] [image-2.png] [image-3.png] ", e.Value())
	require.Len(t, e.attachments, 2)
	e.SetValue("keep [image-3.png]")
	require.Len(t, e.attachments, 1)
	require.Equal(t, "[image-3.png]", e.attachments[0].placeholder)
	e.Cleanup()
	require.Empty(t, e.attachments)
}

func TestClipboardImageFallback(t *testing.T) {
	data := makeTestPNG(t)
	for _, tc := range []struct {
		name, text string
		err        error
	}{
		{"empty", "", nil},
		{"no text format", "", errors.New("unavailable")},
		{"binary text", string(data), nil},
		{"NUL", "a\x00b", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := clipboardEditor(t)
			e.readClipboardImage = func(context.Context) ([]byte, error) { return data, nil }
			_, cmd := e.handleClipboardPaste(func(context.Context) (string, error) { return tc.text, tc.err })
			finishPaste(t, e, cmd)
			require.Equal(t, "[image-1.png] ", e.Value())
			require.Equal(t, "image/png", e.attachments[0].image.MimeType)
		})
	}
}

func TestClipboardFailurePreservesDraft(t *testing.T) {
	large := makeTestPNG(t)
	binary.BigEndian.PutUint32(large[16:], 5120)
	binary.BigEndian.PutUint32(large[20:], 3200)
	binary.BigEndian.PutUint32(large[29:], crc32.ChecksumIEEE(large[12:29]))
	for _, tc := range []struct {
		name string
		data []byte
		err  error
		want string
	}{
		{"text", nil, errors.New("read failed"), "read failed"},
		{"over pixel limit", large, nil, "image dimensions too large"},
		{"invalid image", []byte("plain text"), nil, "unsupported"},
		{"oversized image", make([]byte, chat.MaxInlineBinarySize+1), nil, "too large"},
		{"stream limit", nil, errClipboardTooLarge, "too large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := clipboardEditor(t)
			e.SetValue("keep me")
			e.textarea.SelectAll()
			e.readClipboardImage = func(context.Context) ([]byte, error) {
				require.NotErrorIs(t, tc.err, errClipboardTooLarge)
				return tc.data, nil
			}
			_, cmd := e.handleClipboardPaste(func(context.Context) (string, error) { return "", tc.err })
			notice := finishPaste(t, e, cmd)
			require.NotNil(t, notice)
			show := notice().(notification.ShowMsg)
			require.Equal(t, notification.TypeWarning, show.Type)
			require.Contains(t, show.Text, tc.want)
			require.Equal(t, "keep me", e.Value())
			require.Empty(t, e.attachments)
			require.Empty(t, e.pendingPastes)
		})
	}
}

func TestClipboardRequiresExplicitSend(t *testing.T) {
	e := clipboardEditor(t)
	e.SetValue("explain ")
	cmd := startImagePaste(e, makeTestPNG(t))
	for _, mod := range []tea.KeyMod{0, tea.ModAlt} {
		_, sub, notice := UpdateWithSubmission(e, tea.KeyPressMsg{Code: tea.KeyEnter, Mod: mod})
		require.Nil(t, sub)
		require.NotNil(t, notice)
		require.Contains(t, notice().(notification.ShowMsg).Text, "Reading clipboard")
	}
	_, _ = e.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	finishPaste(t, e, cmd)
	_, sub, _ := UpdateWithSubmission(e, tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModAlt})
	require.NotNil(t, sub)
	require.True(t, sub.FollowUp)
	require.Equal(t, "explain [image-1.png] x", sub.Content)
	require.Len(t, sub.Attachments, 1)
	require.Empty(t, e.Value())
}

func TestClipboardPasteOrderAndOwnership(t *testing.T) {
	e := clipboardEditor(t)
	for _, original := range []string{"", "old selection"} {
		for _, reverse := range []bool{false, true} {
			e.SetValue(original)
			e.textarea.SelectAll()
			a, b := startTextPaste(e, "first"), startTextPaste(e, " second")
			if reverse {
				a, b = b, a
			}
			finishPaste(t, e, a)
			finishPaste(t, e, b)
			require.Equal(t, "first second", e.Value())
		}
	}

	stale := startTextPaste(e, "late")
	e.SetValue("fresh")
	finishPaste(t, e, stale)
	finishPaste(t, e, startTextPaste(newPasteTestEditor(), "wrong editor"))
	require.Equal(t, "fresh", e.Value())
}

func TestClipboardHistoryDoesNotReuseImage(t *testing.T) {
	e := clipboardEditor(t)
	hist, err := history.NewAtDir(t.TempDir())
	require.NoError(t, err)
	e.hist = hist
	require.NoError(t, e.hist.Add("older [image-1.png]"))
	finishPaste(t, e, startImagePaste(e, makeTestPNG(t)))
	_, _ = e.EnterHistorySearch()
	_, _ = e.Update(tea.KeyPressMsg{Code: 'o', Text: "o"})
	_, _ = e.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.Equal(t, "older [image-1.png]", e.Value())
	require.Empty(t, e.prepareSend(e.Value(), false).Attachments)
}

func TestClipboardKeepsNewSelection(t *testing.T) {
	e := clipboardEditor(t)
	e.textarea.SetVirtualCursor(true)
	const emoji = "👩‍💻"
	e.SetValue(emoji + " more")
	cmd := startTextPaste(e, "!")
	e.textarea.MoveToBegin()
	for range emoji {
		_, _ = e.Update(tea.KeyPressMsg{Code: tea.KeyRight, Mod: tea.ModShift})
	}
	finishPaste(t, e, cmd)
	require.True(t, e.textarea.VirtualCursor())
	require.Equal(t, emoji, e.textarea.SelectedText())
	require.Equal(t, len(emoji), e.cursorByteOffset())
	_, _ = e.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	require.Equal(t, "x more!", e.Value())

	e.textarea.MoveToBegin()
	cmd = startTextPaste(e, "é\n")
	e.textarea.MoveToEnd()
	for range 5 {
		_, _ = e.Update(tea.KeyPressMsg{Code: tea.KeyLeft, Mod: tea.ModShift})
	}
	e.Blur()
	finishPaste(t, e, cmd)
	require.False(t, e.textarea.Focused())
	require.Equal(t, "more!", e.textarea.SelectedText())
	require.Equal(t, len("é\nx "), e.cursorByteOffset())
}

func TestClipboardWithoutDesktopReader(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux clipboard backends")
	}
	e := clipboardEditor(t)
	t.Setenv("PATH", t.TempDir())
	e.readClipboardImage, e.readClipboardFiles = readSystemClipboardImage, readSystemClipboardFiles
	notice := finishPaste(t, e, startTextPaste(e, ""))
	require.NotNil(t, notice)
	require.Contains(t, notice().(notification.ShowMsg).Text, "xclip")
}

func TestClipboardSelection(t *testing.T) {
	e := clipboardEditor(t)
	for _, source := range []string{"bracketed", "shortcut"} {
		e.SetValue("OLD")
		_, _ = e.Update(tea.KeyPressMsg{Code: tea.KeyLeft, Mod: tea.ModShift})
		if source == "bracketed" {
			_, _ = e.Update(tea.PasteMsg{Content: "A"})
		} else {
			finishPaste(t, e, startTextPaste(e, "A"))
		}
		require.Equal(t, "OLA", e.Value(), source)
	}
	e.textarea.SelectAll()
	cmd := startTextPaste(e, "late")
	_, _ = e.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	finishPaste(t, e, cmd)
	require.Equal(t, "x", e.Value())

	e.SetValue("")
	finishPaste(t, e, startImagePaste(e, makeTestPNG(t)))
	e.textarea.SelectAll()
	finishPaste(t, e, startTextPaste(e, "replacement"))
	sent := e.prepareSend(e.Value(), false)
	require.Empty(t, sent.Attachments)
	require.Equal(t, "replacement", sent.Content)
}

func TestClipboardCursor(t *testing.T) {
	e := clipboardEditor(t)
	finishPaste(t, e, startTextPaste(e, "\tcode"))
	_, _ = e.Update(tea.KeyPressMsg{Code: '!', Text: "!"})
	require.Equal(t, "    code!", e.Value())

	e.SetValue("éè")
	e.textarea.SetCursorColumn(1)
	cmd := startTextPaste(e, "before")
	_, _ = e.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	finishPaste(t, e, cmd)
	require.Equal(t, "beforeè", e.Value())

	e.textarea.SetWidth(10)
	wrapped := "first line wraps across rows\nsecond"
	e.SetValue(wrapped)
	e.moveToByteOffset(len(wrapped))
	require.Equal(t, 1, e.textarea.Line())
	require.Equal(t, len("second"), e.textarea.Column())
	e.textarea.CharLimit = 10
	e.SetValue(wrapped)
	e.moveToByteOffset(len(wrapped))
	require.Equal(t, wrapped[:10], e.Value())
}

func TestClipboardPasteBlocksStaleCompletion(t *testing.T) {
	t.Parallel()
	e := newTestEditor("/", "")
	popup := completion.New()
	popup.Update(completion.OpenMsg{Session: e.popup, Items: e.currentCompletion.Items()})
	_, cmd := e.handleClipboardPaste(func(context.Context) (string, error) { return "exit", nil })
	popup.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter}, func(msg tea.Msg) tea.Cmd {
		_, sub, next := UpdateWithSubmission(e, msg)
		require.Nil(t, sub)
		return next
	})
	finishPaste(t, e, cmd)
	require.Equal(t, "/exit", e.Value())
	_, sub, _ := UpdateWithSubmission(e, tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, sub)
	assert.Equal(t, "/exit", sub.Content)
}

func TestClipboardPrimaryPaste(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux primary selection")
	}
	e := clipboardEditor(t)
	t.Setenv("DISPLAY", ":1")
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("a.png", []byte("local"), 0o600))
	e.readClipboardFiles = func(context.Context) ([]string, error) {
		t.Fatal("terminal text must not trigger a CLIPBOARD lookup")
		return nil, nil
	}
	_, cmd := e.Update(tea.PasteMsg{Content: "a.png"})
	collectMsgs(cmd)
	require.Equal(t, "a.png", e.Value())
	require.Empty(t, e.attachments)
}

func TestClipboardFileLookup(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("logo.png", []byte("local"), 0o600))
	other := filepath.Join(t.TempDir(), "logo.png")
	require.NoError(t, os.WriteFile(other, []byte("copied"), 0o600))
	large := filepath.Join(t.TempDir(), "logo.png")
	require.NoError(t, os.WriteFile(large, make([]byte, 5*1024*1024), 0o600))
	for _, tc := range []struct {
		name  string
		paths []string
		err   error
	}{
		{"matching", []string{other}, nil},
		{"unmatched", nil, nil},
		{"too large", []string{large}, nil},
		{"timeout", nil, context.DeadlineExceeded},
	} {
		for _, source := range []string{"bracketed", "shortcut", "file only"} {
			t.Run(tc.name+"/"+source, func(t *testing.T) {
				e := clipboardEditor(t)
				e.readClipboardFiles = func(context.Context) ([]string, error) { return tc.paths, tc.err }
				text := "logo.png"
				if source == "file only" {
					text = ""
				}
				var cmd tea.Cmd
				if source == "shortcut" {
					cmd = startTextPaste(e, text)
				} else {
					_, cmd = e.Update(tea.PasteMsg{Content: text})
				}
				notice := finishPaste(t, e, cmd)
				switch tc.name {
				case "matching":
					require.Len(t, e.attachments, 1)
					require.Equal(t, other, e.attachments[0].path)
					require.Equal(t, "@"+other+" ", e.Value())
					return
				case "too large", "timeout":
					require.NotNil(t, notice)
					require.Equal(t, notification.TypeWarning, notice().(notification.ShowMsg).Type)
				}
				require.Empty(t, e.attachments)
				require.Equal(t, text, e.Value())
			})
		}
	}
}

func TestClipboardFilenameEdits(t *testing.T) {
	e := clipboardEditor(t)
	path := filepath.Join(t.TempDir(), "a.png")
	require.NoError(t, os.WriteFile(path, []byte("image"), 0o600))
	e.SetValue("replace this selection")
	e.textarea.SelectAll()
	cmd := startFilePaste(e, "a.png", path)
	require.Equal(t, "a.png", e.Value())
	e.InsertText(" check")
	e.textarea.MoveToBegin()
	for _, r := range "a " {
		_, _ = e.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	finishPaste(t, e, cmd)
	require.Equal(t, "a @"+path+" check", e.Value())
	require.Len(t, e.attachments, 1)

	e.SetValue("keep ")
	unmatched := startFilePaste(e, "missing.png", path)
	e.InsertText("x")
	e.textarea.MoveToBegin()
	_, _ = e.Update(tea.KeyPressMsg{Code: tea.KeyRight, Mod: tea.ModShift})
	finishPaste(t, e, unmatched)
	require.Equal(t, "keep missing.pngx", e.Value())
	require.Equal(t, "k", e.textarea.SelectedText())
}

func TestClipboardLargeFilenameFallback(t *testing.T) {
	e := clipboardEditor(t)
	text := strings.Repeat("a.png\n", maxInlinePasteLines+1)
	e.readClipboardFiles = func(context.Context) ([]string, error) { return nil, context.DeadlineExceeded }
	for _, source := range []string{"bracketed", "shortcut"} {
		var cmd tea.Cmd
		if source == "shortcut" {
			cmd = startTextPaste(e, text)
		} else {
			_, cmd = e.Update(tea.PasteMsg{Content: text})
		}
		require.Empty(t, e.Value())
		notice := finishPaste(t, e, cmd)
		require.NotNil(t, notice)
		require.Contains(t, notice().(notification.ShowMsg).Text, context.DeadlineExceeded.Error())
		require.True(t, strings.HasPrefix(e.Value(), "@paste-"))
		require.Equal(t, text, e.prepareSend(e.Value(), false).Content)
	}
}

func TestClipboardFileListIsAtomic(t *testing.T) {
	e := clipboardEditor(t)
	dir := t.TempDir()
	names := []string{"a shot.png", "b.jpg", "e.pdf"}
	for i := range 21 {
		names = append(names, string(rune('a'+i))+".png")
	}
	var files []string
	for _, name := range names {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("file"), 0o600))
		files = append(files, path)
	}
	cmd := startFilePaste(e, strings.Join(names, "\n"), files...)
	require.Empty(t, e.Value())
	finishPaste(t, e, cmd)
	require.Len(t, e.attachments, len(files))
	for i, path := range files {
		require.Equal(t, path, e.attachments[i].path)
	}
	before := e.Value()
	missing := filepath.Join(dir, "missing.png")
	_, err := e.stageFileAttachments([]string{files[0], missing})
	require.Error(t, err)
	require.Equal(t, before, e.Value())
	require.Len(t, e.attachments, len(files))

	e = clipboardEditor(t)
	text := "a shot.png\nmissing.png"
	finishPaste(t, e, startFilePaste(e, text, files[0], missing))
	require.Empty(t, e.attachments)
	require.Equal(t, text, e.Value())
}

func TestClipboardPaste_RelativePathRecall(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("logo.png", makeTestPNG(t), 0o600))
	e := clipboardEditor(t)
	require.NoError(t, e.AttachFile("logo.png"))
	sent := e.prepareSend(e.Value(), false)
	require.Len(t, sent.Attachments, 1)
	_, _ = e.Update(messages.RestorePendingMessagesMsg{Content: sent.Content, Attachments: sent.Attachments})
	resent := e.prepareSend(e.Value(), false)
	require.Equal(t, sent.Attachments, resent.Attachments)
}

func TestClipboardFileMatch(t *testing.T) {
	t.Parallel()
	files := []string{"/tmp/re\u0301sume\u0301.png"}
	assert.Equal(t, runtime.GOOS == "darwin", matchClipboardFiles("résumé.png", files))
	assert.False(t, matchClipboardFiles("resume.png", files))
	assert.False(t, matchClipboardFiles("résumé.png\nextra.png", files))
}

func TestClipboardURIs(t *testing.T) {
	t.Parallel()
	local := "file:///tmp/a%20b.png\nfile://localhost/tmp/c.jpg"
	want := []string{filepath.FromSlash("/tmp/a b.png"), filepath.FromSlash("/tmp/c.jpg")}
	assert.Equal(t, want, ParsePastedFiles(local))
	mixed := "# comment\n" + local + "\nhttps://example.com/x.png"
	assert.Equal(t, want, parseURIList(mixed, true))
	assert.Nil(t, parseURIList(mixed, false))
	assert.Equal(t, filepath.Clean(filepath.FromSlash("C:/Pictures/shot.png")), cleanFileURIPath("/C:/Pictures/shot.png", true))
}

func TestClipboardStreamLimit(t *testing.T) {
	t.Parallel()
	_, err := readBoundedClipboardStream(strings.NewReader("123456"), 5)
	require.ErrorIs(t, err, errClipboardTooLarge)
	data, err := readBoundedClipboardStream(strings.NewReader("12345"), 5)
	require.NoError(t, err)
	assert.Equal(t, []byte("12345"), data)
}

func TestClipboardPaste_SharesDeadline(t *testing.T) {
	t.Parallel()
	e := newPasteTestEditor()
	var done <-chan struct{}
	e.readClipboardFiles = func(ctx context.Context) ([]string, error) {
		assert.Equal(t, done, ctx.Done())
		return nil, nil
	}
	e.readClipboardImage = func(ctx context.Context) ([]byte, error) {
		assert.Equal(t, done, ctx.Done())
		return nil, nil
	}
	_, cmd := e.handleClipboardPaste(func(ctx context.Context) (string, error) {
		done = ctx.Done()
		_, ok := ctx.Deadline()
		assert.True(t, ok)
		return "", nil
	})
	finishPaste(t, e, cmd)
	select {
	case <-done:
	default:
		t.Fatal("clipboard context was not canceled")
	}
}
