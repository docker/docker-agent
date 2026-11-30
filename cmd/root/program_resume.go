package root

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/sources"
	pathx "github.com/docker/docker-agent/pkg/path"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/programresume"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui"
	"github.com/docker/docker-agent/pkg/userconfig"
)

type (
	resumeTokenKey    struct{}
	resumeReporterKey struct{}
)

// resumeTTYCheck reports whether stdin and stdout are interactive terminals.
// Overridden only in unit tests that exercise non-TTY harnesses.
var resumeTTYCheck = func() bool {
	return isatty.IsTerminal(os.Stdin.Fd()) && isatty.IsTerminal(os.Stdout.Fd())
}

const (
	defaultResumeThrottle      = time.Second
	defaultResumeRefresh       = 12 * time.Hour
	defaultResumeDeleteTimeout = 100 * time.Millisecond
	defaultResumeCloseTimeout  = 2 * time.Second
)

type resumeReporter struct {
	ctx             context.Context //nolint:containedctx // Reporter is scoped to this invocation.
	token           string
	instanceID      string
	command         []string
	agent           string
	agentCanonical  string
	configDir       string
	dataDir         string
	sessionDB       string
	out             io.Writer
	throttleWindow  time.Duration
	refreshInterval time.Duration
	deleteTimeout   time.Duration
	closeTimeout    time.Duration

	// ioMu serializes persistence and stdout writes; never acquire ioMu while holding mu.
	ioMu   sync.Mutex
	pruned bool
	wg     sync.WaitGroup

	// mu protects in-memory coordination fields only and is never held across I/O.
	mu                sync.Mutex
	store             *programresume.InstanceStore
	last              string
	lastStateJSON     string
	lastSavedAt       time.Time
	lastSnapshot      *tui.ProgramResumeSnapshot
	hasPersistedState bool
	hasTerminalReport bool
	pinnedCWDs        map[string]string
	lastCheck         time.Time
	lastCheckedKey    string
	force             bool
	current           string
	generation        uint64
	checking          bool
	cleared           bool
	closing           bool
	closed            bool
	wanted            *resumeLookup
	retryTimer        *time.Timer
	refreshTimer      *time.Timer
	stopCtxCancel     func() bool
}

func programResumeFromContext(ctx context.Context) *resumeReporter {
	r, _ := ctx.Value(resumeReporterKey{}).(*resumeReporter)
	return r
}

func buildResumeCommand(executable, absDataDir string, explicitDataDir bool, instanceID string) []string {
	if explicitDataDir {
		return []string{executable, "--data-dir", absDataDir, "run", "--resume-instance", instanceID}
	}
	return []string{executable, "run", "--resume-instance", instanceID}
}

func dataDirExplicitlyConfigured(cmd *cobra.Command) bool {
	if cmd != nil && (cmd.Flags().Changed("data-dir") || cmd.InheritedFlags().Changed("data-dir")) {
		return true
	}
	return os.Getenv(envDataDir) != ""
}

