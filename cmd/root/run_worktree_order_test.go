package root

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sqliteutil"
	"github.com/docker/docker-agent/pkg/teamloader"
	"github.com/docker/docker-agent/pkg/tui"
	"github.com/docker/docker-agent/pkg/tui/service/tuistate"
	"github.com/docker/docker-agent/pkg/userconfig"
	"github.com/docker/docker-agent/pkg/worktree"
)

// workdirRecordingBackend records the working directory the flags carry at the
// moment LoadTeam is called. Toolsets capture that directory when they are
// built during LoadTeam, so this is exactly the value every tool (the shell
// included) would operate in.
type workdirRecordingBackend struct {
	flags          *runExecFlags
	workingDirSeen string
	includedSeen   string
}

func (b *workdirRecordingBackend) LoadTeamRequest() runtime.LoadTeamRequest {
	return runtime.LoadTeamRequest{RunConfig: &b.flags.runConfig}
}

func (b *workdirRecordingBackend) LoadTeam(context.Context, runtime.LoadTeamRequest) (*teamloader.LoadResult, error) {
	b.workingDirSeen = b.flags.runConfig.WorkingDir
	included, _ := os.ReadFile(filepath.Join(b.workingDirSeen, "local.env"))
	b.includedSeen = string(included)
	return nil, nil
}

func (b *workdirRecordingBackend) CreateSession(context.Context, *teamloader.LoadResult, runtime.CreateSessionRequest) (runtime.Runtime, *session.Session, func(), error) {
	return nil, nil, func() {}, nil
}

func (b *workdirRecordingBackend) Spawner(runtime.Runtime) tui.SessionSpawner { return nil }
func (b *workdirRecordingBackend) Close() error                               { return nil }

func (b *workdirRecordingBackend) ResumeWorkingDir(context.Context) (string, bool, error) {
	return "", false, nil
}

