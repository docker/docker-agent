package chat

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/artifacts"
	"github.com/docker/docker-agent/pkg/session"
	tuiimage "github.com/docker/docker-agent/pkg/tui/image"
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/types"
)

// Generated media rendering.
//
// The run loop materializes model-generated images into the owning
// session's workspace and persists manifest-gated references (see
// materializeGeneratedMedia in pkg/runtime/loop.go). This file renders
// those references: a sanitized "unavailable" placeholder is attached
// synchronously, and the actual bytes + validated canonical path are
// resolved through the runtime's generated-file resolver capability inside
// a tea.Cmd — never synchronously in Update — then swapped in by ID via
// messages.Model.UpdateAssistantMedia. Runtimes without the capability
// (e.g. remote) render nothing, as before.

// mediaTracker extracts and deduplicates generated-image placeholders across
// live turns and restored sessions. Its zero value is ready for use.
type mediaTracker struct {
	keys map[string]uint64
}

// generatedMediaIDs issues process-unique placeholder IDs, so a resolution
// result can never match a placeholder from another page or an earlier
// session load.
var generatedMediaIDs atomic.Uint64

// generatedMediaRequest pairs one pending placeholder with the reference
// the resolver needs.
type generatedMediaRequest struct {
	id       uint64
	ref      artifacts.GeneratedFileRef
	name     string
	mimeType string
}

// generatedMediaResolvedMsg delivers asynchronously resolved media items
// back to the page, which applies them by ID.
type generatedMediaResolvedMsg struct {
	media []types.AssistantMedia
}

// handleMessageAdded surfaces model-generated media in the turn it was
// produced: the run loop announces the persisted assistant message via
// MessageAddedEvent; without this handler the file sits in the workspace
// with nothing visible in the chat.
func (p *chatPage) handleMessageAdded(msg *runtime.MessageAddedEvent) tea.Cmd {
	if msg.Message == nil {
		// The payload is process-local (json:"-"): events decoded from a
		// remote runtime carry only IDs. Nothing to resolve or render.
		return nil
	}
	if p.stream.isCancelled() || msg.Message.Message.Role != chat.MessageRoleAssistant {
		return nil
	}
	if msg.Message.Implicit {
		return nil
	}
	sessionID := p.contentSession(msg.SessionID)
	identity := p.stream.resolveContent(sessionID, msg.StreamID, msg.Message.Message.MessageID)
	if msg.Message.Message.Content != "" {
		defer p.stream.finishReply(sessionID, msg.StreamID)
	}
	agentName := msg.Message.AgentName
	if agentName == "" {
		agentName = msg.AgentName
	}
	var placeholders []types.AssistantMedia
	var requests []generatedMediaRequest
	if p.app.CanResolveGeneratedFiles() {
		placeholders, requests = p.media.extract(identity.SessionID, identity.MessageID, msg.Message.Message.MultiContent)
		p.messages.AdoptAssistantMediaIdentity(identity.SessionID, identity.MessageID, agentName, placeholders)
	}
	content := chat.VisibleAssistantContent(msg.Message.Message.Content)
	var contentCmd tea.Cmd
	if content != "" {
		contentCmd = p.messages.ReconcileAssistantContent(identity.SessionID, identity.MessageID, agentName, content)
		p.hasReceivedAssistantContent = true
		p.setPendingResponse(false)
	}
	if !p.app.CanResolveGeneratedFiles() {
		return contentCmd
	}
	if len(placeholders) == 0 {
		return contentCmd
	}
	p.trackContentSession(msg.SessionID)
	p.hasReceivedAssistantContent = true
	p.setPendingResponse(false)
	return tea.Batch(
		contentCmd,
		p.sidebar.SetAgentActivity(agentName),
		p.messages.AppendAssistantMediaContent(identity.SessionID, identity.MessageID, agentName, placeholders),
		p.resolveGeneratedMediaCmd(requests),
	)
}

// collectRestoredGeneratedMedia extracts the generated media of every
// restored assistant message, keyed by its index in sess.Messages, for
// messages.Model.LoadFromSession, plus the resolution requests to run
// asynchronously. Nil when the runtime cannot resolve generated files.
func (p *chatPage) collectRestoredGeneratedMedia(sess *session.Session) (map[int][]types.AssistantMedia, []generatedMediaRequest) {
	if !p.app.CanResolveGeneratedFiles() {
		return nil, nil
	}
	return p.media.collectRestored(sess)
}

func (m *mediaTracker) collectRestored(sess *session.Session) (map[int][]types.AssistantMedia, []generatedMediaRequest) {
	if sess == nil {
		return nil, nil
	}
	var restored map[int][]types.AssistantMedia
	var requests []generatedMediaRequest
	for pos, item := range sess.Messages {
		if !item.IsMessage() || item.Message.Implicit || item.Message.Message.Role != chat.MessageRoleAssistant {
			continue
		}
		placeholders, reqs := m.extract(sess.ID, item.Message.Message.MessageID, item.Message.Message.MultiContent)
		if len(placeholders) == 0 {
			continue
		}
		if restored == nil {
			restored = make(map[int][]types.AssistantMedia)
		}
		restored[pos] = placeholders
		requests = append(requests, reqs...)
	}
	return restored, requests
}

