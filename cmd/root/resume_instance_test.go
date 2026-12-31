package root

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/permissions"
	"github.com/docker/docker-agent/pkg/programresume"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/server"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/tui"
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service/tuistate"
)

func newTestResumeFlags(instanceID string) *runExecFlags {
	f := &runExecFlags{resumeInstanceID: instanceID}
	f.runConfig.ModelsDevStoreOverride = modelsdev.NewDatabaseStore(&modelsdev.Database{})
	return f
}

func clearResumeTargetEnvVars(t *testing.T) {
	t.Helper()
	// Also unset OPENAI_API_KEY so .env.test's empty OPENAI_API_KEY= does not shadow configDir/.env.
	for _, envVar := range []string{envModelsGateway, cagentEnvModelsGateway, envDefaultModel, cagentEnvDefaultModel, "OPENAI_API_KEY"} {
		t.Setenv(envVar, "")
		require.NoError(t, os.Unsetenv(envVar))
	}
}

func TestResumeInstanceEndToEndMultiTabRestore(t *testing.T) {
	clearResumeTargetEnvVars(t)
	t.Setenv("SANDBOX_VM_ID", "")
	dataDir := testResumeDataDir(t)
	instStore := requireTestInstanceStore(t, dataDir)

	// Set up isolated configDir with custom gateway, global permissions, and hook drop-in.
	configDir := t.TempDir()
	otherConfigDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(`models_gateway: http://127.0.0.1:9999
settings:
  permissions:
    deny:
      - write_file
`), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(configDir, "hooks.d"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "hooks.d", "10-guard.yaml"), []byte("stop:\n  - type: command\n    command: echo guarded\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte("CLI_RUNTIME_TEST_TOKEN=from-restored-config-dir\n"), 0o600))

	// Populate shared tuistate with unrelated tabs to verify isolation.
	setTestResumePaths(t, dataDir, otherConfigDir)
	ts, err := tuistate.New(t.Context())
	require.NoError(t, err)
	sharedDir := t.TempDir()
	require.NoError(t, ts.AddTab(t.Context(), "unrelated-restore-tab", sharedDir))
	require.NoError(t, ts.SetActiveTab(t.Context(), "unrelated-restore-tab"))
	require.NoError(t, ts.Close())

	// Create two workspaces and a local agent file.
	dirA, dirB := t.TempDir(), t.TempDir()
	canonA, err := filepath.EvalSymlinks(dirA)
	require.NoError(t, err)
	canonB, err := filepath.EvalSymlinks(dirB)
	require.NoError(t, err)

	agentPath := filepath.Join(dataDir, "agent.yaml")
	require.NoError(t, os.WriteFile(agentPath, []byte(fmt.Sprintf(cliRuntimeConfigYAML, "http://127.0.0.1:9999")), 0o600))
	agentCanonical, err := filepath.EvalSymlinks(agentPath)
	require.NoError(t, err)

	// Persist two sessions with non-UUID explicit IDs (including "-1") and distinct safety/permissions.
	sessionDB := filepath.Join(dataDir, "session.db")
	dbStore := openTestSessionStore(t, sessionDB)
	sessA := session.New(
		session.WithID("custom-alpha"),
		session.WithTitle("Alpha Tab"),
		session.WithWorkingDir(dirA),
		session.WithSafetyPolicy(session.SafetyPolicyStrict),
		session.WithPermissions(&session.PermissionsConfig{Deny: []string{"shell"}}),
	)
	sessB := session.New(
		session.WithID("-1"),
		session.WithTitle("Negative One Tab"),
		session.WithWorkingDir(dirB),
		session.WithSafetyPolicy(session.SafetyPolicyAutonomous),
	)
	require.NoError(t, dbStore.AddSession(t.Context(), sessA))
	require.NoError(t, dbStore.AddSession(t.Context(), sessB))
	require.NoError(t, dbStore.Close())

	instanceID, err := programresume.NewInstanceID()
	require.NoError(t, err)
	state := programresume.Instance{
		Version:        programresume.Version(),
		Agent:          agentPath,
		AgentCanonical: agentCanonical,
		ConfigDir:      configDir,
		DataDir:        dataDir,
		SessionDB:      sessionDB,
		Active:         "-1",
		Tabs: []programresume.Tab{
			{
				SessionID:       sessA.ID,
				WorkingDir:      dirA,
				Canonical:       canonA,
				Safety:          string(session.SafetyPolicyStrict),
				PermissionsHash: sessionPermissionsHash(sessA.ClonePermissions()),
			},
			{
				SessionID:  sessB.ID,
				WorkingDir: dirB,
				Canonical:  canonB,
				Safety:     string(session.SafetyPolicyAutonomous),
			},
		},
	}
	require.NoError(t, instStore.Save(instanceID, state))

	f := newTestResumeFlags(instanceID)
	injectedStore := f.runConfig.ModelsDevStoreOverride
	// Pre-materialize EnvProvider against otherConfigDir to ensure prepareResumeInstance
	// refreshes it against the instance's restored ConfigDir.
	_ = f.runConfig.EnvProvider()
	prepared, err := f.prepareResumeInstance(t.Context())
	require.NoError(t, err)
	assert.True(t, f.interactiveLogin)
	assert.Same(t, injectedStore, f.runConfig.ModelsDevStoreOverride)
	t.Cleanup(func() {
		_ = prepared.instanceStore.Close()
		prepared.cleanupAll()
	})
	initialLocal, ok := prepared.initialRT.(*runtime.LocalRuntime)
	require.True(t, ok)
	initialModelCfg := initialLocal.CurrentAgent().Model(t.Context()).BaseConfig()
	assert.Same(t, injectedStore, initialModelCfg.ModelOptions.ModelsDevStore())
	tok, found := f.runConfig.EnvProvider().Get(t.Context(), "CLI_RUNTIME_TEST_TOKEN")
	assert.True(t, found)
	assert.Equal(t, "from-restored-config-dir", tok)

	// Launch config, hooks, global permissions, and per-tab state are reproduced.
	assert.Equal(t, configDir, paths.GetConfigDir())
	assert.Equal(t, "http://127.0.0.1:9999", f.runConfig.ModelsGateway)
	require.NotNil(t, f.runConfig.GlobalHooks)
	require.Len(t, f.runConfig.GlobalHooks.Stop, 1)
	assert.Equal(t, "echo guarded", f.runConfig.GlobalHooks.Stop[0].Command)
	require.NotNil(t, f.globalPermissions)
	assert.Equal(t, permissions.Deny, f.globalPermissions.Check("write_file"))

	assert.Equal(t, "custom-alpha", prepared.initialSess.ID)
	assert.Equal(t, dirA, prepared.initialSess.WorkingDir)
	assert.Equal(t, session.SafetyPolicyStrict, prepared.initialSess.GetSafetyPolicy())
	require.NotNil(t, prepared.initialSess.ClonePermissions())
	assert.Equal(t, []string{"shell"}, prepared.initialSess.ClonePermissions().Deny)

	require.Len(t, prepared.extraTabs, 1)
	assert.Equal(t, "-1", prepared.extraTabs[0].Session.ID)
	assert.Equal(t, dirB, prepared.extraTabs[0].WorkingDir)
	assert.Equal(t, session.SafetyPolicyAutonomous, prepared.extraTabs[0].Session.GetSafetyPolicy())

	// Wire into TUI and confirm re-reporting and shared tuistate isolation.
	var oscOut bytes.Buffer
	exe := filepath.Join(dataDir, "docker-agent")
	reporter := &resumeReporter{
		ctx:            t.Context(),
		token:          "dummy-token-replace-me",
		instanceID:     instanceID,
		command:        buildResumeCommand(exe, dataDir, true, instanceID),
		agent:          state.Agent,
		agentCanonical: state.AgentCanonical,
		configDir:      state.ConfigDir,
		dataDir:        state.DataDir,
		sessionDB:      state.SessionDB,
		store:          prepared.instanceStore,
		out:            &oscOut,
	}
	initialApp := app.New(t.Context(), prepared.initialRT, prepared.initialSess, prepared.initialAppOpts...)
	model := tui.New(
		t.Context(),
		prepared.backend.Spawner(prepared.initialRT),
		initialApp,
		prepared.initialSess.WorkingDir,
		prepared.initialCleanup,
		tui.WithInstanceTabs(prepared.extraTabs, prepared.state.Active),
		tui.WithProgramResume(reporter.update, reporter.clear, reporter.resumed),
	)
	model.Init()
	require.Eventually(t, func() bool {
		reporter.mu.Lock()
		defer reporter.mu.Unlock()
		return !reporter.checking && reporter.last != ""
	}, 2*time.Second, time.Millisecond)

	assert.Contains(t, oscOut.String(), base64.StdEncoding.EncodeToString([]byte("--data-dir")))
	assert.Contains(t, oscOut.String(), base64.StdEncoding.EncodeToString([]byte("--resume-instance")))
	assert.Contains(t, oscOut.String(), "cwd="+base64.StdEncoding.EncodeToString([]byte(canonB)))

	// Verify shared restore_tabs state was never touched.
	tsCheck, err := tuistate.New(t.Context())
	require.NoError(t, err)
	defer tsCheck.Close()
	tabs, active, err := tsCheck.GetTabs(t.Context())
	require.NoError(t, err)
	require.Len(t, tabs, 1)
	assert.Equal(t, "unrelated-restore-tab", tabs[0].SessionID)
	assert.Equal(t, "unrelated-restore-tab", active)
}

func TestResumeInstanceValidationRejectsInvalidInvocations(t *testing.T) {
	t.Parallel()

	validID := "0123456789abcdef0123456789abcdef"
	dir := t.TempDir()

	for _, tc := range []struct {
		name   string
		args   []string
		useTUI bool
		want   string
	}{
		{name: "positional prompt rejected", args: []string{"run", "--resume-instance", validID, "replay prompt"}, useTUI: true, want: "positional arguments"},
		{name: "extra flag --session rejected", args: []string{"run", "--resume-instance", validID, "--session", "abc"}, useTUI: true, want: "other run flags"},
		{name: "extra flag --safety rejected", args: []string{"run", "--resume-instance", validID, "--safety", "autonomous"}, useTUI: true, want: "other run flags"},
		{name: "extra flag --attach rejected", args: []string{"run", "--resume-instance", validID, "--attach", filepath.Join(dir, "a.png")}, useTUI: true, want: "other run flags"},
		{name: "extra flag --config-dir rejected", args: []string{"--config-dir", dir, "run", "--resume-instance", validID}, useTUI: true, want: "other run flags"},
		{name: "non-tui rejected", args: []string{"run", "--resume-instance", validID}, useTUI: false, want: "interactive terminal"},
		{name: "invalid id rejected", args: []string{"run", "--resume-instance", "../escape"}, useTUI: true, want: "invalid --resume-instance ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := NewRootCmd()
			cmd, rest, err := root.Find(tc.args)
			require.NoError(t, err)
			require.NoError(t, cmd.ParseFlags(rest))
			id, err := cmd.Flags().GetString("resume-instance")
			require.NoError(t, err)
			f := &runExecFlags{resumeInstanceID: id}
			err = f.validateResumeInstanceInvocation(cmd, cmd.Flags().Args(), tc.useTUI)
			require.ErrorContains(t, err, tc.want)
		})
	}

	// Valid invocation with optional --data-dir passes validation.
	root := NewRootCmd()
	cmd, rest, err := root.Find([]string{"--data-dir", dir, "run", "--resume-instance", validID})
	require.NoError(t, err)
	require.NoError(t, cmd.ParseFlags(rest))
	f := &runExecFlags{resumeInstanceID: validID}
	require.NoError(t, f.validateResumeInstanceInvocation(cmd, cmd.Flags().Args(), true))
}

