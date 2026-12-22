// Package atomicfile writes files atomically (write-to-temp + rename)
// with a configurable file mode.
//
// On non-Windows platforms it writes to a sibling temporary file, syncs it,
// applies the requested permission bits before publication, and atomically
// renames it over the destination. A permission failure therefore cleans up
// the temporary file and leaves any existing destination untouched.
//
// # Platform Support
//
// File modes are POSIX-only. On Windows, the mode parameter is ignored and
// the file inherits default ACLs from the parent directory. Windows publishes
// through [os.Root.Rename]: its POSIX-semantics rename replaces a destination
// that concurrent readers still hold open (provided they share deletion),
// where MoveFileEx fails with "Access is denied".
package atomicfile

import (
	"io"
	"os"
)

// Write atomically writes data from r to path and sets the file's mode
// (POSIX only; see the package documentation for Windows).
//
// The write goes to a temporary file in the same directory, is synced and
// chmod-ed before publication, and is then renamed into place; readers
// therefore observe either the previous contents or the new contents, never a
// partial write, and a failed write or chmod never replaces an existing file.
func Write(path string, r io.Reader, mode os.FileMode) error {
	return write(path, r, mode)
}
