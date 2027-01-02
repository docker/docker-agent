package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/echolog"
	"github.com/docker/docker-agent/pkg/httpsec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools/mcp"
	"github.com/docker/docker-agent/pkg/upstream"
)

type Server struct {
	e         *echo.Echo
	sm        *SessionManager
	authToken string
	// heartbeatInterval is how often an idle /events stream emits an SSE
	// comment (": ping") so clients can tell a quiet session from a dead
	// transport. SSE comments are invisible to EventSource clients and carry
	// no id, so they never interfere with the sequenced stream or its replay.
	heartbeatInterval time.Duration
	// deliverOAuthCallback overrides mcp.DeliverPendingOAuthCallback in tests.
	deliverOAuthCallback func(state string, cb mcp.PendingOAuthCallback) error
}

func New(ctx context.Context, sessionStore session.Store, runConfig *config.RuntimeConfig, refreshInterval time.Duration, agentSources config.Sources, authToken string, maxRequestBytes int64, opts ...SessionManagerOpt) (*Server, error) {
	return NewWithManager(NewSessionManager(ctx, agentSources, sessionStore, refreshInterval, runConfig, opts...), authToken, WithMaxRequestBytes(maxRequestBytes)), nil
}

const defaultMaxRequestBytes int64 = 32 << 20 // 32 MiB

// Option configures a [Server] at construction time.
type Option func(*serverOptions)

type serverOptions struct {
	maxRequestBytes int64
}

// WithMaxRequestBytes sets the maximum request body size in bytes. Requests
// whose body exceeds the limit are rejected with HTTP 413. Zero or negative
// values fall back to the default (32 MiB).
func WithMaxRequestBytes(n int64) Option {
	return func(o *serverOptions) { o.maxRequestBytes = n }
}

// NewWithManager builds a Server around an already-constructed SessionManager.
// Useful when the runtime is owned by another component (e.g. the TUI) and
// only needs to be exposed over HTTP.
func NewWithManager(sm *SessionManager, authToken string, opts ...Option) *Server {
	var o serverOptions
	for _, opt := range opts {
		opt(&o)
	}
	maxBytes := o.maxRequestBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxRequestBytes
	}

	e := echo.New()
	e.Pre(sameOrigin())
	e.Use(echolog.RedactedRequestLogger())
	e.Use(middleware.BodyLimit(strconv.FormatInt(maxBytes, 10)))
	e.Use(echo.WrapMiddleware(upstream.Handler))

	// Add bearer token middleware if token is configured
	if authToken != "" {
		e.Use(BearerTokenMiddleware(authToken))
	}
	e.Use(decodePathParams)

	s := &Server{e: e, sm: sm, authToken: authToken, heartbeatInterval: defaultEventsHeartbeatInterval}
	s.registerRoutes()
	return s
}

func (s *Server) registerRoutes() {
	// Health and readiness endpoints (not under /api)
	s.e.GET("/health", s.health)
	s.e.GET("/ready", s.ready)

	group := s.e.Group("/api")

	group.GET("/agents", s.getAgents)
	group.GET("/agents/:id", s.getAgentConfig)

	group.GET("/sessions", s.getSessions)
	group.GET("/sessions/:id", s.getSession)
	group.GET("/sessions/:id/status", s.getSessionStatus)
	group.GET("/sessions/:id/snapshot", s.getSessionSnapshot)
	group.POST("/sessions/:id/resume", s.resumeSession, requireJSON)
	group.POST("/sessions/:id/tools/toggle", s.toggleSessionYolo)
	group.PATCH("/sessions/:id/safety-policy", s.updateSessionSafetyPolicy, requireJSON)
	group.PATCH("/sessions/:id/permissions", s.updateSessionPermissions, requireJSON)
	group.PATCH("/sessions/:id/title", s.updateSessionTitle, requireJSON)
	group.PATCH("/sessions/:id/tokens", s.updateSessionTokens, requireJSON)
	group.PATCH("/sessions/:id/starred", s.setSessionStarred, requireJSON)
	group.GET("/sessions/:id/models", s.getSessionModels)
	group.POST("/sessions", s.createSession, requireJSON)
	group.POST("/sessions/:id/fork", s.forkSession, requireJSON)
	group.DELETE("/sessions/:id", s.deleteSession)
	group.POST("/sessions/:id/agent/:agent", s.runAgent, requireJSON)
	group.POST("/sessions/:id/agent/:agent/:agent_name", s.runAgent, requireJSON)
	if s.sm != nil && s.sm.mcpApps {
		group.GET("/sessions/:id/mcp-apps/:app_id/resource", s.readMCPApp)
		group.POST("/sessions/:id/mcp-apps/:app_id/tools/call", s.callMCPAppTool, requireJSON)
	}
	group.POST("/sessions/:id/elicitation", s.elicitation, requireJSON)
	group.POST("/sessions/:id/steer", s.steerSession, requireJSON)
	group.POST("/sessions/:id/followup", s.followUpSession, requireJSON)
	group.GET("/sessions/:id/events", s.sessionEvents)
	group.POST("/sessions/:id/messages", s.addMessage, requireJSON)
	group.PATCH("/sessions/:id/messages/:msg_id", s.updateMessage, requireJSON)
	group.POST("/sessions/:id/summaries", s.addSummary, requireJSON)
	group.GET("/sessions/:id/queue", s.getSessionQueueStatus)
	group.GET("/sessions/:id/recovery", s.getSessionRecoveryData)
	group.POST("/sessions/batch/delete", s.batchDeleteSessions, requireJSON)
	group.POST("/sessions/batch/export", s.batchExportSessions, requireJSON)

	group.GET("/agents/:id/:agent_name/tools/count", s.getAgentToolCount)

	group.POST("/mcp-oauth/callback", s.mcpOAuthCallback)

	group.GET("/ping", func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	})
	group.GET("/ready", s.sessionsReady)
}

