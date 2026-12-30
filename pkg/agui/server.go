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

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/echolog"
	"github.com/docker/docker-agent/pkg/httpsec"
	"github.com/docker/docker-agent/pkg/internal/serveteam"
	"github.com/docker/docker-agent/pkg/jsonpatch"
	"github.com/docker/docker-agent/pkg/model/provider/catalog"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/modelsdev/embedded"
	pathx "github.com/docker/docker-agent/pkg/path"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/servesafety"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/version"
)

const (
	// Path is the endpoint that takes a RunAgentInput.
	Path = "/ag-ui"

	// sessionOrigin marks the sessions this server may resume.
	sessionOrigin = session.OriginAGUI
	// batchesAttribute maps the ID a merged prompt keeps to the IDs of the
	// messages merged before it.
	batchesAttribute = "ag-ui.batches"

	// defaultMaxRequestBytes bounds a RunAgentInput, history included; the
	// attachments of messages the thread holds need not be resent.
	defaultMaxRequestBytes int64 = 32 << 20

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
	// ToolApproval lets the client approve a tool call the safety policy asks
	// about, through an interrupt; otherwise such calls are denied.
	ToolApproval bool
	// Elicitation lets the client answer the elicitations of the thread's
	// tools, through an interrupt; otherwise they are declined.
	Elicitation bool
	// MaxRequestBytes bounds a request body; zero or less means 32 MiB.
	MaxRequestBytes int64
	// SharedState gives the thread's agents the client's state and tools to
	// change it; otherwise the state is ignored, with a warning.
	SharedState bool
}

func Run(ctx context.Context, agentFilename, agentName, sessionDB string, runConfig *config.RuntimeConfig, ln net.Listener, options RunOptions) error {
	slog.DebugContext(ctx, "Starting AG-UI server", "source", agentFilename, "agent", agentName, "addr", ln.Addr().String())

	loaded, err := serveteam.Load(ctx, agentFilename, agentName, runConfig, options.CLISafety, options.OnSafetyPolicy)
	if err != nil {
		return err
	}
	defer loaded.Stop(ctx)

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

	srv := newRunServer(ctx, loaded, sessStore, workingDir, runConfig, options)
	handler, err := srv.handler(options, ln.Addr())
	if err != nil {
		return fmt.Errorf("failed to create AG-UI server: %w", err)
	}
	return srv.serve(ctx, &http.Server{Handler: handler, ReadHeaderTimeout: 30 * time.Second}, ln)
}

func newRunServer(ctx context.Context, loaded *serveteam.Loaded, sessStore session.Store, workingDir string, runConfig *config.RuntimeConfig, options RunOptions) *server {
	srv := newServer(loaded.Team, loaded.AgentName, sessStore, loaded.Safety, workingDir)
	srv.modelStore = resolveModelStore(runConfig)
	srv.headers = forwardedHeaders(loaded.Team)
	warnUnforwardedAuthorization(ctx, slog.Default(), srv.headers.names, options.AuthToken)
	warnIgnoredCache(ctx, slog.Default(), loaded.Team, srv.headers)
	srv.approvals = newApprovals(options.ToolApproval)
	srv.approvals.elicitation = options.Elicitation
	srv.sharedState = options.SharedState
	return srv
}

// resolveModelStore returns a shared models.dev store for the server.
// Callers that supply their own store override or fallback reuse runConfig's
// shared store; otherwise AG-UI builds one with the embedded catalog fallback.
func resolveModelStore(runConfig *config.RuntimeConfig) runtime.ModelStore {
	if runConfig != nil && (runConfig.ModelsDevStoreOverride != nil || runConfig.ModelsDevFallback != nil) {
		if store, err := runConfig.ModelsDevStore(); err == nil {
			return store
		}
	}
	if store, err := modelsdev.NewStore(
		modelsdev.WithKnownProvider(catalog.IsKnownProvider),
		modelsdev.WithFallback(embedded.Snapshot),
	); err == nil {
		return store
	}
	return nil
}

type server struct {
	team       *team.Team
	agentName  string
	store      session.Store
	modelStore runtime.ModelStore
	safety     servesafety.Resolved
	workingDir string
	// headers is what the toolsets read of a request's headers. When they
	// read some, each run gets toolsets of its own: a shared toolset would
	// keep the first caller's headers on its connection and cache.
	headers headerUse

	// active holds the threads that have a run, streaming or parked.
	active       concurrent.Map[string, struct{}]
	approvals    *approvals
	sharedState  bool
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
	return &server{
		team: t, agentName: agentName, store: store, safety: safety, workingDir: workingDir,
		approvals: newApprovals(false), drainTimeout: runDrainTimeout,
	}
}

// handler serves the endpoint for a listener bound to addr.
func (s *server) handler(options RunOptions, addr net.Addr) (http.Handler, error) {
	return routeHandler(options, addr, s.headers, s.handleRun)
}

