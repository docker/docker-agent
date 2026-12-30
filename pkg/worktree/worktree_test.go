package worktree

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateWorktree(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)
	root := t.TempDir()

	wt, err := Create(t.Context(), dir, "", WithRoot(root))
	require.NoError(t, err)
	require.NotNil(t, wt)

	assert.DirExists(t, wt.Dir)
	// A random name looks like "focused_turing" (adjective_surname).
	assert.Regexp(t, `^[a-z]+_[a-z]+$`, wt.Name)
	assert.Equal(t, "worktree-"+wt.Name, wt.Branch)
	assert.Equal(t, filepath.Join(root, "worktrees", wt.Name), wt.Dir)

	// The worktree shares the repository's history: the initial commit's
	// files must be present in the new working directory.
	assert.FileExists(t, filepath.Join(wt.Dir, "a.txt"))

	// The checked-out branch must match the one reported by the worktree.
	out := gitOut(t, wt.Dir, "rev-parse", "--abbrev-ref", "HEAD")
	assert.Equal(t, wt.Branch, out)
}

func TestCreateWithName(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)
	root := t.TempDir()

	wt, err := Create(t.Context(), dir, "my-feature", WithRoot(root))
	require.NoError(t, err)

	assert.Equal(t, "my-feature", wt.Name)
	assert.Equal(t, "worktree-my-feature", wt.Branch)
	assert.Equal(t, filepath.Join(root, "worktrees", "my-feature"), wt.Dir)
	assert.FileExists(t, filepath.Join(wt.Dir, "a.txt"))
}

func TestCreateWithBaseBranchesFromRef(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)

	// Add a second commit on a side branch; the default HEAD (main) stays at
	// the first commit.
	runGit(t, dir, "branch", "feature")
	runGit(t, dir, "checkout", "feature")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("B"), 0o644))
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "feature work")
	featureHead := gitOut(t, dir, "rev-parse", "feature")
	runGit(t, dir, "checkout", "-")

	wt, err := Create(t.Context(), dir, "from-feature", WithRoot(t.TempDir()), WithBase("feature"))
	require.NoError(t, err)

	// The worktree branched from feature, so it carries feature's commit and
	// its file.
	assert.Equal(t, featureHead, gitOut(t, wt.Dir, "rev-parse", "HEAD"))
	assert.FileExists(t, filepath.Join(wt.Dir, "b.txt"))
	assert.Equal(t, featureHead, wt.BaseCommit)
}

func TestCreateWithEmptyBaseUsesHead(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)

	head := gitOut(t, dir, "rev-parse", "HEAD")

	// An empty base is ignored: the worktree branches from the current HEAD.
	wt, err := Create(t.Context(), dir, "default-base", WithRoot(t.TempDir()), WithBase(""))
	require.NoError(t, err)
	assert.Equal(t, head, gitOut(t, wt.Dir, "rev-parse", "HEAD"))
}

func TestCreateWithInvalidBase(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)

	_, err := Create(t.Context(), dir, "bad-base", WithRoot(t.TempDir()), WithBase("does-not-exist"))
	assert.ErrorIs(t, err, ErrInvalidBase)
}

func TestCreateWithRemoteBaseFetches(t *testing.T) {
	t.Parallel()
	// A "remote" repo whose branch advances after the clone is created.
	remote := bootstrapRepo(t)
	remoteBranch := gitOut(t, remote, "rev-parse", "--abbrev-ref", "HEAD")

	// A clone that is behind: it lacks the remote's latest commit until
	// WithBase triggers a fetch.
	clone, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	runGit(t, clone, "clone", remote, ".")
	// Move the remote forward so the clone's remote-tracking ref is
	// stale; only an explicit fetch (done by WithBase) brings it up to date.
	require.NoError(t, os.WriteFile(filepath.Join(remote, "newer.txt"), []byte("N"), 0o644))
	runGit(t, remote, "add", ".")
	runGit(t, remote, "commit", "-m", "newer work")
	newerHead := gitOut(t, remote, "rev-parse", "HEAD")

	wt, err := Create(t.Context(), clone, "from-remote", WithRoot(t.TempDir()), WithBase("origin/"+remoteBranch))
	require.NoError(t, err)

	// The fetch pulled the latest remote commit, so the worktree starts there.
	assert.Equal(t, newerHead, gitOut(t, wt.Dir, "rev-parse", "HEAD"))
	assert.FileExists(t, filepath.Join(wt.Dir, "newer.txt"))

	// With an upstream, "git push" could send the commits to the base branch.
	assert.Empty(t, gitOut(t, wt.Dir, "for-each-ref", "--format=%(upstream)", "refs/heads/"+wt.Branch))
}

