package agui

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"image"
	"image/png"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/promptattach"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
)

var allMedia = &latest.CapabilitiesConfig{Image: true, PDF: true, Audio: true, Video: true}

// multimodal returns a provider whose model accepts every media kind.
func multimodal(streams ...[]chat.MessageStreamResponse) *scriptedProvider {
	prov := script(streams...)
	prov.caps = allMedia
	return prov
}

func pngImage(t *testing.T) []byte {
	t.Helper()

	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewGray(image.Rect(0, 0, 2, 2))))
	return buf.Bytes()
}

// hugePNG is a PNG whose header claims more pixels than an image may have.
func hugePNG(t *testing.T) []byte {
	t.Helper()

	data := pngImage(t)
	binary.BigEndian.PutUint32(data[16:], 5000)
	binary.BigEndian.PutUint32(data[20:], 5000)
	binary.BigEndian.PutUint32(data[29:], crc32.ChecksumIEEE(data[12:29]))
	return data
}

func b64(data []byte) string { return base64.StdEncoding.EncodeToString(data) }

func textPart(text string) map[string]any {
	return map[string]any{"type": "text", "text": text}
}

func dataPart(kind, mimeType string, data []byte) map[string]any {
	return map[string]any{"type": kind, "source": map[string]any{"type": "data", "value": b64(data), "mimeType": mimeType}}
}

func sourcePart(kind, sourceType, value string) map[string]any {
	return map[string]any{"type": kind, "source": map[string]any{"type": sourceType, "value": value}}
}

// userWith is the user message u1 with parts.
func userWith(parts ...map[string]any) map[string]any {
	return map[string]any{"id": "u1", "role": "user", "content": parts}
}

// partsInput is a request on thread-1.
func partsInput(runID string, messages ...map[string]any) string {
	return inputWith("thread-1", runID, []any{}, nil, messages...)
}

// describe renders message parts as "text:..." or "document:<mime>", with
// the inline text of text documents.
func describe(parts []chat.MessagePart) []string {
	var out []string
	for _, p := range parts {
		switch p.Type {
		case chat.MessagePartTypeText:
			out = append(out, "text:"+p.Text)
		case chat.MessagePartTypeDocument:
			line := "document:" + p.Document.MimeType
			if p.Document.Source.InlineText != "" {
				line += ":" + p.Document.Source.InlineText
			}
			out = append(out, line)
		default:
			out = append(out, string(p.Type))
		}
	}
	return out
}

// parts returns the parts of the messages with the given role that the n-th
// model call received.
func (p *scriptedProvider) parts(n int, role chat.MessageRole) [][]string {
	p.mu.Lock()
	defer p.mu.Unlock()

	var out [][]string
	for _, m := range p.calls[n] {
		if m.Role == role {
			out = append(out, describe(m.MultiContent))
		}
	}
	return out
}

func TestAttachments_ImageReachesTheModel(t *testing.T) {
	t.Parallel()

	prov := multimodal(text("A gray square"))
	server := startServer(t, singleAgentTeam(prov), sqliteStore(t), RunOptions{})

	status, events, body := server.post(t, partsInput("run-1",
		userWith(textPart("What is this?"), dataPart("image", "image/png", pngImage(t)))))
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, "RUN_FINISHED runId=run-1 threadId=thread-1", render(events)[len(render(events))-1])
	assert.Empty(t, warningsOf(events))

	assert.Equal(t, [][]string{{"text:What is this?", "document:image/png"}}, prov.parts(0, chat.MessageRoleUser))
	assert.Equal(t, []string{"user: What is this?"}, prov.conversation(0))
	assert.Equal(t, []string{"user: What is this?", "assistant: A gray square"}, server.transcript(t))
}

func TestAttachments_ImageOnly(t *testing.T) {
	t.Parallel()

	prov := multimodal(text("A gray square"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})

	lines := server.run(t, partsInput("run-1", userWith(dataPart("image", "image/png", pngImage(t)))))
	assert.Equal(t, "RUN_FINISHED runId=run-1 threadId=thread-1", lines[len(lines)-1])
	assert.Equal(t, [][]string{{"document:image/png", "text:[Attachment: image 0]"}}, prov.parts(0, chat.MessageRoleUser))
}

