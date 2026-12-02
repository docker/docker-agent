// Package agui serves an agent over the AG-UI protocol: an HTTP endpoint
// takes a RunAgentInput and streams the run back as AG-UI events over SSE.
package agui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/encoding/sse"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/sources"
	"github.com/docker/docker-agent/pkg/echolog"
	"github.com/docker/docker-agent/pkg/httpsec"
	"github.com/docker/docker-agent/pkg/modelsdev/embedded"
	pathx "github.com/docker/docker-agent/pkg/path"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/servesafety"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/teamloader"
	loaderdefaults "github.com/docker/docker-agent/pkg/teamloader/defaults"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/version"
)

const (
	// Path is the endpoint that takes a RunAgentInput.
	Path = "/ag-ui"

	// sessionOrigin marks the sessions this server may resume.
	sessionOrigin = "ag-ui"
	// batchesAttribute maps the ID a merged prompt keeps to the IDs of the
	// messages merged before it.
	batchesAttribute = "ag-ui.batches"

	// maxRequestBytes bounds a RunAgentInput: clients resend their history.
	maxRequestBytes = 8 << 20

	// runDrainTimeout bounds how long shutdown waits for canceled runs.
	runDrainTimeout = 10 * time.Second
)

var (
	errThreadUnavailable = errors.New("threadId is not available")
	errNoNewMessage      = errors.New("messages: no new user message for this thread")
)

// sessionIDFor derives the session ID of a thread. The session ID names a
// directory, and some filesystems compare names without their case.
func sessionIDFor(threadID string) string {
	sum := sha256.Sum256([]byte(threadID))
	return sessionOrigin + "-" + hex.EncodeToString(sum[:])
}

type RunOptions struct {
	CLISafety      session.SafetyPolicy
	OnSafetyPolicy func(servesafety.Resolved)
	AuthToken      string
	CORSOrigin     string
}

func Run(ctx context.Context, agentFilename, agentName, sessionDB string, runConfig *config.RuntimeConfig, ln net.Listener, options RunOptions) error {
	slog.DebugContext(ctx, "Starting AG-UI server", "source", agentFilename, "agent", agentName, "addr", ln.Addr().String())

	agentSource, err := sources.Resolve(agentFilename, nil)
	if err != nil {
		return err
	}
	t, err := teamloader.Load(ctx, agentSource, runConfig, loaderdefaults.Opts()...)
	if err != nil {
		return fmt.Errorf("failed to load agents: %w", err)
	}
	defer func() {
		if err := t.StopToolSets(ctx); err != nil {
			slog.ErrorContext(ctx, "Failed to stop tool sets", "error", err)
		}
	}()

	selectedAgent, err := t.AgentOrDefault(agentName)
	if err != nil {
		return fmt.Errorf("failed to get agent: %w", err)
	}
	resolvedSafety, err := servesafety.Resolve(options.CLISafety, string(selectedAgent.Safety()), string(t.RuntimeSafety()))
	if err != nil {
		return fmt.Errorf("resolve serve safety policy: %w", err)
	}
	if options.OnSafetyPolicy != nil {
		options.OnSafetyPolicy(resolvedSafety)
	}

	expandedSessionDB, err := pathx.ExpandHomeDir(sessionDB)
	if err != nil {
		return fmt.Errorf("failed to expand session db path: %w", err)
	}
	sessStore, err := sqlitestore.New(ctx, expandedSessionDB)
	if err != nil {
		return fmt.Errorf("failed to open session store: %w", err)
	}
	defer func() {
		if err := sessStore.Close(); err != nil {
			slog.ErrorContext(ctx, "Failed to close session store", "error", err)
		}
	}()

	var configuredWd string
	if runConfig != nil {
		configuredWd = runConfig.WorkingDir
	}
	workingDir, err := session.CaptureLocalWorkingDir(configuredWd)
	if err != nil {
		return err
	}

	srv := newServer(t, selectedAgent.Name(), sessStore, resolvedSafety, workingDir)
	handler, err := srv.handler(options, ln.Addr())
	if err != nil {
		return fmt.Errorf("failed to create AG-UI server: %w", err)
	}
	return srv.serve(ctx, &http.Server{Handler: handler, ReadHeaderTimeout: 30 * time.Second}, ln)
}

type server struct {
	team       *team.Team
	agentName  string
	store      session.Store
	safety     servesafety.Resolved
	workingDir string

	active       concurrent.Map[string, struct{}]
	drainTimeout time.Duration
	// runtimeOpts adds options to the runtime of each run.
	runtimeOpts func() []runtime.Opt

	// mu orders new runs against shutdown: none starts once closing is set.
	mu      sync.Mutex
	closing bool
	runs    sync.WaitGroup // runs, and runtimes still closing
}

func (s *server) beginRun() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	s.runs.Add(1)
	return true
}