func TestCreateWithRemoteBaseUpdatesTrackingRefWithoutFetchConfig(t *testing.T) {
	t.Parallel()
	// A remote with one extra commit beyond what the clone has.
	remote := bootstrapRepo(t)
	remoteBranch := gitOut(t, remote, "rev-parse", "--abbrev-ref", "HEAD")

	clone, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	runGit(t, clone, "clone", remote, ".")
	// Drop the default fetch refspec so a bare "git fetch origin <branch>"
	// would only write FETCH_HEAD and leave refs/remotes/origin/<branch>
	// stale. fetchBase must use an explicit refspec to update it anyway.
	runGit(t, clone, "config", "--unset-all", "remote.origin.fetch")

	require.NoError(t, os.WriteFile(filepath.Join(remote, "newer.txt"), []byte("N"), 0o644))
	runGit(t, remote, "add", ".")
	runGit(t, remote, "commit", "-m", "newer work")
	newerHead := gitOut(t, remote, "rev-parse", "HEAD")

	wt, err := Create(t.Context(), clone, "from-remote-noconfig", WithRoot(t.TempDir()), WithBase("origin/"+remoteBranch))
	require.NoError(t, err)

	// The explicit refspec updated the remote-tracking ref despite the missing
	// fetch config, so the worktree starts at the latest remote commit.
	assert.Equal(t, newerHead, gitOut(t, wt.Dir, "rev-parse", "HEAD"))
	assert.FileExists(t, filepath.Join(wt.Dir, "newer.txt"))
}

func TestCreateFromSubfolder(t *testing.T) {
	t.Parallel()
	repoRoot := bootstrapRepo(t)
	sub := filepath.Join(repoRoot, "nested")
	require.NoError(t, os.MkdirAll(sub, 0o755))

	wt, err := Create(t.Context(), sub, "", WithRoot(t.TempDir()))
	require.NoError(t, err)
	assert.DirExists(t, wt.Dir)
	assert.FileExists(t, filepath.Join(wt.Dir, "a.txt"))
}

func TestCreateOutsideGitRepo(t *testing.T) {
	t.Parallel()
	_, err := Create(t.Context(), t.TempDir(), "", WithRoot(t.TempDir()))
	assert.ErrorIs(t, err, ErrNotGitRepository)
}

func TestCreateRejectsUnsafeNames(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)
	root := t.TempDir()

	for _, name := range []string{
		"../escape",
		"../../etc/evil",
		"foo/bar",
		`foo\bar`,
		".",
		"..",
		" leading",
		"trailing ",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := Create(t.Context(), dir, name, WithRoot(root))
			assert.ErrorIs(t, err, ErrInvalidName)
		})
	}
}

func TestCreateRejectsDuplicateName(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)
	root := t.TempDir()

	_, err := Create(t.Context(), dir, "dup", WithRoot(root))
	require.NoError(t, err)

	_, err = Create(t.Context(), dir, "dup", WithRoot(root))
	assert.ErrorIs(t, err, ErrInvalidName)
}

func TestStatusClean(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)

	wt, err := Create(t.Context(), dir, "clean", WithRoot(t.TempDir()))
	require.NoError(t, err)

	st, err := wt.Status(t.Context())
	require.NoError(t, err)
	assert.False(t, st.IsDirty())
	assert.False(t, st.Modified)
	assert.False(t, st.Untracked)
	assert.False(t, st.NewCommits)
}

func TestStatusDetectsUntracked(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)

	wt, err := Create(t.Context(), dir, "untracked", WithRoot(t.TempDir()))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "new.txt"), []byte("x"), 0o644))

	st, err := wt.Status(t.Context())
	require.NoError(t, err)
	assert.True(t, st.IsDirty())
	assert.True(t, st.Untracked)
	assert.False(t, st.Modified)
	assert.False(t, st.NewCommits)
}

