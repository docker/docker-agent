package agui

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"

	"github.com/docker/docker-agent/pkg/elicitationform"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tools"
)

const (
	interruptReasonInputRequired = "input_required"

	elicitationModeForm = "form"
	elicitationModeURL  = "url"

	// maxQueuedElicitations bounds the requests a run holds before it parks.
	maxQueuedElicitations = 16
)

var elicitationActions = []string{string(tools.ElicitationActionAccept), string(tools.ElicitationActionDecline)}

// pendingElicitation is an elicitation of a run's own session, raised as an
// input_required interrupt.
type pendingElicitation struct {
	interruptID string
	request     *runtime.ElicitationRequestEvent
	mode        string
	// form is the requested schema, in form mode.
	form *elicitationform.Form
}

func (e *pendingElicitation) interrupt(expiresAt time.Time) types.Interrupt {
	properties := map[string]any{
		"action": map[string]any{"type": "string", "enum": elicitationActions},
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           properties,
		"required":             []string{"action"},
		"additionalProperties": false,
	}
	metadata := types.Metadata{"mode": e.mode}
	switch e.mode {
	case elicitationModeForm:
		properties["content"] = e.form.Schema
		// Content answers the form: a decline carries none, an accept the
		// fields the form requires.
		rules := []any{whenAction(tools.ElicitationActionDecline, map[string]any{"not": map[string]any{"required": []string{"content"}}})}
		if required, _ := e.form.Schema["required"].([]any); len(required) > 0 {
			rules = append(rules, whenAction(tools.ElicitationActionAccept, map[string]any{"required": []string{"content"}}))
		}
		schema["allOf"] = rules
	case elicitationModeURL:
		metadata["url"] = e.request.URL
	}
	return types.Interrupt{
		ID:             e.interruptID,
		Reason:         interruptReasonInputRequired,
		Message:        e.request.Message,
		ResponseSchema: schema,
		ExpiresAt:      expiresAt.UTC().Format(time.RFC3339),
		Metadata:       metadata,
	}
}

func whenAction(action tools.ElicitationAction, then map[string]any) map[string]any {
	return map[string]any{
		"if":   map[string]any{"properties": map[string]any{"action": map[string]any{"const": string(action)}}},
		"then": then,
	}
}

// check validates the answer to the elicitation, as advertised by its
// responseSchema.
func (e *pendingElicitation) check(answer *elicitationAnswer) error {
	if answer == nil {
		return badResume(fmt.Sprintf("resume: interrupt %s expects an elicitation answer: {action, content}", e.interruptID))
	}
	if answer.content == nil {
		if answer.action != string(tools.ElicitationActionAccept) || e.mode != elicitationModeForm {
			return nil
		}
		if err := e.form.Validate(map[string]any{}); err != nil {
			return badResume(fmt.Sprintf("resume: interrupt %s expects content on %q: %v", e.interruptID, tools.ElicitationActionAccept, err))
		}
		return nil
	}
	if answer.action != string(tools.ElicitationActionAccept) || e.mode != elicitationModeForm {
		return badResume(fmt.Sprintf("resume: interrupt %s takes content only with action %q on a form", e.interruptID, tools.ElicitationActionAccept))
	}
	if err := e.form.Validate(answer.content); err != nil {
		return badResume(fmt.Sprintf("resume: content does not match the form of interrupt %s: %v", e.interruptID, err))
	}
	return nil
}

// result maps the answer to the elicitation onto the MCP result.
func (e *pendingElicitation) result(entry resumeEntry) (tools.ElicitationAction, map[string]any) {
	switch {
	case entry.cancelled:
		return tools.ElicitationActionCancel, nil
	case entry.elicitation.action == string(tools.ElicitationActionDecline):
		return tools.ElicitationActionDecline, nil
	case e.mode == elicitationModeURL:
		return tools.ElicitationActionAccept, nil
	case entry.elicitation.content == nil:
		return tools.ElicitationActionAccept, map[string]any{}
	default:
		return tools.ElicitationActionAccept, entry.elicitation.content
	}
}