// routeHandler serves run behind the middlewares of the endpoint.
func routeHandler(options RunOptions, addr net.Addr, headers headerUse, run echo.HandlerFunc) (http.Handler, error) {
	e := echo.New()
	e.HideBanner = true
	e.HidePort = true

	if options.CORSOrigin != "" {
		cfg, err := corsMiddlewareConfig(options.CORSOrigin, headers.names)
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
	limit := options.MaxRequestBytes
	if limit <= 0 {
		limit = defaultMaxRequestBytes
	}
	e.Use(middleware.BodyLimit(strconv.FormatInt(limit, 10)))
	// Toolsets resolve ${headers.NAME} from the run's context.
	e.Use(echo.WrapMiddleware(forwardHeaders(headers, options.AuthToken)))

	e.POST(Path, run, requireJSON)

	var handler http.Handler = e
	// Without a token, only the Host check stops a DNS-rebinding page.
	if tcp, ok := addr.(*net.TCPAddr); ok && tcp.IP.IsLoopback() && options.AuthToken == "" {
		handler = httpsec.LoopbackHost(handler)
	}
	// otelhttp extracts the caller's trace context; the span covers the stream.
	return withRoute(otelhttp.NewHandler(handler, "agui.run")), nil
}

// withRoute tells otelhttp the route of the request: it names the server
// span "{method} {route}" and sets http.route from the request's Pattern,
// which only http.ServeMux fills in.
func withRoute(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == Path {
			r.Pattern = Path
		}
		next.ServeHTTP(w, r)
	})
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
	janitorCtx, stopJanitor := context.WithCancel(ctx)
	defer stopJanitor()
	go s.approvals.janitor(janitorCtx)

	err := httpServer.Serve(ln)
	// Serve may also fail on its own: the runs are canceled either way.
	_ = httpServer.Close()

	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	// Parked runs hold a slot of s.runs until they are drained.
	s.approvals.shutdown()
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

