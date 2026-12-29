package acp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"uuid"

	"github.com/coder/acp-go-sdk"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
)

// Steering extension, wire-compatible with claude-agent-acp: clients discover
// it through initialize `_meta.steering.supported` and call `_session/steering`
// to add a message to the running turn instead of preempting it.
const (
	steeringMethod        = "_session/steering"
	steeringCapabilityKey = "steering"

	idleBehaviorPromptRequired = "promptRequired"
)

type steerOutcome string

const (
	steerInjected       steerOutcome = "injected"
	steerStartedNewTurn steerOutcome = "startedNewTurn"
	steerPromptRequired steerOutcome = "promptRequired"
)

type steerRequest struct {
	SessionID string             `json:"sessionId"`
	Prompt    []acp.ContentBlock `json:"prompt"`
	Meta      acp.Meta           `json:"_meta,omitempty"`
}

type steerResponse struct {
	Outcome steerOutcome `json:"outcome"`
	Reason  string       `json:"reason,omitempty"`
}

// turnSteering is guarded by Session.mu.
type turnSteering struct {
	// turn is the generation accepting steers; 0 when none does.
	turn uint64
	// live is set once the turn's prompt is in history. It holds the run
	// token then, so its run is the only reader of the runtime queue.
	live bool
	// queued steers are on the runtime queue; held ones wait, in order, for
	// the turn to go live or the queue to have room.
	queued []runtime.QueuedMessage
	held   []runtime.QueuedMessage
}

func parseSteerRequest(params json.RawMessage) (steerRequest, string, error) {
	var req steerRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return steerRequest{}, "", acp.NewInvalidParams(map[string]any{"error": err.Error()})
	}
	if req.SessionID == "" {
		return steerRequest{}, "", acp.NewInvalidParams(map[string]any{"error": "steer params require a non-empty sessionId"})
	}
	if len(req.Prompt) == 0 {
		return steerRequest{}, "", acp.NewInvalidParams(map[string]any{"error": "steer params require a non-empty prompt array"})
	}
	var idleBehavior string
	var steering map[string]any
	if err := req.Meta.Get("steering", &steering); err == nil {
		if raw, present := steering["idleBehavior"]; present {
			value, _ := raw.(string)
			if value != idleBehaviorPromptRequired {
				return steerRequest{}, "", acp.NewInvalidParams(map[string]any{"error": "unsupported steering idleBehavior"})
			}
			idleBehavior = value
		}
	}
	return req, idleBehavior, nil
}

// Steer handles `_session/steering`.
func (a *Agent) Steer(ctx context.Context, params json.RawMessage) (steerResponse, error) {
	req, idleBehavior, err := parseSteerRequest(params)
	if err != nil {
		return steerResponse{}, err
	}
	ctx, span := startACPRequest(ctx, steeringMethod, req.Meta)
	defer span.End()
	slog.DebugContext(ctx, "ACP Steer called", "session_id", req.SessionID)

	acpSess, err := a.promptSession(req.SessionID)
	if err != nil {
		return steerResponse{}, err
	}
	if isCommand(ctx, acpSess, req.Prompt) {
		return steerResponse{}, acp.NewInvalidParams(map[string]any{"error": "slash commands cannot be steered; send them with session/prompt"})
	}
	// Resolved outside the session lock: it may read client files.
	built := a.buildUserMessage(ctx, req.SessionID, req.Prompt)
	msg := runtime.QueuedMessage{ID: uuid.NewV4().String(), Content: built.Message.Content, MultiContent: built.Message.MultiContent}

	outcome, reservation, err := acpSess.steer(context.WithoutCancel(ctx), msg, idleBehavior != idleBehaviorPromptRequired)
	if err != nil {
		if errors.Is(err, errSessionClosed) {
			return steerResponse{}, sessionNotFound(req.SessionID)
		}
		return steerResponse{}, err
	}
	if reservation != nil {
		go a.runSteeredTurn(acpSess, reservation, msg)
	}
	if outcome == steerPromptRequired {
		return steerResponse{Outcome: outcome, Reason: "noRunningTurn"}, nil
	}
	return steerResponse{Outcome: outcome}, nil
}