func TestAttachments_MediaKinds(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		part map[string]any
		want []string
	}{
		"pdf":            {dataPart("document", "application/pdf", []byte("%PDF-1.4\n%%EOF")), []string{"text:Read", "document:application/pdf"}},
		"text document":  {dataPart("document", "text/markdown", []byte("# Title")), []string{"text:Read", "document:text/markdown:# Title"}},
		"json document":  {dataPart("document", "application/json", []byte(`{"a":1}`)), []string{"text:Read", `document:application/json:{"a":1}`}},
		"audio":          {dataPart("audio", "audio/wav", []byte("RIFF....WAVE")), []string{"text:Read", "document:audio/wav", "text:" + promptattach.AudioNote}},
		"audio document": {dataPart("document", "audio/wav", []byte("RIFF....WAVE")), []string{"text:Read", "document:audio/wav", "text:" + promptattach.AudioNote}},
		"video":          {dataPart("video", "video/mp4", []byte("....ftypmp42")), []string{"text:Read", "document:video/mp4"}},
		"image data URI": {
			sourcePart("image", "url", "data:image/png;base64,"+b64(pngImage(t))),
			[]string{"text:Read", "document:image/png"},
		},
		"percent-encoded data URI": {
			sourcePart("document", "url", "data:,hello%20world"),
			[]string{"text:Read", "document:text/plain:hello world"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			prov := multimodal(text("Done"))
			server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})
			status, events, body := server.post(t, partsInput("run-1", userWith(textPart("Read"), tc.part)))
			require.Equal(t, http.StatusOK, status, body)
			assert.Empty(t, warningsOf(events))
			assert.Equal(t, [][]string{tc.want}, prov.parts(0, chat.MessageRoleUser))
		})
	}
}

// New messages of one request become one prompt, in order.
func TestAttachments_BatchKeepsTheOrder(t *testing.T) {
	t.Parallel()

	prov := multimodal(text("Both seen"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})

	server.run(t, partsInput("run-1",
		userWith(textPart("first"), dataPart("image", "image/png", pngImage(t))),
		userMsg("u2", "second")))
	assert.Equal(t, [][]string{{"text:first", "document:image/png", "text:second"}}, prov.parts(0, chat.MessageRoleUser))
	assert.Equal(t, []string{"user: first\n\nsecond"}, prov.conversation(0))
}

// Placeholders and markers number the parts of merged messages as one prompt.
func TestAttachments_BatchNumbersPartsAcrossMessages(t *testing.T) {
	t.Parallel()

	prov := multimodal(text("Both seen"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})

	second := userWith(dataPart("image", "image/png", pngImage(t)), sourcePart("image", "url", "https://example.com/a.png"))
	second["id"] = "u2"
	_, events, _ := server.post(t, partsInput("run-1", userWith(dataPart("image", "image/png", pngImage(t))), second))
	assert.Equal(t, []string{"messages[1].content[1]: image part skipped: URL sources are not fetched"}, warningsOf(events))
	assert.Equal(t, [][]string{{
		"document:image/png", "text:[Attachment: image 0]",
		"document:image/png", "text:[Attachment: image 2 (content unavailable)]",
	}}, prov.parts(0, chat.MessageRoleUser))
}

// A text document is user text: the prompt hooks see it.
func TestAttachments_HooksSeeTextDocuments(t *testing.T) {
	t.Parallel()

	var seen []string
	withHook, runtimeOpts := blockForbidden(t, &seen)
	prov := multimodal(text("answer"))
	server := startServer(t, singleAgentTeam(prov, withHook), sqliteStore(t), RunOptions{})
	server.srv.runtimeOpts = runtimeOpts

	for name, part := range map[string]map[string]any{
		"data":         dataPart("document", "text/plain", []byte("this is forbidden")),
		"data-uri":     sourcePart("document", "url", "data:,this%20is%20forbidden"),
		"json":         dataPart("document", "application/json", []byte(`{"say":"forbidden"}`)),
		"only-content": dataPart("document", "text/markdown", []byte("# forbidden")),
	} {
		msg := userWith(textPart("see attached"), part)
		if name == "only-content" {
			msg = userWith(part)
		}
		msg["id"] = "u-" + name
		lines := server.run(t, inputWith("thread-"+name, "run-1", []any{}, nil, msg))
		assert.Contains(t, lines[len(lines)-1], "RUN_ERROR", name)
	}
	assert.Zero(t, prov.callCount())
	require.Len(t, seen, 4)
	for _, prompt := range seen {
		assert.Contains(t, prompt, "forbidden")
	}
}

