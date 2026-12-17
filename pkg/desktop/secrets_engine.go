//go:build darwin || linux || windows

package desktop

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	secretsengine "github.com/docker/secrets-engine/client"
	clientconfig "github.com/docker/secrets-engine/client/config"
	"github.com/docker/secrets-engine/client/dockerhub"
	"github.com/docker/secrets-engine/client/realms"

	"github.com/docker/docker-agent/pkg/hubauth"
)

const (
	// secretsEngineBudget bounds a session read and how long callers wait for a lookup: the SDK has no default timeout.
	secretsEngineBudget = 5 * time.Second

	// secretsEnginePingBudget bounds the liveness check made before asking for authorization.
	secretsEnginePingBudget = time.Second

	// secretsEngineAuthorizeBudget leaves the user time to answer Docker Desktop's prompt.
	secretsEngineAuthorizeBudget = time.Minute

	// secretsEngineCooldown is how long a failing engine is skipped.
	secretsEngineCooldown = 30 * time.Second
)

var (
	errSecretsEngineCoolingDown = errors.New("secrets engine lookup failed recently, not retrying yet")
	errSecretsEngineSlow        = errors.New("secrets engine did not answer in time")
)

// authRealms are the entries [dockerhub.ClientAuth] reads: Hub sessions and their profiles.
func authRealms(staging bool) []secretsengine.Pattern {
	if staging {
		return []secretsengine.Pattern{realms.DockerHubStagingAuthentication, realms.DockerHubStagingAuthenticationMetadata}
	}
	return []secretsengine.Pattern{realms.DockerHubAuthentication, realms.DockerHubAuthenticationMetadata}
}

const secretsEngineFailureMsg = "Could not read the Docker Hub session from the secrets engine"

// defaultSecretsEngine is the engine [GetTokenWithSource] reads, created on first use.
var defaultSecretsEngine = sync.OnceValue(newSecretsEngine)

// newSecretsEngine connects to Docker Desktop's secrets engine, reading staging sessions on staging.
func newSecretsEngine() *secretsEngine {
	socketPath := clientconfig.DesktopSocketPath()
	client, err := secretsengine.New(secretsengine.WithSocketPath(socketPath))
	if err != nil {
		return &secretsEngine{clientErr: err}
	}
	staging := hubauth.Staging()
	var opts []dockerhub.Option
	if staging {
		opts = append(opts, dockerhub.Staging())
	}
	return &secretsEngine{client: client.HubAuth(opts...), engine: client, socketPath: socketPath, authPatterns: authRealms(staging)}
}

// engineAPI is the part of the secrets engine that gates access to sessions.
type engineAPI interface {
	Authorize(ctx context.Context, patterns ...secretsengine.Pattern) (secretsengine.AuthorizeResponse, error)
	Version(ctx context.Context) (secretsengine.DaemonVersion, error)
}

// secretsEngine reads Docker Hub sessions from the secrets engine, sharing lookups and cooling down after failures.
type secretsEngine struct {
	client       dockerhub.ClientAuth
	engine       engineAPI
	socketPath   string
	authPatterns []secretsengine.Pattern
	clientErr    error
	logger       *slog.Logger // nil logs to slog.Default()

	// Only run touches these, and runs never overlap.
	authorized      bool
	authorizedUntil time.Time // zero means the decision never expires

	mu          sync.Mutex
	nextAttempt time.Time            // earliest time the engine may be asked again
	reported    bool                 // the current run of failures was logged as a warning
	inflight    *secretsEngineLookup // the lookup callers share, nil when none runs
	last        *secretsEngineLookup // the lookup that ended last, nil before the first
	lastFound   *secretsEngineLookup // the latest successful lookup, if its session is usable
	lastErr     error                // why the last lookup failed, nil when it didn't
}

// secretsEngineLookup is one session lookup shared by concurrent callers.
type secretsEngineLookup struct {
	done     chan struct{} // closed once session and err are set
	deadline time.Time     // callers stop waiting here, the lookup may go on
	finished time.Time
	session  dockerhub.UserSession
	err      error
}

// awaitSecretsEngineToken is [secretsEngineToken] for callers with nothing else to offer: it outwaits a
// lookup still pending, such as a Docker Desktop prompt the user has not answered yet, and uses one that
// ended since the caller started.
func awaitSecretsEngineToken(ctx context.Context, since time.Time) (string, DockerHubInfo, bool) {
	if session, ok, err := defaultSecretsEngine().awaitPending(ctx, since); ok {
		return usableSecretsEngineToken(ctx, session, err)
	}
	return secretsEngineToken(ctx)
}

