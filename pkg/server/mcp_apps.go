package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

// WithMCPApps permits clients to opt in when starting a session's first run.
func WithMCPApps(enabled bool) SessionManagerOpt {
	return func(sm *SessionManager) { sm.mcpApps = enabled }
}

func (sm *SessionManager) appRuntime(id string) (*activeRuntimes, runtime.MCPApps, error) {
	rs, ok := sm.runtimeSessions.Load(id)
	if !ok || !rs.mcpApps || !sm.attachmentCoord().isActive(id, rs) {
		return nil, nil, tools.ErrMCPAppUnavailable
	}
	apps, ok := rs.runtime.(runtime.MCPApps)
	if !ok {
		return nil, nil, tools.ErrMCPAppUnavailable
	}
	return rs, apps, nil
}

func appError(err error) error {
	switch {
	case errors.Is(err, tools.ErrMCPAppUnavailable):
		return echo.NewHTTPError(http.StatusNotFound, err.Error())
	case errors.Is(err, tools.ErrConfirmationDenied):
		return echo.NewHTTPError(http.StatusForbidden, "tool unavailable to this app")
	case errors.Is(err, ErrSessionBusy), errors.Is(err, runtime.ErrMCPAppBusy):
		return echo.NewHTTPError(http.StatusConflict, ErrSessionBusy.Error())
	default:
		return echo.NewHTTPError(http.StatusBadGateway, "MCP app request failed")
	}
}

func (s *Server) readMCPApp(c echo.Context) error {
	rs, apps, err := s.sm.appRuntime(c.Param("id"))
	if err != nil {
		return appError(err)
	}
	var sess *session.Session
	rs.state.withMetadataRead(func() {
		sess = rs.session
	})
	result, err := apps.ReadMCPApp(c.Request().Context(), sess, c.Param("app_id"))
	if !s.sm.attachmentCoord().isActive(c.Param("id"), rs) {
		return appError(tools.ErrMCPAppUnavailable)
	}
	if err != nil {
		return appError(err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")
	return c.JSON(http.StatusOK, result)
}

func (s *Server) callMCPAppTool(c echo.Context) error {
	var req struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	dec := json.NewDecoder(c.Request().Body)
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "expected a tool name and optional arguments object")
	}
	id := c.Param("id")
	rs, apps, err := s.sm.appRuntime(id)
	if err != nil {
		return appError(err)
	}
	if !rs.state.tryAcquireStream() {
		return appError(ErrSessionBusy)
	}
	defer s.sm.attachmentCoord().releaseStream(id, rs)
	ctx, cancel := context.WithCancel(c.Request().Context())
	defer cancel()
	var (
		sess   *session.Session
		active bool
	)
	rs.state.withMetadataLock(func() func(*session.Session) {
		if !s.sm.attachmentCoord().isActive(id, rs) {
			return nil
		}
		active = true
		rs.cancel = cancel
		sess = rs.session
		return nil
	})
	if !active {
		return appError(tools.ErrMCPAppUnavailable)
	}
	stream, err := apps.CallMCPAppTool(ctx, sess, c.Param("app_id"), req.Name, req.Arguments)
	if err != nil {
		return appError(err)
	}
	defer func() {
		cancel()
		for range stream {
		}
	}()
	return streamEvents(c, stream)
}
