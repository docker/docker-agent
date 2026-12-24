package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tools"
)

// WithMCPApps permits clients to opt in when starting a session's first run.
func WithMCPApps(enabled bool) SessionManagerOpt {
	return func(sm *SessionManager) { sm.mcpApps = enabled }
}

func (sm *SessionManager) appRuntime(id string) (*activeRuntimes, runtime.MCPApps, error) {
	rs, ok := sm.runtimeSessions.Load(id)
	if !ok || !rs.mcpApps || !sm.runtimeActive(id, rs) {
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
	rs.modelSwitch.Lock()
	sess := rs.session
	rs.modelSwitch.Unlock()
	result, err := apps.ReadMCPApp(c.Request().Context(), sess, c.Param("app_id"))
	if !s.sm.runtimeActive(c.Param("id"), rs) {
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
	if err := json.NewDecoder(c.Request().Body).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "expected a tool name and optional arguments object")
	}
	id := c.Param("id")
	rs, apps, err := s.sm.appRuntime(id)
	if err != nil {
		return appError(err)
	}
	if !rs.streaming.TryLock() {
		return appError(ErrSessionBusy)
	}
	defer rs.unlockStream(s.sm, id)
	ctx, cancel := context.WithCancel(c.Request().Context())
	defer cancel()
	rs.modelSwitch.Lock()
	if !s.sm.runtimeActive(id, rs) {
		rs.modelSwitch.Unlock()
		return appError(tools.ErrMCPAppUnavailable)
	}
	rs.cancel = cancel
	sess := rs.session
	rs.modelSwitch.Unlock()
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
