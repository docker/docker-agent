package e2e_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/server"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
)

type Session struct {
	Title string `json:"title"`
}

func TestCagentAPI_ListSessions(t *testing.T) {
	t.Parallel()

	type testcase struct {
		db            string
		expectedCount int
	}

	for _, tc := range []testcase{
		{"one-session.db", 1},
		{"two-sessions.db", 2},
		{"transfer-task.db", 1},
		{"session.db", 1},
		{"session-not-found.db", 17},
		{"desktop.db", 2},
	} {
		t.Run(tc.db, func(t *testing.T) {
			t.Parallel()

			socketPath := startCagentAPI(t, filepath.Join("testdata", "db", tc.db))

			transport := &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
				},
			}
			client := &http.Client{Transport: transport}
			t.Cleanup(transport.CloseIdleConnections)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/api/sessions", http.NoBody)
			require.NoError(t, err)
			resp, err := client.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			var sessions []Session
			err = json.NewDecoder(resp.Body).Decode(&sessions)
			require.NoError(t, err)

			assert.Len(t, sessions, tc.expectedCount)
		})
	}
}

// maxUnixSocketPath stays below macOS's 104-byte and Linux/Windows's 108-byte sun_path limit.
const maxUnixSocketPath = 100

func shortSocketPath(t *testing.T) string {
	t.Helper()

	if p := filepath.Join(t.TempDir(), "c.sock"); len(p) <= maxUnixSocketPath {
		return p
	}

	// Try increasingly short roots until the resulting socket path fits within
	// the platform sun_path limit (including Windows with a long %TMP%).
	roots := []string{""}
	if runtime.GOOS != "windows" {
		roots = append(roots, "/tmp")
	}
	roots = append(roots, ".")

	for _, root := range roots {
		dir, err := os.MkdirTemp(root, "ca-*") //nolint:forbidigo,usetesting // short path keeps Unix socket under sun_path limit without t.Chdir
		if err != nil {
			continue
		}
		p := filepath.Join(dir, "c.sock")
		if len(p) <= maxUnixSocketPath {
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return p
		}
		_ = os.RemoveAll(dir)
	}

	t.Fatalf("could not create a Unix socket path within %d bytes", maxUnixSocketPath)
	return ""
}

func startCagentAPI(t *testing.T, db string) string {
	t.Helper()

	absDB, err := filepath.Abs(db)
	require.NoError(t, err)

	// Copy database files to temp directory
	dbCopy := filepath.Join(t.TempDir(), "session.db")
	copyFile(t, dbCopy, absDB)
	if _, err := os.Stat(absDB + "-wal"); err == nil {
		copyFile(t, dbCopy+"-wal", absDB+"-wal")
	}

	socketPath := shortSocketPath(t)
	ln, err := server.Listen(t.Context(), "unix://"+socketPath)
	require.NoError(t, err)

	sessionStore, err := sqlitestore.New(t.Context(), dbCopy)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = sessionStore.Close()
	})

	srv, err := server.New(t.Context(), sessionStore, &config.RuntimeConfig{}, 0, nil, "", 0)
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(t.Context(), ln)
	}()
	// Stop the server and wait for it before the store is closed and the
	// temp dir removed — Windows refuses to delete files with open handles.
	t.Cleanup(func() {
		_ = ln.Close()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("API server did not stop during cleanup")
		}
	})

	return socketPath
}

func copyFile(t *testing.T, dst, src string) {
	t.Helper()

	srcFile, err := os.Open(src)
	require.NoError(t, err)
	defer srcFile.Close()

	dstFile, err := os.Create(dst)
	require.NoError(t, err)
	defer dstFile.Close()

	_, err = io.Copy(dstFile, srcFile)
	require.NoError(t, err)
}