// A text document stays out of the stored prompt text, which other code reads
// as the user's own words; the hooks still see it, on a retry too.
func TestAttachments_TextDocumentStaysOutOfContent(t *testing.T) {
	t.Parallel()

	var seen []string
	withHook, runtimeOpts := blockForbidden(t, &seen)
	prov := multimodal(text("answer"))
	prov.setErr(errors.New("simulated model failure"))
	server := startServer(t, singleAgentTeam(prov, withHook), sqliteStore(t), RunOptions{})
	server.srv.runtimeOpts = runtimeOpts
	input := func(runID string) string {
		return partsInput(runID, userWith(textPart("see attached"), dataPart("document", "text/plain", []byte("save it as notes.png"))))
	}

	failed := server.run(t, input("run-1"))
	require.Contains(t, failed[len(failed)-1], "RUN_ERROR")
	prov.setErr(nil)
	retried := server.run(t, input("run-2"))
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", retried[len(retried)-1])

	assert.Equal(t, []string{"see attached\nsave it as notes.png", "see attached\nsave it as notes.png"}, seen)
	sess, err := server.store.GetSession(t.Context(), sessionIDFor("thread-1"))
	require.NoError(t, err)
	users := 0
	for _, m := range sess.GetAllMessages() {
		if m.Message.Role == chat.MessageRoleUser {
			users++
			assert.Equal(t, "see attached", m.Message.Content)
			assert.Equal(t, []string{"text:see attached", "document:text/plain:save it as notes.png"}, describe(m.Message.MultiContent))
		}
	}
	assert.NotZero(t, users)
}

// A part the server cannot use never fails the run: the model gets a
// placeholder, the client a warning, and neither ever sees the source.
func TestAttachments_UnusablePartsAreSkipped(t *testing.T) {
	t.Parallel()

	const secretURL = "https://example.com/cat.png?token=placeholder-secret"
	const handle = "file-handle-placeholder-secret"
	for name, tc := range map[string]struct {
		part   map[string]any
		reason string
	}{
		"http URL":             {sourcePart("image", "url", secretURL), "URL sources are not fetched"},
		"file handle":          {sourcePart("document", "file", handle), "file sources are not resolved"},
		"undecodable":          {dataPart("image", "image/png", []byte("not an image")), "the image cannot be decoded"},
		"too many pixels":      {dataPart("image", "image/png", hugePNG(t)), "the image has too many pixels"},
		"invalid text":         {dataPart("document", "text/plain", []byte{0xff, 0xfe}), "the text is not valid UTF-8 or is too large"},
		"mismatched MIME":      {dataPart("image", "application/pdf", []byte("%PDF-1.4")), "the MIME type does not match the part type"},
		"unsupported audio":    {dataPart("audio", "video/mp4", []byte("....")), "the audio MIME type is not supported"},
		"empty audio":          {dataPart("audio", "audio/wav", nil), "the audio is empty"},
		"empty audio document": {dataPart("document", "audio/wav", nil), "the audio is empty"},
		"SVG image":            {dataPart("image", "image/svg+xml", []byte("<svg/>")), "the image format is not supported"},
		"URL with null MIME": {
			map[string]any{"type": "image", "source": map[string]any{"type": "url", "value": secretURL, "mimeType": nil}},
			"URL sources are not fetched",
		},
		"bad base64": {
			map[string]any{"type": "image", "source": map[string]any{"type": "data", "value": "@@placeholder-secret@@", "mimeType": "image/png"}},
			"the data is not valid base64 or a valid data URI",
		},
		"bad data URI":           {sourcePart("image", "url", "data:image/png;base64,@@placeholder-secret@@"), "the data is not valid base64 or a valid data URI"},
		"data URI without comma": {sourcePart("image", "url", "data:image/png;placeholder-secret"), "the data is not valid base64 or a valid data URI"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			prov := multimodal(text("Sorry"))
			server := startServer(t, singleAgentTeam(prov), sqliteStore(t), RunOptions{})
			kind := tc.part["type"].(string)

			status, events, body := server.post(t, partsInput("run-1", userWith(textPart("Look"), tc.part)))
			require.Equal(t, http.StatusOK, status, body)
			assert.Equal(t, "RUN_FINISHED runId=run-1 threadId=thread-1", render(events)[len(render(events))-1])
			assert.Equal(t, []string{"messages[0].content[1]: " + kind + " part skipped: " + tc.reason}, warningsOf(events))

			placeholder := "[Attachment: " + kind + " 1 (content unavailable)]"
			assert.Equal(t, []string{"user: Look\n" + placeholder}, prov.conversation(0))
			// Text only: the stored message has no parts.
			assert.Equal(t, [][]string{nil}, prov.parts(0, chat.MessageRoleUser))

			raw, err := json.Marshal(events)
			require.NoError(t, err)
			sess, err := server.store.GetSession(t.Context(), sessionIDFor("thread-1"))
			require.NoError(t, err)
			stored, err := json.Marshal(sess.GetAllMessages())
			require.NoError(t, err)
			for _, secret := range []string{"placeholder-secret", "example.com"} {
				assert.NotContains(t, string(raw), secret)
				assert.NotContains(t, string(stored), secret)
			}
		})
	}
}

