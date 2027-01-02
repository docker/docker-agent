package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/eventmerge"
	"github.com/docker/docker-agent/pkg/tools/mcp"
)

func (s *Server) runAgent(c echo.Context) error {
	sessionID := c.Param("id")
	agentFilename := c.Param("agent")
	// agent_name may be empty when the route /api/sessions/:id/agent/:agent
	// is used. In that case, the session manager resolves the team's default
	// agent (one explicitly named "root" if it exists, otherwise the first
	// agent declared).
	currentAgent := c.Param("agent_name")

	slog.Debug("Running agent", "agent_filename", agentFilename, "session_id", sessionID, "current_agent", currentAgent)

	var req api.RunAgentRequest
	if err := json.NewDecoder(c.Request().Body).Decode(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}

	apps := s.sm.mcpApps && c.Request().Header.Get("X-MCP-Apps") == "1"
	runEvents, err := s.sm.runSession(c.Request().Context(), sessionID, agentFilename, currentAgent, req.Messages, req.Model, apps)
	if err != nil {
		if errors.Is(err, ErrSessionBusy) {
			return echo.NewHTTPError(http.StatusConflict, err.Error())
		}
		if errors.Is(err, ErrModelSwitchingNotSupported) {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, err.Error())
		}
		return agentSourceHTTPError("failed to run session", err)
	}
	return streamEvents(c, eventmerge.Coalesce(c.Request().Context(), runEvents, s.sm.streamCoalesceWindow))
}

func streamEvents(c echo.Context, streamChan <-chan runtime.Event) error {
	c.Response().Header().Set("Content-Type", "text/event-stream")
	c.Response().Header().Set("Cache-Control", "no-cache")
	c.Response().Header().Set("Connection", "keep-alive")
	c.Response().WriteHeader(http.StatusOK)
	for {
		select {
		case event, ok := <-streamChan:
			if !ok {
				return nil
			}
			data, err := json.Marshal(event)
			if err != nil {
				return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("failed to marshal event: %v", err))
			}
			if _, err := fmt.Fprintf(c.Response(), "data: %s\n\n", data); err != nil {
				return err
			}
			c.Response().Flush()
		case <-c.Request().Context().Done():
			slog.DebugContext(c.Request().Context(), "Client disconnected from stream", "session_id", c.Param("id"))
			return nil
		}
	}
}

func (s *Server) resumeSession(c echo.Context) error {
	var req api.ResumeSessionRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}

	if err := s.sm.ResumeSession(c.Request().Context(), c.Param("id"), req.Confirmation, req.Reason, req.ToolName); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("failed to resume session: %v", err))
	}

	return c.JSON(http.StatusOK, map[string]string{"message": "session resumed"})
}

func (s *Server) elicitation(c echo.Context) error {
	sessionID := c.Param("id")
	req, err := decodeResumeElicitationRequest(c.Request().Body)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}

	if err := s.sm.ResumeElicitation(c.Request().Context(), sessionID, req.Action, req.Content, req.ElicitationID); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("failed to resume elicitation: %v", err))
	}

	return c.JSON(http.StatusOK, nil)
}

// decodeResumeElicitationRequest decodes ResumeElicitationRequest while
// rejecting duplicate "content" or "content.iss" JSON members before
// json.Unmarshal collapses repeated object keys to the last value.
func decodeResumeElicitationRequest(r io.Reader) (api.ResumeElicitationRequest, error) {
	body, err := io.ReadAll(r)
	if err != nil {
		return api.ResumeElicitationRequest{}, err
	}
	if err := validateElicitationJSON(body); err != nil {
		return api.ResumeElicitationRequest{}, err
	}
	var req api.ResumeElicitationRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return api.ResumeElicitationRequest{}, err
	}
	return req, nil
}

func validateElicitationJSON(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil
	}
	seenContent := false
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := keyTok.(string)
		if !ok {
			return errors.New("expected JSON object key")
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		if strings.EqualFold(key, "content") {
			if seenContent {
				return errors.New("duplicate content field in elicitation request")
			}
			seenContent = true
			if err := rejectDuplicateJSONObjectKey(raw, "iss"); err != nil {
				return err
			}
		}
	}
	_, err = dec.Token()
	return err
}

func rejectDuplicateJSONObjectKey(raw []byte, targetKey string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil
	}
	seen := false
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := keyTok.(string)
		if !ok {
			return errors.New("expected JSON object key")
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return err
		}
		if key == targetKey {
			if seen {
				return fmt.Errorf("duplicate %s field in elicitation content", targetKey)
			}
			seen = true
		}
	}
	_, err = dec.Token()
	return err
}