func newServer(t *team.Team, agentName string, store session.Store, safety servesafety.Resolved, workingDir string) *server {
	return &server{team: t, agentName: agentName, store: store, safety: safety, workingDir: workingDir, drainTimeout: runDrainTimeout}
}

// handler serves the endpoint for a listener bound to addr.
func (s *server) handler(options RunOptions, addr net.Addr) (http.Handler, error) {
	e := echo.New()
	e.HideBanner = true
	e.HidePort = true

	if options.CORSOrigin != "" {
		cfg, err := corsMiddlewareConfig(options.CORSOrigin)
		if err != nil {
			return nil, fmt.Errorf("invalid CORS origin: %w", err)
		}
		e.Use(middleware.CORSWithConfig(cfg))
	}
	if options.AuthToken != "" {
		// Preflights never get here: the CORS middleware answers them.
		e.Use(echo.WrapMiddleware(httpsec.BearerAuth(options.AuthToken)))
	}
	e.Use(echolog.RedactedRequestLogger())
	e.Use(middleware.BodyLimit(strconv.Itoa(maxRequestBytes)))

	e.POST(Path, s.handleRun, requireJSON)

	var handler http.Handler = e
	// Without a token, only the Host check stops a DNS-rebinding page.
	if tcp, ok := addr.(*net.TCPAddr); ok && tcp.IP.IsLoopback() && options.AuthToken == "" {
		handler = httpsec.LoopbackHost(handler)
	}
	// otelhttp extracts the caller's trace context; the span covers the stream.
	return otelhttp.NewHandler(handler, "agui.run"), nil
}

// requireJSON makes a cross-origin browser request need a CORS preflight.
func requireJSON(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		mediaType, _, err := mime.ParseMediaType(c.Request().Header.Get(echo.HeaderContentType))
		if err != nil || mediaType != echo.MIMEApplicationJSON {
			return writeError(c, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		}
		return next(c)
	}
}

// serve runs httpServer until ctx is canceled, then gives its runs drainTimeout to stop.
func (s *server) serve(ctx context.Context, httpServer *http.Server, ln net.Listener) error {
	// Closing the connections cancels the in-flight runs.
	stop := context.AfterFunc(ctx, func() { _ = httpServer.Close() })
	defer stop()

	err := httpServer.Serve(ln)
	// Serve may also fail on its own: the runs are canceled either way.
	_ = httpServer.Close()

	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	drained := make(chan struct{})
	go func() {
		s.runs.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(s.drainTimeout):
		// A run that ignores its cancellation must not block the shutdown.
		slog.WarnContext(ctx, "Abandoning AG-UI runs still active at shutdown")
	}

	if err != nil && !errors.Is(err, http.ErrServerClosed) && ctx.Err() == nil {
		slog.ErrorContext(ctx, "Failed to start server", "error", err)
		return err
	}
	return nil
}

func corsMiddlewareConfig(spec string) (middleware.CORSConfig, error) {
	origins, err := httpsec.ParseOrigins(spec)
	if err != nil {
		return middleware.CORSConfig{}, err
	}
	cfg := middleware.CORSConfig{
		AllowOrigins: origins.Literals(),
		AllowMethods: []string{http.MethodPost, http.MethodOptions},
		AllowHeaders: []string{"Authorization", "Content-Type", "Accept"},
		MaxAge:       86400,
	}
	if origins.HasPatterns() {
		// Echo ignores AllowOrigins once AllowOriginFunc is set.
		cfg.AllowOriginFunc = func(origin string) (bool, error) { return origins.Match(origin), nil }
	}
	return cfg, nil
}

func writeError(c echo.Context, status int, message string) error {
	return c.JSON(status, map[string]string{"error": message})
}

func (s *server) handleRun(c echo.Context) error {
	in, err := decodeRunInput(c.Request().Body)
	if err != nil {
		if httpErr, ok := errors.AsType[*echo.HTTPError](err); ok {
			return httpErr
		}
		return writeError(c, http.StatusBadRequest, err.Error())
	}

	if !s.beginRun() {
		return writeError(c, http.StatusServiceUnavailable, "the server is shutting down")
	}
	defer s.runs.Done()
	sessionID := sessionIDFor(in.threadID)
	if _, running := s.active.LoadOrStore(sessionID, struct{}{}); running {
		return writeError(c, http.StatusConflict, "a run is already in progress for this threadId")
	}
	defer s.active.Delete(sessionID)

	ctx := c.Request().Context()
	sess, err := s.resolveSession(ctx, sessionID, in)
	switch {
	case errors.Is(err, errThreadUnavailable):
		return writeError(c, http.StatusConflict, err.Error())
	case errors.Is(err, errNoNewMessage):
		return writeError(c, http.StatusBadRequest, err.Error())
	case err != nil:
		slog.ErrorContext(ctx, "Failed to resolve AG-UI session", "thread_id", in.threadID, "error", err)
		return writeError(c, http.StatusInternalServerError, "failed to load the thread")
	}

	opts := []runtime.Opt{
		runtime.WithCurrentAgent(s.agentName),
		runtime.WithModelsDevFallback(embedded.Snapshot),
		runtime.WithSessionStore(s.store),
		// Same tracer scope as the CLI, or runtime spans are no-ops.
		runtime.WithTracer(otel.Tracer(version.AppName)),
	}
	if s.runtimeOpts != nil {
		opts = append(opts, s.runtimeOpts()...)
	}
	rt, err := runtime.New(ctx, s.team, opts...)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create runtime", "error", err)
		return writeError(c, http.StatusInternalServerError, "failed to create runtime")
	}

	s.stream(c, rt, sess, in)
	s.closeRuntime(ctx, rt, in.threadID)
	return nil
}

