//go:build linux

package programresume

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const (
	dirTraverseOpenFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	maxPOSIXACLBytes     = 64 * 1024
)

func verifyNoGrantingACL(fd int, private bool) error {
	data, err := readFDXattr(fd, "system.posix_acl_access")
	switch {
	case err == nil:
		if err := verifyPOSIXAccessACL(data, int64(os.Geteuid()), private); err != nil {
			return err
		}
	case errors.Is(err, unix.ENODATA):
	case errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOTSUP):
		// When a local POSIX filesystem disables POSIX ACL xattrs,
		// standard owner/mode bits are authoritative. Fail closed on
		// network or FUSE filesystems that may enforce non-POSIX ACLs.
		if err := verifyLocalPOSIXModeFS(fd); err != nil {
			return err
		}
	default:
		return errACLUnverifiable
	}
	_, err = unix.Fgetxattr(fd, "system.nfs4_acl", nil)
	switch {
	case err == nil:
		return errACLGranting
	case errors.Is(err, unix.ENODATA):
		return nil
	case errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOTSUP):
		return verifyLocalPOSIXModeFS(fd)
	default:
		return errACLUnverifiable
	}
}

func readFDXattr(fd int, attr string) ([]byte, error) {
	for range 2 {
		size, err := unix.Fgetxattr(fd, attr, nil)
		if err != nil {
			return nil, err
		}
		if size <= 0 || size > maxPOSIXACLBytes {
			return nil, errACLUnverifiable
		}
		buf := make([]byte, size)
		n, err := unix.Fgetxattr(fd, attr, buf)
		if errors.Is(err, unix.ERANGE) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return buf[:n], nil
	}
	return nil, errACLUnverifiable
}

func verifyLocalPOSIXModeFS(fd int) error {
	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		return errACLUnverifiable
	}
	// statfs.f_type is int32 on 32-bit Linux (sign-extending magics >= 0x80000000)
	// and int64 on 64-bit Linux; normalize 32-bit sign extension without unsigned casts.
	fsType := int64(st.Type) //nolint:unconvert // st.Type is int32 on 32-bit Linux.
	if fsType < 0 && fsType >= -0x80000000 {
		fsType += 1 << 32
	}
	switch fsType {
	case unix.TMPFS_MAGIC,
		unix.EXT4_SUPER_MAGIC,
		unix.XFS_SUPER_MAGIC,
		unix.BTRFS_SUPER_MAGIC,
		unix.OVERLAYFS_SUPER_MAGIC,
		unix.F2FS_SUPER_MAGIC,
		unix.RAMFS_MAGIC:
		return nil
	default:
		return errACLUnverifiable
	}
}
