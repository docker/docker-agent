package root

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/programresume"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui"
)

var testResumePackageDir = func() string {
	wd, _ := os.Getwd()
	return wd
}()

func testResumeDataDir(t *testing.T) string {
	t.Helper()
	if goruntime.GOOS == "linux" && testResumePackageDir != "" {
		// cmd/root TestMain sets HOME to /tmp/..., which is world-writable (1777) on Linux;
		// create temp dirs under the checkout directory (0755) and let t.TempDir clean up.
		t.Setenv("TMPDIR", testResumePackageDir)
	}
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	return dir
}

func newTestResumeReporter(t *testing.T, ctx context.Context, out *bytes.Buffer) (*resumeReporter, *programresume.InstanceStore, string) {
	t.Helper()
	dataDir := testResumeDataDir(t)
	instStore := requireTestInstanceStore(t, dataDir)

	agent := filepath.Join(dataDir, "agent.yaml")
	require.NoError(t, os.WriteFile(agent, []byte("agents:\n  root:\n    model: openai/gpt-4o\n"), 0o600))
	agentCanonical, err := filepath.EvalSymlinks(agent)
	require.NoError(t, err)

	id, err := programresume.NewInstanceID()
	require.NoError(t, err)
	exe := filepath.Join(dataDir, "docker-agent")
	r := &resumeReporter{
		ctx:            ctx,
		token:          "dummy-token-replace-me",
		instanceID:     id,
		command:        buildResumeCommand(exe, dataDir, false, id),
		agent:          agent,
		agentCanonical: agentCanonical,
		configDir:      dataDir,
		dataDir:        dataDir,
		sessionDB:      filepath.Join(dataDir, "sessions.db"),
		store:          instStore,
		out:            out,
	}
	t.Cleanup(r.closeStore)
	return r, instStore, dataDir
}

func singleTabSnapshot(store session.Store, sess *session.Session, pending bool) tui.ProgramResumeSnapshot {
	if sess == nil {
		return tui.ProgramResumeSnapshot{ActiveIndex: -1}
	}
	return tui.ProgramResumeSnapshot{
		Tabs: []tui.ProgramResumeTab{{
			SessionID:   sess.ID,
			WorkingDir:  sess.WorkingDir,
			Safety:      sess.GetSafetyPolicy(),
			Permissions: sess.ClonePermissions(),
			Pending:     pending,
			Store:       store,
		}},
		ActiveIndex: 0,
	}
}

func updateResumeAndWait(t *testing.T, r *resumeReporter, snapshot tui.ProgramResumeSnapshot) {
	t.Helper()
	r.update(snapshot)
	require.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return !r.checking
	}, time.Second, time.Millisecond)
}

func clearResumeAndWait(t *testing.T, r *resumeReporter) {
	t.Helper()
	r.clear()
	require.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return !r.checking
	}, time.Second, time.Millisecond)
}