// mcpOAuthCallback is the out-of-band entry point used by embedders
// that receive an OAuth deeplink (e.g. a system-wide URL-scheme handler
// or an OS-integrated launcher) and want to forward the resulting
// {code, state} to docker-agent without going through the session-keyed
// ResumeElicitation path.
//
// The state value is opaque, high-entropy and was generated in-process by
// docker-agent's unmanaged OAuth flow (see GenerateState in
// pkg/tools/mcp). Looking it up in the pending-oauth registry IS the
// per-request authorization: docker-agent only accepts callbacks for
// states it is currently awaiting. An unknown state returns 404 (which
// is the expected outcome for replays and any state value the agent did
// not itself generate).
//
// Threat model:
//
//   - The registry is the primary defence. State values are >=128-bit
//     opaque tokens from GenerateState; an attacker that has not
//     observed a live state cannot brute-force one in a useful window.
//   - State values DO appear in transit: in the elicitation Meta on the
//     session SSE stream (visible only to the connected client), and in
//     the authorize URL the user opens (visible to the user's browser
//     and the authorization server). They are also written to debug
//     logs when --debug is on.
//   - If an attacker DOES observe a live state (e.g. via leaked debug
//     logs or a compromised host), they could POST here with an
//     attacker-controlled code; the resulting token would be bound to
//     the attacker's account, not the user's. Setting --auth-token
//     blocks this regardless of state leakage, because the route then
//     also requires bearer auth.
//   - Operators running docker-agent on a network-reachable interface
//     must configure --auth-token. Defaults to localhost-only via the
//     existing socket binding when not overridden.
//
// The handler never blocks: it hands the callback to the buffered
// channel of the waiting flow and returns immediately. The token
// exchange and storage happen inside that flow's goroutine, which then
// emits the existing authorization_event on the session SSE stream.
func (s *Server) mcpOAuthCallback(c echo.Context) error {
	q, err := url.ParseQuery(c.Request().URL.RawQuery)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid query string")
	}
	state := q.Get("state")
	if state == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "missing state query parameter")
	}
	code := q.Get("code")
	errStr := q.Get("error")
	errDesc := q.Get("error_description")
	if code == "" && errStr == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "missing both code and error query parameters")
	}
	issValues, hasIss := q["iss"]
	if hasIss && len(issValues) != 1 {
		return echo.NewHTTPError(http.StatusBadRequest, "multiple iss query parameters")
	}
	var iss string
	if hasIss {
		iss = issValues[0]
	}

	deliver := s.deliverOAuthCallback
	if deliver == nil {
		deliver = mcp.DeliverPendingOAuthCallback
	}
	err = deliver(state, mcp.PendingOAuthCallback{
		Code:      code,
		Error:     errStr,
		ErrDesc:   errDesc,
		Issuer:    iss,
		HasIssuer: hasIss,
	})
	if errors.Is(err, mcp.ErrPendingOAuthNoWaiter) {
		return echo.NewHTTPError(http.StatusNotFound, "no pending OAuth flow for the given state")
	}
	if err != nil {
		slog.WarnContext(c.Request().Context(), "Failed to deliver pending oauth callback", "error", err)
		return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("failed to deliver pending oauth callback: %v", err))
	}
	return c.JSON(http.StatusOK, nil)
}

func (s *Server) steerSession(c echo.Context) error {
	sessionID := c.Param("id")
	var req api.SteerSessionRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}

	if len(req.Messages) == 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "at least one message is required")
	}

	if err := s.sm.SteerSession(c.Request().Context(), sessionID, req.Messages); err != nil {
		if errors.Is(err, runtime.ErrSteerQueueFull) {
			c.Response().Header().Set("Retry-After", "1")
			return echo.NewHTTPError(http.StatusTooManyRequests, "steer queue full")
		}
		return echo.NewHTTPError(http.StatusConflict, fmt.Sprintf("failed to steer session: %v", err))
	}

	return c.JSON(http.StatusAccepted, map[string]string{"status": "queued"})
}

// defaultEventsHeartbeatInterval is the default for [Server.heartbeatInterval].
const defaultEventsHeartbeatInterval = 15 * time.Second