// newPendingElicitation returns the interrupt for a request the client may
// answer, or nil: forms asking for credentials, OAuth flows and unsafe URLs
// are declined, as over ACP.
func newPendingElicitation(ev *runtime.ElicitationRequestEvent) *pendingElicitation {
	if ev.Message == "" || len(ev.Message)+len(ev.URL) > elicitationform.MaxBytes || elicitationform.OAuthFlow(ev.Meta) {
		return nil
	}
	mode := ev.Mode
	if mode == "" {
		mode = elicitationModeForm
		if ev.URL != "" || ev.ServerElicitationID != "" {
			mode = elicitationModeURL
		}
	}
	p := &pendingElicitation{interruptID: "interrupt-" + uuid.NewV4().String(), request: ev, mode: mode}
	switch mode {
	case elicitationModeForm:
		if elicitationform.CredentialField(ev.Message) || elicitationform.SensitiveLabels(ev.Meta) {
			return nil
		}
		form, err := elicitationform.Parse(ev.Schema)
		if err != nil {
			return nil
		}
		p.form = form
	case elicitationModeURL:
		if !elicitationform.ValidURL(ev.URL) {
			return nil
		}
	default:
		return nil
	}
	return p
}

// elicitations holds the elicitations of a run until it parks on them. The
// runtime delivers them through its sink, exactly once, and waits for an
// answer: every request is queued or declined.
type elicitations struct {
	mu      sync.Mutex
	closed  bool
	pending []*pendingElicitation
	// ready signals a queued request.
	ready chan struct{}
}

func newElicitations() *elicitations {
	return &elicitations{ready: make(chan struct{}, 1)}
}

// add queues e. It returns false once the run has ended or the queue is full.
func (q *elicitations) add(e *pendingElicitation) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || len(q.pending) >= maxQueuedElicitations {
		return false
	}
	q.pending = append(q.pending, e)
	select {
	case q.ready <- struct{}{}:
	default:
	}
	return true
}

// take returns the queued requests.
func (q *elicitations) take() []*pendingElicitation {
	q.mu.Lock()
	defer q.mu.Unlock()
	pending := q.pending
	q.pending = nil
	return pending
}

// close refuses new requests and returns those still queued.
func (q *elicitations) close() []*pendingElicitation {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	pending := q.pending
	q.pending = nil
	return pending
}

// onElicitation is the elicitation sink of run. Only the thread's own session
// can raise an interrupt: sub-agents and background agents are declined.
func (s *server) onElicitation(run *liveRun) func(runtime.Event) {
	return func(event runtime.Event) {
		ev, ok := event.(*runtime.ElicitationRequestEvent)
		if !ok {
			return
		}
		if s.approvals.elicitation && ev.SessionID == run.sess.ID {
			if p := newPendingElicitation(ev); p != nil && run.elicitations.add(p) {
				return
			}
		}
		declineElicitation(run, ev)
	}
}

// endElicitations declines the requests run will never raise.
func endElicitations(run *liveRun) {
	for _, p := range run.elicitations.close() {
		declineElicitation(run, p.request)
	}
}

func declineElicitation(run *liveRun, ev *runtime.ElicitationRequestEvent) {
	answerElicitation(run, ev, tools.ElicitationActionDecline, nil)
}

func answerElicitation(run *liveRun, ev *runtime.ElicitationRequestEvent, action tools.ElicitationAction, content map[string]any) {
	ctx := context.WithoutCancel(run.ctx)
	// The content is user data: never logged.
	if err := run.rt.ResumeElicitation(ctx, action, content, ev.ElicitationID); err != nil {
		// The request is gone: its tool was canceled.
		slog.DebugContext(ctx, "Failed to answer an elicitation", "session_id", run.sess.ID, "action", action, "error", err)
	}
}

// elicitationAnswer is a decoded elicitation payload: {action, content}.
type elicitationAnswer struct {
	action  string
	content map[string]any
}

// decodeElicitationAnswer reads an elicitation payload; unknown fields are
// rejected. The content is checked against the form of the interrupt.
func decodeElicitationAnswer(fields map[string]any) (*elicitationAnswer, error) {
	answer := &elicitationAnswer{}
	for key, value := range fields {
		switch key {
		case "action":
			text, ok := value.(string)
			if !ok {
				return nil, errors.New("action must be a string")
			}
			answer.action = text
		case "content":
			content, ok := value.(map[string]any)
			if !ok {
				return nil, errors.New("content must be an object")
			}
			answer.content = content
		default:
			return nil, fmt.Errorf("unknown field %q", key)
		}
	}
	if !slices.Contains(elicitationActions, answer.action) {
		return nil, fmt.Errorf("action must be one of [%s]", strings.Join(elicitationActions, ", "))
	}
	return answer, nil
}
