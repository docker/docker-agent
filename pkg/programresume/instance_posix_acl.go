package programresume

import (
	"encoding/binary"
	"errors"
)

const (
	posixACLXattrVersion = 2
	posixACLHeaderSize   = 4
	posixACLEntrySize    = 8

	posixACLTagUserObj  = 0x01
	posixACLTagUser     = 0x02
	posixACLTagGroupObj = 0x04
	posixACLTagGroup    = 0x08
	posixACLTagMask     = 0x10
	posixACLTagOther    = 0x20

	posixACLWrite = 0x02
	posixACLAll   = 0x07
)

var (
	errACLUnverifiable = errors.New("instance path ACL cannot be verified as private")
	errACLGranting     = errors.New("instance path has granting ACL")
)

// verifyPOSIXAccessACL validates a Linux system.posix_acl_access xattr payload.
// Ancestors (private=false) reject any write permission granted to non-root,
// non-euid users/groups/other; private directories and files (private=true)
// reject any read, write, or execute permission granted to non-root, non-euid
// principals. Malformed or unrecognized ACLs fail closed.
func verifyPOSIXAccessACL(data []byte, euid int64, private bool) error {
	if len(data) < posixACLHeaderSize+3*posixACLEntrySize || (len(data)-posixACLHeaderSize)%posixACLEntrySize != 0 {
		return errACLUnverifiable
	}
	if binary.LittleEndian.Uint32(data[:posixACLHeaderSize]) != posixACLXattrVersion {
		return errACLUnverifiable
	}

	var (
		hasUserObj  bool
		hasGroupObj bool
		hasOther    bool
		hasMask     bool
		needsMask   bool
		mask        uint16 = posixACLAll
	)
	for off := posixACLHeaderSize; off < len(data); off += posixACLEntrySize {
		tag := binary.LittleEndian.Uint16(data[off : off+2])
		perm := binary.LittleEndian.Uint16(data[off+2 : off+4])
		if perm&^posixACLAll != 0 {
			return errACLUnverifiable
		}
		switch tag {
		case posixACLTagUserObj:
			if hasUserObj {
				return errACLUnverifiable
			}
			hasUserObj = true
		case posixACLTagGroupObj:
			if hasGroupObj {
				return errACLUnverifiable
			}
			hasGroupObj = true
		case posixACLTagOther:
			if hasOther {
				return errACLUnverifiable
			}
			hasOther = true
		case posixACLTagMask:
			if hasMask {
				return errACLUnverifiable
			}
			hasMask = true
			mask = perm
		case posixACLTagUser, posixACLTagGroup:
			needsMask = true
		default:
			return errACLUnverifiable
		}
	}
	if !hasUserObj || !hasGroupObj || !hasOther || (needsMask && !hasMask) {
		return errACLUnverifiable
	}

	forbidden := uint16(posixACLWrite)
	if private {
		forbidden = posixACLAll
	}
	for off := posixACLHeaderSize; off < len(data); off += posixACLEntrySize {
		tag := binary.LittleEndian.Uint16(data[off : off+2])
		perm := binary.LittleEndian.Uint16(data[off+2 : off+4])
		id := binary.LittleEndian.Uint32(data[off+4 : off+8])
		switch tag {
		case posixACLTagUserObj, posixACLTagMask:
		case posixACLTagUser:
			if id == 0 || int64(id) == euid {
				continue
			}
			if (perm&mask)&forbidden != 0 {
				return errACLGranting
			}
		case posixACLTagGroupObj, posixACLTagGroup:
			if (perm&mask)&forbidden != 0 {
				return errACLGranting
			}
		case posixACLTagOther:
			if perm&forbidden != 0 {
				return errACLGranting
			}
		}
	}
	return nil
}