// secretsEngineToken returns a usable token from the secrets engine and its account, and caches both.
func secretsEngineToken(ctx context.Context) (string, DockerHubInfo, bool) {
	session, err := defaultSecretsEngine().fetch(ctx)
	return usableSecretsEngineToken(ctx, session, err)
}

// usableSecretsEngineToken validates a looked-up session and caches its token and account.
func usableSecretsEngineToken(ctx context.Context, session dockerhub.UserSession, err error) (string, DockerHubInfo, bool) {
	token, claims := session.AccessToken, session.Claims
	switch {
	case err != nil:
		slog.DebugContext(ctx, "Skipping the secrets engine", "error", err)
		return "", DockerHubInfo{}, false
	case token == "":
		slog.DebugContext(ctx, "No Docker Hub session in the secrets engine")
		return "", DockerHubInfo{}, false
	case claims.Username == "":
		slog.WarnContext(ctx, "The secrets engine served a session without an account",
			"fingerprint", tokenFingerprint(token))
		return "", DockerHubInfo{}, false
	case claims.ExpiresAt == nil || hubauth.ExpiringAt(claims.ExpiresAt.Time):
		slog.DebugContext(ctx, "The secrets engine served a session that expired, is about to, or has no expiry",
			"fingerprint", tokenFingerprint(token),
			"expires_at", sessionExpiry(session))
		return "", DockerHubInfo{}, false
	case wasRejected(token):
		slog.DebugContext(ctx, "The secrets engine served a token Docker refused",
			"fingerprint", tokenFingerprint(token))
		return "", DockerHubInfo{}, false
	}

	account := DockerHubInfo{Username: claims.Username, Email: claims.Email}
	if !rememberSession(token, SourceSecretsEngine, account, claims.ExpiresAt.Time) {
		return "", DockerHubInfo{}, false
	}
	return token, account, true
}

func sessionExpiry(session dockerhub.UserSession) string {
	if exp := session.Claims.ExpiresAt; exp != nil && !exp.IsZero() {
		return exp.UTC().Format(time.RFC3339)
	}
	return "none"
}

// SecretsEngineError returns the last lookup error, or a timeout error while a lookup is still running.
func SecretsEngineError() error {
	return defaultSecretsEngine().lastError()
}

// fetch waits at most half of ctx's remaining time for the shared lookup, and never past its deadline.
func (e *secretsEngine) fetch(ctx context.Context) (dockerhub.UserSession, error) {
	lookup, err := e.join(ctx)
	if err != nil {
		return dockerhub.UserSession{}, err
	}

	wait, cancel := context.WithTimeout(ctx, secretsEngineWait(ctx, lookup))
	defer cancel()

	select {
	case <-lookup.done:
		return lookup.session, lookup.err
	case <-wait.Done():
		if err := ctx.Err(); err != nil {
			return dockerhub.UserSession{}, err
		}
		return dockerhub.UserSession{}, errSecretsEngineSlow
	}
}

// secretsEngineWait is how long ctx's caller may wait for the lookup.
func secretsEngineWait(ctx context.Context, lookup *secretsEngineLookup) time.Duration {
	wait := time.Until(lookup.deadline)
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline)/2)
	}
	return wait
}

// join returns the running lookup, or starts one.
func (e *secretsEngine) join(ctx context.Context) (*secretsEngineLookup, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if lookup := e.inflight; lookup != nil {
		return lookup, nil
	}
	if time.Now().Before(e.nextAttempt) {
		return nil, errSecretsEngineCoolingDown
	}

	lookup := &secretsEngineLookup{done: make(chan struct{}), deadline: time.Now().Add(secretsEngineBudget)}
	e.inflight = lookup
	go e.run(context.WithoutCancel(ctx), lookup)
	return lookup, nil
}

// run reads the session; a failure is logged and starts the cooldown.
func (e *secretsEngine) run(ctx context.Context, lookup *secretsEngineLookup) {
	session, err := e.session(ctx)
	if err != nil {
		e.logError(ctx, err)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.nextAttempt = time.Now().Add(secretsEngineCooldown)
	} else {
		e.reported = false
	}
	e.lastErr = err
	e.inflight = nil
	lookup.session, lookup.err, lookup.finished = session, err, time.Now()
	e.last = lookup
	switch {
	case err != nil: // a failed read says nothing about the session
	case sessionUsable(session):
		e.lastFound = lookup
	default:
		e.lastFound = nil
	}
	close(lookup.done)
}

