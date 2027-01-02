package root

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/sources"
	pathx "github.com/docker/docker-agent/pkg/path"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/remote"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/teamloader"
	"github.com/docker/docker-agent/pkg/tui"
)

// backend exposes the two-step protocol a future RPC server will mirror:
//   - LoadTeam reads the team description (config sources, model overrides,
//     prompt files) and resolves the team.
//   - CreateSession turns that result into a live runtime and session.
//
// Both --remote and the local code path implement this so runOrExec stops
// branching on f.remoteAddress.
type backend interface {
	LoadTeamRequest() runtime.LoadTeamRequest
	LoadTeam(ctx context.Context, req runtime.LoadTeamRequest) (*teamloader.LoadResult, error)

	CreateSession(ctx context.Context, loaded *teamloader.LoadResult, req runtime.CreateSessionRequest) (runtime.Runtime, *session.Session, func(), error)

	// ResumeWorkingDir looks up the existing session this run would resume
	// (--session naming a session already in the store) and returns its stored
	// working directory along with found=true. The returned directory may be
	// empty or no longer exist on disk; callers check whether it still exists
	// before reattaching, while found=true alone lets them reject conflicting
	// flags such as --worktree even when the saved path is gone. An error means
	// that the lookup failed, so the session may exist.
	ResumeWorkingDir(ctx context.Context) (dir string, found bool, err error)

	Spawner(rt runtime.Runtime) tui.SessionSpawner

	// Close releases backend-owned resources (e.g., the shared session
	// store). It is called once when the embedder is shutting down,
	// after every per-session cleanup has run.
	Close() error
}

// selectBackend picks the backend implied by the current flags.
func (f *runExecFlags) selectBackend(agentFileName string) (backend, error) {
	if f.remoteAddress != "" {
		return &remoteBackend{flags: f, agentFileName: agentFileName}, nil
	}
	agentSource, err := sources.Resolve(agentFileName, f.runConfig.EnvProvider())
	if err != nil {
		return nil, err
	}
	return &localBackend{flags: f, agentSource: agentSource}, nil
}

// localBackend builds the in-process runtime and session.
//
// The session store is owned by the backend (not by individual
// runtimes) because the TUI's session spawner reuses the same store
// across spawned sessions. Closing it inside a per-session cleanup
// would break later session lookups (issue #2872). The store is
// lazily opened on the first CreateSession call and closed once when
// Close is invoked.
type localBackend struct {
	flags       *runExecFlags
	agentSource config.Source

	storeOnce sync.Once
	storeErr  error
	store     session.Store
}

func (b *localBackend) LoadTeamRequest() runtime.LoadTeamRequest {
	return b.flags.loadTeamRequest(b.agentSource)
}

func (b *localBackend) LoadTeam(ctx context.Context, req runtime.LoadTeamRequest) (*teamloader.LoadResult, error) {
	return b.flags.loadAgentFrom(ctx, req)
}

// sessionStore returns the backend-owned session store, opening it on
// first use. The store is shared by the initial runtime and by every
// runtime spawned by [localBackend.Spawner].
func (b *localBackend) sessionStore(ctx context.Context, req runtime.CreateSessionRequest) (session.Store, error) {
	b.storeOnce.Do(func() {
		sessionDB, err := pathx.ExpandHomeDir(req.SessionDB)
		if err != nil {
			b.storeErr = err
			return
		}
		store, err := sqlitestore.New(context.WithoutCancel(ctx), sessionDB)
		if err != nil {
			b.storeErr = fmt.Errorf("creating session store: %w", err)
			return
		}
		b.store = store
	})
	return b.store, b.storeErr
}

func (b *localBackend) CreateSession(ctx context.Context, loaded *teamloader.LoadResult, req runtime.CreateSessionRequest) (runtime.Runtime, *session.Session, func(), error) {
	store, err := b.sessionStore(ctx, req)
	if err != nil {
		stopToolSets(ctx, loaded.Team)
		return nil, nil, nil, err
	}

	rt, sess, err := b.flags.createLocalRuntimeAndSession(ctx, loaded, req, store)
	if err != nil {
		stopToolSets(ctx, loaded.Team)
		return nil, nil, nil, err
	}

	var once sync.Once
	cleanup := func() {
		once.Do(func() { closeRuntime(ctx, loaded.Team, rt) })
	}
	return rt, sess, cleanup, nil
}