func corsMiddlewareConfig(spec string, forwarded []string) (middleware.CORSConfig, error) {
	origins, err := httpsec.ParseOrigins(spec)
	if err != nil {
		return middleware.CORSConfig{}, err
	}
	cfg := middleware.CORSConfig{
		AllowOrigins: origins.Literals(),
		AllowMethods: []string{http.MethodPost, http.MethodOptions},
		AllowHeaders: corsHeaders(forwarded),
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
	// A server that ignores the state accepts any: the client sends it anyway.
	if s.sharedState && in.stateSize > maxStateBytes {
		return writeError(c, http.StatusBadRequest, fmt.Sprintf("state: the state is larger than %d bytes", maxStateBytes))
	}
	if len(in.resume) > 0 && !s.approvals.interrupting() {
		return writeError(c, http.StatusBadRequest, "resume: no interrupt is ever raised: tool approval is disabled on this server, and so is elicitation")
	}
	if !s.beginRun() {
		return writeError(c, http.StatusServiceUnavailable, "the server is shutting down")
	}
	abandoning := false
	if len(in.resume) > 0 {
		proceed, err := s.resumeRun(c, in)
		if !proceed {
			s.runs.Done()
			return err
		}
		// The interrupt is gone and the client abandons it: a new run.
		abandoning = true
	}

	// Claimed before the run's toolsets start: a busy thread costs none.
	sessionID := sessionIDFor(in.threadID)
	if _, busy := s.active.LoadOrStore(sessionID, struct{}{}); busy {
		s.runs.Done()
		if run, parked := s.approvals.pending(in.threadID); parked {
			return writeError(c, http.StatusConflict, fmt.Sprintf("the thread is waiting for interrupt %s: send a resume", strings.Join(run.interruptIDs(), ", ")))
		}
		return writeError(c, http.StatusConflict, "a run is already in progress for this threadId")
	}
	// The thread and the shutdown slot belong to the run, parked or not.
	// Captured now: release may run after the handler, when echo reuses c.
	ctx := c.Request().Context()
	var (
		once sync.Once
		tm   *team.Team
		rt   runtime.Runtime
	)
	// The team is dropped before the shutdown slot is given back, on every return.
	release := func() {
		once.Do(func() {
			// Only once the run has ended: a parked run still needs its runtime.
			switch {
			case rt != nil:
				s.closeRuntime(ctx, rt, tm, in.threadID)
			case tm != nil:
				s.dropTeam(ctx, tm)
			}
			s.active.Delete(sessionID)
			s.runs.Done()
		})
	}
	owned := true
	defer func() {
		if owned {
			release()
		}
	}()

	// Only a new run gets a team: a resumed one keeps its own.
	tm, err = s.runTeam(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to build the toolsets of the run", "error", err)
		return writeError(c, http.StatusInternalServerError, "failed to build the toolsets of the run")
	}
	if status, err := s.checkToolNames(ctx, tm, in.tools); err != nil {
		return writeError(c, status, err.Error())
	}

	var abandoned pausedCalls
	if abandoning {
		var unknown []string
		abandoned, unknown = s.approvals.abandonedOf(in.threadID, in.resume)
		for _, id := range unknown {
			// Lost in a restart, or already abandoned: nothing waits for it.
			slog.WarnContext(ctx, "Ignoring a cancelled AG-UI interrupt the server does not know", "thread_id", in.threadID, "interrupt_id", id)
		}
	}

	if abandoning && len(in.newMessages) == 0 && len(in.toolResults) == 0 {
		s.approvals.dropAbandoned(in.threadID, in.resume)
		s.writeAbandoned(c, in, sessionID, abandoned)
		return nil
	}
	sess, answered, err := s.resolveSession(ctx, sessionID, in)
	switch {
	case errors.Is(err, errThreadUnavailable):
		return writeError(c, http.StatusConflict, err.Error())
	case errors.Is(err, errNoNewMessage) && abandoning:
		s.approvals.dropAbandoned(in.threadID, in.resume)
		s.writeAbandoned(c, in, sessionID, abandoned)
		return nil
	case errors.Is(err, errNoNewMessage):
		return writeError(c, http.StatusBadRequest, err.Error())
	case errors.As(err, new(*inputError)):
		return writeError(c, http.StatusBadRequest, err.Error())
	case errors.Is(err, errStoreAnswers):
		return writeError(c, http.StatusInternalServerError, err.Error())
	case err != nil:
		slog.ErrorContext(ctx, "Failed to resolve AG-UI session", "thread_id", in.threadID, "error", err)
		return writeError(c, http.StatusInternalServerError, "failed to load the thread")
	}

	var state *sharedState
	if s.sharedState {
		state = newSharedState(in.state, in.stateUnset)
		sess.ExtraToolSets = []tools.ToolSet{&stateToolSet{state: state, sess: sess}}
	}
	gate := &pauseGate{sessionID: sess.ID}
	appContext := newRunContext(in.context)
	opts := []runtime.Opt{
		runtime.WithCurrentAgent(s.runAgent(answered)),
		runtime.WithModelsDevFallback(embedded.Snapshot),
		runtime.WithSessionStore(s.store),
		// Same tracer scope as the CLI, or runtime spans are no-ops.
		runtime.WithTracer(otel.Tracer(version.AppName)),
		// Background agents' requests are declined by the runtime, which tells the model why.
		runtime.WithForegroundElicitationOnly(),
		runtime.WithMessageTransform("ag-ui-pause", gate.hold),
		runtime.WithToolApproval(toolexec.ClientExecutedApproval),
		runtime.WithMessageTransform("ag-ui-context", appContext.transform(sess.ID)),
		runtime.WithResponseCacheBypass(appContext.bypassCache(sess.ID)),
	}
	if s.modelStore != nil {
		opts = append(opts, runtime.WithModelStore(s.modelStore))
	}
	if state != nil {
		opts = append(opts, runtime.WithMessageTransform("ag-ui-state", state.transform(sess.ID)))
	}
	if s.runtimeOpts != nil {
		opts = append(opts, s.runtimeOpts()...)
	}
	rt, err = runtime.New(ctx, tm, opts...)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create runtime", "error", err)
		return writeError(c, http.StatusInternalServerError, "failed to create runtime")
	}

	tr := newTranslator(sess.ID, in.threadID, in.runID)
	if abandoning {
		s.approvals.dropAbandoned(in.threadID, in.resume)
		tr = newAbandonTranslator(sess.ID, in.threadID, in.runID, abandoned)
	}
	s.withInput(tr, state, in)
	// Snapshot history before RunStream can append this run's own calls.
	s.trackCalls(ctx, tr, sess, in.callIDs)
	tr.stored(answered)

	owned = false
	run := s.startRun(ctx, rt, sess, release)
	run.team = tm
	run.gate, run.state, run.context = gate, state, appContext
	s.stream(c, run, tr, in)
	return nil
}

// withInput gives tr the warnings about the input and the run's shared state
// to stream, or warns that the server ignores the state the client sent.
func (s *server) withInput(tr *translator, state *sharedState, in *runInput) {
	for _, w := range in.warnings.list {
		tr.warnInput(w)
	}
	tr.omittedWarnings += in.warnings.omitted
	tr.state = state
	if !s.sharedState && !jsonpatch.IsEmpty(in.state) {
		tr.warn(stateDisabledWarning)
	}
}

// runAgent returns the agent a run starts with: the entry agent, or the agent
// whose turn the run continues.
func (s *server) runAgent(a *answers) string {
	if a.agent != "" {
		if _, err := s.team.Agent(a.agent); err == nil {
			return a.agent
		}
	}
	return s.agentName
}

// startRun starts the run of sess. It keeps the values of the request (trace)
// but not its cancellation, so a parked run survives the request; stream
// binds it to the request while it streams.
func (s *server) startRun(ctx context.Context, rt runner, sess *session.Session, release func()) *liveRun {
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	run := &liveRun{rt: rt, sess: sess, ctx: runCtx, cancel: cancel, elicitations: newElicitations(), release: release}
	// The sink is the runtime's exactly-once delivery: the copy on the
	// stream is best effort.
	if sub, ok := rt.(runtime.ElicitationRequestSubscriber); ok {
		sub.OnElicitationRequest(s.onElicitation(run))
	}
	// Closures come out of band: they reach a parked run too.
	rt.OnBackgroundEvent(onClosed(run))
	run.events = rt.RunStream(runCtx, sess)
	return run
}

