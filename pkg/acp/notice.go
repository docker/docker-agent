package acp

import (
	"context"
	"fmt"
	"strings"

	"github.com/coder/acp-go-sdk"

	"github.com/docker/docker-agent/pkg/runtime"
)

func (a *Agent) supportsNotices() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.clientNotices
}

func warningNoticeUpdate(message string) acp.SessionUpdate {
	notice := &acp.SessionUpdateNotice{
		SessionUpdate: "notice",
		Severity:      acp.NoticeSeverityWarning,
		Title:         "Warning",
	}
	if detail := strings.TrimSpace(message); detail != "" {
		notice.Description = new(detail)
	}
	return acp.SessionUpdate{Notice: notice}
}

func modelFallbackNoticeUpdate(e *runtime.ModelFallbackEvent) acp.SessionUpdate {
	var failed, fallback, reason string
	if e != nil {
		failed = strings.TrimSpace(e.FailedModel)
		fallback = strings.TrimSpace(e.FallbackModel)
		reason = strings.TrimSpace(e.Reason)
	}

	title := "Model fallback"
	if fallback != "" {
		title = "Falling back to " + fallback
	}

	var detail string
	switch {
	case failed != "" && fallback != "":
		detail = fmt.Sprintf("Model %s failed, falling back to %s", failed, fallback)
	case failed != "":
		detail = fmt.Sprintf("Model %s failed", failed)
	case fallback != "":
		detail = "Falling back to " + fallback
	}
	if reason != "" {
		if detail != "" {
			detail += fmt.Sprintf(" (%s)", reason)
		} else {
			detail = reason
		}
	}

	notice := &acp.SessionUpdateNotice{
		SessionUpdate: "notice",
		Severity:      acp.NoticeSeverityWarning,
		Title:         title,
	}
	if detail != "" {
		notice.Description = new(detail)
	}
	return acp.SessionUpdate{Notice: notice}
}

func (a *Agent) sendWarning(ctx context.Context, sessionID, message, legacyText string) error {
	if a.supportsNotices() {
		return a.sendUpdate(ctx, sessionID, warningNoticeUpdate(message))
	}
	return a.sendUpdate(ctx, sessionID, acp.UpdateAgentMessageText(legacyText))
}

func (a *Agent) sendModelFallback(ctx context.Context, sessionID string, e *runtime.ModelFallbackEvent) error {
	if a.supportsNotices() {
		return a.sendUpdate(ctx, sessionID, modelFallbackNoticeUpdate(e))
	}
	return a.sendUpdate(ctx, sessionID, acp.UpdateAgentMessageText(
		fmt.Sprintf("\nModel %s failed, falling back to %s (%s)\n", e.FailedModel, e.FallbackModel, e.Reason),
	))
}