// closeRuntime stops the run's background agents, which ignore the request's
// cancellation. It runs off the response path, and shutdown waits for it.
func (s *server) closeRuntime(ctx context.Context, rt runtime.Runtime, threadID string) {
	ctx = context.WithoutCancel(ctx)
	s.runs.Go(func() {
		if err := rt.Close(); err != nil {
			slog.WarnContext(ctx, "Failed to close AG-UI runtime", "thread_id", threadID, "error", err)
		}
	})
}

// resolveSession returns the session of the thread, ending on the prompt of
// the run, and creates it for an unknown threadId.
func (s *server) resolveSession(ctx context.Context, sessionID string, in *runInput) (*session.Session, error) {
	a, err := s.team.AgentOrDefault(s.agentName)
	if err != nil {
		return nil, err
	}
	limits := []session.Opt{
		session.WithMaxIterations(a.MaxIterations()),
		session.WithMaxConsecutiveToolCalls(a.MaxConsecutiveToolCalls()),
		session.WithMaxOldToolCallTokens(a.MaxOldToolCallTokens()),
		session.WithMaxToolResultTokens(a.MaxToolResultTokens()),
	}

	stored, err := s.store.GetSessionByOrigin(ctx, sessionID, sessionOrigin)
	switch {
	case err == nil:
		// Some stores hand out their own object: never append to it directly.
		sess := stored.Clone()
		prompt, err := nextPrompt(sess, in.newMessages)
		if err != nil {
			return nil, err
		}
		hideRejectedPrompts(sess)

		// Limits follow the current agent config, not the stored session.
		for _, opt := range limits {
			opt(sess)
		}
		sess.SetSafetyPolicy(servesafety.ResumeCeiling(sess.GetSafetyPolicy(), s.safety.Policy))
		sess.NonInteractive = true
		sess.SendUserMessage = true
		sess.AddMessage(prompt)
		return sess, nil

	case !errors.Is(err, session.ErrNotFound):
		return nil, fmt.Errorf("look up AG-UI session: %w", err)
	}

	// The ID may belong to a session created through another entry point.
	switch _, err := s.store.GetSession(ctx, sessionID); {
	case err == nil:
		return nil, errThreadUnavailable
	case !errors.Is(err, session.ErrNotFound):
		return nil, fmt.Errorf("check AG-UI threadId: %w", err)
	}

	sess := session.New(append(limits,
		session.WithID(sessionID),
		session.WithOrigin(sessionOrigin),
		session.WithSafetyPolicy(s.safety.Policy),
		session.WithNonInteractive(true),
		session.WithWorkingDir(s.workingDir),
	)...)
	rememberBatch(sess, in.newMessages)
	sess.AddMessage(promptOf(in.newMessages))
	return sess, nil
}

// nextPrompt returns the prompt of a run on a stored thread. The runtime
// announces and stores it, and submits it to the user_prompt_submit hooks:
// every user text reaches the model through a prompt.
func nextPrompt(sess *session.Session, trailing []userMessage) (*session.Message, error) {
	batches := storedBatches(sess)
	known := make(map[string]bool)
	for _, m := range sess.GetAllMessages() {
		if id := m.Message.MessageID; m.Message.Role == chat.MessageRoleUser && id != "" {
			known[id] = true
			for _, merged := range batches[id] {
				known[merged] = true
			}
		}
	}
	// What precedes the last message the thread knows is history too.
	fresh := trailing
	for i, m := range trailing {
		if known[m.id] {
			fresh = trailing[i+1:]
		}
	}
	if len(fresh) > 0 {
		rememberBatch(sess, fresh)
		return promptOf(fresh), nil
	}

	// A retry resends a prompt whose run stored no output: submit it again.
	for _, item := range slices.Backward(sess.Messages) {
		switch {
		case item.IsSubSession():
			return nil, errNoNewMessage
		case item.IsMessage():
			m := item.Message
			if m.Implicit || m.Message.Role != chat.MessageRoleUser {
				return nil, errNoNewMessage
			}
			return promptOf([]userMessage{{id: m.Message.MessageID, text: m.Message.Content}}), nil
		}
	}
	return nil, errNoNewMessage
}

