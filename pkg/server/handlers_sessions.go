package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/session"
)

func (s *Server) getSessions(c echo.Context) error {
	if c.QueryParam("active") == "true" {
		return c.JSON(http.StatusOK, s.sm.GetActiveSessions())
	}

	sessions, err := s.sm.GetSessions(c.Request().Context())
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("failed to get sessions: %v", err))
	}

	responses := make([]api.SessionsResponse, len(sessions))
	for i, sess := range sessions {
		// The in-memory store hands back live session pointers, so read the
		// mutable scalars through one locked snapshot each.
		title := sess.TitleSnapshot()
		inputTokens, outputTokens := sess.Usage()
		responses[i] = api.SessionsResponse{
			ID:           sess.ID,
			Title:        title,
			CreatedAt:    sess.CreatedAt.Format(time.RFC3339),
			NumMessages:  sess.AllMessageCount(),
			InputTokens:  inputTokens,
			OutputTokens: outputTokens,
			WorkingDir:   sess.WorkingDir,
		}
	}
	return c.JSON(http.StatusOK, responses)
}

func (s *Server) createSession(c echo.Context) error {
	var sessionTemplate session.Session
	if err := c.Bind(&sessionTemplate); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}

	sess, err := s.sm.CreateSession(c.Request().Context(), &sessionTemplate)
	if err != nil {
		if errors.Is(err, ErrInvalidWorkingDir) {
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		return agentSourceHTTPError("failed to create session", err)
	}

	return c.JSON(http.StatusOK, sess)
}

// forkSession creates a new session whose history is a deep copy of
// an existing session up to (but excluding) the Nth user message. The
// new session uses a fork-numbered title and starts with no runtime
// attached.
func (s *Server) forkSession(c echo.Context) error {
	var req api.ForkSessionRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}

	forked, err := s.sm.ForkSession(c.Request().Context(), c.Param("id"), req.UserMessageIndex)
	if err != nil {
		switch {
		case errors.Is(err, ErrForkOutOfRange),
			errors.Is(err, ErrForkInSubSession):
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("failed to fork session: %v", err))
	}

	return c.JSON(http.StatusOK, api.SessionResponse{
		ID:            forked.ID,
		Title:         forked.Title,
		CreatedAt:     forked.CreatedAt,
		Messages:      forked.GetAllMessages(),
		ToolsApproved: forked.ToolsApproved,
		SafetyPolicy:  forked.SafetyPolicy,
		InputTokens:   forked.InputTokens,
		OutputTokens:  forked.OutputTokens,
		WorkingDir:    forked.WorkingDir,
		Permissions:   forked.ClonePermissions(),
		Cost:          new(forked.TotalCost()),
		Unpriced:      forked.HasUnpricedUsage(),
	})
}

func (s *Server) getSession(c echo.Context) error {
	sess, err := s.sm.GetSession(c.Request().Context(), c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, fmt.Sprintf("session not found: %v", err))
	}

	title := sess.TitleSnapshot()
	inputTokens, outputTokens := sess.Usage()
	return c.JSON(http.StatusOK, api.SessionResponse{
		ID:            sess.ID,
		Title:         title,
		CreatedAt:     sess.CreatedAt,
		Messages:      sess.GetAllMessages(),
		ToolsApproved: sess.ToolsApproved,
		SafetyPolicy:  sess.SafetyPolicy,
		InputTokens:   inputTokens,
		OutputTokens:  outputTokens,
		WorkingDir:    sess.WorkingDir,
		Permissions:   sess.ClonePermissions(),
		Cost:          new(sess.TotalCost()),
		Unpriced:      sess.HasUnpricedUsage(),
	})
}

// getSessionStatus returns the session's current runtime state. With
// ?wait=<duration> it blocks until the session's runtime is attached (ready
// to accept follow-ups and produce events) before responding, so a client
// that just launched a run can wait for that exact session instead of polling.
func (s *Server) getSessionStatus(c echo.Context) error {
	if v := c.QueryParam("wait"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid wait: %v", err))
		}
		if !s.sm.WaitSessionAttached(c.Request().Context(), c.Param("id"), min(d, maxAPITimeout)) {
			return echo.NewHTTPError(http.StatusServiceUnavailable, "session not ready within timeout")
		}
	}

	status, err := s.sm.GetSessionStatus(c.Request().Context(), c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, fmt.Sprintf("session not found: %v", err))
	}
	return c.JSON(http.StatusOK, status)
}

// getSessionSnapshot returns the full state of a session in one response
// (stored fields + live runtime state + last event sequence number) so a
// client can rebuild its view and then tail /events?since=<last_event_seq>
// without missing any transition.
//
// An unknown session yields a 404 whose body carries
// [api.ErrCodeUnknownSession], so clients can tell "this server does not
// have that session" (wait or recreate) from a route-less 404 produced by a
// binary that predates this endpoint (upgrade/relaunch).
func (s *Server) getSessionSnapshot(c echo.Context) error {
	snapshot, err := s.sm.GetSessionSnapshot(c.Request().Context(), c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusNotFound, api.ErrorResponse{
			Code:    api.ErrCodeUnknownSession,
			Message: fmt.Sprintf("session not found: %v", err),
		})
	}
	return c.JSON(http.StatusOK, snapshot)
}

func (s *Server) toggleSessionYolo(c echo.Context) error {
	if err := s.sm.ToggleToolApproval(c.Request().Context(), c.Param("id")); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("failed to toggle session tool approval mode: %v", err))
	}
	return c.JSON(http.StatusOK, nil)
}

