//go:build windows

package runregistry

import (
	"errors"

	"golang.org/x/sys/windows"
)

// isTransientRemoveErr reports whether a failed remove may succeed on retry.
// Any handle opened without FILE_SHARE_DELETE (os.Open, a concurrent List, an
// AV scanner) makes DeleteFile fail until it is closed.
func isTransientRemoveErr(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}
