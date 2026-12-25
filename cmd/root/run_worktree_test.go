package root

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/worktree"
)

// TestCleanupWorktreeAutoRemovesWhenClean verifies a pristine worktree is
// removed without prompting.
func TestCleanupWorktreeAutoRemovesWhenClean(t *testing.T) {
	t.Parallel()

	wt := createTestWorktree(t)

	var f runExecFlags
	assert.True(t, f.cleanupWorktree(t.Context(), discardPrinter(), wt))

	assert.NoDirExists(t, wt.Dir)
}

// TestCleanupWorktreeKeepsDirtyWithoutConfirmation verifies that a worktree
// holding uncommitted work is preserved when the user does not confirm
// removal (here: stdin is at EOF, so the prompt reads no "yes").
func TestCleanupWorktreeKeepsDirtyWithoutConfirmation(t *testing.T) {
	wt := createTestWorktree(t)
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "untracked.txt"), []byte("x"), 0o644))

	setStdin(t, "") // EOF => prompt reads no answer => keep.

	var f runExecFlags
	assert.False(t, f.cleanupWorktree(t.Context(), discardPrinter(), wt))

	assert.DirExists(t, wt.Dir)
}

// TestCleanupWorktreeRemovesDirtyOnConfirmation verifies that explicit
// confirmation discards a worktree that still holds work.
func TestCleanupWorktreeRemovesDirtyOnConfirmation(t *testing.T) {
	wt := createTestWorktree(t)
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "untracked.txt"), []byte("x"), 0o644))

	setStdin(t, "y\n")

	var f runExecFlags
	assert.True(t, f.cleanupWorktree(t.Context(), discardPrinter(), wt))

	assert.NoDirExists(t, wt.Dir)
}

// TestCleanupWorktreePartialRemoveSuppressesWhenDirDeleted verifies that when
// the directory is removed but branch deletion fails, cleanup still reports
// the workspace as gone so the exit resume hint is suppressed.
func TestCleanupWorktreePartialRemoveSuppressesWhenDirDeleted(t *testing.T) {
	t.Parallel()

	wt := createTestWorktree(t)
	wt.Branch = "nonexistent-branch"

	var buf bytes.Buffer
	var f runExecFlags
	assert.True(t, f.cleanupWorktree(t.Context(), cli.NewPrinter(&buf), wt))

	assert.NoDirExists(t, wt.Dir)
	assert.Contains(t, buf.String(), "deleting worktree branch")
}

func discardPrinter() *cli.Printer {
	return cli.NewPrinter(io.Discard)
}

// setStdin replaces os.Stdin with a pipe pre-loaded with the given input for
// the duration of the test.
func setStdin(t *testing.T, input string) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	if input != "" {
		_, err = w.WriteString(input)
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())

	old := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = old; _ = r.Close() })
}

func createTestWorktree(t *testing.T) *worktree.Worktree {
	t.Helper()
	dir := initTestRepo(t)

	wt, err := worktree.Create(t.Context(), dir, "", worktree.WithRoot(t.TempDir()))
	require.NoError(t, err)
	return wt
}
