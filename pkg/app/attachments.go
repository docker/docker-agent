package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

// buildUserMultiContent assembles the MultiContent parts for a user message
// with attachments. It builds a single text string with the user's message
// and inlined text files — keeping everything in one text block ensures the
// model sees file content together with the message, rather than as separate
// content blocks — followed by any binary parts (images, PDFs, …).
func (a *App) buildUserMultiContent(ctx context.Context, sess *session.Session, message string, attachments []messages.Attachment) []chat.MessagePart {
	var textBuilder strings.Builder
	textBuilder.WriteString(message)

	// binaryParts holds non-text file parts (images, PDFs, etc.)
	var binaryParts []chat.MessagePart

	for _, att := range attachments {
		switch {
		case att.FilePath != "":
			// File-reference attachment: read and classify from disk.
			// Only remember the path on the session when the file actually
			// exists as a regular file — we don't want sub-agents to inherit
			// dangling references to directories or missing paths. The editor
			// resolves @-mentions to absolute paths before this point.
			if a.processFileAttachment(ctx, att, &textBuilder, &binaryParts) {
				sess.AddAttachedFile(att.FilePath)
			}
		case att.Content != "":
			// Inline content attachment (e.g. pasted text).
			a.processInlineAttachment(att, &textBuilder)
		case len(att.Data) > 0:
			// Binary inline content.
			doc, resizeMeta, procErr := chat.ProcessAttachmentWithMetadata(chat.MessagePart{
				Type: chat.MessagePartTypeDocument,
				Document: &chat.Document{
					Name:     att.Name,
					MimeType: att.MimeType,
					Source: chat.DocumentSource{
						InlineData: att.Data,
					},
				},
			})
			if procErr != nil {
				slog.WarnContext(ctx, "skipping inline attachment: processing failed", "name", att.Name, "error", procErr)
				a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: %s", att.Name, procErr), ""))
				continue
			}
			if resizeMeta != nil {
				if note := chat.FormatDimensionNote(resizeMeta); note != "" {
					textBuilder.WriteString("\n")
					textBuilder.WriteString(note)
				}
			}
			binaryParts = append(binaryParts, chat.MessagePart{
				Type:     chat.MessagePartTypeDocument,
				Document: &doc,
			})
		default:
			slog.DebugContext(ctx, "skipping attachment with no file path, content, or data", "name", att.Name)
		}
	}

	multiContent := []chat.MessagePart{
		{Type: chat.MessagePartTypeText, Text: textBuilder.String()},
	}
	return append(multiContent, binaryParts...)
}

// processFileAttachment reads a file from disk, classifies it, and either
// appends its text content to textBuilder or adds a binary part to binaryParts.
// Returns true when the path resolved to a real, regular file that we attempted
// to surface to the model — even if the content itself was rejected (too
// large, unsupported MIME, transient read error, etc.). The boolean is meant
// for callers that want to record the path on the session for later reuse by
// sub-agents; we don't want those references to point at directories or
// missing files, but we do want them to cover "the agent has bigger tools
// than us" cases.
func (a *App) processFileAttachment(ctx context.Context, att messages.Attachment, textBuilder *strings.Builder, binaryParts *[]chat.MessagePart) bool {
	absPath := att.FilePath

	fi, err := os.Stat(absPath)
	if err != nil {
		var reason string
		switch {
		case os.IsNotExist(err):
			reason = "file does not exist"
		case os.IsPermission(err):
			reason = "permission denied"
		default:
			reason = fmt.Sprintf("cannot access file: %v", err)
		}
		slog.WarnContext(ctx, "skipping attachment", "path", absPath, "reason", reason)
		a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: %s", att.Name, reason), ""))
		return false
	}

	if !fi.Mode().IsRegular() {
		slog.WarnContext(ctx, "skipping attachment: not a regular file", "path", absPath, "mode", fi.Mode().String())
		a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: not a regular file", att.Name), ""))
		return false
	}

	const maxAttachmentSize = 100 * 1024 * 1024 // 100MB
	if fi.Size() > maxAttachmentSize {
		slog.WarnContext(ctx, "skipping attachment: file too large", "path", absPath, "size", fi.Size(), "max", maxAttachmentSize)
		a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: file too large (max 100MB)", att.Name), ""))
		return true
	}

	mimeType := chat.DetectMimeType(absPath)

	switch {
	case chat.IsTextFile(absPath):
		if fi.Size() > chat.MaxInlineFileSize {
			slog.WarnContext(ctx, "skipping attachment: text file too large to inline", "path", absPath, "size", fi.Size(), "max", chat.MaxInlineFileSize)
			a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: text file too large to inline (max 5MB)", att.Name), ""))
			return true
		}
		content, err := chat.ReadFileForInline(absPath)
		if err != nil {
			slog.WarnContext(ctx, "skipping attachment: failed to read file", "path", absPath, "error", err)
			a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: failed to read file", att.Name), ""))
			return true
		}
		textBuilder.WriteString("\n\n")
		textBuilder.WriteString(content)

	case chat.IsSupportedMimeType(mimeType):
		// Route through ProcessAttachmentWithMetadata for normalised Document output.
		// For images this also returns resize metadata used to emit a dimension note.
		doc, resizeMeta, procErr := chat.ProcessAttachmentWithMetadata(chat.MessagePart{
			Type: chat.MessagePartTypeFile,
			File: &chat.MessageFile{Path: absPath, MimeType: mimeType},
		})
		if procErr != nil {
			slog.WarnContext(ctx, "skipping attachment: processing failed", "path", absPath, "error", procErr)
			a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: %s", att.Name, procErr), ""))
			return true
		}
		// For images, emit a dimension note so the model can map coordinates back to the original.
		if resizeMeta != nil {
			if note := chat.FormatDimensionNote(resizeMeta); note != "" {
				textBuilder.WriteString("\n" + note)
			}
		}
		*binaryParts = append(*binaryParts, chat.MessagePart{
			Type:     chat.MessagePartTypeDocument,
			Document: &doc,
		})

	default:
		slog.WarnContext(ctx, "skipping attachment: unsupported file type", "path", absPath, "mime_type", mimeType)
		a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: unsupported file type", att.Name), ""))
	}

	return true
}