func (b *localBackend) Spawner(rt runtime.Runtime) tui.SessionSpawner {
	return b.flags.createSessionSpawner(b.agentSource, rt.SessionStore())
}

// ResumeWorkingDir looks up the session named by --session and returns the
// working directory it was created with along with found=true when the session
// exists in the store. It opens (and shares) the same session store
// CreateSession uses, so this peek does not pay for a second connection. Both
// explicit IDs and relative refs (e.g. "-1" for the last session) are
// honoured. It intentionally does not stat the stored directory: callers need
// to know a session is being resumed (for example, to reject --worktree) even
// if its worktree has since been removed.
func (b *localBackend) ResumeWorkingDir(ctx context.Context) (string, bool, error) {
	if b.flags.sessionID == "" {
		return "", false, nil
	}

	store, err := b.sessionStore(ctx, b.flags.createSessionRequest(""))
	if err != nil {
		return "", false, err
	}

	// Relative refs (-1, -2, ...) resolve against the shared store here, which
	// is already open at this point, so they reattach to their worktree too.
	resolvedID, err := session.ResolveSessionID(ctx, store, b.flags.sessionID)
	if err != nil {
		return "", false, fmt.Errorf("resolving session %q: %w", b.flags.sessionID, err)
	}
	sess, err := store.GetSession(ctx, resolvedID)
	if errors.Is(err, session.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("loading session %q: %w", resolvedID, err)
	}
	return sess.WorkingDir, true, nil
}

func (b *localBackend) Close() error {
	// Ensure any in-progress sessionStore initialization is observed
	// before reading b.store. If sessionStore was never called, the Do
	// runs an empty closure and b.store stays nil.
	b.storeOnce.Do(func() {})
	if b.store == nil {
		return nil
	}
	return b.store.Close()
}

// remoteBackend talks to a docker-agent server.
type remoteBackend struct {
	flags         *runExecFlags
	agentFileName string
}

func (b *remoteBackend) LoadTeamRequest() runtime.LoadTeamRequest {
	// The server resolves its own source; ours is intentionally nil. The
	// request still carries the user-level overrides so a future server
	// can apply them server-side.
	return b.flags.loadTeamRequest(nil)
}

func (b *remoteBackend) LoadTeam(context.Context, runtime.LoadTeamRequest) (*teamloader.LoadResult, error) {
	// The server owns the team; no client-side load. Returning a nil
	// LoadResult signals 'no client-side cleanup needed' to runOrExec.
	return nil, nil
}

func (b *remoteBackend) CreateSession(ctx context.Context, _ *teamloader.LoadResult, req runtime.CreateSessionRequest) (runtime.Runtime, *session.Session, func(), error) {
	token := cmp.Or(b.flags.remoteAuthToken, os.Getenv("DOCKER_AGENT_REMOTE_AUTH_TOKEN"))
	client, err := remote.NewClient(b.flags.remoteAddress, remote.WithAuthToken(token))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create remote client: %w", err)
	}

	sessTemplate := session.New(
		session.WithToolsApproved(req.ToolsApproved),
		session.WithSafetyPolicy(req.SafetyPolicy),
		session.WithTitle(strings.TrimSpace(req.Title)),
		// WorkingDir is intentionally not sent: the client checkout is not the
		// remote server's workspace. The server establishes its own workspace
		// provenance for the session it creates (see server.SessionManager).
	)

	sess, err := client.CreateSession(ctx, sessTemplate)
	if err != nil {
		return nil, nil, nil, err
	}

	rt, err := remote.NewRuntime(client,
		remote.WithRemoteCurrentAgent(req.AgentName),
		remote.WithRemoteAgentFilename(b.agentFileName),
	)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create remote runtime: %w", err)
	}

	slog.DebugContext(ctx, "Using remote runtime", "address", b.flags.remoteAddress, "agent", req.AgentName)

	cleanup := func() {
		if err := rt.Close(); err != nil {
			slog.ErrorContext(ctx, "Failed to close remote runtime", "error", err)
		}
	}
	return rt, sess, cleanup, nil
}

func (b *remoteBackend) Spawner(runtime.Runtime) tui.SessionSpawner {
	return nil
}

// ResumeWorkingDir never resolves remotely: --remote is mutually exclusive
// with --session (and with --worktree), so there is no local session to peek.
func (b *remoteBackend) ResumeWorkingDir(context.Context) (string, bool, error) {
	return "", false, nil
}

func (b *remoteBackend) Close() error {
	return nil
}