// Exercise the real inline limit without round-tripping 27 MiB through JSON and HTTP.
func TestAttachments_OversizedDataIsSkipped(t *testing.T) {
	t.Parallel()

	value := strings.Repeat("A", base64.StdEncoding.EncodedLen(chat.MaxInlineBinarySize)+4)
	parts, err := decodeContent([]any{
		textPart("Look"),
		map[string]any{"type": "video", "source": map[string]any{"type": "data", "value": value, "mimeType": "video/mp4"}},
	})
	require.NoError(t, err)
	prompt, warnings := promptOf([]userMessage{{id: "u1", parts: parts}})
	assert.Equal(t, []string{"messages[0].content[1]: video part skipped: the content is too large"}, warnings)
	assert.Equal(t, "Look\n[Attachment: video 1 (content unavailable)]", prompt.Message.Content)
	assert.Empty(t, prompt.Message.MultiContent)
}

// A skipped part next to a used one keeps the used one.
func TestAttachments_SkippedAndUsedParts(t *testing.T) {
	t.Parallel()

	prov := multimodal(text("One of two"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})

	_, events, _ := server.post(t, partsInput("run-1", userWith(
		sourcePart("image", "url", "https://example.com/a.png"),
		dataPart("image", "image/png", pngImage(t)))))
	assert.Equal(t, []string{"messages[0].content[0]: image part skipped: URL sources are not fetched"}, warningsOf(events))
	assert.Equal(t, [][]string{{"text:[Attachment: image 0 (content unavailable)]", "document:image/png"}}, prov.parts(0, chat.MessageRoleUser))
}

// A text-only model loses the image, not the run.
func TestAttachments_TextOnlyModel(t *testing.T) {
	t.Parallel()

	prov := script(text("I cannot see it"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})

	lines := server.run(t, partsInput("run-1", userWith(textPart("Describe"), dataPart("image", "image/png", pngImage(t)))))
	assert.Equal(t, "RUN_FINISHED runId=run-1 threadId=thread-1", lines[len(lines)-1])
	assert.Equal(t, [][]string{{"text:Describe"}}, prov.parts(0, chat.MessageRoleUser))
}

// A message made only of parts the model cannot take keeps some text: an
// empty message would be refused, then replayed on every later turn.
func TestAttachments_MediaOnlyMessageForATextOnlyModel(t *testing.T) {
	t.Parallel()

	prov := script(calls(call("c1", "pick_date", `{}`)), text("No video for me"), text("Still here"))
	server := startServer(t, singleAgentTeam(prov), sqliteStore(t), RunOptions{})

	server.run(t, frontendInput("thread-1", "run-1", userWith(dataPart("video", "video/mp4", []byte("....ftypmp42")))))
	assert.Equal(t, [][]string{{"text:[Attachment: video 0]"}}, prov.parts(0, chat.MessageRoleUser))
	assert.Equal(t, []string{"user: [Attachment: video 0]"}, prov.conversation(0))

	answer := toolMsg("c1", "")
	answer["content"] = []map[string]any{dataPart("image", "image/png", pngImage(t))}
	lines := server.run(t, frontendInput("thread-1", "run-2",
		userWith(dataPart("video", "video/mp4", []byte("....ftypmp42"))), assistantCall("c1", "pick_date"), answer))
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
	assert.Equal(t, []string{"c1: [Attachment: image 0]"}, prov.toolResults(1))
	assert.Equal(t, [][]string{{"text:[Attachment: image 0]"}}, prov.parts(1, chat.MessageRoleTool))

	server.run(t, frontendInput("thread-1", "run-3", userMsg("u2", "Hello?")))
	assert.Equal(t, "user: [Attachment: video 0]", prov.conversation(2)[0])
}