// sessionEvents streams events for a session as Server-Sent Events. The
// stream lasts until the client disconnects or the session ends.
//
// Each delivered event carries its monotonic sequence number in the SSE
// "id:" field. A client that reconnects may resume from where it left off by
// supplying the last sequence number it saw, either as the standard
// Last-Event-ID request header (sent automatically by EventSource clients) or
// as a ?since=<seq> query parameter. Buffered events newer than that point are
// replayed before live tailing resumes. If the resume point has already been
// evicted from the buffer, a {"type":"gap"} event is sent first so the client
// knows to re-snapshot (GET /api/sessions/:id/snapshot) before continuing.
//
// End-of-session contract: when the session ends (the agent process exits or
// the session is deleted) a terminal {"type":"session_exited"} event is sent
// and the stream closes. A client that receives session_exited should stop. A
// stream that closes WITHOUT a session_exited event indicates a transport
// drop; the client should reconnect with its last id to replay and continue.
//
// Liveness contract: while connected, the stream emits an SSE comment
// (": ping") every [Server.heartbeatInterval] even when the session is quiet.
// A client that has seen at least one heartbeat can treat a prolonged silence
// as a hung transport and reconnect, instead of waiting forever on a
// connection that will never fail a read (e.g. across a paused VM).
func (s *Server) sessionEvents(c echo.Context) error {
	if !s.sm.HasEventSource(c.Param("id")) {
		return echo.NewHTTPError(http.StatusNotFound, "no event source for session")
	}

	since := parseSinceParam(c)

	c.Response().Header().Set("Content-Type", "text/event-stream")
	c.Response().Header().Set("Cache-Control", "no-cache")
	c.Response().Header().Set("Connection", "keep-alive")
	c.Response().WriteHeader(http.StatusOK)
	c.Response().Flush()

	// Event writes and heartbeat writes come from different goroutines;
	// interleaved partial frames would corrupt the stream, so serialize them.
	var writeMu sync.Mutex

	heartbeatCtx, stopHeartbeat := context.WithCancel(c.Request().Context())
	heartbeatDone := make(chan struct{})
	defer func() {
		stopHeartbeat()
		<-heartbeatDone
	}()
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(s.heartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-ticker.C:
				writeMu.Lock()
				fmt.Fprint(c.Response(), ": ping\n\n")
				c.Response().Flush()
				writeMu.Unlock()
			}
		}
	}()

	s.sm.StreamEvents(c.Request().Context(), c.Param("id"), since, func(seq uint64, event any) {
		data, err := json.Marshal(event)
		if err != nil {
			return
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		// seq 0 marks a per-connection control event (e.g. gap) that is not
		// part of the sequenced stream, so it carries no id.
		if seq > 0 {
			fmt.Fprintf(c.Response(), "id: %d\n", seq)
		}
		fmt.Fprintf(c.Response(), "data: %s\n\n", data)
		c.Response().Flush()
	})
	return nil
}

// parseSinceParam resolves the resume point for an /events stream from the
// ?since=<seq> query parameter, falling back to the Last-Event-ID header that
// SSE clients replay automatically on reconnect. Returns nil when neither is
// present or parseable, meaning "replay the current buffer, then tail".
func parseSinceParam(c echo.Context) *uint64 {
	raw := c.QueryParam("since")
	if raw == "" {
		raw = c.Request().Header.Get("Last-Event-ID")
	}
	if raw == "" {
		return nil
	}
	seq, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return nil
	}
	return &seq
}

func (s *Server) followUpSession(c echo.Context) error {
	sessionID := c.Param("id")
	var req api.SteerSessionRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}

	if len(req.Messages) == 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "at least one message is required")
	}

	// An optional Idempotency-Key makes the request safe to retry: a repeat
	// with the same key for this session is acknowledged without delivering
	// the follow-up twice.
	idempotencyKey := c.Request().Header.Get("Idempotency-Key")

	streaming, duplicate, err := s.sm.FollowUpSession(c.Request().Context(), sessionID, req.Messages, idempotencyKey)
	if err != nil {
		if errors.Is(err, runtime.ErrFollowUpQueueFull) {
			c.Response().Header().Set("Retry-After", "1")
			return echo.NewHTTPError(http.StatusTooManyRequests, "follow-up queue full")
		}
		return echo.NewHTTPError(http.StatusConflict, fmt.Sprintf("failed to enqueue follow-up: %v", err))
	}

	status := "queued_streaming"
	switch {
	case duplicate:
		status = "duplicate"
	case !streaming:
		status = "queued_idle"
	}
	return c.JSON(http.StatusAccepted, api.FollowUpResponse{Status: status, Duplicate: duplicate})
}
