package chats

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/promptattach"
	"github.com/docker/docker-agent/pkg/session"
)

// prompt turns a message into the agent's user message: its text, then
// what is attached to it.
func (cs *Chats) prompt(m ahptypes.Message) (*session.Message, error) {
	texts := []string{m.Text}
	var docs []chat.MessagePart
	for _, a := range m.Attachments {
		switch v := a.Value.(type) {
		case *ahptypes.SimpleMessageAttachment:
			texts = append(texts, labelOr(v.ModelRepresentation, v.Label))
		case *ahptypes.MessageEmbeddedResourceAttachment:
			data, err := promptattach.DecodeBase64(v.Data)
			if err != nil {
				return nil, fmt.Errorf("attachment %s: %w", v.Label, err)
			}
			doc, err := document(v.Label, v.ContentType, data, &texts)
			if err != nil {
				return nil, err
			}
			docs = append(docs, doc)
		case *ahptypes.MessageResourceAttachment:
			data, err := readAttachment(v.Uri)
			if err != nil {
				return nil, fmt.Errorf("attachment %s: %w", v.Label, err)
			}
			doc, err := document(labelOr(&v.Label, filepath.Base(v.Uri)), labelOr(v.ContentType, ""), data, &texts)
			if err != nil {
				return nil, err
			}
			docs = append(docs, doc)
		case *ahptypes.MessageChatAttachment:
			transcript, err := cs.store.transcript(v.Resource, v.EndTurn)
			if err != nil {
				return nil, fmt.Errorf("attachment %s: %w", v.Label, err)
			}
			texts = append(texts, fmt.Sprintf("<chat name=%q>\n%s</chat>", v.Label, transcript))
		default:
			return nil, errors.New("this host takes text, file, embedded and chat attachments")
		}
	}

	content := strings.Join(slices.DeleteFunc(texts, func(s string) bool { return s == "" }), "\n\n")
	if len(docs) == 0 {
		return session.UserMessage(content), nil
	}
	parts := append([]chat.MessagePart{{Type: chat.MessagePartTypeText, Text: content}}, docs...)
	return session.UserMessage(content, parts...), nil
}

func queuedPromptBytes(prompt *session.Message) int64 {
	// Allow for the message, map entry, and parts even when the payload is empty.
	const messageOverhead, partOverhead = 512, 256
	m := &prompt.Message
	size := int64(messageOverhead) + int64(len(m.Content)) + int64(cap(m.MultiContent))*partOverhead
	for _, part := range m.MultiContent {
		if doc := part.Document; doc != nil {
			size += int64(len(doc.Name)) + int64(len(doc.MimeType)) +
				int64(len(doc.Source.InlineText)) + int64(cap(doc.Source.InlineData))
		}
	}
	return size
}

func equalWireMessage(a, b ahptypes.Message) bool {
	rawA, errA := json.Marshal(a)
	rawB, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(rawA, rawB)
}

func equalSessionMessage(a, b *session.Message) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Message.Content == b.Message.Content &&
		slices.EqualFunc(a.Message.MultiContent, b.Message.MultiContent, equalMessagePart)
}

func equalMessagePart(a, b chat.MessagePart) bool {
	return a.Type == b.Type &&
		a.Text == b.Text &&
		equalDocument(a.Document, b.Document) &&
		equalPtr(a.ImageURL, b.ImageURL) &&
		equalPtr(a.File, b.File)
}

func equalDocument(a, b *chat.Document) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Name == b.Name &&
		a.MimeType == b.MimeType &&
		a.Size == b.Size &&
		a.Source.InlineText == b.Source.InlineText &&
		bytes.Equal(a.Source.InlineData, b.Source.InlineData) &&
		a.Source.ArtifactPath == b.Source.ArtifactPath &&
		a.Source.ArtifactRoot == b.Source.ArtifactRoot &&
		a.Source.ArtifactOwnerSessionID == b.Source.ArtifactOwnerSessionID
}

// document validates attached content as a chat document; a note on what
// was changed, such as a resized image, joins the texts.
func document(name, contentType string, data []byte, texts *[]string) (chat.MessagePart, error) {
	doc, note, err := promptattach.Document(name, contentType, chat.DocumentSource{InlineData: data})
	if err != nil {
		return chat.MessagePart{}, fmt.Errorf("attachment %s: %w", name, err)
	}
	if note != "" {
		*texts = append(*texts, note)
	}
	return chat.MessagePart{Type: chat.MessagePartTypeDocument, Document: doc}, nil
}

// readAttachment reads an attached file of the host.
func readAttachment(uri ahptypes.URI) ([]byte, error) {
	path, err := wire.FilePath(uri)
	if err != nil {
		return nil, err
	}
	f, err := wire.OpenRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, chat.MaxInlineBinarySize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > chat.MaxInlineBinarySize {
		return nil, errors.New("file too large to attach")
	}
	return data, nil
}

func labelOr(value *string, fallback string) string {
	if value != nil && *value != "" {
		return *value
	}
	return fallback
}

// transcriptText renders completed turns as the conversation they hold.
// Chat attachments inside stay references.
func transcriptText(turns []ahptypes.Turn) string {
	var b strings.Builder
	for _, t := range turns {
		fmt.Fprintf(&b, "User: %s\n", t.Message.Text)
		var reply []string
		for _, part := range t.ResponseParts {
			if md, ok := part.Value.(*ahptypes.MarkdownResponsePart); ok {
				reply = append(reply, md.Content)
			}
		}
		fmt.Fprintf(&b, "Assistant: %s\n", strings.Join(reply, "\n"))
	}
	return b.String()
}