// Attachments are stored with the thread: after a restart the model still
// gets them, and the history the client sends again is not processed again.
func TestAttachments_SurviveRestart(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "session.db")
	prov := multimodal(text("A gray square"), text("Still gray"))
	asked := userWith(textPart("What is this?"), dataPart("image", "image/png", pngImage(t)))

	store, err := sqlitestore.New(t.Context(), dbPath)
	require.NoError(t, err)
	before := startServer(t, singleAgentTeam(prov), store, RunOptions{})
	before.run(t, partsInput("run-1", asked))
	require.NoError(t, store.Close())

	reopened, err := sqlitestore.New(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	after := startServer(t, singleAgentTeam(prov), reopened, RunOptions{})

	// The client sends the known message with an unusable part: it is not
	// looked at again.
	resent := userWith(textPart("What is this?"), sourcePart("image", "file", "handle"))
	status, events, body := after.post(t, partsInput("run-2",
		resent, map[string]any{"id": "a1", "role": "assistant", "content": "A gray square"}, userMsg("u2", "Sure?")))
	require.Equal(t, http.StatusOK, status, body)
	assert.Empty(t, warningsOf(events))
	assert.Equal(t, [][]string{{"text:What is this?", "document:image/png"}, nil}, prov.parts(1, chat.MessageRoleUser))
	assert.Equal(t, []string{"user: What is this?", "assistant: A gray square", "user: Sure?"}, prov.conversation(1))
}

// A client may drop the attachments of messages the thread holds, so the
// history it resends stays under the body limit: the stored ones are used,
// by a later turn as by a retry.
func TestAttachments_ResentHistoryWithoutMedia(t *testing.T) {
	t.Parallel()

	prov := multimodal(text("A gray square"), text("Still gray"), text("Recovered"))
	server := startServer(t, singleAgentTeam(prov), sqliteStore(t), RunOptions{})
	stub := userWith(textPart("What is this?"), textPart("[Attachment: image]"))

	server.run(t, partsInput("run-1", userWith(textPart("What is this?"), dataPart("image", "image/png", pngImage(t)))))
	status, events, body := server.post(t, partsInput("run-2",
		stub, map[string]any{"id": "a1", "role": "assistant", "content": "A gray square"}, userMsg("u2", "Sure?")))
	require.Equal(t, http.StatusOK, status, body)
	assert.Empty(t, warningsOf(events))
	assert.Equal(t, [][]string{{"text:What is this?", "document:image/png"}, nil}, prov.parts(1, chat.MessageRoleUser))
	assert.Equal(t, []string{"user: What is this?", "assistant: A gray square", "user: Sure?"}, prov.conversation(1))

	prov.setErr(errors.New("simulated model failure"))
	again := func(parts ...map[string]any) map[string]any {
		return map[string]any{"id": "u3", "role": "user", "content": parts}
	}
	failed := server.run(t, partsInput("run-3", again(textPart("Again"), dataPart("image", "image/png", pngImage(t)))))
	require.Contains(t, failed[len(failed)-1], "RUN_ERROR")
	prov.setErr(nil)
	retried := server.run(t, partsInput("run-4", again(textPart("Again"), textPart("[Attachment: image]"))))
	assert.Equal(t, "RUN_FINISHED runId=run-4 threadId=thread-1", retried[len(retried)-1])
	got := prov.parts(prov.callCount()-1, chat.MessageRoleUser)
	assert.Equal(t, []string{"text:Again", "document:image/png"}, got[len(got)-1])
}

// A retry after a failed run sends the stored prompt again, attachments
// included.
func TestAttachments_RetryKeepsThem(t *testing.T) {
	t.Parallel()

	prov := multimodal(text("Recovered"))
	prov.setErr(errors.New("simulated model failure"))
	server := startServer(t, singleAgentTeam(prov), sqliteStore(t), RunOptions{})
	input := func(runID string) string {
		return partsInput(runID, userWith(textPart("Look"), dataPart("image", "image/png", pngImage(t))))
	}

	failed := server.run(t, input("run-1"))
	require.Contains(t, failed[len(failed)-1], "RUN_ERROR")

	prov.setErr(nil)
	retried := server.run(t, input("run-2"))
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", retried[len(retried)-1])
	last := prov.callCount() - 1
	got := prov.parts(last, chat.MessageRoleUser)
	assert.Equal(t, []string{"text:Look", "document:image/png"}, got[len(got)-1])
}