// TestLoadTeamInWorktreeSetsWorkingDirBeforeLoad is the regression test for
// the ordering bug: the worktree must be created and installed as the working
// directory BEFORE LoadTeam builds the toolsets, otherwise the shell tool ends
// up rooted in the user's checkout instead of the worktree.
func TestLoadTeamInWorktreeSetsWorkingDirBeforeLoad(t *testing.T) {
	repo := initTestRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.env\n"), 0o644))
	for _, args := range [][]string{{"add", ".gitignore"}, {"commit", "-m", "ignore env files"}} {
		out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".worktreeinclude"), []byte("*.env\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "local.env"), []byte("copied"), 0o600))

	paths.SetDataDir(t.TempDir())
	t.Cleanup(func() { paths.SetDataDir("") })

	f := &runExecFlags{worktree: true}
	b := &workdirRecordingBackend{flags: f}

	loadResult, wt, wd, err := f.loadTeamInWorktree(t.Context(), b, repo, nil)
	require.NoError(t, err)
	require.Nil(t, loadResult)
	require.NotNil(t, wt)
	t.Cleanup(func() { _ = wt.Remove(context.WithoutCancel(t.Context())) })

	// The worktree lives under the data dir, not the source repo.
	assert.Equal(t, wt.Dir, wd)
	assert.NotEqual(t, repo, wt.Dir)

	// The crux: LoadTeam saw the worktree directory, so toolsets are rooted
	// there.
	assert.Equal(t, wt.Dir, b.workingDirSeen)
	assert.Equal(t, "copied", b.includedSeen)
	assert.Equal(t, wt.Dir, f.runConfig.WorkingDir)
}

// TestLoadTeamInWorktreeBranchesFromBaseDir proves --worktree and
// --working-dir compose: the worktree is branched from the supplied base
// directory (which --working-dir selects), not from the process working
// directory. The worktree shares the base repository's object store, so its
// HEAD matches the base repo's HEAD.
func TestLoadTeamInWorktreeBranchesFromBaseDir(t *testing.T) {
	baseRepo := initTestRepo(t)

	paths.SetDataDir(t.TempDir())
	t.Cleanup(func() { paths.SetDataDir("") })

	f := &runExecFlags{worktree: true}
	b := &workdirRecordingBackend{flags: f}

	loadResult, wt, _, err := f.loadTeamInWorktree(t.Context(), b, baseRepo, nil)
	require.NoError(t, err)
	require.Nil(t, loadResult)
	require.NotNil(t, wt)
	t.Cleanup(func() { _ = wt.Remove(context.WithoutCancel(t.Context())) })

	assert.Equal(t, baseRepo, wt.SourceDir)

	baseHead := gitHead(t, baseRepo)
	assert.Equal(t, baseHead, gitHead(t, wt.Dir))
}

func TestLoadTeamInWorktreeDestinationIgnore(t *testing.T) {
	for _, kind := range []string{"base", "pr"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "pr" && goruntime.GOOS == "windows" {
				t.Skip("shell script")
			}
			repo := initTestRepo(t)
			runGit := func(args ...string) string {
				t.Helper()
				out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...).CombinedOutput()
				require.NoError(t, err, string(out))
				return string(out)
			}
			runGit("branch", "destination")
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.env\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".worktreeinclude"), []byte("*.env\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(repo, "local.env"), []byte("secret"), 0o600))
			paths.SetDataDir(t.TempDir())
			t.Cleanup(func() { paths.SetDataDir("") })
			f := &runExecFlags{worktree: true, worktreeBase: "destination"}
			if kind == "pr" {
				bin := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\ngit checkout destination\n"), 0o755))
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
				f = &runExecFlags{worktreePR: "123"}
			}
			b := &workdirRecordingBackend{flags: f}
			_, wt, _, err := f.loadTeamInWorktree(t.Context(), b, repo, nil)
			require.NoError(t, err)
			require.NotNil(t, wt)
			t.Cleanup(func() { _ = wt.Remove(context.WithoutCancel(t.Context())) })
			assert.Empty(t, b.includedSeen)
			assert.NoFileExists(t, filepath.Join(wt.Dir, "local.env"))
			require.Len(t, wt.Warnings, 1)
			assert.Contains(t, wt.Warnings[0], "not ignored in destination")
			out, err := exec.CommandContext(t.Context(), "git", "-C", wt.Dir, "status", "--porcelain").CombinedOutput()
			require.NoError(t, err, string(out))
			assert.Empty(t, string(out))
		})
	}
}

// gitHead returns the commit HEAD points at in dir.
func gitHead(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", "-C", dir, "rev-parse", "HEAD").CombinedOutput()
	require.NoError(t, err, string(out))
	return strings.TrimSpace(string(out))
}

var testGitRepoTemplate struct {
	once sync.Once
	fsys fstest.MapFS
	skip bool
	err  error
}

func buildTestGitRepoTemplate(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		testGitRepoTemplate.skip = true
		return
	}
	dir := t.TempDir()
	ctx := t.Context()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test User"},
		{"config", "commit.gpgsign", "false"},
	} {
		if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			testGitRepoTemplate.err = fmt.Errorf("git %v: %w: %s", args, err, strings.TrimSpace(string(out)))
			return
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("A"), 0o644); err != nil {
		testGitRepoTemplate.err = err
		return
	}
	for _, args := range [][]string{
		{"add", "."},
		{"commit", "-m", "init"},
	} {
		if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			testGitRepoTemplate.err = fmt.Errorf("git %v: %w: %s", args, err, strings.TrimSpace(string(out)))
			return
		}
	}

	template := make(fstest.MapFS)
	testGitRepoTemplate.err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		key := filepath.ToSlash(rel)
		if d.IsDir() {
			template[key] = &fstest.MapFile{Mode: fs.ModeDir | 0o755}
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		template[key] = &fstest.MapFile{
			Data: data,
			Mode: info.Mode().Perm() | 0o200,
		}
		return nil
	})
	if testGitRepoTemplate.err == nil {
		testGitRepoTemplate.fsys = template
	}
}