// withProgramResume attaches an instance reporter to ctx when the invocation
// can be safely reproduced via --resume-instance. Prompts, attachments,
// environment overrides, and unsupported flags are deliberately not reported.
func (f *runExecFlags) withProgramResume(ctx context.Context, cmd *cobra.Command, args []string, useTUI bool) context.Context {
	token, _ := ctx.Value(resumeTokenKey{}).(string)
	if !programresume.ValidToken(token) || !useTUI || !resumeTTYCheck() || len(args) != 1 {
		return ctx
	}
	if f.lean || f.sandbox || f.sandboxOptions.Cloud || f.remoteAddress != "" ||
		f.recordPath != "" || f.fakeResponses != "" || f.dryRun || f.tour ||
		f.exitAfterResponse || f.sessionReadOnly || f.worktree || f.worktreePR != "" {
		return ctx
	}
	if !resumeFlagsSupported(cmd) || resumeEnvironmentChangesTarget(ctx, f) {
		return ctx
	}
	agent, agentCanonical, ok := resolveResumeAgent(args[0])
	if !ok {
		return ctx
	}
	executable, err := os.Executable()
	if err != nil || !filepath.IsAbs(executable) {
		return ctx
	}
	db, err := pathx.ExpandHomeDir(sessionDBPath(f.sessionDB))
	if err != nil {
		return ctx
	}
	db, err = filepath.Abs(db)
	if err != nil {
		return ctx
	}
	configDir, err := filepath.Abs(paths.GetConfigDir())
	if err != nil {
		return ctx
	}
	dataDir, err := filepath.Abs(paths.GetDataDir())
	if err != nil {
		return ctx
	}
	instanceID, err := programresume.NewInstanceID()
	if err != nil {
		return ctx
	}
	explicitDataDir := dataDirExplicitlyConfigured(cmd)
	r := &resumeReporter{
		ctx:            ctx,
		token:          token,
		instanceID:     instanceID,
		command:        buildResumeCommand(executable, dataDir, explicitDataDir, instanceID),
		agent:          agent,
		agentCanonical: agentCanonical,
		configDir:      configDir,
		dataDir:        dataDir,
		sessionDB:      db,
		out:            os.Stdout,
	}
	return context.WithValue(ctx, resumeReporterKey{}, r)
}

func resolveResumeAgent(arg string) (absPath, canonicalPath string, ok bool) {
	if arg == "" || slices.Contains(sources.BuiltinAgentNames(), arg) || config.IsOCIReference(arg) || config.IsURLReference(arg) {
		return "", "", false
	}
	userCfg, err := userconfig.Load()
	if err != nil {
		return "", "", false
	}
	if _, isAlias := userCfg.GetAlias(arg); isAlias {
		return "", "", false
	}
	absPath = arg
	if !filepath.IsAbs(absPath) {
		absPath, err = filepath.Abs(absPath)
		if err != nil {
			return "", "", false
		}
	}
	info, err := os.Stat(absPath)
	if err != nil || !info.Mode().IsRegular() {
		return "", "", false
	}
	canonicalPath, err = filepath.EvalSymlinks(absPath)
	if err != nil || !filepath.IsAbs(canonicalPath) {
		return "", "", false
	}
	return absPath, canonicalPath, true
}