// A prompt the hooks block keeps its attachments out of later turns.
func TestAttachments_BlockedPromptKeepsThemFromTheModel(t *testing.T) {
	t.Parallel()

	var seen []string
	withHook, runtimeOpts := blockForbidden(t, &seen)
	prov := multimodal(text("answer"))
	server := startServer(t, singleAgentTeam(prov, withHook), sqliteStore(t), RunOptions{})
	server.srv.runtimeOpts = runtimeOpts

	blocked := userWith(textPart("forbidden"), dataPart("image", "image/png", pngImage(t)))
	first := server.run(t, partsInput("run-1", blocked))
	assert.Contains(t, first[len(first)-1], "RUN_ERROR")
	assert.Zero(t, prov.callCount())

	server.run(t, partsInput("run-2", blocked, userMsg("u2", "fine")))
	assert.Equal(t, []string{"forbidden", "fine"}, seen)
	require.Equal(t, 1, prov.callCount())
	assert.Equal(t, [][]string{nil}, prov.parts(0, chat.MessageRoleUser))
	assert.Equal(t, []string{"user: fine"}, prov.conversation(0))
}

// A frontend tool may answer with media: the model gets them with the result.
func TestAttachments_FrontendToolResult(t *testing.T) {
	t.Parallel()

	prov := multimodal(calls(call("c1", "pick_date", `{}`)), text("Nice photo"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})
	server.run(t, frontendInput("thread-1", "run-1", userMsg("u1", "Take a photo")))

	answer := toolMsg("c1", "")
	answer["content"] = []map[string]any{textPart("Here"), dataPart("image", "image/png", pngImage(t)), sourcePart("image", "url", "https://example.com/b.png")}
	status, events, body := server.post(t, frontendInput("thread-1", "run-2",
		userMsg("u1", "Take a photo"), assistantCall("c1", "pick_date"), answer))
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, []string{"messages[2].content[2]: image part skipped: URL sources are not fetched"}, warningsOf(events))
	assert.Equal(t, []string{"c1: Here\n[Attachment: image 2 (content unavailable)]"}, prov.toolResults(1))
	assert.Equal(t, [][]string{{"text:Here\n[Attachment: image 2 (content unavailable)]", "document:image/png"}}, prov.parts(1, chat.MessageRoleTool))
}

func TestAttachments_RequestSizeLimit(t *testing.T) {
	t.Parallel()

	prov := multimodal(text("Small enough"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{MaxRequestBytes: 4096})

	big := partsInput("run-1", userWith(dataPart("document", "text/plain", []byte(strings.Repeat("x", 4096)))))
	status, _, _ := server.post(t, big)
	assert.Equal(t, http.StatusRequestEntityTooLarge, status)

	padded := io.MultiReader(strings.NewReader(partsInput("run-1", userWith(textPart("Hi")))), strings.NewReader(strings.Repeat(" ", 4096)))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.url, padded)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
	assert.Zero(t, prov.callCount())

	lines := server.run(t, partsInput("run-1", userWith(dataPart("image", "image/png", pngImage(t)))))
	assert.Equal(t, "RUN_FINISHED runId=run-1 threadId=thread-1", lines[len(lines)-1])
}