// initTestRepo creates a throwaway git repository with one commit and returns
// its (symlink-resolved) root.
func initTestRepo(t *testing.T) string {
	t.Helper()
	testGitRepoTemplate.once.Do(func() { buildTestGitRepoTemplate(t) })
	if testGitRepoTemplate.skip {
		t.Skip("git not available")
	}
	require.NoError(t, testGitRepoTemplate.err)

	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.CopyFS(dir, testGitRepoTemplate.fsys))
	return dir
}

// A harness is another program, started from the process's directory, which
// --worktree leaves in the user's checkout.
func TestHarnessEditsWorktreeNotCheckout(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("shell script")
	}
	repo := initTestRepo(t)
	t.Chdir(repo)
	t.Setenv("TELEMETRY_ENABLED", "false")
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(`#!/bin/sh
pwd -P >> "${0%/*}/cwd"
echo "$2" >> edited.txt
echo '{"type":"thread.started","thread_id":"thread-123"}'
echo '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`), 0o700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	agentFile := filepath.Join(bin, "agent.yaml")
	hookLog := filepath.Join(bin, "hook-cwds")
	agentYAML := "agents:\n" +
		"  root:\n" +
		"    harness:\n" +
		"      type: codex\n" +
		"    hooks:\n" +
		"      worktree_create:\n" +
		"        - type: command\n" +
		"          command: 'pwd -P >> \"" + hookLog + "\"'\n"
	require.NoError(t, os.WriteFile(agentFile, []byte(agentYAML), 0o600))
	dataDir, err := filepath.EvalSymlinks(otelDataDir(t))
	require.NoError(t, err)
	run := func(args ...string) error {
		var out bytes.Buffer
		return Execute(t.Context(), strings.NewReader(""), &out, &out, append([]string{"--data-dir", dataDir, "run", "--exec"}, args...)...)
	}

	require.NoError(t, run("--session", "explicit-id", "--worktree=feature", agentFile, "first"))
	require.NoError(t, run("--session", "-1", agentFile, "second"))
	require.ErrorContains(t, run("--session", "-1", "--worktree=other", agentFile, "third"), "cannot resume a session in a new worktree")

	feature := filepath.Join(dataDir, "worktrees", "feature")
	edited, err := os.ReadFile(filepath.Join(feature, "edited.txt"))
	require.NoError(t, err)
	assert.Equal(t, "--json\nresume\n", string(edited))

	// Removing the saved worktree must still reject resuming with --worktree or
	// --worktree-pr before any new checkout is created or worktree_create runs.
	require.NoError(t, os.RemoveAll(feature))
	require.ErrorContains(t, run("--session", "explicit-id", "--worktree=after-delete", agentFile, "fourth"), "cannot resume a session in a new worktree")
	require.ErrorContains(t, run("--session", "-1", "--worktree=after-delete", agentFile, "fifth"), "cannot resume a session in a new worktree")
	require.ErrorContains(t, run("--session", "-1", "--worktree-pr=123", agentFile, "sixth"), "cannot resume a session in a new worktree")

	// A database that cannot be read does not mean that the session is new.
	db, err := sqliteutil.OpenDB(t.Context(), filepath.Join(dataDir, "session.db"))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "INSERT INTO migrations (id, name, applied_at) VALUES (9999, 'newer', '')")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.ErrorIs(t, run("--session", "new-id", "--worktree=other", agentFile, "seventh"), session.ErrNewerDatabase)

	cwds, err := os.ReadFile(filepath.Join(bin, "cwd"))
	require.NoError(t, err)
	assert.Equal(t, []string{feature, feature}, strings.Split(strings.TrimSpace(string(cwds)), "\n"))
	hookCWDs, err := os.ReadFile(hookLog)
	require.NoError(t, err)
	assert.Equal(t, []string{feature}, strings.Split(strings.TrimSpace(string(hookCWDs)), "\n"))
	assert.NoDirExists(t, filepath.Join(dataDir, "worktrees", "other"))
	assert.NoDirExists(t, filepath.Join(dataDir, "worktrees", "after-delete"))
	assert.NoFileExists(t, filepath.Join(repo, "edited.txt"))
}