// resumeRun answers the interrupt of the run parked on the thread and streams
// the rest of that run. Nothing changes until the resume is validated. It
// returns true, having written nothing, when the resume only abandons
// interrupts that no run waits for: the request then starts a new run.
func (s *server) resumeRun(c echo.Context, in *runInput) (bool, error) {
	ctx := c.Request().Context()
	run, parked := s.approvals.pending(in.threadID)
	if parked && s.approvals.expireDue(run, time.Now()) {
		// The janitor has not run yet: expiresAt is the contract.
		run.cancelAndDrain()
		parked = false
	}
	if !parked {
		return s.noPendingInterrupt(c, in)
	}
	// Against the toolsets the run goes on with, listed as its start saw them.
	if status, err := s.checkToolNames(run.ctx, run.team, in.tools); err != nil {
		return false, writeError(c, status, err.Error())
	}
	if err := checkResume(run, in.resume); err != nil {
		return false, writeResumeError(c, err)
	}
	if err := s.checkNoNewMessage(ctx, in); err != nil {
		return false, writeResumeError(c, err)
	}
	if err := checkMedia(run.sess, in); err != nil {
		return false, writeError(c, http.StatusBadRequest, err.Error())
	}
	// The parked session recorded the calls of its run when it paused.
	answered, err := matchToolResults(run.sess, in.toolResults)
	if err != nil {
		return false, writeError(c, http.StatusBadRequest, err.Error())
	}
	if taken, expired := s.approvals.take(run, time.Now()); !taken {
		if expired {
			run.cancelAndDrain()
		}
		// Expired, or resolved by a concurrent request.
		return s.noPendingInterrupt(c, in)
	}

	// First: the only step a replay of this resume finds done (the results
	// are then history), so a failure leaves nothing acted on.
	if err := s.storeAnswers(ctx, run.sess, in.threadID, answered); err != nil {
		if !s.approvals.park(run) {
			run.cancelAndDrain()
		}
		return false, writeError(c, http.StatusInternalServerError, "failed to store the tool results: the interrupt is still pending, retry the resume")
	}

	// Either an elicitation answer or an approval can unblock the runtime.
	resumed := ""
	if run.approval != nil {
		resumed = run.approval.toolCallID
	}
	tr := newResumeTranslator(run.sess.ID, in.threadID, in.runID, *run.pendingCalls, resumed)
	s.trackCalls(ctx, tr, run.sess, in.callIDs)

	// Before the grant: a resume rejected here leaves only the answers stored,
	// which its replay finds as history.
	lost, delivered := run.answerElicitations(in.resume)
	if len(lost) > 0 && !delivered {
		if !s.approvals.park(run) {
			run.cancelAndDrain()
		}
		return false, writeResumeError(c, notAnswerable(lost[0]))
	}

	var req runtime.ResumeRequest
	if run.approval != nil {
		req = run.approval.resumeRequest(in.resume)
	}
	if run.approval != nil && req.Type == runtime.ResumeTypeApproveTool {
		// The next run reloads the session from the store: the grant is stored
		// before the call runs, or the run stays parked for a retry.
		stored := run.sess.Clone()
		stored.AppendPermissionAllow(run.approval.grant)
		if err := session.UpdateTurnMetadata(context.WithoutCancel(ctx), s.store, stored, false); err != nil {
			slog.ErrorContext(ctx, "Failed to persist tool approval", "thread_id", in.threadID, "error", err)
			if !s.approvals.park(run) {
				run.cancelAndDrain()
			}
			return false, writeError(c, http.StatusInternalServerError, "failed to store the grant: the interrupt is still pending, retry the resume")
		}
		run.sess.AppendPermissionAllow(run.approval.grant)
	}
	// The input is the baseline of the resumed run: the application may have
	// changed the state while the run was paused.
	dropped := 0
	if run.state != nil {
		dropped = run.state.reset(in.state, in.stateUnset)
	}
	if run.context != nil {
		run.context.set(in.context)
	}
	if run.approval != nil {
		run.rt.Resume(ctx, req)
	}
	s.withInput(tr, run.state, in)
	if dropped > 0 {
		tr.warn(fmt.Sprintf(stateDroppedWarning, dropped))
	}
	tr.stored(answered)
	for _, id := range lost {
		// Other answers were delivered: AG-UI has the run go on without an
		// entry it cannot use, and warn. The tool reports its own result.
		slog.WarnContext(ctx, "AG-UI elicitation answer arrived after its tool stopped waiting", "thread_id", in.threadID, "interrupt_id", id)
		tr.warn(fmt.Sprintf("interrupt %s was answered after its tool stopped waiting: the answer was dropped", id))
	}
	s.stream(c, run.liveRun, tr, in)
	return false, nil
}

