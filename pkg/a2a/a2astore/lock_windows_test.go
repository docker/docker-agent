//go:build windows

package a2astore

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStoreLockSentinelCannotBeRenamedOrRemoved(t *testing.T) {
	t.Parallel()
	for _, reopened := range []bool{false, true} {
		t.Run(map[bool]string{false: "first init", true: "reopened"}[reopened], func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			store, err := New(t.Context(), dir)
			require.NoError(t, err)
			if reopened {
				require.NoError(t, store.Close())
				store, err = New(t.Context(), dir)
				require.NoError(t, err)
			}
			defer func() { require.NoError(t, store.Close()) }()

			lockPath := filepath.Join(dir, lockFile)
			renamed := filepath.Join(dir, "other")
			require.Error(t, os.Rename(lockPath, renamed), "the lifetime handle must deny rename/delete access")
			require.Error(t, os.Remove(lockPath), "the lifetime handle must deny delete access")
			require.FileExists(t, lockPath)
			require.NoFileExists(t, renamed)
		})
	}
}