func TestResumeInstanceFailsClosedOnBadHooksOrWorkspacePolicy(t *testing.T) {
	dataDir := testResumeDataDir(t)
	instStore := requireTestInstanceStore(t, dataDir)
	setTestResumePaths(t, dataDir, "")

	configDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(configDir, "hooks.d"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "hooks.d", "bad.yaml"), []byte("pre_tool_uss: []\n"), 0o600))

	workDir := t.TempDir()
	canonWork, err := filepath.EvalSymlinks(workDir)
	require.NoError(t, err)
	agentPath := filepath.Join(dataDir, "agent.yaml")
	require.NoError(t, os.WriteFile(agentPath, []byte(fmt.Sprintf(cliRuntimeConfigYAML, "http://127.0.0.1:9999")), 0o600))
	agentCanon, err := filepath.EvalSymlinks(agentPath)
	require.NoError(t, err)

	sessionDB := filepath.Join(dataDir, "session.db")
	dbStore := openTestSessionStore(t, sessionDB)
	sess := session.New(session.WithWorkingDir(workDir))
	require.NoError(t, dbStore.AddSession(t.Context(), sess))
	require.NoError(t, dbStore.Close())

	id, err := programresume.NewInstanceID()
	require.NoError(t, err)
	state := programresume.Instance{
		Version:        programresume.Version(),
		Agent:          agentPath,
		AgentCanonical: agentCanon,
		ConfigDir:      configDir,
		DataDir:        dataDir,
		SessionDB:      sessionDB,
		Active:         sess.ID,
		Tabs:           []programresume.Tab{{SessionID: sess.ID, WorkingDir: workDir, Canonical: canonWork}},
	}
	require.NoError(t, instStore.Save(id, state))

	f := newTestResumeFlags(id)
	f.runConfig.EnvProviderOverride = environment.NewMapEnvProvider(nil)
	_, err = f.prepareResumeInstance(t.Context())
	require.ErrorContains(t, err, "resume security preflight")

	// Fix hooks, then introduce .agentsignore and verify preflight fails closed.
	require.NoError(t, os.Remove(filepath.Join(configDir, "hooks.d", "bad.yaml")))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, ".agentsignore"), []byte("secret\n"), 0o600))
	_, err = f.prepareResumeInstance(t.Context())
	require.ErrorContains(t, err, "cannot verify workspace policy")
}