func TestResumeReporterOnlyUsesStoredSession(t *testing.T) {
	var output bytes.Buffer
	r, instStore, dir := newTestResumeReporter(t, t.Context(), &output)
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sess := session.New(session.WithWorkingDir(dir))

	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	assert.Empty(t, output.String())
	_, err := instStore.Load(r.instanceID)
	require.ErrorIs(t, err, os.ErrNotExist)

	require.NoError(t, store.AddSession(t.Context(), sess))
	r.lastCheck = time.Time{}
	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	assert.Contains(t, output.String(), "\x1b]7577;")
	assert.Contains(t, output.String(), base64.StdEncoding.EncodeToString([]byte("--resume-instance")))
	assert.Contains(t, output.String(), base64.StdEncoding.EncodeToString([]byte(r.instanceID)))
	assert.NotContains(t, output.String(), base64.StdEncoding.EncodeToString([]byte("--session")))

	saved, err := instStore.Load(r.instanceID)
	require.NoError(t, err)
	assert.Equal(t, sess.ID, saved.Active)
	require.Len(t, saved.Tabs, 1)

	first := output.String()
	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	assert.Equal(t, first, output.String())

	r.resumed()
	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	assert.Equal(t, 2, strings.Count(output.String(), "\x1b]7577;"))

	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, true))
	assert.Contains(t, output.String(), "clear=1")
	_, err = instStore.Load(r.instanceID)
	require.ErrorIs(t, err, os.ErrNotExist)

	r.lastCheck = time.Time{}
	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	assert.Greater(t, len(output.String()), len(first))

	clearResumeAndWait(t, r)
	assert.Empty(t, r.last)
	_, err = instStore.Load(r.instanceID)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestResumeReporterMultiTabOrderingActiveAndUnpersistedTabs(t *testing.T) {
	var output bytes.Buffer
	r, instStore, _ := newTestResumeReporter(t, t.Context(), &output)
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	dir1, dir2, dir3 := t.TempDir(), t.TempDir(), t.TempDir()
	s1 := session.New(session.WithID("custom/tab-1"), session.WithWorkingDir(dir1), session.WithSafetyPolicy(session.SafetyPolicyStrict))
	s2 := session.New(session.WithID("-1"), session.WithWorkingDir(dir2), session.WithSafetyPolicy(session.SafetyPolicyAutonomous))
	s3 := session.New(session.WithWorkingDir(dir3)) // unpersisted empty tab
	require.NoError(t, store.AddSession(t.Context(), s1))
	require.NoError(t, store.AddSession(t.Context(), s2))

	snap := tui.ProgramResumeSnapshot{
		Tabs: []tui.ProgramResumeTab{
			{SessionID: s1.ID, WorkingDir: s1.WorkingDir, Safety: s1.GetSafetyPolicy(), Store: store},
			{SessionID: s3.ID, WorkingDir: s3.WorkingDir, Safety: s3.GetSafetyPolicy(), Store: store},
			{SessionID: s2.ID, WorkingDir: s2.WorkingDir, Safety: s2.GetSafetyPolicy(), Store: store},
		},
		ActiveIndex: 2,
	}
	updateResumeAndWait(t, r, snap)
	saved, err := instStore.Load(r.instanceID)
	require.NoError(t, err)
	require.Len(t, saved.Tabs, 2)
	assert.Equal(t, []string{"custom/tab-1", "-1"}, []string{saved.Tabs[0].SessionID, saved.Tabs[1].SessionID})
	assert.Equal(t, "-1", saved.Active)
	canon2, err := filepath.EvalSymlinks(dir2)
	require.NoError(t, err)
	assert.Contains(t, output.String(), "cwd="+base64.StdEncoding.EncodeToString([]byte(canon2)))

	// Switching to the unpersisted tab clears OSC report and removes instance file.
	snap.ActiveIndex = 1
	updateResumeAndWait(t, r, snap)
	assert.Contains(t, output.String(), "clear=1")
	_, err = instStore.Load(r.instanceID)
	require.ErrorIs(t, err, os.ErrNotExist)

	// Once persisted, all 3 tabs appear in order with s3 active.
	require.NoError(t, store.AddSession(t.Context(), s3))
	r.lastCheck = time.Time{}
	updateResumeAndWait(t, r, snap)
	saved, err = instStore.Load(r.instanceID)
	require.NoError(t, err)
	require.Len(t, saved.Tabs, 3)
	assert.Equal(t, []string{"custom/tab-1", s3.ID, "-1"}, []string{saved.Tabs[0].SessionID, saved.Tabs[1].SessionID, saved.Tabs[2].SessionID})
	assert.Equal(t, s3.ID, saved.Active)
}

func TestResumeReporterFollowsSessionAndPersistence(t *testing.T) {
	var output bytes.Buffer
	r, instStore, _ := newTestResumeReporter(t, t.Context(), &output)
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	first := session.New(session.WithWorkingDir(t.TempDir()))
	second := session.New(session.WithWorkingDir(t.TempDir()))
	require.NoError(t, store.AddSession(t.Context(), first))
	require.NoError(t, store.AddSession(t.Context(), second))

	updateResumeAndWait(t, r, singleTabSnapshot(store, first, false))
	saved, err := instStore.Load(r.instanceID)
	require.NoError(t, err)
	assert.Equal(t, first.ID, saved.Active)

	updateResumeAndWait(t, r, singleTabSnapshot(store, second, false))
	saved, err = instStore.Load(r.instanceID)
	require.NoError(t, err)
	assert.Equal(t, second.ID, saved.Active)

	require.NoError(t, store.DeleteSession(t.Context(), second.ID))
	r.lastCheck = time.Time{}
	updateResumeAndWait(t, r, singleTabSnapshot(store, second, false))
	assert.Empty(t, r.last)
	assert.Contains(t, output.String(), "clear=1")
}

func TestResumeTokenRemovedBeforeStartup(t *testing.T) {
	if os.Getenv("RESUME_CHILD_TEST") == "1" {
		err := Execute(t.Context(), nil, &bytes.Buffer{}, &bytes.Buffer{}, "version")
		if err != nil || os.Getenv("OSC7577_TOKEN") != "" {
			os.Exit(1)
		}
		c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
		c.Env = os.Environ()
		for _, entry := range c.Env {
			if strings.HasPrefix(entry, "OSC7577_TOKEN=") {
				os.Exit(2)
			}
		}
		if err := c.Run(); err != nil {
			os.Exit(3)
		}
		return
	}
	c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestResumeTokenRemovedBeforeStartup$")
	c.Env = append(os.Environ(), "RESUME_CHILD_TEST=1", "OSC7577_TOKEN=dummy-token-replace-me", "DOCKER_AGENT_AUTO_UPDATE=1")
	out, err := c.CombinedOutput()
	require.NoError(t, err, string(out))
}

