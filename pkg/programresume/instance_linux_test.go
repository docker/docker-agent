//go:build linux

package programresume

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestInstanceStoreRejectsLinuxExtendedACL(t *testing.T) {
	base := testInstanceDataDir(t)
	child := filepath.Join(base, "data")
	require.NoError(t, os.Mkdir(child, 0o700))

	// Extended POSIX ACL granting uid 1 rwx access despite 0700 mode bits.
	writableACL := encodeTestPOSIXACL(posixACLXattrVersion,
		testPOSIXACLEntry{posixACLTagUserObj, 7, posixACLUndefinedID},
		testPOSIXACLEntry{posixACLTagUser, 7, 1},
		testPOSIXACLEntry{posixACLTagGroupObj, 0, posixACLUndefinedID},
		testPOSIXACLEntry{posixACLTagMask, 7, posixACLUndefinedID},
		testPOSIXACLEntry{posixACLTagOther, 0, posixACLUndefinedID},
	)
	if err := unix.Setxattr(child, "system.posix_acl_access", writableACL, 0); err != nil {
		t.Skipf("ACLs unavailable: %v", err)
	}
	_, err := OpenInstanceStore(child)
	require.Error(t, err)

	// Read-only POSIX ACL on dataDir (ancestor) is allowed while the private
	// subdirectory and saved files remain 0700/0600 without granting ACLs.
	readOnlyACL := encodeTestPOSIXACL(posixACLXattrVersion,
		testPOSIXACLEntry{posixACLTagUserObj, 7, posixACLUndefinedID},
		testPOSIXACLEntry{posixACLTagUser, 5, 1},
		testPOSIXACLEntry{posixACLTagGroupObj, 0, posixACLUndefinedID},
		testPOSIXACLEntry{posixACLTagMask, 5, posixACLUndefinedID},
		testPOSIXACLEntry{posixACLTagOther, 0, posixACLUndefinedID},
	)
	require.NoError(t, unix.Setxattr(child, "system.posix_acl_access", readOnlyACL, 0))
	require.NoError(t, unix.Setxattr(child, "system.posix_acl_default", readOnlyACL, 0))
	store, err := OpenInstanceStore(child)
	require.NoError(t, err)
	id, err := NewInstanceID()
	require.NoError(t, err)
	require.NoError(t, store.Save(id, testInstance(t)))
	_, err = store.Load(id)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	// Even a read-only POSIX ACL on the private subdirectory must be rejected.
	require.NoError(t, unix.Setxattr(filepath.Join(child, instanceDirName), "system.posix_acl_access", readOnlyACL, 0))
	_, err = OpenExistingInstanceStore(child)
	require.Error(t, err)
}