// The user's git settings must not make a worktree with work look clean.
func TestStatusIgnoresGitSettings(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)
	runGit(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", bootstrapRepo(t), "sub")
	runGit(t, dir, "commit", "-m", "add submodule")
	runGit(t, dir, "config", "status.showUntrackedFiles", "no")
	runGit(t, dir, "config", "submodule.sub.ignore", "all")

	wt, err := Create(t.Context(), dir, "", WithRoot(t.TempDir()))
	require.NoError(t, err)
	runGit(t, wt.Dir, "-c", "protocol.file.allow=always", "submodule", "update", "--init")

	for _, file := range []string{"new.txt", "sub/new.txt"} {
		p := filepath.Join(wt.Dir, file)
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o644))

		st, err := wt.Status(t.Context())
		require.NoError(t, err)
		assert.True(t, st.IsDirty(), file)

		require.NoError(t, os.Remove(p))
	}
}

func TestStatusDetectsModified(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)

	wt, err := Create(t.Context(), dir, "modified", WithRoot(t.TempDir()))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "a.txt"), []byte("changed"), 0o644))

	st, err := wt.Status(t.Context())
	require.NoError(t, err)
	assert.True(t, st.IsDirty())
	assert.True(t, st.Modified)
	assert.False(t, st.Untracked)
	assert.False(t, st.NewCommits)
}

func TestStatusDetectsNewCommits(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)

	wt, err := Create(t.Context(), dir, "committed", WithRoot(t.TempDir()))
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "a.txt"), []byte("changed"), 0o644))
	runGit(t, wt.Dir, "commit", "-am", "work")

	st, err := wt.Status(t.Context())
	require.NoError(t, err)
	assert.True(t, st.IsDirty())
	assert.True(t, st.NewCommits)
	// A committed change leaves a clean tree.
	assert.False(t, st.Modified)
	assert.False(t, st.Untracked)

	// The commit is still only on the branch that Remove deletes.
	runGit(t, wt.Dir, "switch", "--detach", wt.BaseCommit)
	st, err = wt.Status(t.Context())
	require.NoError(t, err)
	assert.True(t, st.NewCommits)
}

func TestRemove(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)

	wt, err := Create(t.Context(), dir, "gone", WithRoot(t.TempDir()))
	require.NoError(t, err)
	require.DirExists(t, wt.Dir)

	require.NoError(t, wt.Remove(t.Context()))
	assert.NoDirExists(t, wt.Dir)

	// The branch must be gone too.
	branches := gitOut(t, dir, "branch", "--list", wt.Branch)
	assert.Empty(t, branches)
}

func TestRemoveDiscardsDirtyWork(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)

	wt, err := Create(t.Context(), dir, "dirty", WithRoot(t.TempDir()))
	require.NoError(t, err)
	// Uncommitted change + untracked file + a new commit: removal must
	// still succeed and wipe everything.
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "a.txt"), []byte("changed"), 0o644))
	runGit(t, wt.Dir, "commit", "-am", "work")
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "untracked.txt"), []byte("x"), 0o644))

	require.NoError(t, wt.Remove(t.Context()))
	assert.NoDirExists(t, wt.Dir)
}

const templateGitConfig = `
[user]
	email = test@example.com
	name = Test User
[commit]
	gpgsign = false
[gc]
	auto = 0
[maintenance]
	auto = false
`

var (
	templateRepoOnce  sync.Once
	templateRepoDir   string
	errTemplateRepo   error
	envIgnoreRepoOnce sync.Once
	envIgnoreRepoDir  string
	errEnvIgnoreRepo  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	for _, dir := range []string{templateRepoDir, envIgnoreRepoDir} {
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
	}
	os.Exit(code)
}