func TestSameResumeDirectory(t *testing.T) {
	dir := t.TempDir()
	assert.True(t, sameResumeDirectory(dir, dir))
	assert.False(t, sameResumeDirectory(dir, t.TempDir()))
	assert.False(t, sameResumeDirectory(dir, filepath.Join(dir, "missing")))
	if goruntime.GOOS != "windows" {
		link := filepath.Join(t.TempDir(), "alias")
		require.NoError(t, os.Symlink(dir, link))
		assert.True(t, sameResumeDirectory(dir, link))
	}
}

func TestResumeEnvironmentChangesTarget(t *testing.T) {
	for _, name := range []string{envModelsGateway, cagentEnvModelsGateway, envDefaultModel, cagentEnvDefaultModel} {
		t.Run(name, func(t *testing.T) {
			f := &runExecFlags{}
			f.runConfig.EnvProviderOverride = environment.NewMapEnvProvider(map[string]string{name: "value"})
			assert.True(t, resumeEnvironmentChangesTarget(t.Context(), f))
		})
	}
	f := &runExecFlags{}
	f.runConfig.EnvProviderOverride = environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "credential"})
	assert.False(t, resumeEnvironmentChangesTarget(t.Context(), f))
}

func TestResumeReporterClearsWhenWorkspacePolicyAppears(t *testing.T) {
	var output bytes.Buffer
	r, _, dir := newTestResumeReporter(t, t.Context(), &output)
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sess := session.New(session.WithWorkingDir(dir))
	require.NoError(t, store.AddSession(t.Context(), sess))

	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	require.NotEmpty(t, r.last)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".agentsignore"), []byte("secret\n"), 0o600))
	r.lastCheck = time.Time{}
	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	assert.Empty(t, r.last)
	assert.Contains(t, output.String(), "clear=1")
}

func TestResumeReporterRejectsUnusableWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name string
		dir  string
	}{
		{"empty", ""},
		{"relative", "relative"},
		{"missing", "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			r, _, baseDir := newTestResumeReporter(t, t.Context(), &output)
			dir := tc.dir
			if tc.dir == "missing" {
				dir = filepath.Join(baseDir, "no-such-workspace")
			}
			store := session.NewInMemorySessionStore()
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			sess := session.New(session.WithWorkingDir(dir))
			require.NoError(t, store.AddSession(t.Context(), sess))
			updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
			assert.Empty(t, output.String())
		})
	}
}

type cancelLookupStore struct {
	session.Store

	cancel context.CancelFunc
}

func (s cancelLookupStore) ResumeMetadata(ctx context.Context, _ string) (*session.Session, error) {
	s.cancel()
	return nil, ctx.Err()
}

func TestResumeReporterPreservesReportOnCanceledLookup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var output bytes.Buffer
	r, instStore, dir := newTestResumeReporter(t, ctx, &output)
	sess := session.New(session.WithWorkingDir(dir))
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.AddSession(ctx, sess))

	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	before := output.String()
	require.NotEmpty(t, before)

	r.lastCheck = time.Time{}
	updateResumeAndWait(t, r, singleTabSnapshot(cancelLookupStore{Store: store, cancel: cancel}, sess, false))
	assert.Equal(t, before, output.String())
	assert.NotEmpty(t, r.last)
	updateResumeAndWait(t, r, singleTabSnapshot(store, nil, true))
	assert.Equal(t, before, output.String())
	clearResumeAndWait(t, r)
	assert.Equal(t, before, output.String())
	// Instance state on disk must remain intact for terminal restart.
	_, err := instStore.Load(r.instanceID)
	require.NoError(t, err)
}

func TestResumeReporterCanonicalizesSymlinkWorkspace(t *testing.T) {
	var output bytes.Buffer
	r, _, _ := newTestResumeReporter(t, t.Context(), &output)
	first, second := t.TempDir(), t.TempDir()
	link := filepath.Join(t.TempDir(), "workspace")
	if err := os.Symlink(first, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sess := session.New(session.WithWorkingDir(link))
	require.NoError(t, store.AddSession(t.Context(), sess))

	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	canonical, err := filepath.EvalSymlinks(first)
	require.NoError(t, err)
	assert.Contains(t, output.String(), "cwd="+base64.StdEncoding.EncodeToString([]byte(canonical)))

	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(second, link))
	assert.False(t, sameResumeDirectory(link, canonical))
	r.lastCheck = time.Time{}
	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	assert.Contains(t, output.String(), "clear=1")
	before := output.String()
	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	assert.Equal(t, before, output.String())
}

type countingLookupStore struct {
	session.Store

	calls int
}

func (s *countingLookupStore) ResumeMetadata(ctx context.Context, id string) (*session.Session, error) {
	s.calls++
	return s.Store.(session.ResumeMetadataStore).ResumeMetadata(ctx, id)
}