// noPendingInterrupt answers a resume for a thread with no parked run. A
// resume that only cancels lets the client move past an interrupt that
// expired or was lost in a restart, as the AG-UI coverage rule requires.
func (s *server) noPendingInterrupt(c echo.Context, in *runInput) (bool, error) {
	if !slices.ContainsFunc(in.resume, func(e resumeEntry) bool { return !e.cancelled }) {
		return true, nil
	}
	for _, e := range in.resume {
		if !e.cancelled && s.approvals.expiredID(in.threadID, e.interruptID) {
			return false, writeError(c, http.StatusBadRequest, fmt.Sprintf("resume: interrupt %s expired: its run was canceled; cancel it to continue the thread", e.interruptID))
		}
	}
	if _, busy := s.active.Load(sessionIDFor(in.threadID)); busy {
		return false, writeError(c, http.StatusConflict, "a run is already in progress for this threadId")
	}
	// Also after a restart: parked runs are held in memory only.
	return false, writeError(c, http.StatusConflict, "resume: no interrupt is pending on this threadId")
}

// checkNoNewMessage rejects a resume that also sends a new user message.
func (s *server) checkNoNewMessage(ctx context.Context, in *runInput) error {
	if len(in.newMessages) == 0 {
		return nil
	}
	stored, err := s.store.GetSessionByOrigin(ctx, sessionIDFor(in.threadID), sessionOrigin)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to load AG-UI session", "thread_id", in.threadID, "error", err)
		return &resumeError{status: http.StatusInternalServerError, message: "failed to load the thread"}
	}
	sess := stored.Clone()
	// Checked first: nextPrompt would materialize the new messages.
	if len(freshMessages(sess, in.newMessages)) > 0 {
		return badResume("messages: a resume cannot send a new user message")
	}
	if _, _, err := nextPrompt(sess, in.newMessages); !errors.Is(err, errNoNewMessage) {
		return badResume("messages: a resume cannot send a new user message")
	}
	return nil
}

func writeResumeError(c echo.Context, err error) error {
	if re, ok := errors.AsType[*resumeError](err); ok {
		return writeError(c, re.status, re.message)
	}
	return writeError(c, http.StatusInternalServerError, err.Error())
}

// closeRuntime stops the run's background agents, which ignore the request's
// cancellation, then disposes of its team. It runs off the response path, and
// shutdown waits for it.
func (s *server) closeRuntime(ctx context.Context, rt runtime.Runtime, tm *team.Team, threadID string) {
	ctx = context.WithoutCancel(ctx)
	s.runs.Go(func() {
		if err := rt.Close(); err != nil {
			slog.WarnContext(ctx, "Failed to close AG-UI runtime", "thread_id", threadID, "error", err)
		}
		s.disposeTeam(ctx, tm)
	})
}

// runTeam returns the team a request runs: the server's, or a copy with
// toolsets of its own when they read the request's headers.
func (s *server) runTeam(ctx context.Context) (*team.Team, error) {
	if !s.headers.forwards {
		return s.team, nil
	}
	// As at startup, a toolset that cannot be created is skipped.
	tm, err := s.team.ForWorkingDir(agent.WithBestEffortTools(ctx), s.workingDir)
	if err != nil {
		return nil, err
	}
	// The response cache keys on the question, not on who asks it.
	for _, a := range teamAgents(tm) {
		agent.WithCache(nil)(a)
	}
	return tm, nil
}

// dropTeam disposes of the team of a request that started no runtime. Like
// closeRuntime, it runs off the response path and shutdown waits for it: call
// it while the request still holds its slot of s.runs.
func (s *server) dropTeam(ctx context.Context, tm *team.Team) {
	if tm == s.team {
		return
	}
	ctx = context.WithoutCancel(ctx)
	s.runs.Go(func() { s.disposeTeam(ctx, tm) })
}

// disposeTeam releases the toolsets of a team runTeam copied.
func (s *server) disposeTeam(ctx context.Context, tm *team.Team) {
	if tm == s.team {
		return
	}
	if err := tm.Dispose(context.WithoutCancel(ctx)); err != nil {
		slog.WarnContext(ctx, "Failed to dispose of the toolsets of an AG-UI run", "error", err)
	}
}