func TestOrdinaryExplicitSessionIDBehaviorUnchanged(t *testing.T) {
	t.Parallel()

	f := &runExecFlags{}
	rt, sess, err := f.createLocalRuntimeAndSession(
		t.Context(),
		newSessionTestLoadResult(),
		runtime.CreateSessionRequest{AgentName: "root", ResumeSessionID: "caller-owned-id"},
		session.NewInMemorySessionStore(),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	assert.Equal(t, "caller-owned-id", sess.ID)
}

func TestResumeInstanceIgnoresAliasAndRejectsRuntimeSandbox(t *testing.T) {
	clearResumeTargetEnvVars(t)
	dataDir := testResumeDataDir(t)
	instStore := requireTestInstanceStore(t, dataDir)
	setTestResumePaths(t, dataDir, "")

	configDir := t.TempDir()
	workDir := t.TempDir()
	canonWork, err := filepath.EvalSymlinks(workDir)
	require.NoError(t, err)

	agentPath := filepath.Join(dataDir, "agent.yaml")
	require.NoError(t, os.WriteFile(agentPath, []byte(fmt.Sprintf(cliRuntimeConfigYAML, "http://127.0.0.1:9999")), 0o600))
	agentCanon, err := filepath.EvalSymlinks(agentPath)
	require.NoError(t, err)

	// Register an alias keyed by the saved agent file path pointing to a missing target.
	// --resume-instance must load the verified local file directly instead of following the alias.
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(fmt.Sprintf("aliases:\n  %q:\n    path: %q\n", agentPath, filepath.Join(dataDir, "does-not-exist.yaml"))), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte("CLI_RUNTIME_TEST_TOKEN=test-token\nOPENAI_API_KEY=test-key\n"), 0o600))

	sessionDB := filepath.Join(dataDir, "session.db")
	dbStore := openTestSessionStore(t, sessionDB)
	sess := session.New(session.WithID("alias-test"), session.WithWorkingDir(workDir))
	require.NoError(t, dbStore.AddSession(t.Context(), sess))
	require.NoError(t, dbStore.Close())

	id, err := programresume.NewInstanceID()
	require.NoError(t, err)
	state := programresume.Instance{
		Version:        programresume.Version(),
		Agent:          agentPath,
		AgentCanonical: agentCanon,
		ConfigDir:      configDir,
		DataDir:        dataDir,
		SessionDB:      sessionDB,
		Active:         sess.ID,
		Tabs:           []programresume.Tab{{SessionID: sess.ID, WorkingDir: workDir, Canonical: canonWork}},
	}
	require.NoError(t, instStore.Save(id, state))

	f := newTestResumeFlags(id)
	prepared, err := f.prepareResumeInstance(t.Context())
	require.NoError(t, err)
	_ = prepared.instanceStore.Close()
	prepared.cleanupAll()

	// Enabling runtime.sandbox on the local agent file must fail closed on resume.
	sandboxYAML := "agents:\n  root:\n    model: openai/gpt-4o\nruntime:\n  sandbox: true\n"
	require.NoError(t, os.WriteFile(agentPath, []byte(sandboxYAML), 0o600))
	_, err = f.prepareResumeInstance(t.Context())
	require.ErrorContains(t, err, "runtime.sandbox")
}

