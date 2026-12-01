//go:build !linux && !(darwin && cgo)

package programresume

import (
	"errors"
	"os"
	"runtime"
)

func openTrustedInstanceRoot(string, bool) (*os.Root, error) {
	switch runtime.GOOS {
	case "windows":
		// Windows file modes do not establish private ACLs; fail closed until ACLs are checked.
		return nil, errors.New("instance state storage is not supported on Windows")
	case "darwin":
		return nil, errors.New("instance state storage requires cgo ACL verification on macOS")
	default:
		return nil, errors.New("instance state storage is not supported on this platform")
	}
}

func verifyPrivateFile(*os.File, os.FileInfo) error {
	return errors.New("instance state storage is not supported on this platform")
}