func (s *Server) updateSessionSafetyPolicy(c echo.Context) error {
	var req api.UpdateSessionSafetyPolicyRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}
	if err := s.sm.SetSessionSafetyPolicy(c.Request().Context(), c.Param("id"), req.SafetyPolicy); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	return c.JSON(http.StatusOK, map[string]string{"message": "session safety policy updated"})
}

func (s *Server) updateSessionPermissions(c echo.Context) error {
	sessionID := c.Param("id")
	var req api.UpdateSessionPermissionsRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}

	if err := s.sm.UpdateSessionPermissions(c.Request().Context(), sessionID, req.Permissions); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("failed to update session permissions: %v", err))
	}

	return c.JSON(http.StatusOK, map[string]string{"message": "session permissions updated"})
}

func (s *Server) updateSessionTitle(c echo.Context) error {
	sessionID := c.Param("id")
	var req api.UpdateSessionTitleRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}

	if strings.TrimSpace(req.Title) == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "title must not be blank")
	}
	titleState, err := s.sm.UpdateSessionTitleWithState(c.Request().Context(), sessionID, req.Title)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("failed to update session title: %v", err))
	}

	return c.JSON(http.StatusOK, api.UpdateSessionTitleResponse{
		ID:           sessionID,
		Title:        titleState.Title,
		TitleVersion: titleState.Version,
		TitleSource:  titleState.Source,
	})
}

func (s *Server) deleteSession(c echo.Context) error {
	sessionID := c.Param("id")

	timeout := 10 * time.Second
	if v := c.QueryParam("timeout"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid timeout: %v", err))
		}
		timeout = min(d, maxAPITimeout)
	}

	if err := s.sm.DeleteSession(c.Request().Context(), sessionID); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("failed to delete session: %v", err))
	}

	// When ?wait=true, block until the runtime's stream goroutine has
	// fully exited (the streaming mutex is released) or the timeout fires.
	if c.QueryParam("wait") == "true" {
		if err := s.sm.WaitStopped(c.Request().Context(), sessionID, timeout); err != nil {
			return c.JSON(http.StatusAccepted, map[string]string{"message": "session deleted, stop still in progress"})
		}
	}

	return c.JSON(http.StatusOK, map[string]string{"message": "session deleted"})
}

func (s *Server) setSessionStarred(c echo.Context) error {
	sessionID := c.Param("id")
	var req api.SetSessionStarredRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}

	if err := s.sm.SetSessionStarred(c.Request().Context(), sessionID, req.Starred); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("failed to set starred: %v", err))
	}

	return c.JSON(http.StatusOK, map[string]string{"status": "updated"})
}

// getSessionModels lists the models the user can pick from for the
// session's current agent. Returns 404 if the session has no active runtime
// (it must have been started at least once or be attached out-of-band)
// or 422 if the runtime does not support model switching.
func (s *Server) getSessionModels(c echo.Context) error {
	sessionID := c.Param("id")

	agentName, current, choices, err := s.sm.AvailableSessionModels(c.Request().Context(), sessionID)
	if err != nil {
		switch {
		case errors.Is(err, ErrModelSwitchingNotSupported):
			return echo.NewHTTPError(http.StatusUnprocessableEntity, err.Error())
		case errors.Is(err, ErrSessionNotRunning):
			return echo.NewHTTPError(http.StatusNotFound, err.Error())
		default:
			return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
		}
	}

	return c.JSON(http.StatusOK, modelcatalog.SessionModelsResponse{
		Agent:           agentName,
		CurrentModelRef: current,
		Models:          choices,
	})
}

func (s *Server) batchDeleteSessions(c echo.Context) error {
	var req api.BatchDeleteSessionsRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}

	if len(req.SessionIDs) == 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "session_ids cannot be empty")
	}

	deleted, failed := s.sm.BatchDeleteSessions(c.Request().Context(), req.SessionIDs)

	return c.JSON(http.StatusOK, api.BatchDeleteSessionsResponse{
		DeletedCount: deleted,
		FailedCount:  len(failed),
		FailedIDs:    failed,
	})
}

func (s *Server) batchExportSessions(c echo.Context) error {
	var req api.BatchExportSessionsRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}

	if len(req.SessionIDs) == 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "session_ids cannot be empty")
	}

	export, err := s.sm.BatchExportSessions(c.Request().Context(), req.SessionIDs)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("failed to export sessions: %v", err))
	}

	return c.JSON(http.StatusOK, export)
}

func (s *Server) getSessionRecoveryData(c echo.Context) error {
	sessionID := c.Param("id")
	data, err := s.sm.ExportSessionForRecovery(c.Request().Context(), sessionID)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("failed to export session: %v", err))
	}

	return c.JSON(http.StatusOK, data)
}

func (s *Server) getSessionQueueStatus(c echo.Context) error {
	queueStatus, ok := s.sm.sessionQueueStatus(c.Param("id"))
	if !ok {
		return echo.NewHTTPError(http.StatusNotFound, "session not found or not running")
	}

	resp := api.QueueDepthResponse{}
	resp.Steer.Depth = queueStatus.SteerDepth
	resp.Steer.Capacity = queueStatus.SteerCapacity
	resp.Followup.Depth = queueStatus.FollowupDepth
	resp.Followup.Capacity = queueStatus.FollowupCapacity

	return c.JSON(http.StatusOK, resp)
}