// resolveSession returns the session of the thread, ending on the prompt of
// the run, and creates it for an unknown threadId.
func (s *server) resolveSession(ctx context.Context, sessionID string, in *runInput) (*session.Session, *answers, error) {
	a, err := s.team.AgentOrDefault(s.agentName)
	if err != nil {
		return nil, nil, err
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
		if err := checkMedia(sess, in); err != nil {
			return nil, nil, &inputError{err}
		}
		answered, err := matchToolResults(sess, in.toolResults)
		if err != nil {
			return nil, nil, &inputError{err}
		}
		prompt, warnings, err := nextPrompt(sess, in.newMessages)
		switch {
		case err == nil:
		case !errors.Is(err, errNoNewMessage):
			return nil, nil, err
		case answered.given > 0:
			// The results are what the run answers.
		case answered.history && len(answered.results) == 0 && endsOnToolResult(sess):
			// A retry of a run that stored its results but no output.
		default:
			return nil, nil, err
		}
		if prompt == nil && answered.given == 0 {
			// A retry: nothing to store, and nothing left unanswered.
			answered = &answers{restream: answered.restream}
		}
		if prompt == nil {
			// A handoff moved only the previous runtime's agent.
			answered.agent = turnAgent(sess)
			sess.ContinuesTurn = true
		}
		answered.warnings = append(answered.warnings, warnings...)
		if err := s.storeAnswers(ctx, sess, in.threadID, answered); err != nil {
			return nil, nil, err
		}
		// Associate stored hook errors with their prompts before moving a retry.
		hideRejectedPrompts(sess, prompt)
		reusedPrompt := prompt != nil && movePromptToEnd(sess, prompt)

		// Limits follow the current agent config, not the stored session.
		for _, opt := range limits {
			opt(sess)
		}
		sess.SetSafetyPolicy(servesafety.ResumeCeiling(sess.GetSafetyPolicy(), s.safety.Policy))
		sess.NonInteractive = true
		sess.ToolApproval = s.approvals.enabled
		session.WithSendUserMessage(true)(sess)
		sess.ClientTools = in.tools
		if prompt != nil && !reusedPrompt {
			sess.AddMessage(prompt)
		}
		return sess, answered, nil

	case !errors.Is(err, session.ErrNotFound):
		return nil, nil, fmt.Errorf("look up AG-UI session: %w", err)
	}

	// The ID may belong to a session created through another entry point.
	switch _, err := s.store.GetSession(ctx, sessionID); {
	case err == nil:
		return nil, nil, errThreadUnavailable
	case !errors.Is(err, session.ErrNotFound):
		return nil, nil, fmt.Errorf("check AG-UI threadId: %w", err)
	}

	if len(in.toolResults) > 0 {
		return nil, nil, &inputError{fmt.Errorf("messages: tool call %q is unknown on this thread", in.toolResults[0].toolCallID)}
	}
	if len(in.newMessages) == 0 {
		return nil, nil, errNoNewMessage
	}
	if err := checkMedia(nil, in); err != nil {
		return nil, nil, &inputError{err}
	}
	sess := session.New(append(limits,
		session.WithID(sessionID),
		session.WithOrigin(sessionOrigin),
		session.WithSafetyPolicy(s.safety.Policy),
		session.WithNonInteractive(true),
		session.WithToolApproval(s.approvals.enabled),
		session.WithWorkingDir(s.workingDir),
	)...)
	sess.ClientTools = in.tools
	markRecorded(sess)
	rememberBatch(sess, in.newMessages)
	prompt, warnings := promptOf(in.newMessages)
	sess.AddMessage(prompt)
	return sess, &answers{warnings: warnings}, nil
}

// inputError is input the thread's state refuses.
type inputError struct{ error }

func (e *inputError) Unwrap() error { return e.error }

// endsOnToolResult reports whether the last message of the thread is a tool
// result.
func endsOnToolResult(sess *session.Session) bool {
	msgs := sess.OwnMessages()
	return len(msgs) > 0 && msgs[len(msgs)-1].Message.Role == chat.MessageRoleTool
}

// nextPrompt returns the prompt of a run on a stored thread, and warnings
// about the parts it skips. The runtime announces and stores it, and submits
// it to the user_prompt_submit hooks: every user text reaches the model
// through a prompt.
func nextPrompt(sess *session.Session, trailing []userMessage) (*session.Message, []string, error) {
	if fresh := freshMessages(sess, trailing); len(fresh) > 0 {
		rememberBatch(sess, fresh)
		prompt, warnings := promptOf(fresh)
		return prompt, warnings, nil
	}

	// A retry reuses the stored prompt, including its attachments and identity.
	for _, item := range slices.Backward(sess.Messages) {
		switch {
		case item.IsSubSession():
			return nil, nil, errNoNewMessage
		case item.IsMessage():
			m := item.Message
			if m.Implicit || m.Message.Role != chat.MessageRoleUser {
				return nil, nil, errNoNewMessage
			}
			return m, nil, nil
		}
	}
	return nil, nil, errNoNewMessage
}

// freshMessages returns the trailing user messages the thread does not hold.
func freshMessages(sess *session.Session, trailing []userMessage) []userMessage {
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
	return fresh
}

