package root

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/spf13/cobra"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/hcl"
	"github.com/docker/docker-agent/pkg/config/legacy"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/hooks/builtins"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/permissions"
	"github.com/docker/docker-agent/pkg/programresume"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/teamloader"
	"github.com/docker/docker-agent/pkg/tui"
	"github.com/docker/docker-agent/pkg/userconfig"
)

type preparedResumeInstance struct {
	state          programresume.Instance
	instanceStore  *programresume.InstanceStore
	backend        *localBackend
	initialRT      runtime.Runtime
	initialSess    *session.Session
	initialCleanup func()
	initialAppOpts []app.Opt
	extraTabs      []tui.InstanceTab
	cleanupAll     func()
}

func (f *runExecFlags) validateResumeInstanceInvocation(cmd *cobra.Command, args []string, useTUI bool) error {
	if len(args) != 0 {
		return errors.New("--resume-instance does not accept positional arguments")
	}
	if !resumeInstanceFlagsSupported(cmd) {
		return errors.New("--resume-instance cannot be combined with other run flags")
	}
	if !useTUI {
		return errors.New("--resume-instance requires an interactive terminal")
	}
	if !programresume.ValidInstanceID(f.resumeInstanceID) {
		return errors.New("invalid --resume-instance ID")
	}
	return nil
}

func (f *runExecFlags) runResumeInstance(ctx context.Context, explicitDataDir bool) error {
	originalConfigDir := paths.GetConfigDir()
	prepared, err := f.prepareResumeInstance(ctx)
	if err != nil {
		return err
	}
	defer prepared.cleanupAll()

	applyTheme(f.theme)
	tuiOptions := f.tuiOpts(nil)
	tuiOptions = append(tuiOptions, tui.WithInstanceTabs(prepared.extraTabs, prepared.state.Active))

	token, _ := ctx.Value(resumeTokenKey{}).(string)
	executable, _ := os.Executable()
	reporter, resumeOpt := newResumedReporter(ctx, prepared, f.resumeInstanceID, token, executable, explicitDataDir)
	defer reporter.closeStore()
	tuiOptions = append(tuiOptions, resumeOpt)

	var candidates exitSessions
	tuiOptions = append(tuiOptions, tui.WithExitSnapshot(candidates.capture))
	err = runTUI(ctx, prepared.initialRT, prepared.initialSess, prepared.backend.Spawner(prepared.initialRT), prepared.initialCleanup, tuiOptions, prepared.initialAppOpts...)
	if err != nil {
		return err
	}
	if !environment.InSandbox() && exitResumeTTYCheck() {
		opts := exitResumeOptions{
			isPlugin: os.Getenv("DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND") != "",
		}
		if prepared.state.Agent != "" {
			opts.agentRef = prepared.state.Agent
		}
		if !sameResumeDirectory(originalConfigDir, prepared.state.ConfigDir) {
			opts.configDir = prepared.state.ConfigDir
		}
		if prepared.state.SessionDB != sessionDBPath("") {
			opts.sessionDB = prepared.state.SessionDB
		}
		if explicitDataDir {
			opts.dataDir = prepared.state.DataDir
		}
		printExitResumeNotice(ctx, cli.NewPrinter(os.Stdout), prepared.initialRT.SessionStore(), opts, candidates)
	}
	return nil
}

func newResumedReporter(ctx context.Context, prepared *preparedResumeInstance, instanceID, token, executable string, explicitDataDir bool) (*resumeReporter, tui.Option) {
	pinnedCWDs := make(map[string]string, len(prepared.state.Tabs))
	for _, tab := range prepared.state.Tabs {
		pinnedCWDs[tab.SessionID+"\x00"+tab.WorkingDir] = tab.Canonical
	}
	reporter := &resumeReporter{
		ctx:               ctx,
		instanceID:        instanceID,
		agent:             prepared.state.Agent,
		agentCanonical:    prepared.state.AgentCanonical,
		configDir:         prepared.state.ConfigDir,
		dataDir:           prepared.state.DataDir,
		sessionDB:         prepared.state.SessionDB,
		store:             prepared.instanceStore,
		out:               os.Stdout,
		hasPersistedState: true,
		pinnedCWDs:        pinnedCWDs,
	}
	if programresume.ValidToken(token) && resumeTTYCheck() && filepath.IsAbs(executable) {
		reporter.token = token
		reporter.command = buildResumeCommand(executable, prepared.state.DataDir, explicitDataDir, instanceID)
		reporter.hasTerminalReport = true
		return reporter, tui.WithProgramResume(reporter.update, reporter.clear, reporter.resumed)
	}
	// Without an authenticated OSC terminal, never emit reports, but keep
	// intentional-exit cleanup active so /exit or confirmed quit removes the file.
	return reporter, tui.WithProgramResume(nil, reporter.clear, nil)
}

