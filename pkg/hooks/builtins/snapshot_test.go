package builtins_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/hooks/builtins"
)

func TestSnapshotBuiltinUndoSurvivesStreamEnd(t *testing.T) {
	t.Parallel()
	dir := initCommittedGitRepo(t)
	dataDir := t.TempDir()

	r := hooks.NewRegistry()
	ctrl, err := builtins.RegisterSnapshotForTest(r, true, dataDir)
	require.NoError(t, err)
	fn, ok := r.LookupBuiltin(builtins.Snapshot)
	require.True(t, ok)

	_, err = fn(t.Context(), &hooks.Input{
		SessionID:     "s",
		Cwd:           dir,
		HookEventName: hooks.EventTurnStart,
	}, nil)
	require.NoError(t, err)

	changedPath := filepath.Join(dir, "changed.txt")
	require.NoError(t, os.WriteFile(changedPath, []byte("changed"), 0o644))

	_, err = fn(t.Context(), &hooks.Input{
		SessionID:     "s",
		Cwd:           dir,
		HookEventName: hooks.EventTurnEnd,
		Reason:        "continue",
	}, nil)
	require.NoError(t, err)

	_, err = fn(t.Context(), &hooks.Input{
		SessionID:     "s",
		Cwd:           dir,
		HookEventName: hooks.EventTurnStart,
	}, nil)
	require.NoError(t, err)

	_, err = fn(t.Context(), &hooks.Input{
		SessionID:     "s",
		Cwd:           dir,
		HookEventName: hooks.EventTurnEnd,
		Reason:        "normal",
	}, nil)
	require.NoError(t, err)

	_, err = fn(t.Context(), &hooks.Input{
		SessionID:     "s",
		Cwd:           dir,
		HookEventName: hooks.EventSessionEnd,
		Reason:        "stream_ended",
	}, nil)
	require.NoError(t, err)

	entries, err := os.ReadDir(filepath.Join(dataDir, "snapshot"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.DirExists(t, filepath.Join(dataDir, "snapshot", entries[0].Name()))

	files, restored, err := ctrl.UndoLast(t.Context(), "s", dir)
	require.NoError(t, err)
	assert.True(t, restored)
	assert.Equal(t, 1, files)
	assert.NoFileExists(t, changedPath)
}

func TestSnapshotBuiltinListAndReset(t *testing.T) {
	t.Parallel()
	dir := initCommittedGitRepo(t)
	dataDir := t.TempDir()

	r := hooks.NewRegistry()
	ctrl, err := builtins.RegisterSnapshotForTest(r, true, dataDir)
	require.NoError(t, err)
	fn, ok := r.LookupBuiltin(builtins.Snapshot)
	require.True(t, ok)

	// Initially: no checkpoints.
	assert.Empty(t, ctrl.List("s"))

	// Capture three snapshots: each turn modifies one file.
	recordTurn := func(t *testing.T, name, contents string) {
		t.Helper()
		_, err := fn(t.Context(), &hooks.Input{
			SessionID:     "s",
			Cwd:           dir,
			HookEventName: hooks.EventTurnStart,
		}, nil)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644))
		_, err = fn(t.Context(), &hooks.Input{
			SessionID:     "s",
			Cwd:           dir,
			HookEventName: hooks.EventTurnEnd,
			Reason:        "continue",
		}, nil)
		require.NoError(t, err)
	}

	recordTurn(t, "a.txt", "a")
	recordTurn(t, "b.txt", "b")
	recordTurn(t, "c.txt", "c")

	snaps := ctrl.List("s")
	require.Len(t, snaps, 3)
	assert.Equal(t, 1, snaps[0].Files)
	assert.Equal(t, 1, snaps[1].Files)
	assert.Equal(t, 1, snaps[2].Files)

	// Reset to snapshot 2: revert turn 3 only, leaving a.txt and b.txt intact.
	files, restored, err := ctrl.Reset(t.Context(), "s", dir, 2)
	require.NoError(t, err)
	assert.True(t, restored)
	assert.Equal(t, 1, files)
	assert.FileExists(t, filepath.Join(dir, "a.txt"))
	assert.FileExists(t, filepath.Join(dir, "b.txt"))
	assert.NoFileExists(t, filepath.Join(dir, "c.txt"))
	require.Len(t, ctrl.List("s"), 2)

	// Reset to original: revert remaining checkpoints, deleting all three files.
	files, restored, err = ctrl.Reset(t.Context(), "s", dir, 0)
	require.NoError(t, err)
	assert.True(t, restored)
	assert.Equal(t, 2, files)
	assert.NoFileExists(t, filepath.Join(dir, "a.txt"))
	assert.NoFileExists(t, filepath.Join(dir, "b.txt"))
	assert.Empty(t, ctrl.List("s"))

	// Subsequent reset is a no-op (nothing to revert).
	_, restored, err = ctrl.Reset(t.Context(), "s", dir, 0)
	require.NoError(t, err)
	assert.False(t, restored)
}

func TestSnapshotBuiltinResetKeepBeyondHistoryIsNoop(t *testing.T) {
	t.Parallel()
	dir := initCommittedGitRepo(t)
	dataDir := t.TempDir()

	r := hooks.NewRegistry()
	ctrl, err := builtins.RegisterSnapshotForTest(r, true, dataDir)
	require.NoError(t, err)
	fn, ok := r.LookupBuiltin(builtins.Snapshot)
	require.True(t, ok)

	_, err = fn(t.Context(), &hooks.Input{
		SessionID:     "s",
		Cwd:           dir,
		HookEventName: hooks.EventTurnStart,
	}, nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644))
	_, err = fn(t.Context(), &hooks.Input{
		SessionID:     "s",
		Cwd:           dir,
		HookEventName: hooks.EventTurnEnd,
		Reason:        "continue",
	}, nil)
	require.NoError(t, err)

	// keep == len(history) means "keep everything" — no checkpoints reverted.
	files, restored, err := ctrl.Reset(t.Context(), "s", dir, 1)
	require.NoError(t, err)
	assert.False(t, restored)
	assert.Equal(t, 0, files)
	assert.FileExists(t, filepath.Join(dir, "a.txt"))
	require.Len(t, ctrl.List("s"), 1)

	// keep way past the end is also a no-op.
	_, restored, err = ctrl.Reset(t.Context(), "s", dir, 99)
	require.NoError(t, err)
	assert.False(t, restored)
	require.Len(t, ctrl.List("s"), 1)
}
