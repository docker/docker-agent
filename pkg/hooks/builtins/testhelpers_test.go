package builtins_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

const testGitConfig = `
[user]
	email = tester@example.com
	name = Tester
[commit]
	gpgsign = false
[gc]
	auto = 0
[maintenance]
	auto = false
`

var (
	emptyRepoOnce      sync.Once
	emptyRepoDir       string
	errEmptyRepo       error
	committedRepoOnce  sync.Once
	committedRepoDir   string
	errCommittedRepo   error
	threeCommitOnce    sync.Once
	threeCommitRepoDir string
	errThreeCommitRepo error
)

func TestMain(m *testing.M) {
	code := m.Run()
	for _, dir := range []string{emptyRepoDir, committedRepoDir, threeCommitRepoDir} {
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
	}
	os.Exit(code)
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed; skipping git-backed builtin test")
	}
}

func initEmptyTemplateRepo(ctx context.Context) (string, error) {
	dir, err := os.MkdirTemp("", "builtins-git-empty-*") //nolint:forbidigo // Shared across parallel tests; cleaned up in TestMain.
	if err != nil {
		return "", err
	}
	if err := runGitCmd(ctx, dir, "init", "--quiet", "-b", "main"); err != nil {
		return "", err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	_, writeErr := f.WriteString(testGitConfig)
	closeErr := f.Close()
	if writeErr != nil {
		return "", writeErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	return dir, nil
}

func ensureEmptyTemplateRepo(t *testing.T) string {
	t.Helper()
	requireGit(t)
	emptyRepoOnce.Do(func() {
		emptyRepoDir, errEmptyRepo = initEmptyTemplateRepo(t.Context())
	})
	require.NoError(t, errEmptyRepo)
	return emptyRepoDir
}

func initCommittedTemplateRepo(ctx context.Context, base string) (string, error) {
	dir, err := os.MkdirTemp("", "builtins-git-committed-*") //nolint:forbidigo // Shared across parallel tests; cleaned up in TestMain.
	if err != nil {
		return "", err
	}
	if err := os.CopyFS(dir, os.DirFS(base)); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("first\n"), 0o600); err != nil {
		return "", err
	}
	if err := runGitCmd(ctx, dir, "add", "README.md"); err != nil {
		return "", err
	}
	if err := runGitCmd(ctx, dir, "commit", "--quiet", "-m", "init"); err != nil {
		return "", err
	}
	return dir, nil
}

func ensureCommittedTemplateRepo(t *testing.T) string {
	t.Helper()
	base := ensureEmptyTemplateRepo(t)
	committedRepoOnce.Do(func() {
		committedRepoDir, errCommittedRepo = initCommittedTemplateRepo(t.Context(), base)
	})
	require.NoError(t, errCommittedRepo)
	return committedRepoDir
}

// initGitRepo returns a per-test writable copy of a freshly initialized empty
// git repository (no commits yet).
func initGitRepo(t *testing.T) string {
	t.Helper()
	src := ensureEmptyTemplateRepo(t)
	dir := t.TempDir()
	require.NoError(t, os.CopyFS(dir, os.DirFS(src)))
	return dir
}

// initCommittedGitRepo returns a per-test writable copy of a git repository
// with one initial commit containing README.md ("first\n").
func initCommittedGitRepo(t *testing.T) string {
	t.Helper()
	src := ensureCommittedTemplateRepo(t)
	dir := t.TempDir()
	require.NoError(t, os.CopyFS(dir, os.DirFS(src)))
	return dir
}

// sharedCommittedGitRepo returns a shared read-only git repository with one
// clean initial commit. Callers must not modify the returned directory.
func sharedCommittedGitRepo(t *testing.T) string {
	t.Helper()
	return ensureCommittedTemplateRepo(t)
}

func initThreeCommitTemplateRepo(ctx context.Context, base string) (string, error) {
	dir, err := os.MkdirTemp("", "builtins-git-three-*") //nolint:forbidigo // Shared across parallel tests; cleaned up in TestMain.
	if err != nil {
		return "", err
	}
	if err := os.CopyFS(dir, os.DirFS(base)); err != nil {
		return "", err
	}
	for _, subject := range []string{"first commit", "second commit", "third commit"} {
		if err := os.WriteFile(filepath.Join(dir, "log.txt"), []byte(subject), 0o600); err != nil {
			return "", err
		}
		if err := runGitCmd(ctx, dir, "add", "log.txt"); err != nil {
			return "", err
		}
		if err := runGitCmd(ctx, dir, "commit", "--quiet", "-m", subject); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// sharedThreeCommitRepo returns a shared read-only git repository with three
// commits ("first commit", "second commit", "third commit"). Callers must not
// modify the returned directory.
func sharedThreeCommitRepo(t *testing.T) string {
	t.Helper()
	base := ensureEmptyTemplateRepo(t)
	threeCommitOnce.Do(func() {
		threeCommitRepoDir, errThreeCommitRepo = initThreeCommitTemplateRepo(t.Context(), base)
	})
	require.NoError(t, errThreeCommitRepo)
	return threeCommitRepoDir
}

func runGitCmd(ctx context.Context, dir string, args ...string) error {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %v failed: %w: %s", args, err, out)
	}
	return nil
}

// writeFile is a thin shorthand for creating a file inside dir with the
// given content; it's only here so that arrange-blocks read like prose
// rather than a litany of os/filepath calls.
func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
}