func (f *runExecFlags) prepareResumeInstance(ctx context.Context) (*preparedResumeInstance, error) {
	absDataDir, err := filepath.Abs(paths.GetDataDir())
	if err != nil {
		return nil, fmt.Errorf("resume data directory: %w", err)
	}
	instStore, err := programresume.OpenExistingInstanceStore(absDataDir)
	if err != nil {
		return nil, fmt.Errorf("opening resume instance store: %w", err)
	}
	closeInstStore := true
	defer func() {
		if closeInstStore {
			_ = instStore.Close()
		}
	}()

	state, err := instStore.Load(f.resumeInstanceID)
	if err != nil {
		return nil, fmt.Errorf("loading resume instance: %w", err)
	}
	if !sameResumeDirectory(state.DataDir, absDataDir) {
		return nil, errors.New("resume instance data directory mismatch")
	}
	if err := verifyResumeAgentFile(state.Agent, state.AgentCanonical); err != nil {
		return nil, err
	}
	if info, statErr := os.Stat(state.ConfigDir); statErr != nil || !info.IsDir() {
		return nil, fmt.Errorf("resume config directory %q is unavailable", state.ConfigDir)
	}

	// Restore config directory from the verified instance BEFORE loading user
	// config, env providers, hooks, permissions, or model gateway defaults.
	paths.SetConfigDir(state.ConfigDir)
	f.runConfig = config.RuntimeConfig{
		ModelsDevFallback:   f.runConfig.ModelsDevFallback,
		EnvProviderOverride: f.runConfig.EnvProviderOverride,
		EnvProviderForTests: f.runConfig.EnvProviderForTests,
	}
	if resumeEnvironmentChangesTarget(ctx, f) {
		return nil, errors.New("--resume-instance cannot run with model or models gateway environment overrides")
	}
	userCfg, err := userconfig.Load()
	if err != nil {
		return nil, fmt.Errorf("loading user config: %w", err)
	}
	f.runConfig.ModelsGateway = canonize(userCfg.ModelsGateway)
	if userCfg.DefaultModel != nil {
		f.runConfig.DefaultModel = &userCfg.DefaultModel.ModelConfig
	} else {
		f.runConfig.DefaultModel = nil
	}
	f.runConfig.Providers = userCfg.GetProviders()

	userSettings := userCfg.GetSettings()
	f.applyUserSettings(ctx, userSettings)
	if f.lean {
		return nil, errors.New("--resume-instance is not supported in lean mode")
	}
	f.interactiveLogin = f.canDeferChatGPTAuth(true, nil)
	f.runConfig.GlobalHooks, err = resumeHooks()
	if err != nil {
		return nil, fmt.Errorf("resume security preflight: %w", err)
	}
	if userSettings.Permissions != nil {
		f.globalPermissions = permissions.NewChecker(userSettings.Permissions)
	} else {
		f.globalPermissions = nil
	}

	f.sessionDB = state.SessionDB
	agentSource := hcl.NewSource(config.NewFileSource(state.Agent))
	agentCfg, err := config.Load(ctx, agentSource, config.WithVersions(legacy.Register))
	if err != nil {
		return nil, fmt.Errorf("loading resume agent config: %w", err)
	}
	if agentCfg.Runtime != nil && agentCfg.Runtime.Sandbox {
		return nil, errors.New("--resume-instance cannot resume an agent configured with runtime.sandbox")
	}
	b := &localBackend{flags: f, agentSource: agentSource}
	closeBackend := true
	defer func() {
		if closeBackend {
			_ = b.Close()
		}
	}()

	sessStore, err := b.sessionStore(ctx, f.createSessionRequest(""))
	if err != nil {
		return nil, err
	}
	reader, ok := sessStore.(session.ResumeMetadataStore)
	if !ok {
		return nil, errors.New("resume session metadata store unavailable")
	}
	if err := preflightInstance(ctx, state, reader); err != nil {
		return nil, fmt.Errorf("resume preflight: %w", err)
	}

	var (
		cleanups       []func()
		initialRT      runtime.Runtime
		initialSess    *session.Session
		initialCleanup func()
		initialAppOpts []app.Opt
		extraTabs      []tui.InstanceTab
	)
	runCleanups := func() {
		for _, cleanup := range slices.Backward(cleanups) {
			cleanup()
		}
	}
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			runCleanups()
		}
	}()

	for i, tab := range state.Tabs {
		rt, sess, ctrl, tabCleanup, err := f.createInstanceTabRuntimeAndSession(ctx, agentSource, sessStore, tab)
		if err != nil {
			return nil, fmt.Errorf("restoring instance tab %q: %w", tab.SessionID, err)
		}
		tabAppOpts, detachRuntime := f.instanceTabAppOpts(ctx, rt, sess, ctrl, i > 0)
		var idempotentCleanup func()
		if detachRuntime != nil {
			idempotentCleanup = detachOnClose(tabCleanup, detachRuntime)
		} else {
			var once sync.Once
			idempotentCleanup = func() { once.Do(tabCleanup) }
		}
		cleanups = append(cleanups, idempotentCleanup)

		if i == 0 {
			f.runConfig.WorkingDir = tab.WorkingDir
			f.snapshotController = ctrl
			initialRT = rt
			initialSess = sess
			initialCleanup = idempotentCleanup
			initialAppOpts = tabAppOpts
			continue
		}

		extraTabs = append(extraTabs, tui.InstanceTab{
			App:        app.New(ctx, rt, sess, tabAppOpts...),
			Session:    sess,
			WorkingDir: tab.WorkingDir,
			Cleanup:    idempotentCleanup,
		})
	}

	cleanupOnErr = false
	closeBackend = false
	closeInstStore = false
	return &preparedResumeInstance{
		state:          state,
		instanceStore:  instStore,
		backend:        b,
		initialRT:      initialRT,
		initialSess:    initialSess,
		initialCleanup: initialCleanup,
		initialAppOpts: initialAppOpts,
		extraTabs:      extraTabs,
		cleanupAll: func() {
			runCleanups()
			if err := b.Close(); err != nil {
				slog.ErrorContext(ctx, "Failed to close backend", "error", err)
			}
		},
	}, nil
}