func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if err := httpsec.ValidateListenerAuth(ln.Addr(), s.authToken); err != nil {
		return err
	}

	var handler http.Handler = s.e
	if _, tcp := ln.Addr().(*net.TCPAddr); tcp && s.authToken == "" {
		handler = httpsec.LoopbackHost(handler)
	}

	// Wrap the Echo handler with otelhttp so the configured W3C
	// propagator extracts `traceparent` / `tracestate` / `baggage`
	// from incoming API requests. Without this the API server's
	// runtime spans (already wired via `WithTracer` in the session
	// manager) start fresh trace ids per request rather than
	// chaining onto the calling client's trace.
	srv := http.Server{
		BaseContext:       func(net.Listener) context.Context { return ctx },
		Handler:           otelhttp.NewHandler(handler, "agent-api"),
		ReadHeaderTimeout: 10 * time.Second,
	}

	if err := srv.Serve(ln); err != nil && ctx.Err() == nil {
		slog.ErrorContext(ctx, "Failed to start server", "error", err)
		return err
	}

	return nil
}

const maxAPITimeout = 5 * time.Minute

// ready blocks until at least one session is registered. The caller
// may supply a ?timeout=<duration> query parameter (default 30s, max 5m).
func (s *Server) sessionsReady(c echo.Context) error {
	timeout := 30 * time.Second
	if v := c.QueryParam("timeout"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid timeout: %v", err))
		}
		timeout = min(d, maxAPITimeout)
	}

	ctx, cancel := context.WithTimeout(c.Request().Context(), timeout)
	defer cancel()

	if err := s.sm.WaitReady(ctx); err != nil {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "no sessions registered within timeout")
	}
	return c.JSON(http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) health(c echo.Context) error {
	return c.JSON(http.StatusOK, api.HealthResponse{
		Status: "ok",
	})
}

func (s *Server) ready(c echo.Context) error {
	// Check if session store is accessible (quick connectivity check)
	ctx, cancel := context.WithTimeout(c.Request().Context(), 100*time.Millisecond)
	defer cancel()

	sessions, err := s.sm.GetSessions(ctx)
	var storeConnected bool
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		// We assume store is connected if we can query it or we hit a timeout
		// (timeout is still better than a hard connection failure)
		storeConnected = true
	}

	activeSessions := 0
	if sessions != nil {
		activeSessions = len(sessions)
	}

	var toolsetHealth string
	var latestError string

	// Determine overall readiness
	ready := storeConnected
	if !ready {
		latestError = "store disconnected"
	}

	status := http.StatusOK
	if !ready {
		status = http.StatusServiceUnavailable
	}

	if !ready {
		toolsetHealth = "unavailable"
	} else {
		toolsetHealth = "ok"
	}

	return c.JSON(status, api.ReadyResponse{
		Ready:          ready,
		ActiveSessions: activeSessions,
		StoreConnected: storeConnected,
		ToolsetHealth:  toolsetHealth,
		LatestError:    latestError,
	})
}

// BearerTokenMiddleware validates bearer token authentication
func BearerTokenMiddleware(expectedToken string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			// Skip authentication for health and readiness endpoints
			if c.Path() == "/health" || c.Path() == "/ready" {
				return next(c)
			}

			auth := c.Request().Header.Get("Authorization")
			if auth == "" {
				return echo.NewHTTPError(http.StatusUnauthorized, "missing Authorization header")
			}

			// Extract Bearer token
			const prefix = "Bearer "
			if len(auth) < len(prefix) || auth[:len(prefix)] != prefix {
				return echo.NewHTTPError(http.StatusUnauthorized, "invalid Authorization header format")
			}

			token := auth[len(prefix):]
			if subtle.ConstantTimeCompare([]byte(token), []byte(expectedToken)) != 1 {
				return echo.NewHTTPError(http.StatusUnauthorized, "invalid token")
			}

			return next(c)
		}
	}
}