func initTemplateRepo(ctx context.Context) (string, error) {
	tmp, err := os.MkdirTemp("", "worktree-template-*") //nolint:forbidigo // Shared across parallel tests; cleaned up in TestMain.
	if err != nil {
		return "", err
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", tmp, "init").CombinedOutput(); err != nil {
		return "", fmt.Errorf("git init: %w: %s", err, out)
	}
	f, err := os.OpenFile(filepath.Join(tmp, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	_, writeErr := f.WriteString(templateGitConfig)
	closeErr := f.Close()
	if writeErr != nil {
		return "", writeErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	if err := os.WriteFile(filepath.Join(tmp, "a.txt"), []byte("A"), 0o644); err != nil {
		return "", err
	}
	for _, args := range [][]string{
		{"add", "."},
		{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "commit", "-m", "init"},
	} {
		if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", tmp}, args...)...).CombinedOutput(); err != nil {
			return "", fmt.Errorf("git %v: %w: %s", args, err, out)
		}
	}
	return tmp, nil
}

func ensureTemplateRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	templateRepoOnce.Do(func() {
		templateRepoDir, errTemplateRepo = initTemplateRepo(t.Context())
	})
	require.NoError(t, errTemplateRepo)
	return templateRepoDir
}

func initEnvIgnoreTemplateRepo(ctx context.Context, base string) (string, error) {
	tmp, err := os.MkdirTemp("", "worktree-envignore-*") //nolint:forbidigo // Shared across parallel tests; cleaned up in TestMain.
	if err != nil {
		return "", err
	}
	if err := os.CopyFS(tmp, os.DirFS(base)); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(tmp, ".gitignore"), []byte("*.env\n"), 0o644); err != nil {
		return "", err
	}
	for _, args := range [][]string{
		{"add", ".gitignore"},
		{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "commit", "-m", "ignore env files"},
	} {
		if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", tmp}, args...)...).CombinedOutput(); err != nil {
			return "", fmt.Errorf("git %v: %w: %s", args, err, out)
		}
	}
	return tmp, nil
}

func ensureEnvIgnoreTemplateRepo(t *testing.T) string {
	t.Helper()
	base := ensureTemplateRepo(t)
	envIgnoreRepoOnce.Do(func() {
		envIgnoreRepoDir, errEnvIgnoreRepo = initEnvIgnoreTemplateRepo(t.Context(), base)
	})
	require.NoError(t, errEnvIgnoreRepo)
	return envIgnoreRepoDir
}

func copyTemplateRepo(t *testing.T, templateDir, destDir string) {
	t.Helper()
	require.NoError(t, os.CopyFS(destDir, os.DirFS(templateDir)))
}

