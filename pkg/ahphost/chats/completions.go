package chats

import (
	"io/fs"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
)

const (
	mentionTrigger = "@"
	// maxCompletions bounds one answer.
	maxCompletions = 50
	// maxScanned bounds the files a completion looks at.
	maxScanned = 20000
)

// completions completes "@" file mentions in a chat's message, with files
// of the chat's session folder.
func (cs *Chats) completions(p ahptypes.CompletionsParams) (ahptypes.CompletionsResult, error) {
	result := ahptypes.CompletionsResult{Items: []ahptypes.CompletionItem{}}
	if p.Kind != ahptypes.CompletionItemKindUserMessage {
		return result, nil
	}
	session, ok := cs.store.chatSession(p.Channel)
	if !ok {
		return result, protocol.Errorf(ahptypes.ErrorCodeNotFound, "no chat %s", p.Channel)
	}
	offset, ok := byteIndex(p.Text, p.Offset)
	if !ok {
		return result, nil
	}
	start, end, query, ok := mentionAt(p.Text, offset)
	if !ok {
		return result, nil
	}
	rangeStart, rangeEnd := utf16Len(p.Text[:start]), utf16Len(p.Text[:end])

	// WalkDir does not follow a link given as its root: walk where it
	// leads, and name files under the session's folder.
	dir := cs.sessionDir(session)
	root := dir
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		root = resolved
	}
	scanned := 0
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if len(result.Items) >= maxCompletions || scanned >= maxScanned {
			return filepath.SkipAll
		}
		if err != nil {
			// An unreadable entry: the rest of the tree may still match.
			return nil
		}
		scanned++
		if path == root {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
		if d.IsDir() || !strings.Contains(strings.ToLower(rel), strings.ToLower(query)) {
			return nil
		}
		result.Items = append(result.Items, ahptypes.CompletionItem{
			InsertText: mentionTrigger + rel,
			RangeStart: &rangeStart, RangeEnd: &rangeEnd,
			Attachment: ahptypes.MessageAttachment{Value: &ahptypes.MessageResourceAttachment{
				Type: ahptypes.MessageAttachmentKindResource, Label: rel, Uri: wire.FileURI(filepath.Join(dir, filepath.FromSlash(rel))),
			}},
		})
		return nil
	})
	return result, nil
}

// byteIndex converts an offset in UTF-16 code units, which the protocol
// measures text in, to an index of text.
func byteIndex(text string, units int64) (int, bool) {
	var n int64
	for i, r := range text {
		if n >= units {
			// Past it: the offset splits a surrogate pair.
			return i, n == units
		}
		n += int64(utf16.RuneLen(r))
	}
	return len(text), n == units
}

func utf16Len(s string) int64 {
	var n int64
	for _, r := range s {
		n += int64(utf16.RuneLen(r))
	}
	return n
}

// mentionAt finds the "@" mention the cursor, a byte index, is in: its
// range in bytes and what follows the "@".
func mentionAt(text string, offset int) (start, end int, query string, ok bool) {
	if offset < 0 || offset > len(text) {
		return 0, 0, "", false
	}
	start = strings.LastIndexAny(text[:offset], " \t\n") + 1
	if !strings.HasPrefix(text[start:offset], mentionTrigger) {
		return 0, 0, "", false
	}
	end = offset
	if i := strings.IndexAny(text[offset:], " \t\n"); i >= 0 {
		end += i
	} else {
		end = len(text)
	}
	return start, end, text[start+len(mentionTrigger) : offset], true
}
