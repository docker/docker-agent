package programresume

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

type testPOSIXACLEntry struct {
	tag  uint16
	perm uint16
	id   uint32
}

const posixACLUndefinedID = 0xffffffff

func encodeTestPOSIXACL(version uint32, entries ...testPOSIXACLEntry) []byte {
	buf := make([]byte, posixACLHeaderSize+len(entries)*posixACLEntrySize)
	binary.LittleEndian.PutUint32(buf[:4], version)
	for i, e := range entries {
		off := posixACLHeaderSize + i*posixACLEntrySize
		binary.LittleEndian.PutUint16(buf[off:off+2], e.tag)
		binary.LittleEndian.PutUint16(buf[off+2:off+4], e.perm)
		binary.LittleEndian.PutUint32(buf[off+4:off+8], e.id)
	}
	return buf
}

func TestVerifyPOSIXAccessACL(t *testing.T) {
	t.Parallel()
	const euid int64 = 1000

	for _, tc := range []struct {
		name          string
		data          []byte
		allowAncestor bool
		allowPrivate  bool
	}{
		{
			name: "minimal 0755 acl",
			data: encodeTestPOSIXACL(posixACLXattrVersion,
				testPOSIXACLEntry{posixACLTagUserObj, 7, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagGroupObj, 5, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagOther, 5, posixACLUndefinedID},
			),
			allowAncestor: true,
			allowPrivate:  false,
		},
		{
			name: "minimal 0700 acl",
			data: encodeTestPOSIXACL(posixACLXattrVersion,
				testPOSIXACLEntry{posixACLTagUserObj, 7, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagGroupObj, 0, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagOther, 0, posixACLUndefinedID},
			),
			allowAncestor: true,
			allowPrivate:  true,
		},
		{
			name: "read-only named user and group on ancestor",
			data: encodeTestPOSIXACL(posixACLXattrVersion,
				testPOSIXACLEntry{posixACLTagUserObj, 7, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagUser, 5, 42},
				testPOSIXACLEntry{posixACLTagGroupObj, 5, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagGroup, 5, 42},
				testPOSIXACLEntry{posixACLTagMask, 5, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagOther, 5, posixACLUndefinedID},
			),
			allowAncestor: true,
			allowPrivate:  false,
		},
		{
			name: "writable named user masked to read-only",
			data: encodeTestPOSIXACL(posixACLXattrVersion,
				testPOSIXACLEntry{posixACLTagUserObj, 7, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagUser, 7, 42},
				testPOSIXACLEntry{posixACLTagGroupObj, 0, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagMask, 5, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagOther, 0, posixACLUndefinedID},
			),
			allowAncestor: true,
			allowPrivate:  false,
		},
		{
			name: "writable named user masked to zero",
			data: encodeTestPOSIXACL(posixACLXattrVersion,
				testPOSIXACLEntry{posixACLTagUserObj, 7, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagUser, 7, 42},
				testPOSIXACLEntry{posixACLTagGroupObj, 7, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagMask, 0, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagOther, 0, posixACLUndefinedID},
			),
			allowAncestor: true,
			allowPrivate:  true,
		},
		{
			name: "writable named user unmasked",
			data: encodeTestPOSIXACL(posixACLXattrVersion,
				testPOSIXACLEntry{posixACLTagUserObj, 7, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagUser, 7, 1},
				testPOSIXACLEntry{posixACLTagGroupObj, 0, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagMask, 7, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagOther, 0, posixACLUndefinedID},
			),
			allowAncestor: false,
			allowPrivate:  false,
		},
		{
			name: "writable named group unmasked",
			data: encodeTestPOSIXACL(posixACLXattrVersion,
				testPOSIXACLEntry{posixACLTagUserObj, 7, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagGroupObj, 0, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagGroup, 6, 99},
				testPOSIXACLEntry{posixACLTagMask, 6, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagOther, 0, posixACLUndefinedID},
			),
			allowAncestor: false,
			allowPrivate:  false,
		},
		{
			name: "other is not masked by ACL_MASK",
			data: encodeTestPOSIXACL(posixACLXattrVersion,
				testPOSIXACLEntry{posixACLTagUserObj, 7, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagUser, 0, 42},
				testPOSIXACLEntry{posixACLTagGroupObj, 0, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagMask, 0, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagOther, 6, posixACLUndefinedID},
			),
			allowAncestor: false,
			allowPrivate:  false,
		},
		{
			name: "named user for euid and root allowed",
			data: encodeTestPOSIXACL(posixACLXattrVersion,
				testPOSIXACLEntry{posixACLTagUserObj, 7, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagUser, 7, 0},
				testPOSIXACLEntry{posixACLTagUser, 7, uint32(euid)},
				testPOSIXACLEntry{posixACLTagGroupObj, 0, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagMask, 7, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagOther, 0, posixACLUndefinedID},
			),
			allowAncestor: true,
			allowPrivate:  true,
		},
		{
			name:          "wrong version fails closed",
			data:          encodeTestPOSIXACL(1, testPOSIXACLEntry{posixACLTagUserObj, 7, posixACLUndefinedID}, testPOSIXACLEntry{posixACLTagGroupObj, 0, posixACLUndefinedID}, testPOSIXACLEntry{posixACLTagOther, 0, posixACLUndefinedID}),
			allowAncestor: false,
			allowPrivate:  false,
		},
		{
			name:          "truncated payload fails closed",
			data:          []byte{2, 0, 0, 0, 1, 0},
			allowAncestor: false,
			allowPrivate:  false,
		},
		{
			name: "missing mask for named user fails closed",
			data: encodeTestPOSIXACL(posixACLXattrVersion,
				testPOSIXACLEntry{posixACLTagUserObj, 7, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagUser, 0, 42},
				testPOSIXACLEntry{posixACLTagGroupObj, 0, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagOther, 0, posixACLUndefinedID},
			),
			allowAncestor: false,
			allowPrivate:  false,
		},
		{
			name: "unknown tag fails closed",
			data: encodeTestPOSIXACL(posixACLXattrVersion,
				testPOSIXACLEntry{posixACLTagUserObj, 7, posixACLUndefinedID},
				testPOSIXACLEntry{0x99, 0, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagGroupObj, 0, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagOther, 0, posixACLUndefinedID},
			),
			allowAncestor: false,
			allowPrivate:  false,
		},
		{
			name: "invalid permission bits fail closed",
			data: encodeTestPOSIXACL(posixACLXattrVersion,
				testPOSIXACLEntry{posixACLTagUserObj, 0x0f, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagGroupObj, 0, posixACLUndefinedID},
				testPOSIXACLEntry{posixACLTagOther, 0, posixACLUndefinedID},
			),
			allowAncestor: false,
			allowPrivate:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ancestorErr := verifyPOSIXAccessACL(tc.data, euid, false)
			if tc.allowAncestor {
				require.NoError(t, ancestorErr)
			} else {
				require.Error(t, ancestorErr)
			}
			privateErr := verifyPOSIXAccessACL(tc.data, euid, true)
			if tc.allowPrivate {
				require.NoError(t, privateErr)
			} else {
				require.Error(t, privateErr)
			}
		})
	}
}