func TestResumeReporterThrottlesFailedChecks(t *testing.T) {
	var output bytes.Buffer
	r, _, dir := newTestResumeReporter(t, t.Context(), &output)
	store := &countingLookupStore{Store: session.NewInMemorySessionStore()}
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sess := session.New(session.WithWorkingDir(dir))

	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	assert.Equal(t, 1, store.calls)
	r.lastCheck = time.Time{}
	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	assert.Equal(t, 2, store.calls)
}

func TestResumeReporterPinsWorkspaceAcrossTabSwitches(t *testing.T) {
	var output bytes.Buffer
	r, _, _ := newTestResumeReporter(t, t.Context(), &output)
	first, second, other := t.TempDir(), t.TempDir(), t.TempDir()
	link := filepath.Join(t.TempDir(), "workspace")
	if err := os.Symlink(first, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	one := session.New(session.WithWorkingDir(link))
	two := session.New(session.WithWorkingDir(other))
	require.NoError(t, store.AddSession(t.Context(), one))
	require.NoError(t, store.AddSession(t.Context(), two))

	updateResumeAndWait(t, r, singleTabSnapshot(store, one, false))
	require.NotEmpty(t, r.last)
	updateResumeAndWait(t, r, singleTabSnapshot(store, two, false))
	require.Contains(t, r.last, two.ID)
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(second, link))
	updateResumeAndWait(t, r, singleTabSnapshot(store, one, false))
	assert.Empty(t, r.last)
	assert.Contains(t, output.String(), "clear=1")
}

func TestResumeCommandFlags(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"run", "--session", "existing"}, true},
		{[]string{"--config-dir", dir, "--data-dir", dir, "run", "--session", "existing", "--session-db", filepath.Join(dir, "sessions")}, true},
		{[]string{"run", "--config-dir", dir, "--data-dir", dir, "--session", "existing"}, true},
		{[]string{"run", "--resume-instance", "0123456789abcdef0123456789abcdef"}, true},
		{[]string{"run", "--safety", "strict"}, false},
		{[]string{"run", "--model", "openai/gpt-4o"}, false},
		{[]string{"run", "--working-dir", dir}, false},
		{[]string{"run", "--hook-pre-tool-use", "echo check"}, false},
		{[]string{"run", "--env-from-file", filepath.Join(dir, "env")}, false},
		{[]string{"run", "--session-workingdir-root", dir}, false},
		{[]string{"run", "--attach", filepath.Join(dir, "img.png")}, false},
		{[]string{"run", "--prompt-file", filepath.Join(dir, "prompt.md")}, false},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			root := NewRootCmd()
			cmd, rest, err := root.Find(tc.args)
			require.NoError(t, err)
			require.NoError(t, cmd.ParseFlags(rest))
			assert.Equal(t, tc.ok, resumeFlagsSupported(cmd))
		})
	}
}

func TestBuildResumeCommandPreservesExplicitDataDirOnly(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "docker-agent")
	id := "0123456789abcdef0123456789abcdef"

	assert.Equal(t, []string{exe, "run", "--resume-instance", id}, buildResumeCommand(exe, dir, false, id))
	assert.Equal(t, []string{exe, "--data-dir", dir, "run", "--resume-instance", id}, buildResumeCommand(exe, dir, true, id))

	t.Setenv(envDataDir, "")
	root := NewRootCmd()
	cmd, rest, err := root.Find([]string{"run"})
	require.NoError(t, err)
	require.NoError(t, cmd.ParseFlags(rest))
	assert.False(t, dataDirExplicitlyConfigured(cmd))

	root2 := NewRootCmd()
	cmd2, rest2, err := root2.Find([]string{"--data-dir", dir, "run"})
	require.NoError(t, err)
	require.NoError(t, cmd2.ParseFlags(rest2))
	assert.True(t, dataDirExplicitlyConfigured(cmd2))

	t.Setenv(envDataDir, dir)
	assert.True(t, dataDirExplicitlyConfigured(cmd))
}

func TestResumeOutputAndInstanceFileContainNoSecrets(t *testing.T) {
	var output bytes.Buffer
	r, _, dir := newTestResumeReporter(t, t.Context(), &output)
	r.token = "super-secret-osc7577-token-value"
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sess := session.New(session.WithWorkingDir(dir))
	sess.AddMessage(session.UserMessage("TOP_SECRET_PROMPT_PAYLOAD_12345"))
	require.NoError(t, store.AddSession(t.Context(), sess))

	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	require.NotEmpty(t, output.String())
	assert.NotContains(t, output.String(), r.token)
	assert.NotContains(t, output.String(), "TOP_SECRET_PROMPT_PAYLOAD_12345")

	raw, err := os.ReadFile(filepath.Join(dir, "resume-instances", r.instanceID+".json"))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), r.token)
	assert.NotContains(t, string(raw), "TOP_SECRET_PROMPT_PAYLOAD_12345")
}