// A library caller's non-positive limit means the default one.
func TestAttachments_NonPositiveRequestSizeLimit(t *testing.T) {
	t.Parallel()

	prov := script(text("ok"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{MaxRequestBytes: -1})

	status, _, _ := server.post(t, userInput("thread-1", "run-1", "u1:"+strings.Repeat("x", int(defaultMaxRequestBytes))))
	assert.Equal(t, http.StatusRequestEntityTooLarge, status)
	lines := server.run(t, userInput("thread-1", "run-1", "u1:Hi"))
	assert.Equal(t, "RUN_FINISHED runId=run-1 threadId=thread-1", lines[len(lines)-1])
}

// Rejected parts leave the thread as it was: a valid retry still works.
func TestAttachments_InvalidPartChangesNothing(t *testing.T) {
	t.Parallel()

	prov := multimodal(text("ok"))
	server := startServer(t, singleAgentTeam(prov), sqliteStore(t), RunOptions{})

	for name, part := range map[string]map[string]any{
		"data with null MIME": {"type": "image", "source": map[string]any{"type": "data", "value": b64(pngImage(t)), "mimeType": nil}},
		"unknown source type": {"type": "image", "source": map[string]any{"type": "s3", "value": "bucket/a.png"}},
	} {
		status, _, body := server.post(t, partsInput("run-1", userWith(part)))
		assert.Equal(t, http.StatusBadRequest, status, name)
		assert.Contains(t, body, "messages[0]: content[0]", name)
	}
	sessions, err := server.store.GetSessions(t.Context())
	require.NoError(t, err)
	assert.Empty(t, sessions)
	assert.Zero(t, prov.callCount())

	server.run(t, partsInput("run-1", userWith(dataPart("image", "image/png", pngImage(t)))))
	assert.Equal(t, [][]string{{"document:image/png", "text:[Attachment: image 0]"}}, prov.parts(0, chat.MessageRoleUser))
}

func images(t *testing.T, n int) []map[string]any {
	t.Helper()

	parts := make([]map[string]any, n)
	for i := range parts {
		parts[i] = dataPart("image", "image/png", pngImage(t))
	}
	return parts
}

func documents(parts [][]string) int {
	n := 0
	for _, message := range parts {
		for _, part := range message {
			if strings.HasPrefix(part, "document:") {
				n++
			}
		}
	}
	return n
}

// The media parts a request adds to its thread are bounded across its
// messages, before any is materialized; a request over the bound changes
// nothing.
func TestAttachments_MediaPartLimit(t *testing.T) {
	t.Parallel()

	t.Run("user messages", func(t *testing.T) {
		t.Parallel()

		prov := multimodal(text("Many pictures"))
		server := startServer(t, singleAgentTeam(prov), sqliteStore(t), RunOptions{})
		input := func(first, second int) string {
			return partsInput("run-1", userWith(images(t, first)...), map[string]any{"id": "u2", "role": "user", "content": images(t, second)})
		}

		status, _, body := server.post(t, input(20, maxMediaParts-19))
		assert.Equal(t, http.StatusBadRequest, status)
		assert.Contains(t, body, "at most 32 media parts")
		sessions, err := server.store.GetSessions(t.Context())
		require.NoError(t, err)
		assert.Empty(t, sessions)
		assert.Zero(t, prov.callCount())

		lines := server.run(t, input(20, maxMediaParts-20))
		assert.Equal(t, "RUN_FINISHED runId=run-1 threadId=thread-1", lines[len(lines)-1])
		assert.Equal(t, maxMediaParts, documents(prov.parts(0, chat.MessageRoleUser)))
	})

	t.Run("tool results and user messages", func(t *testing.T) {
		t.Parallel()

		prov := multimodal(calls(call("c1", "pick_date", `{}`)), text("Many pictures"))
		server := startServer(t, singleAgentTeam(prov), sqliteStore(t), RunOptions{})
		server.run(t, frontendInput("thread-1", "run-1", userMsg("u1", "Take photos")))
		before := server.transcript(t)
		input := func(result, prompt int) string {
			answer := toolMsg("c1", "")
			answer["content"] = images(t, result)
			return frontendInput("thread-1", "run-2", userMsg("u1", "Take photos"), assistantCall("c1", "pick_date"), answer,
				map[string]any{"id": "u2", "role": "user", "content": images(t, prompt)})
		}

		status, _, body := server.post(t, input(16, maxMediaParts-15))
		assert.Equal(t, http.StatusBadRequest, status)
		assert.Contains(t, body, "at most 32 media parts")
		assert.Equal(t, before, server.transcript(t))
		assert.Equal(t, 1, prov.callCount())

		lines := server.run(t, input(16, maxMediaParts-16))
		assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
		assert.Equal(t, 16, documents(prov.parts(1, chat.MessageRoleTool)))
		assert.Equal(t, 16, documents(prov.parts(1, chat.MessageRoleUser)))
	})

	// Results the thread holds are history, resent as they were.
	t.Run("results of earlier calls of the turn", func(t *testing.T) {
		t.Parallel()

		prov := multimodal(calls(call("c1", "pick_date", `{}`)), calls(call("c2", "pick_date", `{}`)), text("Both seen"))
		server := startServer(t, singleAgentTeam(prov), sqliteStore(t), RunOptions{})
		first, second := toolMsg("c1", ""), toolMsg("c2", "")
		first["content"], second["content"] = images(t, 20), images(t, 20)
		history := []map[string]any{userMsg("u1", "Take photos"), assistantCall("c1", "pick_date"), first}

		server.run(t, frontendInput("thread-1", "run-1", userMsg("u1", "Take photos")))
		server.run(t, frontendInput("thread-1", "run-2", history...))
		lines := server.run(t, frontendInput("thread-1", "run-3", append(history, assistantCall("c2", "pick_date"), second)...))
		assert.Equal(t, "RUN_FINISHED runId=run-3 threadId=thread-1", lines[len(lines)-1])
		assert.Equal(t, 40, documents(prov.parts(2, chat.MessageRoleTool)))
	})

	// A prompt the thread holds is history, though its run failed.
	t.Run("a stored prompt and a new one", func(t *testing.T) {
		t.Parallel()

		prov := multimodal(text("Recovered"))
		prov.setErr(errors.New("simulated model failure"))
		server := startServer(t, singleAgentTeam(prov), sqliteStore(t), RunOptions{})
		stored := userWith(images(t, 20)...)

		failed := server.run(t, partsInput("run-1", stored))
		require.Contains(t, failed[len(failed)-1], "RUN_ERROR")
		prov.setErr(nil)
		lines := server.run(t, partsInput("run-2", stored, map[string]any{"id": "u2", "role": "user", "content": images(t, 20)}))
		assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
	})

	// URL and file sources are skipped, never decoded.
	t.Run("skipped sources", func(t *testing.T) {
		t.Parallel()

		prov := multimodal(text("None of them"))
		server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})
		parts := []map[string]any{textPart("Look")}
		for range maxMediaParts + 1 {
			parts = append(parts, sourcePart("image", "url", "https://example.com/a.png"))
		}

		status, events, body := server.post(t, partsInput("run-1", userWith(parts...)))
		require.Equal(t, http.StatusOK, status, body)
		assert.Len(t, warningsOf(events), maxMediaParts+1)
	})

	// A resume may answer a frontend call; its media count as well.
	t.Run("resume", func(t *testing.T) {
		t.Parallel()

		var executions atomic.Int32
		prov := script(calls(call("c1", "pick_date", `{}`), call("c2", "lookup", `{}`)), text("Booked"))
		prov.caps = allMedia
		server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))

		_, events, _ := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
		resume := []map[string]any{resolved(interruptOf(t, events)["id"].(string), decision("approve"))}
		input := func(n int) string {
			answer := toolMsg("c1", "")
			answer["content"] = images(t, n)
			return inputWith("thread-1", "run-2", []any{pickDate}, resume,
				userMsg("u1", "Book"), assistantCall("c1", "pick_date"), assistantCall("c2", "lookup"), answer)
		}

		status, _, body := server.post(t, input(maxMediaParts+1))
		assert.Equal(t, http.StatusBadRequest, status)
		assert.Contains(t, body, "at most 32 media parts")
		assert.Zero(t, executions.Load())

		lines := server.run(t, input(maxMediaParts))
		assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1], lines)
		assert.Equal(t, maxMediaParts, documents(prov.parts(1, chat.MessageRoleTool)))
	})
}

// The AG-UI Go SDK types build the parts as a client would.
func TestInterop_SDKClientSendsAttachments(t *testing.T) {
	t.Parallel()

	prov := multimodal(text("A gray square"), text("Yes"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})
	client := newReferenceClient(t, server.url)

	history := []types.Message{{ID: "u1", Role: types.RoleUser, Content: []types.InputContent{
		{Type: types.InputContentTypeText, Text: "What is this?"},
		{Type: types.InputContentTypeImage, Source: &types.InputContentSource{Type: types.InputContentSourceTypeData, Value: b64(pngImage(t)), MimeType: "image/png"}},
	}}}
	_, err := client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-1", Messages: history})
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"text:What is this?", "document:image/png"}}, prov.parts(0, chat.MessageRoleUser))

	client.messages = append(client.messages, types.Message{ID: "u2", Role: types.RoleUser, Content: "Sure?"})
	_, err = client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-2", Messages: client.messages})
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"text:What is this?", "document:image/png"}, nil}, prov.parts(1, chat.MessageRoleUser))
}