// processInlineAttachment handles content that is already in memory (e.g. pasted
// text). The content is appended to textBuilder wrapped in an XML tag for context.
func (a *App) processInlineAttachment(att messages.Attachment, textBuilder *strings.Builder) {
	textBuilder.WriteString("\n\n")
	fmt.Fprintf(textBuilder, "<attached_file path=%q>\n%s\n</attached_file>", att.Name, att.Content)
}

// AttachedFiles returns the current session's attached file paths, the same
// inventory DropAttachedFile resolves against. Backs /drop argument
// completion; nil when there is no active session. Attachments are
// in-memory client-side session state, so this works on remote runtimes too.
func (a *App) AttachedFiles() []string {
	sess := a.Session()
	if sess == nil {
		return nil
	}
	return sess.AttachedFilesSnapshot()
}

// DropAttachedFile removes a file from the current session's attached files
// and returns the absolute path that was dropped. The path is resolved
// against the session's attachment list: exact match first, then the
// absolute form of a relative path, then a unique base-name match. Dropping
// stops the file from being propagated to future sub-agent delegations and
// skill prompts; content already inlined in past messages is unaffected.
//
// Attached files are in-memory session state (recording them never touches
// the store either), so the store sync afterwards is best-effort: it only
// refreshes stores that snapshot the attachment list and a failure does not
// undo the drop.
func (a *App) DropAttachedFile(ctx context.Context, path string) (string, error) {
	sess := a.Session()
	if sess == nil {
		return "", errors.New("no active session")
	}
	resolved, err := resolveAttachedFile(sess.AttachedFilesSnapshot(), path)
	if err != nil {
		return "", err
	}
	if !sess.RemoveAttachedFile(resolved) {
		return "", fmt.Errorf("file is not attached to this session: %s", resolved)
	}
	if store := a.runtime.SessionStore(); store != nil {
		if err := session.UpdateTurnMetadata(ctx, store, sess, false); err != nil {
			slog.WarnContext(ctx, "Failed to sync session store after dropping attachment", "session_id", sess.ID, "path", resolved, "error", err)
		}
	}
	return resolved, nil
}

// resolveAttachedFile maps user input to one recorded attachment path.
func resolveAttachedFile(attached []string, path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("no file specified")
	}
	if len(attached) == 0 {
		return "", errors.New("no files are attached to this session")
	}
	if slices.Contains(attached, path) {
		return path, nil
	}
	if abs, err := filepath.Abs(path); err == nil && slices.Contains(attached, abs) {
		return abs, nil
	}
	var matches []string
	for _, candidate := range attached {
		if filepath.Base(candidate) == path {
			matches = append(matches, candidate)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return "", fmt.Errorf("file is not attached to this session: %s", path)
	default:
		return "", fmt.Errorf("%q matches %d attached files, use the full path", path, len(matches))
	}
}