// extract extracts the generated images from an assistant message's parts:
// document parts carrying an owner-qualified generated-file reference and an
// image MIME type. Every extracted item starts as a sanitized "unavailable"
// placeholder; items whose root kind the resolver supports additionally get a
// resolution request. References with an unknown (empty) root kind stay
// unavailable by design. User attachments (inline sources) and ownerless
// references are not extracted.
func (m *mediaTracker) extract(sessionID, messageID string, parts []chat.MessagePart) ([]types.AssistantMedia, []generatedMediaRequest) {
	var media []types.AssistantMedia
	var requests []generatedMediaRequest
	for _, part := range parts {
		doc := part.Document
		if part.Type != chat.MessagePartTypeDocument || doc == nil {
			continue
		}
		src := doc.Source
		if src.ArtifactPath == "" || src.ArtifactOwnerSessionID == "" {
			continue
		}
		if !chat.IsImageMimeType(doc.MimeType) {
			continue
		}

		name := chat.SanitizeDisplayName(doc.Name)
		if name == "" {
			name = "generated media"
		}
		keyMessageID := messageID
		if strings.HasPrefix(messageID, "legacy:") {
			keyMessageID = ""
		}
		key := fmt.Sprintf("%q:%q:%q:%q:%q:%q:%q", sessionID, keyMessageID, src.ArtifactOwnerSessionID, src.ArtifactRoot, src.ArtifactPath, doc.MimeType, name)
		if m.keys == nil {
			m.keys = make(map[string]uint64)
		}
		id, seen := m.keys[key]
		if !seen {
			if src.ArtifactRoot == chat.ArtifactRootWorkspace {
				id = generatedMediaIDs.Add(1)
			}
			m.keys[key] = id
		}
		item := types.AssistantMedia{ID: id, Key: key, Fallback: fmt.Sprintf("Generated image %q is unavailable.", name)}
		if src.ArtifactRoot == chat.ArtifactRootWorkspace && !seen {
			requests = append(requests, generatedMediaRequest{
				id: item.ID,
				ref: artifacts.GeneratedFileRef{
					OwnerSessionID: src.ArtifactOwnerSessionID,
					Root:           src.ArtifactRoot,
					Path:           src.ArtifactPath,
				},
				name:     name,
				mimeType: doc.MimeType,
			})
		}
		media = append(media, item)
	}
	return media, requests
}

// resolveGeneratedMediaCmd resolves the requested items on a background
// goroutine and routes the results back to this page (its tab may be
// hidden — or another tab active — by the time they arrive). The command
// runs as tab-local work even while the page is hidden.
func (p *chatPage) resolveGeneratedMediaCmd(requests []generatedMediaRequest) tea.Cmd {
	if len(requests) == 0 {
		return nil
	}
	application, ctx, routingID := p.app, p.ctx(), p.routingID
	cmd := func() tea.Msg {
		media := make([]types.AssistantMedia, 0, len(requests))
		for _, req := range requests {
			media = append(media, resolveGeneratedImage(ctx, application, req))
		}
		var inner tea.Msg = generatedMediaResolvedMsg{media: media}
		if routingID == "" {
			return inner
		}
		return msgtypes.RoutedMsg{SessionID: routingID, Inner: inner}
	}
	return p.tabLocal(cmd)
}

// resolveGeneratedImage resolves one generated image through the runtime's
// manifest-gated resolver and prepares it for terminal rendering. Every
// returned item carries a Fallback built exclusively from safe display
// data — the sanitized name and, when resolution validated it, the
// canonical workspace path. Raw resolver errors, references, and owner
// session IDs never reach the fallback; they go to the debug log only.
func resolveGeneratedImage(ctx context.Context, application *app.App, req generatedMediaRequest) types.AssistantMedia {
	fallback := fmt.Sprintf("Generated image %q is unavailable.", req.name)
	resolved, err := application.ResolveGeneratedFile(ctx, req.ref)
	if err != nil {
		slog.DebugContext(ctx, "Generated file could not be resolved for display", "name", req.name, "error", err)
		return types.AssistantMedia{ID: req.id, Fallback: fallback}
	}
	if resolved.Path != "" && displaySafePath(resolved.Path) {
		fallback = fmt.Sprintf("Generated image %q saved to: %s", req.name, resolved.Path)
	}
	inline, decoded := tuiimage.FromBytes(req.name, req.mimeType, resolved.Data)
	if !decoded {
		slog.DebugContext(ctx, "Generated file could not be decoded for display", "name", req.name)
		return types.AssistantMedia{ID: req.id, Fallback: fallback}
	}
	return types.AssistantMedia{ID: req.id, Image: &inline, Fallback: fallback}
}

// displaySafePath reports whether path can be shown verbatim in the chat:
// the canonical path comes from our own validated resolver, but a filename
// containing control characters must still never reach the terminal.
func displaySafePath(path string) bool {
	return !strings.ContainsFunc(path, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	})
}
