//go:build darwin && cgo

package programresume

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func clearDarwinACL(t *testing.T, path string) {
	t.Helper()
	t.Cleanup(func() {
		_ = exec.CommandContext(context.WithoutCancel(t.Context()), "chmod", "-N", path).Run()
	})
}

func TestInstanceStoreDarwinACLHandling(t *testing.T) {
	base := testInstanceDataDir(t)
	dataDir := filepath.Join(base, "data")
	require.NoError(t, os.Mkdir(dataDir, 0o700))

	// Deny-only ACEs (like macOS's built-in home-directory "everyone deny delete")
	// never grant access and must be permitted on ancestors and dataDir.
	if out, err := exec.CommandContext(t.Context(), "chmod", "+a", "everyone deny delete", base).CombinedOutput(); err != nil {
		t.Skipf("macOS ACLs unavailable: %v (%s)", err, string(out))
	}
	clearDarwinACL(t, base)

	store, err := OpenInstanceStore(dataDir)
	require.NoError(t, err)
	id, err := NewInstanceID()
	require.NoError(t, err)
	require.NoError(t, store.Save(id, testInstance(t)))

	// Granting ACL on the state file must be rejected on Load.
	filePath := filepath.Join(dataDir, instanceDirName, id+".json")
	require.NoError(t, exec.CommandContext(t.Context(), "chmod", "+a", "everyone allow read", filePath).Run())
	clearDarwinACL(t, filePath)
	_, err = store.Load(id)
	require.ErrorContains(t, err, "ACL")
	require.NoError(t, exec.CommandContext(t.Context(), "chmod", "-N", filePath).Run())
	_, err = store.Load(id)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	// Granting ACL on resume-instances directory must be rejected.
	subDir := filepath.Join(dataDir, instanceDirName)
	require.NoError(t, exec.CommandContext(t.Context(), "chmod", "+a", "everyone allow list", subDir).Run())
	clearDarwinACL(t, subDir)
	_, err = OpenExistingInstanceStore(dataDir)
	require.ErrorContains(t, err, "ACL")
	require.NoError(t, exec.CommandContext(t.Context(), "chmod", "-N", subDir).Run())

	// Granting ACL on dataDir itself must be rejected.
	require.NoError(t, exec.CommandContext(t.Context(), "chmod", "+a", "everyone allow add_file", dataDir).Run())
	clearDarwinACL(t, dataDir)
	_, err = OpenInstanceStore(dataDir)
	require.ErrorContains(t, err, "ACL")
	require.NoError(t, exec.CommandContext(t.Context(), "chmod", "-N", dataDir).Run())

	// Granting ACL on an ancestor directory must be rejected.
	require.NoError(t, exec.CommandContext(t.Context(), "chmod", "+a", "everyone allow add_subdirectory", base).Run())
	_, err = OpenInstanceStore(dataDir)
	require.ErrorContains(t, err, "ACL")
}