type blockedMetadataStore struct {
	session.Store

	started chan struct{}
	release chan struct{}
}

func (s *blockedMetadataStore) ResumeMetadata(ctx context.Context, id string) (*session.Session, error) {
	close(s.started)
	select {
	case <-s.release:
		return s.Store.(session.ResumeMetadataStore).ResumeMetadata(ctx, id)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestResumeLookupDoesNotBlockAndIgnoresStaleResult(t *testing.T) {
	var out bytes.Buffer
	r, instStore, dir := newTestResumeReporter(t, t.Context(), &out)
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	one := session.New(session.WithWorkingDir(dir))
	two := session.New(session.WithWorkingDir(dir))
	require.NoError(t, store.AddSession(t.Context(), one))
	require.NoError(t, store.AddSession(t.Context(), two))
	blocked := &blockedMetadataStore{Store: store, started: make(chan struct{}), release: make(chan struct{})}

	r.update(singleTabSnapshot(blocked, one, false))
	select {
	case <-blocked.started:
	case <-time.After(time.Second):
		t.Fatal("lookup did not start")
	}
	r.update(singleTabSnapshot(store, two, false))
	close(blocked.release)
	require.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return !r.checking && strings.Contains(r.last, two.ID)
	}, time.Second, time.Millisecond)

	saved, err := instStore.Load(r.instanceID)
	require.NoError(t, err)
	assert.Equal(t, two.ID, saved.Active)
}

func TestResumeQueuedForceSurvivesRepeatedUpdates(t *testing.T) {
	var out bytes.Buffer
	r, _, dir := newTestResumeReporter(t, t.Context(), &out)
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sess := session.New(session.WithWorkingDir(dir))
	require.NoError(t, store.AddSession(t.Context(), sess))

	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	require.Equal(t, 1, strings.Count(out.String(), "\x1b]7577;"))

	blocked := &blockedMetadataStore{Store: store, started: make(chan struct{}), release: make(chan struct{})}
	r.mu.Lock()
	r.lastCheck = time.Time{}
	r.mu.Unlock()
	r.update(singleTabSnapshot(blocked, sess, false))
	select {
	case <-blocked.started:
	case <-time.After(time.Second):
		t.Fatal("lookup did not start")
	}
	r.resumed()
	r.update(singleTabSnapshot(store, sess, false))
	r.update(singleTabSnapshot(store, sess, false))
	close(blocked.release)
	require.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return !r.checking && strings.Count(out.String(), "\x1b]7577;") == 2
	}, time.Second, time.Millisecond)
}

func setTestResumePaths(t *testing.T, dataDir, configDir string) {
	t.Helper()
	if dataDir != "" {
		paths.SetDataDir(dataDir)
	}
	if configDir != "" {
		paths.SetConfigDir(configDir)
	}
	t.Cleanup(func() {
		paths.SetDataDir("")
		paths.SetConfigDir("")
	})
}

func TestResolveResumeAgentRejectsBuiltinsAliasesAndRemoteRefs(t *testing.T) {
	configDir := t.TempDir()
	setTestResumePaths(t, "", configDir)

	workDir := t.TempDir()
	t.Chdir(workDir)

	// Create local files whose names collide with a built-in agent and a user alias.
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "minimal"), []byte("agents:\n  root:\n    model: openai/gpt-4o\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "myalias"), []byte("agents:\n  root:\n    model: openai/gpt-4o\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "local.yaml"), []byte("agents:\n  root:\n    model: openai/gpt-4o\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte("aliases:\n  myalias:\n    path: default\n"), 0o600))

	_, _, ok := resolveResumeAgent("minimal")
	assert.False(t, ok, "bare built-in name must not be treated as a local file")

	_, _, ok = resolveResumeAgent("myalias")
	assert.False(t, ok, "bare alias name must not be treated as a local file")

	_, _, ok = resolveResumeAgent("https://example.com/agent.yaml")
	assert.False(t, ok, "URL reference must not be treated as a local file")

	absPath, canonical, ok := resolveResumeAgent("./minimal")
	assert.True(t, ok, "explicit relative path bypasses built-in lookup")
	assert.True(t, filepath.IsAbs(absPath))
	assert.True(t, filepath.IsAbs(canonical))

	absPath, canonical, ok = resolveResumeAgent("local.yaml")
	assert.True(t, ok)
	assert.Equal(t, filepath.Join(workDir, "local.yaml"), absPath)
	assert.NotEmpty(t, canonical)
}

type blockingResumeWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockingResumeWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		close(w.started)
		<-w.release
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *blockingResumeWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestResumeReporterUpdateDoesNotBlockOnSlowIO(t *testing.T) {
	var unused bytes.Buffer
	r, instStore, dir := newTestResumeReporter(t, t.Context(), &unused)
	writer := &blockingResumeWriter{started: make(chan struct{}), release: make(chan struct{})}
	r.out = writer

	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sess := session.New(session.WithWorkingDir(dir))
	require.NoError(t, store.AddSession(t.Context(), sess))

	r.update(singleTabSnapshot(store, sess, false))
	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("writer did not start")
	}

	// While stdout write is blocked, invalidation via update() must return immediately
	// without waiting for I/O on the UI goroutine.
	done := make(chan struct{})
	go func() {
		r.update(singleTabSnapshot(store, sess, true))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		close(writer.release)
		t.Fatal("update blocked while reporter I/O was in flight")
	}

	close(writer.release)
	require.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return !r.checking
	}, time.Second, time.Millisecond)

	assert.Contains(t, writer.String(), "clear=1")
	_, err := instStore.Load(r.instanceID)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestResumedReporterClearsInheritedStateBeforeFirstLookup(t *testing.T) {
	saveInherited := func(t *testing.T, r *resumeReporter, instStore *programresume.InstanceStore, dir, sessID string) {
		t.Helper()
		canon, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)
		require.NoError(t, instStore.Save(r.instanceID, programresume.Instance{
			Version:        programresume.Version(),
			Agent:          r.agent,
			AgentCanonical: r.agentCanonical,
			ConfigDir:      r.configDir,
			DataDir:        r.dataDir,
			SessionDB:      r.sessionDB,
			Active:         sessID,
			Tabs:           []programresume.Tab{{SessionID: sessID, WorkingDir: dir, Canonical: canon}},
		}))
		r.hasPersistedState = true
		r.hasTerminalReport = true
	}

	t.Run("intentional clear before first lookup", func(t *testing.T) {
		var out bytes.Buffer
		r, instStore, dir := newTestResumeReporter(t, t.Context(), &out)
		saveInherited(t, r, instStore, dir, "tab-1")

		clearResumeAndWait(t, r)
		assert.Contains(t, out.String(), "clear=1")
		_, err := instStore.Load(r.instanceID)
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("invalid update before first lookup", func(t *testing.T) {
		var out bytes.Buffer
		r, instStore, dir := newTestResumeReporter(t, t.Context(), &out)
		saveInherited(t, r, instStore, dir, "tab-1")

		updateResumeAndWait(t, r, tui.ProgramResumeSnapshot{ActiveIndex: -1})
		assert.Contains(t, out.String(), "clear=1")
		_, err := instStore.Load(r.instanceID)
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("shutdown cancellation preserves inherited state", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var out bytes.Buffer
		r, instStore, dir := newTestResumeReporter(t, ctx, &out)
		saveInherited(t, r, instStore, dir, "tab-1")

		cancel()
		clearResumeAndWait(t, r)
		assert.Empty(t, out.String())
		_, err := instStore.Load(r.instanceID)
		require.NoError(t, err)
	})
}

func TestResumeReporterRetriesThrottledSnapshotAfterIdle(t *testing.T) {
	var out blockingResumeWriter
	out.release = make(chan struct{})
	close(out.release)
	out.started = make(chan struct{})

	var unused bytes.Buffer
	r, instStore, dir := newTestResumeReporter(t, t.Context(), &unused)
	r.out = &out
	r.throttleWindow = 40 * time.Millisecond

	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sess := session.New(session.WithWorkingDir(dir))

	// Initial check fails because session is not persisted yet, arming the throttle window.
	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	assert.Empty(t, out.String())

	// Persist session immediately inside the throttle window, emit a single update, and go idle.
	require.NoError(t, store.AddSession(t.Context(), sess))
	r.update(singleTabSnapshot(store, sess, false))

	require.Eventually(t, func() bool {
		saved, err := instStore.Load(r.instanceID)
		return err == nil && saved.Active == sess.ID && strings.Contains(out.String(), "\x1b]7577;")
	}, time.Second, 5*time.Millisecond)
}

func TestResumeReporterClearDoesNotBlockOnWedgedWriterAndFinalizesWithinTimeout(t *testing.T) {
	var unused bytes.Buffer
	r, instStore, dir := newTestResumeReporter(t, t.Context(), &unused)
	r.closeTimeout = 30 * time.Millisecond

	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sess := session.New(session.WithWorkingDir(dir))
	require.NoError(t, store.AddSession(t.Context(), sess))

	// Save initial state to disk so clear has persisted state to remove.
	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	_, err := instStore.Load(r.instanceID)
	require.NoError(t, err)

	// Wedge stdout on the clear write and ensure neither clear() nor closeStore() hangs.
	wedged := &blockingResumeWriter{started: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { close(wedged.release) })
	r.out = wedged

	clearDone := make(chan struct{})
	go func() {
		r.clear()
		close(clearDone)
	}()
	select {
	case <-clearDone:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("clear() blocked on wedged stdout")
	}

	select {
	case <-wedged.started:
	case <-time.After(time.Second):
		t.Fatal("clear worker did not start")
	}

	closeDone := make(chan struct{})
	go func() {
		r.closeStore()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("closeStore() did not respect bounded timeout on wedged stdout")
	}

	_, err = os.Stat(filepath.Join(dir, "resume-instances", r.instanceID+".json"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestIsResumeInstanceInvocation(t *testing.T) {
	assert.True(t, isResumeInstanceInvocation([]string{"run", "--resume-instance", "0123456789abcdef0123456789abcdef"}))
	assert.True(t, isResumeInstanceInvocation([]string{"--data-dir", "/tmp/d", "run", "--resume-instance=0123456789abcdef0123456789abcdef"}))
	assert.False(t, isResumeInstanceInvocation([]string{"run", "./agent.yaml"}))
	assert.False(t, isResumeInstanceInvocation([]string{"run", "./agent.yaml", "--", "--resume-instance", "0123456789abcdef0123456789abcdef"}))
}

func TestOpenStoreCreatesMissingDataAndConfigDirs(t *testing.T) {
	parent := testResumeDataDir(t)
	missingDataDir := filepath.Join(parent, "nested", "data")
	missingConfigDir := filepath.Join(parent, "nested", "config")
	r := &resumeReporter{ctx: t.Context(), dataDir: missingDataDir, configDir: missingConfigDir}
	if !resumeInstanceStoreSupported {
		t.Skip("instance store unsupported on this build/platform")
	}
	require.NoError(t, r.openStore())
	t.Cleanup(r.closeStore)
	assert.DirExists(t, filepath.Join(missingDataDir, "resume-instances"))
	assert.DirExists(t, missingConfigDir)
}

func TestOpenStoreRejectsUnusableConfigDir(t *testing.T) {
	if !resumeInstanceStoreSupported {
		t.Skip("instance store unsupported on this build/platform")
	}
	parent := testResumeDataDir(t)
	dataDir := filepath.Join(parent, "data")

	fileConfig := filepath.Join(parent, "config-file")
	require.NoError(t, os.WriteFile(fileConfig, []byte("not-a-dir"), 0o600))
	r := &resumeReporter{ctx: t.Context(), dataDir: dataDir, configDir: fileConfig}
	require.Error(t, r.openStore())

	danglingConfig := filepath.Join(parent, "config-dangling")
	require.NoError(t, os.Symlink(filepath.Join(parent, "missing-target"), danglingConfig))
	r = &resumeReporter{ctx: t.Context(), dataDir: dataDir, configDir: danglingConfig}
	require.Error(t, r.openStore())
}

func TestResumeReporterRefreshesInstanceFileBeforePrune(t *testing.T) {
	var unused bytes.Buffer
	r, instStore, dir := newTestResumeReporter(t, t.Context(), &unused)
	var out blockingResumeWriter
	out.release = make(chan struct{})
	close(out.release)
	out.started = make(chan struct{})
	r.out = &out
	r.refreshInterval = 30 * time.Millisecond

	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sess := session.New(session.WithWorkingDir(dir))
	require.NoError(t, store.AddSession(t.Context(), sess))

	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	instancePath := filepath.Join(dir, "resume-instances", r.instanceID+".json")
	old := time.Now().Add(-programresume.StaleInstanceMaxAge - time.Hour)
	require.NoError(t, os.Chtimes(instancePath, old, old))

	// Idle periodic refresh updates mtime so another process's Prune does not delete it,
	// without re-emitting redundant OSC sequences.
	require.Eventually(t, func() bool {
		info, err := os.Stat(instancePath)
		return err == nil && time.Since(info.ModTime()) < time.Minute
	}, time.Second, 5*time.Millisecond)
	instStore.Prune(time.Now(), programresume.StaleInstanceMaxAge, "other")
	_, err := instStore.Load(r.instanceID)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(out.String(), "\x1b]7577;"))

	// If the instance file was deleted externally while cached state is unchanged,
	// the next unthrottled update recreates it instead of skipping Save.
	require.NoError(t, instStore.Delete(r.instanceID))
	r.mu.Lock()
	r.lastCheck = time.Time{}
	r.mu.Unlock()
	updateResumeAndWait(t, r, singleTabSnapshot(store, sess, false))
	_, err = instStore.Load(r.instanceID)
	require.NoError(t, err)
}

type blockingFirstLookupStore struct {
	session.Store

	firstOnce sync.Once
	observed  chan struct{}
	release   chan struct{}
}

func (s *blockingFirstLookupStore) ResumeMetadata(ctx context.Context, id string) (*session.Session, error) {
	reader := s.Store.(session.ResumeMetadataStore)
	meta, err := reader.ResumeMetadata(ctx, id)
	s.firstOnce.Do(func() {
		close(s.observed)
		<-s.release
	})
	return meta, err
}

func TestResumeReporterCoalescesSameKeyUpdateDuringInFlightLookup(t *testing.T) {
	var out blockingResumeWriter
	out.release = make(chan struct{})
	close(out.release)
	out.started = make(chan struct{})

	var unused bytes.Buffer
	r, instStore, dir := newTestResumeReporter(t, t.Context(), &unused)
	r.out = &out
	r.throttleWindow = 40 * time.Millisecond

	baseStore := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, baseStore.Close()) })
	store := &blockingFirstLookupStore{
		Store:    baseStore,
		observed: make(chan struct{}),
		release:  make(chan struct{}),
	}
	sess := session.New(session.WithWorkingDir(dir))
	snap := singleTabSnapshot(store, sess, false)

	// Start lookup before the session is persisted; wait until it has already observed ErrNotFound.
	r.update(snap)
	select {
	case <-store.observed:
	case <-time.After(time.Second):
		t.Fatal("first lookup did not start")
	}

	// Persist session and deliver a same-key update while the first lookup is still running.
	require.NoError(t, baseStore.AddSession(t.Context(), sess))
	r.update(snap)
	close(store.release)

	// Without any further UI events, the coalesced same-key recheck must report after the throttle expires.
	require.Eventually(t, func() bool {
		saved, err := instStore.Load(r.instanceID)
		return err == nil && saved.Active == sess.ID && strings.Contains(out.String(), "\x1b]7577;")
	}, time.Second, 5*time.Millisecond)
}

func TestResumeReporterRearmsRefreshWhenUnchangedSnapshotBumpsGeneration(t *testing.T) {
	var unused bytes.Buffer
	r, instStore, dir := newTestResumeReporter(t, t.Context(), &unused)
	var out blockingResumeWriter
	out.release = make(chan struct{})
	close(out.release)
	out.started = make(chan struct{})
	r.out = &out
	r.refreshInterval = 10 * time.Second

	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	persisted := session.New(session.WithWorkingDir(dir))
	require.NoError(t, store.AddSession(t.Context(), persisted))

	updateResumeAndWait(t, r, singleTabSnapshot(store, persisted, false))

	// Open and close an unpersisted background tab so generation advances while saved JSON stays identical.
	unpersisted := session.New(session.WithWorkingDir(dir))
	twoTabs := tui.ProgramResumeSnapshot{
		Tabs: []tui.ProgramResumeTab{
			{SessionID: persisted.ID, WorkingDir: dir, Safety: persisted.GetSafetyPolicy(), Store: store},
			{SessionID: unpersisted.ID, WorkingDir: dir, Safety: unpersisted.GetSafetyPolicy(), Store: store},
		},
		ActiveIndex: 0,
	}
	updateResumeAndWait(t, r, twoTabs)

	instancePath := filepath.Join(dir, "resume-instances", r.instanceID+".json")
	old := time.Now().Add(-programresume.StaleInstanceMaxAge - time.Hour)
	require.NoError(t, os.Chtimes(instancePath, old, old))

	r.mu.Lock()
	r.refreshInterval = 50 * time.Millisecond
	r.lastSavedAt = time.Now()
	r.lastCheck = time.Time{}
	r.mu.Unlock()
	updateResumeAndWait(t, r, singleTabSnapshot(store, persisted, false))

	require.Eventually(t, func() bool {
		info, err := os.Stat(instancePath)
		return err == nil && time.Since(info.ModTime()) < time.Minute
	}, 2*time.Second, 5*time.Millisecond)
	_, err := instStore.Load(r.instanceID)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(out.String(), "\x1b]7577;"))
}