// checkMedia bounds the media parts a request adds to the thread, before any
// is materialized. History is not counted: clients resend it as it was. A
// nil sess is a new thread.
func checkMedia(sess *session.Session, in *runInput) error {
	fresh := in.newMessages
	var pending []pendingCall
	if sess != nil {
		fresh = freshMessages(sess, in.newMessages)
		pending, _, _ = pendingFrontendCalls(sess)
	}
	n := 0
	for _, m := range fresh {
		n += countMedia(m.parts)
	}
	for _, m := range in.toolResults {
		if slices.ContainsFunc(pending, func(p pendingCall) bool { return p.wire == m.toolCallID }) {
			n += countMedia(m.parts)
		}
	}
	if n > maxMediaParts {
		return fmt.Errorf("messages: at most %d media parts are accepted per request", maxMediaParts)
	}
	return nil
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
func hideRejectedPrompts(sess *session.Session, retry *session.Message) {
	for i, item := range sess.Messages {
		m := item.Message
		if m == nil || m == retry || m.Implicit || m.Message.Role != chat.MessageRoleUser {
			continue
		}
		blocked := false
		accepted := sess.PromptAccepted(m)
		for _, next := range sess.Messages[i+1:] {
			if next.IsMessage() && next.Message.Message.Role == chat.MessageRoleAssistant {
				accepted = true
				break
			}
			if next.IsMessage() {
				break
			}
			if next.Error != nil && next.Error.Code == runtime.ErrorCodeHookBlocked {
				blocked = true
			}
		}
		if blocked && !accepted {
			sess.Messages[i].Message = nil
		}
	}
}

// movePromptToEnd reuses the prompt already present in a private session clone
// for a retry. Moving it behind the failed run's error makes it the live turn
// without adding a second copy to the model conversation.
func movePromptToEnd(sess *session.Session, prompt *session.Message) bool {
	for i, item := range sess.Messages {
		if item.Message != prompt {
			continue
		}
		sess.Messages = append(slices.Delete(sess.Messages, i, i+1), item)
		return true
	}
	return false
}

// promptOf merges user messages into one prompt, so the hooks see all of its
// text. Their parts keep the wire order. It returns warnings about the parts
// it skips.
func promptOf(messages []userMessage) (*session.Message, []string) {
	var a attachments
	for _, m := range messages {
		a.add(m.index, m.parts)
	}
	prompt := session.UserMessage(strings.Join(a.texts, "\n\n"), a.multiContent()...)
	// Keeps the client ID so a resent message is recognised.
	prompt.Message.MessageID = messages[len(messages)-1].id
	return prompt, a.warnings
}

type runner interface {
	RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event
	Resume(ctx context.Context, req runtime.ResumeRequest)
	ResumeElicitation(ctx context.Context, action tools.ElicitationAction, content map[string]any, elicitationID ...string) error
	OnBackgroundEvent(handler func(runtime.Event))
}

// stream writes the events of run as AG-UI events. It returns once the run
// has stopped, also when the client disconnects, or once it is parked on an
// interrupt: the registry owns it then.
func (s *server) stream(c echo.Context, run *liveRun, tr *translator, in *runInput) {
	w := openStream(c)
	run.gate.resume()

	reqCtx := c.Request().Context()
	unbind := context.AfterFunc(reqCtx, run.cancel)

	writeCtx := context.WithoutCancel(reqCtx)
	writable, parked := true, false
	write := func(evts []events.Event) {
		for _, ev := range evts {
			if !writable || reqCtx.Err() != nil {
				return
			}
			// Not a write failure: the client is still there.
			if err := ev.Validate(); err != nil {
				slog.ErrorContext(reqCtx, "Dropped an invalid AG-UI event", "thread_id", in.threadID, "event_type", ev.Type(), "error", err)
				tr.delivered(ev)
				continue
			}
			err := deliver(writeCtx, w, tr, ev)
			if err == nil {
				continue
			}
			slog.DebugContext(reqCtx, "AG-UI stream closed", "thread_id", in.threadID, "event_type", ev.Type(), "error", err)
			writable = false
			// The client is gone: stop the run, keep draining it. A parked
			// run waits for a resume, which may come from another client.
			if !parked {
				run.cancel()
			}
		}
	}

	write(tr.start(nil))
	var (
		confirmation *runtime.ToolCallConfirmationEvent
		// asked are the elicitations the run will raise.
		asked []*pendingElicitation
		// hold: calls of the batch still running report their result, or ask
		// for input, before the interrupt, as the runtime asks for the next
		// approval as soon as the previous one is answered.
		hold    bool
		holdEnd <-chan time.Time
	)
	for {
		held := false
		select {
		case event, ok := <-run.events:
			if !ok {
				unbind()
				for _, a := range asked {
					declineElicitation(run, a.request)
				}
				endElicitations(run)
				write(tr.end(run.ctx.Err() != nil))
				run.release()
				return
			}
			if _, mirror := event.(*runtime.ElicitationRequestEvent); mirror {
				// Already delivered through the sink.
				continue
			}
			if e, ok := event.(*runtime.ToolCallConfirmationEvent); ok {
				confirmation = e
				// A call the model did not ask for is asked by a running tool
				// (a skill), which waits for the answer: hold nothing.
				hold = tr.invocation(e.AgentName, e.ToolCall.ID) != nil
				holdEnd = time.After(s.approvals.hold)
			}
			write(tr.translate(event))
		case <-run.elicitations.ready:
		case <-holdEnd:
			// A running call may be a tool waiting to ask its own approval.
			held = true
		}
		// Whatever woke the loop: a request the sink already queued joins
		// this round.
		if fresh := run.elicitations.take(); len(fresh) > 0 {
			if len(asked) == 0 && confirmation == nil {
				hold, holdEnd = true, time.After(s.approvals.hold)
			}
			asked = append(asked, fresh...)
		}
		// A retired request no longer runs: it must not hold the interrupt.
		asked = run.elicitations.live(asked)
		if confirmation == nil && len(asked) == 0 {
			continue
		}
		if hold && !held {
			running, idle := tr.unansweredCalls()
			// Each eliciting call runs until it is answered: fewer running
			// calls means the stream lags behind the sink. Without a
			// confirmation, an idle call of the batch is about to run.
			if running != len(asked) || (confirmation == nil && idle > 0) {
				continue
			}
		}
		e := confirmation
		confirmation, holdEnd = nil, nil
		if e != nil && tr.invocation(e.AgentName, e.ToolCall.ID) == nil {
			// Answered while waiting, e.g. canceled.
			e = nil
		}
		// Held before the last check: a tool that stops waiting from now on
		// leaves the run paused.
		run.gate.pause()
		// Up to the park: a request queued since the loop woke joins too.
		asked = run.elicitations.live(append(asked, run.elicitations.take()...))
		if e == nil && len(asked) == 0 {
			run.gate.resume()
			continue
		}
		p := s.park(reqCtx, run, tr, in, e, asked, writable, unbind)
		if p != nil {
			// Parked first: a client resuming on RUN_FINISHED finds the run.
			parked = true
			write(tr.interrupt(p.interrupts()))
			return
		}
		for _, a := range asked {
			declineElicitation(run, a.request)
		}
		asked = nil
	}
}

func openStream(c echo.Context) sseStream {
	w := c.Response()
	w.Header().Set(echo.HeaderContentType, "text/event-stream")
	w.Header().Set(echo.HeaderCacheControl, "no-cache")
	w.Header().Set(echo.HeaderConnection, "keep-alive")
	w.WriteHeader(http.StatusOK)
	w.Flush()
	// The SDK writer logs every failed write.
	return sseStream{w: w, flusher: errFlusher(w.Writer), writer: sse.NewSSEWriter().WithLogger(slog.New(slog.DiscardHandler))}
}

// errFlusher flushes the innermost writer: echo's Response (also added by
// WrapMiddleware) and otelhttp's wrapper, even its FlushError, drop flush
// errors. Neither buffers.
func errFlusher(w http.ResponseWriter) *http.ResponseController {
	for {
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return http.NewResponseController(w)
		}
		w = u.Unwrap()
	}
}