// wait blocks until the running lookup, if any, ends.
func (e *secretsEngine) wait() {
	e.mu.Lock()
	lookup := e.inflight
	e.mu.Unlock()
	if lookup != nil {
		<-lookup.done
	}
}

// sessionUsable reports whether a session carries a token worth serving.
func sessionUsable(session dockerhub.UserSession) bool {
	claims := session.Claims
	return session.AccessToken != "" && claims.Username != "" &&
		claims.ExpiresAt != nil && !hubauth.ExpiringAt(claims.ExpiresAt.Time) &&
		!wasRejected(session.AccessToken)
}

// awaitPending returns the outcome of a lookup, once it ends: one that found a usable session since the given time,
// else the running one, else one that ended since. It reports false when there is none, or when ctx is done first.
func (e *secretsEngine) awaitPending(ctx context.Context, since time.Time) (dockerhub.UserSession, bool, error) {
	e.mu.Lock()
	lookup := e.inflight
	switch {
	case e.lastFound != nil && !e.lastFound.finished.Before(since) && sessionUsable(e.lastFound.session):
		lookup = e.lastFound
	case lookup == nil && e.last != nil && !e.last.finished.Before(since):
		lookup = e.last
	}
	e.mu.Unlock()
	if lookup == nil {
		return dockerhub.UserSession{}, false, nil
	}
	select {
	case <-lookup.done:
		return lookup.session, true, lookup.err
	case <-ctx.Done():
		return dockerhub.UserSession{}, false, nil
	}
}

// lastError reports failures without waiting for a lookup the caller already stopped waiting for.
func (e *secretsEngine) lastError() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.inflight != nil {
		return errSecretsEngineSlow
	}
	return e.lastErr
}

// session returns the default account's session, or none when signed out; a missing or non-JWT token fails.
func (e *secretsEngine) session(ctx context.Context) (dockerhub.UserSession, error) {
	if e.clientErr != nil {
		return dockerhub.UserSession{}, e.clientErr
	}

	if err := e.authorize(ctx); err != nil {
		return dockerhub.UserSession{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, secretsEngineBudget)
	defer cancel()

	session, err := e.client.GetDefaultSession(ctx)
	switch {
	case err == nil:
		return session, nil
	case errors.Is(err, dockerhub.ErrInvalidAccessToken), errors.Is(err, dockerhub.ErrMissingAccessToken):
		return dockerhub.UserSession{}, err
	case errors.Is(err, dockerhub.ErrNoSession):
		return dockerhub.UserSession{}, nil
	default:
		return dockerhub.UserSession{}, err
	}
}

// authorize asks the engine for access to the Docker sessions unless a decision still holds.
func (e *secretsEngine) authorize(ctx context.Context) error {
	if e.authorized && (e.authorizedUntil.IsZero() || time.Now().Before(e.authorizedUntil)) {
		return nil
	}
	e.authorized, e.authorizedUntil = false, time.Time{}

	if err := e.ping(ctx); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, secretsEngineAuthorizeBudget)
	defer cancel()

	resp, err := e.engine.Authorize(ctx, e.authPatterns...)
	if err == nil && !resp.Allow {
		err = secretsengine.ErrAccessDenied
	}
	if err != nil {
		return fmt.Errorf("authorizing access to the Docker Hub session: %w", err)
	}
	e.authorized, e.authorizedUntil = true, resp.Expiry
	return nil
}

// ping fails fast on an engine that doesn't answer, so the prompt isn't waited on for nothing.
func (e *secretsEngine) ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, secretsEnginePingBudget)
	defer cancel()

	_, err := e.engine.Version(ctx)
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*secretsengine.ConnectError](err); !ok && errors.Is(err, context.DeadlineExceeded) {
		return &secretsengine.ConnectError{Reason: secretsengine.ReasonTimeout, SocketPath: e.socketPath, Err: err}
	}
	return err
}

// logError warns once per run of failures, except for a missing engine.
func (e *secretsEngine) logError(ctx context.Context, err error) {
	level := slog.LevelWarn
	if errors.Is(err, secretsengine.ErrSecretsEngineNotRunning) || e.failureReported() {
		level = slog.LevelDebug
	}
	args := []any{"error", err}
	if connErr, ok := errors.AsType[*secretsengine.ConnectError](err); ok && connErr.Hint() != "" {
		args = append(args, "hint", connErr.Hint())
	}
	cmp.Or(e.logger, slog.Default()).Log(ctx, level, secretsEngineFailureMsg, args...)
}

// failureReported reports whether this run of failures was already warned about.
func (e *secretsEngine) failureReported() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	reported := e.reported
	e.reported = true
	return reported
}