func TestWorktreeDoesNotRestoreSavedTab(t *testing.T) {
	oldDataDir := paths.GetDataDir()
	paths.SetDataDir(t.TempDir())
	t.Cleanup(func() { paths.SetDataDir(oldDataDir) })

	paths.SetConfigDir(t.TempDir())
	t.Cleanup(func() { paths.SetConfigDir("") })
	require.NoError(t, userconfig.Update(func(cfg *userconfig.Config) error {
		cfg.Settings = &userconfig.Settings{RestoreTabs: new(true)}
		return nil
	}))

	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	// Saved session intentionally has an empty WorkingDir: without suppressing
	// restore_tabs on worktree launches, replaceActiveSession would keep the
	// new worktree runtime and resume this old session inside it.
	saved := session.New(session.WithID("saved-empty-wd"))
	require.NoError(t, store.AddSession(t.Context(), saved))

	ts, err := tuistate.New(t.Context())
	require.NoError(t, err)
	require.NoError(t, ts.ClearTabs(t.Context()))
	require.NoError(t, ts.AddTab(t.Context(), saved.ID, ""))
	require.NoError(t, ts.SetActiveTab(t.Context(), saved.ID))
	require.NoError(t, ts.Close())

	for _, tc := range []struct {
		name              string
		worktree          bool
		worktreePR        string
		expectRestoredOld bool
	}{
		{name: "without worktree flags restores saved tab", expectRestoredOld: true},
		{name: "with --worktree keeps fresh worktree session", worktree: true},
		{name: "with --worktree-pr keeps fresh worktree session", worktreePR: "123"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newCLIRuntimeConfig(t)
			f.worktree = tc.worktree
			f.worktreePR = tc.worktreePR
			worktreeDir := f.runConfig.WorkingDir

			yaml := fmt.Sprintf(cliRuntimeConfigYAML, f.runConfig.ModelsGateway)
			loaded := loadCLIRuntimeConfig(t, f, yaml)
			rt, fresh, err := f.createLocalRuntimeAndSession(t.Context(), loaded, runtime.CreateSessionRequest{WorkingDir: worktreeDir}, store)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, rt.Close()) })

			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)

			initialApp := app.New(ctx, rt, fresh)
			model := tui.New(ctx, nil, initialApp, worktreeDir, nil, f.tuiOpts(nil)...)
			shutdowner, ok := model.(interface{ Shutdown() })
			require.True(t, ok, "tui.New model should implement Shutdown")
			t.Cleanup(shutdowner.Shutdown)
			model.Init()

			if tc.expectRestoredOld {
				assert.Equal(t, saved.ID, initialApp.Session().ID)
			} else {
				assert.Equal(t, fresh.ID, initialApp.Session().ID)
				assert.Equal(t, worktreeDir, initialApp.Session().WorkingDir)
			}

			tsCheck, err := tuistate.New(t.Context())
			require.NoError(t, err)
			defer tsCheck.Close()
			tabs, active, err := tsCheck.GetTabs(t.Context())
			require.NoError(t, err)
			require.Len(t, tabs, 1)
			assert.Equal(t, saved.ID, tabs[0].SessionID)
			assert.Equal(t, saved.ID, active)
		})
	}
}

func TestPrintWorktreeStatusWarnings(t *testing.T) {
	var out bytes.Buffer
	printWorktreeStatus(cli.NewPrinter(&out), &worktree.Worktree{Dir: "checkout", Branch: "branch", Warnings: []string{"one", "two"}})
	assert.Equal(t, "Using git worktree: checkout (branch branch)\nWarning: one\nWarning: two\n", out.String())
}