// runSteeredTurn runs a turn no session/prompt waits for, with prompt as its
// prompt; its outcome reaches the client only through session updates.
func (a *Agent) runSteeredTurn(acpSess *Session, reservation *turnReservation, prompt runtime.QueuedMessage) {
	ctx := reservation.ctx
	turn, err := acpSess.admitTurn(reservation)
	if err != nil {
		slog.DebugContext(ctx, "Steered turn not admitted", "session_id", acpSess.id, "error", err)
		return
	}
	input := func(context.Context) (*session.Message, bool, error) {
		return session.UserMessage(prompt.Content, prompt.MultiContent...), false, nil
	}
	if _, err := a.runTurn(acpSess, turn, input); err != nil {
		slog.ErrorContext(ctx, "Steered turn failed", "session_id", acpSess.id, "error", err)
	}
}

// settleSteering hands the steers a finished turn's run left unread to a
// following turn; any other ending discards them.
func (a *Agent) settleSteering(acpSess *Session, turn *activeTurn, finished bool) {
	if next, prompt := acpSess.settleSteering(context.WithoutCancel(turn.ctx), turn.generation, finished); next != nil {
		go a.runSteeredTurn(acpSess, next, prompt)
	}
}

// steer adds msg to the steerable turn, or else reserves a turn with msg as
// its prompt that waits for any finishing one: a steer never cancels work.
func (s *Session) steer(ctx context.Context, msg runtime.QueuedMessage, mayStart bool) (steerOutcome, *turnReservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", nil, errSessionClosed
	}
	if s.steering.turn != 0 {
		s.steering.held = append(s.steering.held, msg)
		s.queueHeldLocked(ctx)
		return steerInjected, nil, nil
	}
	if !mayStart {
		return steerPromptRequired, nil, nil
	}
	reservation, err := s.reserveTurnLocked(ctx, false)
	if err != nil {
		return "", nil, err
	}
	return steerStartedNewTurn, reservation, nil
}

// startSteering queues the steers held while the turn's prompt was prepared,
// behind it, where the runtime's steering hooks see them.
func (s *Session) startSteering(ctx context.Context, generation uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steering.turn == generation {
		s.steering.live = true
		s.queueHeldLocked(ctx)
	}
}

func (s *Session) queueHeldSteers(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queueHeldLocked(ctx)
}

// queueHeldLocked moves held steers to the runtime queue while the turn is
// live and the queue has room. Called with s.mu held.
func (s *Session) queueHeldLocked(ctx context.Context) {
	for s.steering.live && len(s.steering.held) > 0 {
		msg := s.steering.held[0]
		if err := s.rt.Steer(ctx, msg); err != nil {
			return
		}
		s.steering.queued = append(s.steering.queued, msg)
		s.steering.held = s.steering.held[1:]
	}
}

// settleSteering reserves a following turn for the steers a finished turn
// left unread: the first is its prompt, the rest wait for it to go live.
func (s *Session) settleSteering(ctx context.Context, generation uint64, finished bool) (*turnReservation, runtime.QueuedMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steering.turn != generation {
		return nil, runtime.QueuedMessage{}
	}
	unread := s.endSteeringLocked(ctx)
	if !finished || len(unread) == 0 || s.closed {
		return nil, runtime.QueuedMessage{}
	}
	// In the same section as the withdrawal, so later steers join this turn.
	reservation, err := s.reserveTurnLocked(ctx, false)
	if err != nil {
		slog.WarnContext(ctx, "Steers dropped", "session_id", s.id, "error", err)
		return nil, runtime.QueuedMessage{}
	}
	s.steering.held = unread[1:]
	return reservation, unread[0]
}

// endSteeringLocked stops the turn accepting steers and returns, in order,
// those its run did not read. Called with s.mu held.
func (s *Session) endSteeringLocked(ctx context.Context) []runtime.QueuedMessage {
	var unread []runtime.QueuedMessage
	if canceler, ok := s.rt.(runtime.PendingMessageCanceler); ok {
		for _, msg := range s.steering.queued {
			// A cancelled turn still withdraws its steers.
			if canceler.CancelSteer(context.WithoutCancel(ctx), msg.ID) {
				unread = append(unread, msg)
			}
		}
	}
	unread = append(unread, s.steering.held...)
	s.steering = turnSteering{}
	return unread
}