func TestResumeInstanceWiresRecallCoordinatorForAllTabs(t *testing.T) {
	clearResumeTargetEnvVars(t)
	dataDir := testResumeDataDir(t)
	instStore := requireTestInstanceStore(t, dataDir)
	setTestResumePaths(t, dataDir, "")

	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte("CLI_RUNTIME_TEST_TOKEN=test-token\nOPENAI_API_KEY=test-key\n"), 0o600))
	dirA, dirB := t.TempDir(), t.TempDir()
	canonA, err := filepath.EvalSymlinks(dirA)
	require.NoError(t, err)
	canonB, err := filepath.EvalSymlinks(dirB)
	require.NoError(t, err)

	agentPath := filepath.Join(dataDir, "agent.yaml")
	require.NoError(t, os.WriteFile(agentPath, []byte(fmt.Sprintf(cliRuntimeConfigYAML, "http://127.0.0.1:9999")), 0o600))
	agentCanon, err := filepath.EvalSymlinks(agentPath)
	require.NoError(t, err)

	sessionDB := filepath.Join(dataDir, "session.db")
	dbStore := openTestSessionStore(t, sessionDB)
	sessA := session.New(session.WithID("tab-a"), session.WithWorkingDir(dirA))
	sessB := session.New(session.WithID("tab-b"), session.WithWorkingDir(dirB))
	require.NoError(t, dbStore.AddSession(t.Context(), sessA))
	require.NoError(t, dbStore.AddSession(t.Context(), sessB))
	require.NoError(t, dbStore.Close())

	id, err := programresume.NewInstanceID()
	require.NoError(t, err)
	require.NoError(t, instStore.Save(id, programresume.Instance{
		Version:        programresume.Version(),
		Agent:          agentPath,
		AgentCanonical: agentCanon,
		ConfigDir:      configDir,
		DataDir:        dataDir,
		SessionDB:      sessionDB,
		Active:         sessB.ID,
		Tabs: []programresume.Tab{
			{SessionID: sessA.ID, WorkingDir: dirA, Canonical: canonA},
			{SessionID: sessB.ID, WorkingDir: dirB, Canonical: canonB},
		},
	}))

	// Attach a SessionManager so we can observe recallCoordinatorOpt registration
	// on both the initial tab and restored background tabs.
	smStore, err := sqlitestore.New(t.Context(), sessionDB)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, smStore.Close()) })
	sm := server.NewSessionManager(t.Context(), nil, smStore, 0, nil)

	f := newTestResumeFlags(id)
	f.listenSM = sm
	prepared, err := f.prepareResumeInstance(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = prepared.instanceStore.Close()
		prepared.cleanupAll()
	})

	initialApp := app.New(t.Context(), prepared.initialRT, prepared.initialSess, prepared.initialAppOpts...)
	require.Len(t, prepared.extraTabs, 1)

	assert.True(t, sm.HasEventSource(sessA.ID))
	assert.True(t, sm.HasEventSource(sessB.ID))

	for _, tc := range []struct {
		id  string
		app *app.App
	}{
		{sessA.ID, initialApp},
		{sessB.ID, prepared.extraTabs[0].App},
	} {
		events := make(chan tea.Msg, 1)
		ready := make(chan struct{})
		subCtx, cancel := context.WithCancel(t.Context())
		go tc.app.SubscribeReliable(subCtx, func(msg tea.Msg) {
			if _, ok := msg.(msgtypes.SendMsg); ok {
				select {
				case events <- msg:
				default:
				}
				cancel()
			}
		}, app.WithSubscriptionReady(func() { close(ready) }))
		<-ready
		_, _, err := sm.FollowUpSession(t.Context(), tc.id, []api.Message{{Content: "wake " + tc.id}}, "")
		require.NoError(t, err)
		select {
		case msg := <-events:
			sendMsg, ok := msg.(msgtypes.SendMsg)
			require.True(t, ok)
			assert.Equal(t, "wake "+tc.id, sendMsg.Content)
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatalf("timed out waiting for recall injection on tab %s", tc.id)
		}
	}
}