func TestResumeReporterClearDeletesInstanceDuringWedgedReportBeforeForcedExit(t *testing.T) {
	var unused bytes.Buffer
	r, _, dir := newTestResumeReporter(t, t.Context(), &unused)
	r.closeTimeout = 30 * time.Millisecond
	wedged := &blockingResumeWriter{started: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { close(wedged.release) })
	r.out = wedged

	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sess := session.New(session.WithWorkingDir(dir))
	require.NoError(t, store.AddSession(t.Context(), sess))

	r.update(singleTabSnapshot(store, sess, false))
	select {
	case <-wedged.started:
	case <-time.After(time.Second):
		t.Fatal("report write did not start")
	}

	instancePath := filepath.Join(dir, "resume-instances", r.instanceID+".json")
	_, err := os.Stat(instancePath)
	require.NoError(t, err, "instance file should exist before clear while stdout write is wedged")

	// Simulate TUI forced exit path where clear() runs on intentional quit, stdout stays wedged,
	// and os.Exit fires before runTUI returns to deferred closeStore().
	clearDone := make(chan struct{})
	go func() {
		r.clear()
		close(clearDone)
	}()
	select {
	case <-clearDone:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("clear() blocked on wedged report write")
	}

	_, err = os.Stat(instancePath)
	require.ErrorIs(t, err, os.ErrNotExist)
}