// storedBatches returns the batches of the thread: an ID counts only once
// the prompt that keeps it is stored.
func storedBatches(sess *session.Session) map[string][]string {
	var batches map[string][]string
	if raw, ok := sess.AttributesSnapshot()[batchesAttribute]; ok {
		if err := json.Unmarshal([]byte(raw), &batches); err != nil {
			slog.Warn("Ignoring unreadable AG-UI batches", "session_id", sess.ID, "error", err)
		}
	}
	return batches
}

// rememberBatch records the IDs merged into a prompt. The runtime stores the
// session before the prompt, so a stored prompt always has its batch.
func rememberBatch(sess *session.Session, messages []userMessage) {
	if len(messages) < 2 {
		return
	}
	batches := storedBatches(sess)
	if batches == nil {
		batches = make(map[string][]string)
	}
	merged := make([]string, len(messages)-1)
	for i, m := range messages[:len(messages)-1] {
		merged[i] = m.id
	}
	batches[messages[len(messages)-1].id] = merged
	raw, err := json.Marshal(batches)
	if err != nil {
		return
	}
	sess.SetAttribute(batchesAttribute, string(raw))
}

// hideRejectedPrompts keeps the prompts a hook rejected out of the model's
// history. Only this run's copy changes: the store keeps them.
func hideRejectedPrompts(sess *session.Session) {
	for i, item := range sess.Messages {
		if m := item.Message; m == nil || m.Implicit || m.Message.Role != chat.MessageRoleUser {
			continue
		}
		for _, next := range sess.Messages[i+1:] {
			if next.IsMessage() || next.IsSubSession() {
				break
			}
			if next.Error != nil && next.Error.Code == runtime.ErrorCodeHookBlocked {
				sess.Messages[i].Message = nil
				break
			}
		}
	}
}

// promptOf merges user messages into one prompt, so the hooks see all of it.
func promptOf(messages []userMessage) *session.Message {
	texts := make([]string, len(messages))
	for i, m := range messages {
		texts[i] = m.text
	}
	prompt := session.UserMessage(strings.Join(texts, "\n\n"))
	// Keeps the client ID so a resent message is recognised.
	prompt.Message.MessageID = messages[len(messages)-1].id
	return prompt
}

type runner interface {
	RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event
	ResumeElicitation(ctx context.Context, action tools.ElicitationAction, content map[string]any, elicitationID ...string) error
}

// stream runs the agent and writes its events as AG-UI events. It returns
// once the runtime has stopped, also when the client disconnects.
func (s *server) stream(c echo.Context, rt runner, sess *session.Session, in *runInput) {
	w := c.Response()
	w.Header().Set(echo.HeaderContentType, "text/event-stream")
	w.Header().Set(echo.HeaderCacheControl, "no-cache")
	w.Header().Set(echo.HeaderConnection, "keep-alive")
	w.WriteHeader(http.StatusOK)
	w.Flush()

	ctx, cancel := context.WithCancel(c.Request().Context())
	defer cancel()

	// The SDK writer refuses a canceled context and logs every failed write.
	writer := sse.NewSSEWriter().WithLogger(slog.New(slog.DiscardHandler))
	writeCtx := context.WithoutCancel(ctx)
	writable := true
	write := func(evts []events.Event) {
		for _, ev := range evts {
			if !writable || ctx.Err() != nil {
				return
			}
			// Not a write failure: the client is still there.
			if err := ev.Validate(); err != nil {
				slog.ErrorContext(ctx, "Dropped an invalid AG-UI event", "thread_id", in.threadID, "event_type", ev.Type(), "error", err)
				continue
			}
			if err := writer.WriteEvent(writeCtx, w, ev); err != nil {
				// The client is gone: stop the run, keep draining it.
				slog.DebugContext(ctx, "AG-UI stream closed", "thread_id", in.threadID, "event_type", ev.Type(), "error", err)
				writable = false
				cancel()
			}
		}
	}

	tr := newTranslator(sess.ID, in.threadID, in.runID)
	for event := range rt.RunStream(ctx, sess) {
		// Nobody can answer over AG-UI, and the runtime waits for a reply.
		if e, ok := event.(*runtime.ElicitationRequestEvent); ok {
			if err := rt.ResumeElicitation(ctx, tools.ElicitationActionDecline, nil, e.ElicitationID); err != nil {
				slog.WarnContext(ctx, "Failed to decline an elicitation", "thread_id", in.threadID, "error", err)
			}
		}
		write(tr.translate(event))
	}
	write(tr.end(ctx.Err() != nil))
}