// sseStream is a response the SDK writer flushes with an error: echo's Flush
// drops it, and a frame left in the buffer did not reach the client.
type sseStream struct {
	w       *echo.Response
	flusher *http.ResponseController
	writer  *sse.SSEWriter
}

func (s sseStream) Write(p []byte) (int, error) { return s.w.Write(p) }

func (s sseStream) Flush() error { return s.flusher.Flush() }

// send writes ev and flushes it. The SDK writer refuses a canceled context.
func (s sseStream) send(ctx context.Context, ev events.Event) error {
	return s.writer.WriteEvent(ctx, s, ev)
}

// deliver sends ev and, once it is flushed, confirms its state change.
func deliver(ctx context.Context, w sseStream, tr *translator, ev events.Event) error {
	if err := w.send(ctx, ev); err != nil {
		return err
	}
	tr.delivered(ev)
	return nil
}

// writeAbandoned answers the calls an abandoned interrupt left pending, in a
// run with nothing else to do.
func (s *server) writeAbandoned(c echo.Context, in *runInput, sessionID string, pending pausedCalls) {
	tr := newAbandonTranslator(sessionID, in.threadID, in.runID, pending)
	s.withInput(tr, nil, in)
	writeStream(c, in, append(tr.start(nil), tr.finish()...))
}

// writeStream streams events that no runtime produces.
func writeStream(c echo.Context, in *runInput, evts []events.Event) {
	w := openStream(c)
	ctx := c.Request().Context()
	for _, ev := range evts {
		if err := w.send(context.WithoutCancel(ctx), ev); err != nil {
			slog.DebugContext(ctx, "AG-UI stream closed", "thread_id", in.threadID, "event_type", ev.Type(), "error", err)
			return
		}
	}
}

// park hands a run waiting for a tool approval or elicitations to the
// registry. A run that cannot be parked is canceled: the runtime would wait
// for an answer forever.
func (s *server) park(ctx context.Context, run *liveRun, tr *translator, in *runInput, e *runtime.ToolCallConfirmationEvent, asked []*pendingElicitation, writable bool, unbind func() bool) *parkedRun {
	// unbind fails once the end of the request has canceled the run.
	if (e != nil && !s.approvals.enabled) || !writable || ctx.Err() != nil || !unbind() {
		run.cancel()
		return nil
	}
	var approval *pendingApproval
	if e != nil {
		approval = newApproval(ctx, e.ToolCall, tr.wireID(e.AgentName, e.ToolCall.ID))
	}
	parked := s.approvals.newParkedRun(run, in.threadID, approval, asked, tr.paused())
	if !s.approvals.park(parked) {
		run.cancel()
		return nil
	}
	return parked
}
