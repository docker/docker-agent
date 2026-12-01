//go:build !windows

package runregistry

// isTransientRemoveErr reports whether a failed remove may succeed on retry.
// Unlinking an open file succeeds on Unix, so no failure is transient.
func isTransientRemoveErr(error) bool {
	return false
}