func bootstrapRepo(t *testing.T) string {
	t.Helper()
	src := ensureTemplateRepo(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	copyTemplateRepo(t, src, dir)
	return dir
}

func bootstrapEnvIgnoreRepo(t *testing.T) string {
	t.Helper()
	src := ensureEnvIgnoreTemplateRepo(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	copyTemplateRepo(t, src, dir)
	return dir
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	require.NoError(t, err)
	return string(trimNL(out))
}

func trimNL(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}

func TestParsePRRef(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{in: "123", want: 123},
		{in: "#123", want: 123},
		{in: "  42 ", want: 42},
		{in: "https://github.com/owner/repo/pull/123", want: 123},
		{in: "https://github.com/owner/repo/pull/123/files", want: 123},
		{in: "https://github.com/owner/repo/pull/123#issuecomment-1", want: 123},
		{in: "https://github.com/owner/repo/pull/7?w=1", want: 7},
		{in: "", wantErr: true},
		{in: "abc", wantErr: true},
		{in: "0", wantErr: true},
		{in: "-3", wantErr: true},
		{in: "https://github.com/owner/repo/issues/123", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			got, err := parsePRRef(tt.in)
			if tt.wantErr {
				assert.ErrorIs(t, err, ErrInvalidPRRef)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestCreatePRValidatesRefBeforeGit checks a malformed ref fails fast with
// ErrInvalidPRRef, before touching git or gh, even outside a repository.
func TestCreatePRValidatesRefBeforeGit(t *testing.T) {
	t.Parallel()
	_, err := CreatePR(t.Context(), t.TempDir(), "not-a-pr")
	assert.ErrorIs(t, err, ErrInvalidPRRef)
}

func TestRemoveKeepsPRBranch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	dir := bootstrapRepo(t)
	runGit(t, dir, "branch", "pr-branch")
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\ngit checkout pr-branch\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	wt, err := CreatePR(t.Context(), dir, "123", WithRoot(t.TempDir()))
	require.NoError(t, err)
	require.NoError(t, wt.Remove(t.Context()))

	assert.NoDirExists(t, wt.Dir)
	assert.Equal(t, "pr-branch", gitOut(t, dir, "branch", "--list", "--format=%(refname:short)", "pr-branch"))
}

// TestCreateWaitsForInflightAdd pins the per-repository serialization of
// `git worktree add` (#4922): concurrent adds in one repo race on the
// .git/worktrees admin entries.
func TestCreateWaitsForInflightAdd(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)

	commonDir, err := repoCommonDir(t.Context(), dir)
	require.NoError(t, err)
	unlock, err := lockAdds(t.Context(), commonDir)
	require.NoError(t, err)

	worktreeRoot := t.TempDir()
	done := make(chan error, 1)
	go func() {
		_, err := Create(t.Context(), dir, "blocked", WithRoot(worktreeRoot))
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("Create finished while another add held the repo lock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	unlock()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Create did not finish after the repo lock was released")
	}
}

// TestCreateLockSharedAcrossLinkedCheckouts pins that the add lock is keyed
// by the common git directory: a main checkout and its linked worktrees
// update the same .git/worktrees, so creations through either serialize.
func TestCreateLockSharedAcrossLinkedCheckouts(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)

	linked := filepath.Join(t.TempDir(), "linked")
	runGit(t, dir, "worktree", "add", "--detach", linked)

	mainCommon, err := repoCommonDir(t.Context(), dir)
	require.NoError(t, err)
	linkedCommon, err := repoCommonDir(t.Context(), linked)
	require.NoError(t, err)
	require.Equal(t, mainCommon, linkedCommon, "both checkouts must resolve the same common git directory")

	unlock, err := lockAdds(t.Context(), mainCommon)
	require.NoError(t, err)

	worktreeRoot := t.TempDir()
	done := make(chan error, 1)
	go func() {
		_, err := Create(t.Context(), linked, "blocked", WithRoot(worktreeRoot))
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("Create from a linked checkout finished while the repo lock was held: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	unlock()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Create did not finish after the repo lock was released")
	}
}

// TestRepoCommonDirCanonicalAcrossSpellings pins that one repository maps to
// one add-lock key however its path is spelled: through a parent ".."
// segment, and through a symlink alias.
func TestRepoCommonDirCanonicalAcrossSpellings(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)

	base, err := repoCommonDir(t.Context(), dir)
	require.NoError(t, err)

	viaDotDot, err := repoCommonDir(t.Context(), dir+"/../"+filepath.Base(dir))
	require.NoError(t, err)
	require.Equal(t, base, viaDotDot, "\"..\" spelling must resolve to one identity")

	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Skipf("symlink aliases unavailable: %v", err)
	}
	viaAlias, err := repoCommonDir(t.Context(), alias)
	require.NoError(t, err)
	require.Equal(t, base, viaAlias, "symlink alias must resolve to one identity")
}

// TestLockAddsCancelsWaiter pins the cancellable acquisition directly: while
// one caller holds the repository's add semaphore, a second acquisition with
// a cancelled context returns the context error instead of waiting for the
// holder to release. No Create call is involved, so no repository-probe
// timing can mask a regression back to an unconditional wait.
func TestLockAddsCancelsWaiter(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)

	key, err := repoCommonDir(t.Context(), dir)
	require.NoError(t, err)
	release, err := lockAdds(t.Context(), key)
	require.NoError(t, err)
	defer release()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := lockAdds(ctx, key)
		done <- err
	}()
	// The semaphore is held, so the send case can never be chosen; the only
	// way out of the acquisition select is ctx.Done().
	cancel()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled, "a cancelled waiter must return the context error")
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled acquisition did not return while the semaphore was held")
	}
}

// TestCreateCancelledDuringRepoProbe keeps repository-probe cancellation as
// its own regression: a cancellation landing before or inside the probe must
// surface as the context error, not ErrNotGitRepository — a killed probe is
// cancellation, not proof the directory is not a repository.
func TestCreateCancelledDuringRepoProbe(t *testing.T) {
	t.Parallel()
	dir := bootstrapRepo(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := Create(ctx, dir, "cancelled", WithRoot(t.TempDir()))
	require.ErrorIs(t, err, context.Canceled)
}