func (r *resumeReporter) openStore() error {
	r.ioMu.Lock()
	defer r.ioMu.Unlock()
	r.mu.Lock()
	if r.store != nil {
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()
	if _, err := os.Lstat(r.dataDir); errors.Is(err, os.ErrNotExist) {
		_ = os.MkdirAll(r.dataDir, 0o700)
	}
	store, err := programresume.OpenInstanceStore(r.dataDir)
	if err != nil {
		return err
	}
	if err := ensureResumeConfigDir(r.configDir); err != nil {
		_ = store.Close()
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.store = store
	return nil
}

func ensureResumeConfigDir(configDir string) error {
	if configDir == "" {
		return errors.New("resume config directory is empty")
	}
	if info, err := os.Stat(configDir); err == nil {
		if !info.IsDir() {
			return errors.New("resume config directory is not a directory")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := os.Lstat(configDir); err == nil {
		return errors.New("resume config directory is unavailable")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return err
	}
	info, err := os.Stat(configDir)
	if err != nil || !info.IsDir() {
		return errors.New("resume config directory is unavailable")
	}
	return nil
}

func (r *resumeReporter) closeStore() {
	r.mu.Lock()
	if r.closing || r.closed {
		r.mu.Unlock()
		return
	}
	r.closing = true
	r.stopRetryTimerLocked()
	r.stopRefreshTimerLocked()
	if r.stopCtxCancel != nil {
		r.stopCtxCancel()
		r.stopCtxCancel = nil
	}
	store := r.store
	cleared := r.cleared
	timeout := r.closeTimeout
	if timeout <= 0 {
		timeout = defaultResumeCloseTimeout
	}
	r.mu.Unlock()

	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	timedOut := false
	select {
	case <-done:
	case <-time.After(timeout):
		timedOut = true
	}

	r.mu.Lock()
	r.closed = true
	r.generation++
	r.wanted = nil
	r.mu.Unlock()

	if timedOut {
		// Stalled I/O (such as a wedged PTY or mount): do not block shutdown past
		// closeTimeout, trigger best-effort deletion asynchronously on intentional
		// exit, and leave store open until process exit so in-flight I/O never races Close.
		if cleared && store != nil {
			instanceID := r.instanceID
			go func() { _ = store.Delete(instanceID) }()
		}
		return
	}

	r.ioMu.Lock()
	defer r.ioMu.Unlock()
	r.mu.Lock()
	store = r.store
	r.store = nil
	r.mu.Unlock()

	if store != nil {
		_ = store.Close()
	}
}

func sameResumeDirectory(a, b string) bool {
	left, err := os.Stat(a)
	if err != nil || !left.IsDir() {
		return false
	}
	right, err := os.Stat(b)
	return err == nil && right.IsDir() && os.SameFile(left, right)
}

func resumeEnvironmentChangesTarget(ctx context.Context, f *runExecFlags) bool {
	env := f.runConfig.EnvProvider()
	for _, name := range []string{envModelsGateway, cagentEnvModelsGateway, envDefaultModel, cagentEnvDefaultModel} {
		if value, _ := env.Get(ctx, name); value != "" {
			return true
		}
	}
	return false
}

func changedFlagsAllowed(cmd *cobra.Command, allowed ...string) bool {
	supported := true
	check := func(flag *pflag.Flag) {
		if flag.Changed && !slices.Contains(allowed, flag.Name) {
			supported = false
		}
	}
	cmd.Flags().VisitAll(check)
	cmd.InheritedFlags().VisitAll(check)
	return supported
}

func resumeFlagsSupported(cmd *cobra.Command) bool {
	return changedFlagsAllowed(cmd, "config-dir", "data-dir", "session", "session-db", "resume-instance")
}

func resumeInstanceFlagsSupported(cmd *cobra.Command) bool {
	return changedFlagsAllowed(cmd, "resume-instance", "data-dir")
}

type resumeLookup struct {
	key        string
	snapshot   tui.ProgramResumeSnapshot
	generation uint64
	force      bool
	refresh    bool
	invalidate bool
	finalClear bool
}

func writePermissionsKey(b *strings.Builder, p *session.PermissionsConfig) {
	if p == nil {
		return
	}
	for _, list := range [][]string{p.Allow, p.Ask, p.Deny} {
		b.WriteByte('\x02')
		for _, item := range list {
			b.WriteString(item)
			b.WriteByte('\x03')
		}
	}
}

func snapshotKey(command []string, instanceID string, snapshot tui.ProgramResumeSnapshot) string {
	var b strings.Builder
	b.WriteString(strings.Join(command, "\x00"))
	b.WriteByte('\x00')
	b.WriteString(instanceID)
	b.WriteByte('\x00')
	b.WriteString(strconv.Itoa(snapshot.ActiveIndex))
	for _, tab := range snapshot.Tabs {
		b.WriteByte('\x01')
		b.WriteString(tab.SessionID)
		b.WriteByte('\x00')
		b.WriteString(tab.WorkingDir)
		b.WriteByte('\x00')
		b.WriteString(string(tab.Safety))
		b.WriteByte('\x00')
		writePermissionsKey(&b, tab.Permissions)
		b.WriteByte('\x00')
		if tab.Pending {
			b.WriteByte('1')
		} else {
			b.WriteByte('0')
		}
	}
	return b.String()
}

// update snapshots UI-owned tab state and delegates persistence and terminal I/O
// to a background worker so UI updates never block on fsync or stdout writes.
func (r *resumeReporter) update(snapshot tui.ProgramResumeSnapshot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil || r.closing || r.closed || r.cleared {
		return
	}
	if len(snapshot.Tabs) == 0 || snapshot.ActiveIndex < 0 || snapshot.ActiveIndex >= len(snapshot.Tabs) {
		r.queueInvalidationLocked()
		return
	}
	active := snapshot.Tabs[snapshot.ActiveIndex]
	if active.Pending || active.SessionID == "" || active.Store == nil {
		r.queueInvalidationLocked()
		return
	}
	if _, ok := active.Store.(session.ResumeMetadataStore); !ok {
		r.queueInvalidationLocked()
		return
	}
	key := snapshotKey(r.command, r.instanceID, snapshot)
	snapCopy := snapshot
	r.lastSnapshot = &snapCopy
	if key != r.current {
		r.current = key
		r.generation++
		r.wanted = nil
	}
	job := &resumeLookup{key: key, snapshot: snapshot, generation: r.generation, force: r.force}
	r.force = false
	if r.checking {
		// Coalesce into one trailing recheck; same-key updates can signal that
		// a session finished persisting while the in-flight lookup ran.
		if r.wanted != nil && !r.wanted.invalidate && r.wanted.key == job.key && r.wanted.generation == job.generation {
			job.force = job.force || r.wanted.force
		}
		r.wanted = job
		return
	}
	r.startWorkerLocked(job)
}

func (r *resumeReporter) queueInvalidationLocked() {
	r.stopRetryTimerLocked()
	r.stopRefreshTimerLocked()
	r.lastSnapshot = nil
	r.current = ""
	r.lastCheckedKey = ""
	r.generation++
	r.wanted = nil
	if !r.hasPersistedState && !r.hasTerminalReport && !r.checking {
		return
	}
	job := &resumeLookup{generation: r.generation, invalidate: true}
	if r.checking {
		r.wanted = job
		return
	}
	r.startWorkerLocked(job)
}

func (r *resumeReporter) throttleDuration() time.Duration {
	if r.throttleWindow > 0 {
		return r.throttleWindow
	}
	return defaultResumeThrottle
}

func (r *resumeReporter) refreshDuration() time.Duration {
	if r.refreshInterval > 0 {
		return r.refreshInterval
	}
	return defaultResumeRefresh
}

func (r *resumeReporter) clearDeleteDuration() time.Duration {
	if r.deleteTimeout > 0 {
		return r.deleteTimeout
	}
	return defaultResumeDeleteTimeout
}

func (r *resumeReporter) stopTimers() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopRetryTimerLocked()
	r.stopRefreshTimerLocked()
}

func (r *resumeReporter) stopRetryTimerLocked() {
	if r.retryTimer != nil {
		r.retryTimer.Stop()
		r.retryTimer = nil
	}
}

func (r *resumeReporter) stopRefreshTimerLocked() {
	if r.refreshTimer != nil {
		r.refreshTimer.Stop()
		r.refreshTimer = nil
	}
}

func (r *resumeReporter) ensureCtxCancelStopLocked() {
	if r.stopCtxCancel == nil {
		r.stopCtxCancel = context.AfterFunc(r.ctx, r.stopTimers)
	}
}

func (r *resumeReporter) scheduleRefreshLocked() {
	r.stopRefreshTimerLocked()
	if r.ctx.Err() != nil || r.closing || r.closed || r.cleared || !r.hasPersistedState || r.lastSnapshot == nil || r.current == "" {
		return
	}
	r.ensureCtxCancelStopLocked()
	delay := r.refreshDuration()
	if !r.lastSavedAt.IsZero() {
		delay = max(delay-time.Since(r.lastSavedAt), time.Millisecond)
	}
	gen := r.generation
	r.refreshTimer = time.AfterFunc(delay, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.refreshTimer = nil
		if r.ctx.Err() != nil || r.closing || r.closed || r.cleared || !r.hasPersistedState || r.lastSnapshot == nil || r.generation != gen {
			return
		}
		job := &resumeLookup{key: r.current, snapshot: *r.lastSnapshot, generation: r.generation, refresh: true}
		if r.checking {
			if r.wanted == nil {
				r.wanted = job
			}
			return
		}
		r.startWorkerLocked(job)
	})
}

func (r *resumeReporter) rearmRefreshForGeneration(generation uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() == nil && !r.closing && !r.closed && !r.cleared && r.hasPersistedState && r.generation == generation {
		r.scheduleRefreshLocked()
	}
}

func (r *resumeReporter) scheduleThrottleRetryLocked(job *resumeLookup, delay time.Duration) {
	if r.closing || r.closed {
		return
	}
	r.wanted = job
	r.ensureCtxCancelStopLocked()
	if r.retryTimer != nil {
		r.retryTimer.Stop()
	}
	gen := job.generation
	r.retryTimer = time.AfterFunc(delay, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.retryTimer = nil
		if r.ctx.Err() != nil || r.closing || r.closed || r.cleared || r.checking || r.wanted == nil || r.wanted.generation != gen {
			return
		}
		next := r.wanted
		r.wanted = nil
		r.startWorkerLocked(next)
	})
}

func (r *resumeReporter) startWorkerLocked(job *resumeLookup) {
	if r.closing || r.closed {
		return
	}
	if !job.invalidate {
		throttle := r.throttleDuration()
		if job.key == r.lastCheckedKey && !job.force && !job.refresh {
			if elapsed := time.Since(r.lastCheck); elapsed < throttle {
				r.scheduleThrottleRetryLocked(job, throttle-elapsed)
				return
			}
		}
		r.stopRetryTimerLocked()
		r.lastCheck = time.Now()
		r.lastCheckedKey = job.key
	} else {
		r.stopRetryTimerLocked()
	}
	r.checking = true
	r.wg.Add(1)
	go r.runWorker(job)
}

func (r *resumeReporter) resolveSnapshotTabs(snapshot tui.ProgramResumeSnapshot) ([]programresume.Tab, string, string, error) {
	if err := verifyResumeAgentFile(r.agent, r.agentCanonical); err != nil {
		return nil, "", "", err
	}
	var (
		tabs            []programresume.Tab
		activeID        string
		activeCanonical string
		seen            = make(map[string]bool, len(snapshot.Tabs))
	)
	for i, tab := range snapshot.Tabs {
		isActive := i == snapshot.ActiveIndex
		if tab.SessionID == "" || tab.Store == nil {
			if isActive {
				return nil, "", "", os.ErrInvalid
			}
			continue
		}
		reader, ok := tab.Store.(session.ResumeMetadataStore)
		if !ok {
			return nil, "", "", os.ErrInvalid
		}
		stored, err := reader.ResumeMetadata(r.ctx, tab.SessionID)
		if err != nil {
			if errors.Is(err, session.ErrNotFound) && !isActive {
				// Fresh, unpersisted background tab: omit until persisted.
				continue
			}
			return nil, "", "", err
		}
		if stored == nil || stored.ID != tab.SessionID {
			return nil, "", "", os.ErrInvalid
		}
		storedPermHash := sessionPermissionsHash(stored.ClonePermissions())
		if !tab.Pending {
			if stored.WorkingDir != tab.WorkingDir || stored.GetSafetyPolicy() != tab.Safety || storedPermHash != sessionPermissionsHash(tab.Permissions) {
				return nil, "", "", os.ErrInvalid
			}
		}
		dir, canonical, err := resolveResumeWorkspace(r.ctx, stored)
		if err != nil {
			return nil, "", "", err
		}
		if seen[stored.ID] {
			return nil, "", "", os.ErrInvalid
		}
		seen[stored.ID] = true
		tabs = append(tabs, programresume.Tab{
			SessionID:       stored.ID,
			WorkingDir:      dir,
			Canonical:       canonical,
			Safety:          string(stored.GetSafetyPolicy()),
			PermissionsHash: storedPermHash,
		})
		if isActive {
			activeID = stored.ID
			activeCanonical = canonical
		}
	}
	if activeID == "" || activeCanonical == "" {
		return nil, "", "", os.ErrInvalid
	}
	return tabs, activeID, activeCanonical, nil
}

func (r *resumeReporter) runWorker(job *resumeLookup) {
	defer r.wg.Done()
	for job != nil {
		r.executeJob(job)

		r.mu.Lock()
		if r.closed || r.wanted == nil || (!r.wanted.finalClear && (r.ctx.Err() != nil || r.closing || r.cleared)) {
			r.checking = false
			r.mu.Unlock()
			return
		}
		next := r.wanted
		r.wanted = nil
		if !next.invalidate {
			throttle := r.throttleDuration()
			if next.key == r.lastCheckedKey && !next.force && !next.refresh {
				if elapsed := time.Since(r.lastCheck); elapsed < throttle {
					r.checking = false
					r.scheduleThrottleRetryLocked(next, throttle-elapsed)
					r.mu.Unlock()
					return
				}
			}
			r.stopRetryTimerLocked()
			r.lastCheck = time.Now()
			r.lastCheckedKey = next.key
		} else {
			r.stopRetryTimerLocked()
		}
		r.mu.Unlock()
		job = next
	}
}

func (r *resumeReporter) executeJob(job *resumeLookup) {
	if job.invalidate {
		r.executeInvalidation(job)
		return
	}
	r.executeReport(job)
}

func (r *resumeReporter) executeInvalidation(job *resumeLookup) {
	r.ioMu.Lock()
	defer r.ioMu.Unlock()
	r.mu.Lock()
	if r.closed || (!job.finalClear && (r.ctx.Err() != nil || r.cleared || r.generation != job.generation)) {
		r.mu.Unlock()
		return
	}
	store := r.store
	needDelete := r.hasPersistedState || job.finalClear
	needClear := r.ctx.Err() == nil && r.hasTerminalReport
	r.mu.Unlock()
	r.performClearIO(store, needDelete, needClear)
}

func (r *resumeReporter) executeReport(job *resumeLookup) {
	tabs, activeID, activeCanonical, err := r.resolveSnapshotTabs(job.snapshot)

	r.ioMu.Lock()
	defer r.ioMu.Unlock()

	r.mu.Lock()
	if r.ctx.Err() != nil || r.closed || r.cleared || r.current != job.key || r.generation != job.generation {
		r.mu.Unlock()
		return
	}
	if err == nil {
		for _, tab := range tabs {
			pinKey := tab.SessionID + "\x00" + tab.WorkingDir
			if pinned, ok := r.pinnedCWDs[pinKey]; ok && tab.Canonical != pinned {
				err = os.ErrInvalid
				break
			}
		}
	}
	store := r.store
	needDelete := r.hasPersistedState
	needClear := r.hasTerminalReport
	if err != nil {
		r.mu.Unlock()
		r.performClearIO(store, needDelete, needClear)
		return
	}
	state := programresume.Instance{
		Version:        programresume.Version(),
		Agent:          r.agent,
		AgentCanonical: r.agentCanonical,
		ConfigDir:      r.configDir,
		DataDir:        r.dataDir,
		SessionDB:      r.sessionDB,
		Tabs:           tabs,
		Active:         activeID,
	}
	encoded, marshalErr := json.Marshal(state)
	if marshalErr != nil {
		r.mu.Unlock()
		r.performClearIO(store, needDelete, needClear)
		return
	}
	stateJSON := string(encoded)
	unchanged := stateJSON == r.lastStateJSON && !job.force && r.last != ""
	lastSavedAt := r.lastSavedAt
	refreshWindow := r.refreshDuration()
	r.mu.Unlock()

	if store == nil {
		r.performClearIO(nil, false, needClear)
		return
	}
	if !job.refresh && unchanged && !lastSavedAt.IsZero() && time.Since(lastSavedAt) < refreshWindow && store.Exists(r.instanceID) {
		r.rearmRefreshForGeneration(job.generation)
		return
	}
	if !r.pruned {
		r.pruned = true
		store.Prune(time.Now(), programresume.StaleInstanceMaxAge, r.instanceID)
	}
	r.mu.Lock()
	abortedBeforeSave := r.ctx.Err() != nil || r.closed || r.cleared || r.generation != job.generation
	r.mu.Unlock()
	if abortedBeforeSave {
		return
	}
	if saveErr := store.Save(r.instanceID, state); saveErr != nil {
		if r.ctx.Err() == nil {
			r.performClearIO(store, needDelete, needClear)
		}
		return
	}

	r.mu.Lock()
	if r.cleared {
		r.hasPersistedState = false
		r.lastStateJSON = ""
		r.lastSavedAt = time.Time{}
		r.mu.Unlock()
		_ = store.Delete(r.instanceID)
		return
	}
	r.hasPersistedState = true
	r.lastStateJSON = stateJSON
	r.lastSavedAt = time.Now()
	if r.ctx.Err() != nil || r.closed || r.generation != job.generation {
		r.mu.Unlock()
		return
	}
	if unchanged {
		r.scheduleRefreshLocked()
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()

	report := programresume.Report(r.token, os.Getpid(), time.Now(), r.command, activeCanonical)
	if report == "" {
		if r.ctx.Err() == nil {
			r.performClearIO(store, true, needClear)
		}
		return
	}
	if n, writeErr := io.WriteString(r.out, report); writeErr != nil || n != len(report) {
		if r.ctx.Err() == nil {
			r.performClearIO(store, true, needClear)
		}
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.hasTerminalReport = true
	r.last = job.key
	if r.pinnedCWDs == nil {
		r.pinnedCWDs = make(map[string]string)
	}
	for _, tab := range tabs {
		r.pinnedCWDs[tab.SessionID+"\x00"+tab.WorkingDir] = tab.Canonical
	}
	r.scheduleRefreshLocked()
}

func (r *resumeReporter) resumed() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.force = true
	r.generation++
}

// clear marks the reporter intentionally exited, removes any saved instance
// file within a short bound independent of stdout writes (so forced TUI exit
// on a wedged terminal cannot leave stale resume state behind), and dispatches
// OSC clear output to the background worker without blocking the UI loop.
func (r *resumeReporter) clear() {
	r.mu.Lock()
	if r.ctx.Err() != nil || r.closing || r.closed || r.cleared {
		r.mu.Unlock()
		return
	}
	r.cleared = true
	r.generation++
	r.current = ""
	r.lastSnapshot = nil
	r.wanted = nil
	r.stopRetryTimerLocked()
	r.stopRefreshTimerLocked()
	store := r.store
	needImmediateDelete := store != nil && (r.hasPersistedState || r.checking)
	deleteWait := r.clearDeleteDuration()
	if r.hasPersistedState || r.hasTerminalReport || r.checking {
		job := &resumeLookup{generation: r.generation, invalidate: true, finalClear: true}
		if r.checking {
			r.wanted = job
		} else {
			r.startWorkerLocked(job)
		}
	}
	if !needImmediateDelete {
		r.mu.Unlock()
		return
	}
	deleted := make(chan struct{})
	r.wg.Add(1)
	r.mu.Unlock()

	go r.deleteInstanceAsync(store, deleted)
	select {
	case <-deleted:
	case <-time.After(deleteWait):
	}
}

func (r *resumeReporter) deleteInstanceAsync(store *programresume.InstanceStore, done chan<- struct{}) {
	defer r.wg.Done()
	defer close(done)
	if store == nil {
		return
	}
	err := store.Delete(r.instanceID)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.hasPersistedState = false
		r.lastStateJSON = ""
		r.lastSavedAt = time.Time{}
	}
}

func (r *resumeReporter) performClearIO(store *programresume.InstanceStore, needDelete, needClear bool) {
	if needDelete && store != nil {
		_ = store.Delete(r.instanceID)
	}
	if needClear {
		_, _ = io.WriteString(r.out, programresume.Clear(r.token, os.Getpid(), time.Now()))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if needDelete && store != nil {
		r.stopRefreshTimerLocked()
		r.hasPersistedState = false
		r.lastStateJSON = ""
		r.lastSavedAt = time.Time{}
	}
	if needClear {
		r.hasTerminalReport = false
		r.last = ""
	}
}
