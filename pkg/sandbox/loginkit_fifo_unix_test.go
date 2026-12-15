//go:build !windows

package sandbox

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDetectShortcutKitV3_RejectsFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()

	assertPromptError := func(t *testing.T, fn func() error) {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			done <- fn()
		}()
		select {
		case err := <-done:
			require.ErrorContains(t, err, "not a regular file")
		case <-time.After(2 * time.Second):
			t.Fatal("kit probe blocked on FIFO instead of failing promptly")
		}
	}

	t.Run("direct spec.yaml FIFO", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "spec.yaml"), 0o600))
		assertPromptError(t, func() error {
			_, err := detectDirKitV3(dir)
			return err
		})
	})

	t.Run("symlink to FIFO as spec.yaml", func(t *testing.T) {
		t.Parallel()
		fifoDir := t.TempDir()
		fifoPath := filepath.Join(fifoDir, "pipe")
		require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))

		kitDir := t.TempDir()
		require.NoError(t, os.Symlink(fifoPath, filepath.Join(kitDir, "spec.yaml")))
		assertPromptError(t, func() error {
			_, err := detectDirKitV3(kitDir)
			return err
		})
	})

	t.Run("symlink to FIFO as v3 yaml descriptor", func(t *testing.T) {
		t.Parallel()
		fifoDir := t.TempDir()
		fifoPath := filepath.Join(fifoDir, "pipe")
		require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))

		kitDir := t.TempDir()
		require.NoError(t, os.Symlink(fifoPath, filepath.Join(kitDir, "docker-agent.yaml")))
		assertPromptError(t, func() error {
			_, err := detectDirKitV3(kitDir)
			return err
		})
	})

	t.Run("top-level FIFO shortcut path", func(t *testing.T) {
		t.Parallel()
		fifoPath := filepath.Join(t.TempDir(), "shortcut-pipe")
		require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))
		assertPromptError(t, func() error {
			_, err := NewBackend(false).detectShortcutKitV3(t.Context(), fifoPath, nil)
			return err
		})
	})
}

func TestDetectDirKitV3_IgnoresUnrelatedDanglingSymlinks(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "spec.yaml"),
		[]byte("schemaVersion: \"2\"\nkind: sandbox\nname: docker-agent\n"), 0o600))
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing-target"), filepath.Join(dir, "unrelated.yaml")))
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing-dockerfile"), filepath.Join(dir, "unrelated.dockerfile")))

	v3, err := detectDirKitV3(dir)
	require.NoError(t, err)
	require.False(t, v3)
}