func (f *runExecFlags) instanceTabAppOpts(
	ctx context.Context,
	rt runtime.Runtime,
	sess *session.Session,
	ctrl builtins.SnapshotController,
	includeTitleGen bool,
) ([]app.Opt, func()) {
	var opts []app.Opt
	if includeTitleGen {
		if gen := rt.TitleGenerator(ctx); gen != nil {
			opts = append(opts, app.WithTitleGenerator(gen))
		}
	}
	if ctrl != nil {
		opts = append(opts, app.WithSnapshotController(ctrl))
	}
	coordinatorOpt, detachRuntime := f.recallCoordinatorOpt(ctx, rt, sess)
	if coordinatorOpt != nil {
		opts = append(opts, coordinatorOpt)
	}
	return opts, detachRuntime
}

func (f *runExecFlags) createInstanceTabRuntimeAndSession(
	ctx context.Context,
	agentSource config.Source,
	sessStore session.Store,
	tab programresume.Tab,
) (runtime.Runtime, *session.Session, builtins.SnapshotController, func(), error) {
	// Load the exact persisted session directly by ID (never ResolveSessionID)
	// so arbitrary explicit IDs like "-1" are never treated as relative offsets.
	sess, err := sessStore.GetSession(ctx, tab.SessionID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if err := validateResumeTabSession(ctx, sess, tab); err != nil {
		return nil, nil, nil, nil, err
	}

	runConfigCopy := f.runConfig.Clone()
	runConfigCopy.WorkingDir = tab.WorkingDir

	loadReq := f.loadTeamRequest(agentSource)
	loadReq.RunConfig = runConfigCopy
	loadResult, err := f.loadAgentFrom(ctx, loadReq)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	rt, ctrl, err := f.buildInstanceTabRuntime(ctx, loadResult, runConfigCopy, sessStore, sess)
	if err != nil {
		stopToolSets(ctx, loadResult.Team)
		return nil, nil, nil, nil, err
	}
	cleanup := func() {
		stopToolSets(ctx, loadResult.Team)
		if err := rt.Close(); err != nil {
			slog.ErrorContext(ctx, "Failed to close runtime", "error", err)
		}
	}
	return rt, sess, ctrl, cleanup, nil
}

func (f *runExecFlags) buildInstanceTabRuntime(
	ctx context.Context,
	loadResult *teamloader.LoadResult,
	runConfigCopy *config.RuntimeConfig,
	sessStore session.Store,
	sess *session.Session,
) (runtime.Runtime, builtins.SnapshotController, error) {
	t := loadResult.Team
	if f.globalPermissions != nil && !f.globalPermissions.IsEmpty() {
		t.SetPermissions(permissions.Merge(t.Permissions(), f.globalPermissions))
	}

	agt, err := t.AgentOrDefault(f.agentName)
	if err != nil {
		return nil, nil, err
	}
	rtOpts, ctrl, err := f.builtinRuntimeOpts()
	if err != nil {
		return nil, nil, err
	}
	runtimeOpts := append(f.runtimeOpts(loadResult, runConfigCopy, sessStore, agt.Name()), rtOpts...)
	localRt, err := runtime.New(ctx, t, runtimeOpts...)
	if err != nil {
		return nil, nil, fmt.Errorf("creating runtime: %w", err)
	}

	sess.HideToolResults = f.hideToolResults
	applyStoredModelOverrides(ctx, localRt, sess)
	return localRt, ctrl, nil
}