func TestResumeInstanceValidatesEnvOverridesAgainstRestoredConfigDir(t *testing.T) {
	clearResumeTargetEnvVars(t)
	dataDir := testResumeDataDir(t)
	instStore := requireTestInstanceStore(t, dataDir)

	defaultConfigDir := t.TempDir()
	savedConfigDir := t.TempDir()
	setTestResumePaths(t, dataDir, defaultConfigDir)

	// Put a gateway override in the unrelated default config dir's .env.
	require.NoError(t, os.WriteFile(filepath.Join(defaultConfigDir, ".env"), []byte("DOCKER_AGENT_MODELS_GATEWAY=http://wrong-default:1111\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(savedConfigDir, ".env"), []byte("CLI_RUNTIME_TEST_TOKEN=test-token\nOPENAI_API_KEY=test-key\n"), 0o600))

	workDir := t.TempDir()
	canonWork, err := filepath.EvalSymlinks(workDir)
	require.NoError(t, err)
	agentPath := filepath.Join(dataDir, "agent.yaml")
	require.NoError(t, os.WriteFile(agentPath, []byte(fmt.Sprintf(cliRuntimeConfigYAML, "http://127.0.0.1:9999")), 0o600))
	agentCanon, err := filepath.EvalSymlinks(agentPath)
	require.NoError(t, err)

	sessionDB := filepath.Join(dataDir, "session.db")
	dbStore := openTestSessionStore(t, sessionDB)
	sess := session.New(session.WithID("cfg-dir-env"), session.WithWorkingDir(workDir))
	require.NoError(t, dbStore.AddSession(t.Context(), sess))
	require.NoError(t, dbStore.Close())

	id, err := programresume.NewInstanceID()
	require.NoError(t, err)
	require.NoError(t, instStore.Save(id, programresume.Instance{
		Version:        programresume.Version(),
		Agent:          agentPath,
		AgentCanonical: agentCanon,
		ConfigDir:      savedConfigDir,
		DataDir:        dataDir,
		SessionDB:      sessionDB,
		Active:         sess.ID,
		Tabs:           []programresume.Tab{{SessionID: sess.ID, WorkingDir: workDir, Canonical: canonWork}},
	}))

	// Resuming succeeds because savedConfigDir/.env has no model/gateway override.
	f := newTestResumeFlags(id)
	prepared, err := f.prepareResumeInstance(t.Context())
	require.NoError(t, err)
	_ = prepared.instanceStore.Close()
	prepared.cleanupAll()

	// An override inside savedConfigDir/.env is rejected.
	paths.SetConfigDir(defaultConfigDir)
	require.NoError(t, os.WriteFile(filepath.Join(savedConfigDir, ".env"), []byte("DOCKER_AGENT_MODELS_GATEWAY=http://saved-override:2222\nCLI_RUNTIME_TEST_TOKEN=test-token\nOPENAI_API_KEY=test-key\n"), 0o600))
	f2 := newTestResumeFlags(id)
	_, err = f2.prepareResumeInstance(t.Context())
	require.ErrorContains(t, err, "environment overrides")

	// A process-level override is also rejected.
	require.NoError(t, os.WriteFile(filepath.Join(savedConfigDir, ".env"), []byte("CLI_RUNTIME_TEST_TOKEN=test-token\nOPENAI_API_KEY=test-key\n"), 0o600))
	f3 := newTestResumeFlags(id)
	f3.runConfig.EnvProviderOverride = environment.NewMapEnvProvider(map[string]string{envDefaultModel: "openai/gpt-4o"})
	_, err = f3.prepareResumeInstance(t.Context())
	require.ErrorContains(t, err, "environment overrides")

	// A missing saved config directory fails closed instead of silently dropping hooks/permissions.
	require.NoError(t, os.RemoveAll(savedConfigDir))
	f4 := newTestResumeFlags(id)
	_, err = f4.prepareResumeInstance(t.Context())
	require.ErrorContains(t, err, "config directory")
}

func TestNewResumedReporterSeedsPinsAndCleansUpWithoutToken(t *testing.T) {
	dataDir := testResumeDataDir(t)
	instStore := requireTestInstanceStore(t, dataDir)

	agentPath := filepath.Join(dataDir, "agent.yaml")
	require.NoError(t, os.WriteFile(agentPath, []byte("agents:\n  root:\n    model: openai/gpt-4o\n"), 0o600))
	agentCanon, err := filepath.EvalSymlinks(agentPath)
	require.NoError(t, err)

	targetA := filepath.Join(dataDir, "ws-a")
	targetB := filepath.Join(dataDir, "ws-b")
	require.NoError(t, os.Mkdir(targetA, 0o700))
	require.NoError(t, os.Mkdir(targetB, 0o700))
	link := filepath.Join(dataDir, "ws-link")
	if err := os.Symlink(targetA, link); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	canonA, err := filepath.EvalSymlinks(targetA)
	require.NoError(t, err)

	id, err := programresume.NewInstanceID()
	require.NoError(t, err)
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sess := session.New(session.WithID("pin-sess"), session.WithWorkingDir(link))
	require.NoError(t, store.AddSession(t.Context(), sess))

	state := programresume.Instance{
		Version:        programresume.Version(),
		Agent:          agentPath,
		AgentCanonical: agentCanon,
		ConfigDir:      dataDir,
		DataDir:        dataDir,
		SessionDB:      filepath.Join(dataDir, "session.db"),
		Active:         sess.ID,
		Tabs:           []programresume.Tab{{SessionID: sess.ID, WorkingDir: link, Canonical: canonA}},
	}
	require.NoError(t, instStore.Save(id, state))

	prevTTY := resumeTTYCheck
	resumeTTYCheck = func() bool { return true }
	t.Cleanup(func() { resumeTTYCheck = prevTTY })

	// With a valid token, workspace pins are seeded from saved tabs so a symlink
	// retarget before the first update is rejected and clears the saved file.
	var out blockingResumeWriter
	out.release = make(chan struct{})
	close(out.release)
	out.started = make(chan struct{})

	prepared := &preparedResumeInstance{state: state, instanceStore: instStore}
	reporter, _ := newResumedReporter(t.Context(), prepared, id, "valid-resumed-token-1234567890", filepath.Join(dataDir, "docker-agent"), false)
	reporter.out = &out
	t.Cleanup(reporter.closeStore)

	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(targetB, link))
	updateResumeAndWait(t, reporter, singleTabSnapshot(store, sess, false))
	_, err = instStore.Load(id)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Contains(t, out.String(), "clear=1")

	// Without a valid OSC token, intentional exit still deletes the instance file
	// without writing any OSC sequence to stdout.
	require.NoError(t, instStore.Save(id, state))
	var noTokenOut blockingResumeWriter
	noTokenOut.release = make(chan struct{})
	close(noTokenOut.release)
	noTokenOut.started = make(chan struct{})

	noTokenReporter, _ := newResumedReporter(t.Context(), prepared, id, "", filepath.Join(dataDir, "docker-agent"), false)
	noTokenReporter.out = &noTokenOut
	t.Cleanup(noTokenReporter.closeStore)

	clearResumeAndWait(t, noTokenReporter)
	_, err = instStore.Load(id)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Empty(t, noTokenOut.String())
}
