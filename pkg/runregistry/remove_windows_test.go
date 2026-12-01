//go:build windows

package runregistry

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// TestWriteCleanupRetriesWhileRecordIsHeld pins the cleanup against sharing
// violations: os.Open omits FILE_SHARE_DELETE, so DeleteFile fails while a
// reader holds the record. A single attempt would leave it behind for good,
// since List never prunes a live pid.
func TestWriteCleanupRetriesWhileRecordIsHeld(t *testing.T) {
	t.Parallel()
	r := newTestRegistry(t)

	cleanup, err := r.Write(Record{PID: 1234, SessionID: "sess-1", StartedAt: time.Now()})
	require.NoError(t, err)

	path := filepath.Join(r.Dir(), "1234.json")
	held, err := os.Open(path)
	require.NoError(t, err)
	require.ErrorIs(t, os.Remove(path), windows.ERROR_SHARING_VIOLATION, "prove the held descriptor blocks deletion")

	done := make(chan struct{})
	go func() {
		cleanup()
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("cleanup returned while the record was still held")
	case <-time.After(100 * time.Millisecond):
	}
	require.NoError(t, held.Close())

	select {
	case <-done:
	case <-time.After(removeRetryTimeout):
		t.Fatal("cleanup did not return after the record was released")
	}
	_, err = os.Stat(path)
	assert.ErrorIs(t, err, fs.ErrNotExist, "cleanup must remove the record once it is released")
}
