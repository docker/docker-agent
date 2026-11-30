//go:build linux || (darwin && cgo)

package programresume

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const maxDarwinRootSymlinkHops = 8

// openTrustedInstanceRoot walks every directory from / down to dataDir using
// open directory descriptors so an attacker cannot replace an ancestor between
// processes, verifies ownership/mode/ACL invariants on every component and on
// the private resume-instances subdirectory, and confines subsequent file I/O
// to an os.Root verified against the open descriptor's (dev, ino).
func openTrustedInstanceRoot(dataDir string, create bool) (*os.Root, error) {
	cleaned := filepath.Clean(dataDir)
	dirFD, resolvedDir, err := walkTrustedPath(splitUnixComponents(cleaned), 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(dirFD) }()

	if create {
		if err := unix.Mkdirat(dirFD, instanceDirName, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, err
		}
	}
	var subLstat unix.Stat_t
	if err := unix.Fstatat(dirFD, instanceDirName, &subLstat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, &os.PathError{Op: "lstat", Path: filepath.Join(resolvedDir, instanceDirName), Err: os.ErrNotExist}
		}
		return nil, err
	}
	if subLstat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return nil, errors.New("unsafe instance state directory")
	}
	subFD, err := unix.Openat(dirFD, instanceDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(subFD) }()

	var subStat unix.Stat_t
	if err := unix.Fstat(subFD, &subStat); err != nil || !sameUnixStat(&subLstat, &subStat) {
		return nil, errors.New("instance state directory changed")
	}
	if err := checkTrustedFD(subFD, &subStat, true, true); err != nil {
		return nil, err
	}

	root, err := os.OpenRoot(filepath.Join(resolvedDir, instanceDirName))
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !sameFileInfoAndStat(opened, &subStat) {
		_ = root.Close()
		return nil, errors.New("instance state directory changed")
	}
	return root, nil
}

func splitUnixComponents(absPath string) []string {
	return strings.FieldsFunc(absPath, func(r rune) bool { return r == '/' })
}

func walkTrustedPath(components []string, hops int) (int, string, error) {
	if hops > maxDarwinRootSymlinkHops {
		return -1, "", errors.New("too many symlinks in instance path")
	}
	dirFD, err := unix.Open("/", dirTraverseOpenFlags, 0)
	if err != nil {
		return -1, "", err
	}
	fail := func(err error) (int, string, error) {
		_ = unix.Close(dirFD)
		return -1, "", err
	}
	var rootStat unix.Stat_t
	if err := unix.Fstat(dirFD, &rootStat); err != nil {
		return fail(err)
	}
	if err := checkTrustedFD(dirFD, &rootStat, len(components) == 0, false); err != nil {
		return fail(err)
	}

	resolved := "/"
	for idx, component := range components {
		isFinal := idx == len(components)-1
		var lstat unix.Stat_t
		if err := unix.Fstatat(dirFD, component, &lstat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fail(fmt.Errorf("unsafe instance path component %q: %w", component, err))
		}
		if lstat.Mode&unix.S_IFMT == unix.S_IFLNK {
			// On macOS, standard top-level system links like /var -> private/var
			// live in root-owned / and point under /private/. Never follow user
			// symlinks or a symlink at the final dataDir component.
			if idx == 0 && !isFinal && isTrustedDarwinSystemSymlink(&lstat) {
				target, err := readLinkAt(dirFD, component)
				if err != nil {
					return fail(fmt.Errorf("unsafe instance path component %q", component))
				}
				expanded := resolveDarwinSystemLink(target)
				if expanded == "" {
					return fail(fmt.Errorf("unsafe instance path component %q", component))
				}
				_ = unix.Close(dirFD)
				nextComponents := append(splitUnixComponents(expanded), components[idx+1:]...)
				return walkTrustedPath(nextComponents, hops+1)
			}
			return fail(fmt.Errorf("unsafe instance path component %q", component))
		}
		if lstat.Mode&unix.S_IFMT != unix.S_IFDIR {
			return fail(fmt.Errorf("unsafe instance path component %q", component))
		}
		nextFD, err := unix.Openat(dirFD, component, dirTraverseOpenFlags, 0)
		if err != nil {
			return fail(err)
		}
		var nextStat unix.Stat_t
		if err := unix.Fstat(nextFD, &nextStat); err != nil || !sameUnixStat(&lstat, &nextStat) {
			_ = unix.Close(nextFD)
			return fail(errors.New("instance path changed"))
		}
		if err := checkTrustedFD(nextFD, &nextStat, isFinal, false); err != nil {
			_ = unix.Close(nextFD)
			return fail(err)
		}
		_ = unix.Close(dirFD)
		dirFD = nextFD
		resolved = filepath.Join(resolved, component)
	}
	return dirFD, resolved, nil
}

func readLinkAt(dirFD int, name string) (string, error) {
	buf := make([]byte, 256)
	for {
		n, err := unix.Readlinkat(dirFD, name, buf)
		if err != nil {
			return "", err
		}
		if n < len(buf) {
			return string(buf[:n]), nil
		}
		if len(buf) >= 4096 {
			return "", errors.New("symlink target too long")
		}
		buf = make([]byte, len(buf)*2)
	}
}

func isTrustedDarwinSystemSymlink(st *unix.Stat_t) bool {
	return runtime.GOOS == "darwin" && st.Uid == 0
}

func resolveDarwinSystemLink(target string) string {
	cleaned := filepath.Clean("/" + strings.TrimPrefix(target, "/"))
	if !strings.HasPrefix(cleaned, "/private/") {
		return ""
	}
	return cleaned
}

func sameUnixStat(a, b *unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino
}

func sameFileInfoAndStat(info os.FileInfo, st *unix.Stat_t) bool {
	sys, ok := info.Sys().(*syscall.Stat_t)
	return ok && sys.Dev == st.Dev && sys.Ino == st.Ino
}

func checkTrustedFD(fd int, st *unix.Stat_t, ownerOnly, private bool) error {
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errors.New("unsafe instance path ownership or permissions")
	}
	euid := int64(os.Geteuid())
	uid := int64(st.Uid)
	if ownerOnly {
		if uid != euid {
			return errors.New("instance directory must be owned by the current user")
		}
	} else if uid != 0 && uid != euid {
		return errors.New("unsafe instance path ownership or permissions")
	}
	if st.Mode&0o022 != 0 {
		return errors.New("unsafe instance path ownership or permissions")
	}
	if private && st.Mode&0o077 != 0 {
		return errors.New("unsafe instance state directory")
	}
	return verifyNoGrantingACL(fd, private)
}

func verifyPrivateFile(f *os.File, info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || int64(stat.Uid) != int64(os.Geteuid()) || info.Mode().Perm()&0o077 != 0 || info.Size() > maxInstanceBytes {
		return errors.New("unsafe instance state file")
	}
	return verifyNoGrantingACL(int(f.Fd()), true)
}
