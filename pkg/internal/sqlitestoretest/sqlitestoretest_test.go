package sqlitestoretest

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/session"
)

func TestOpenMemory(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := OpenMemory(t)

	sess := session.New(session.WithID("mem-1"), session.WithTitle("hello"))
	require.NoError(t, store.AddSession(ctx, sess))

	got, err := store.GetSession(ctx, "mem-1")
	require.NoError(t, err)
	assert.Equal(t, "hello", got.Title)

	// Foreign-key constraints must match production sqliteutil.OpenDB: an
	// orphan sub-session referencing a missing parent must be rejected.
	orphan := session.New(session.WithID("mem-orphan"), session.WithParentID("missing-parent"))
	require.Error(t, store.AddSession(ctx, orphan))
}

func TestOpenFileReopen(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "session.db")

	store := OpenFile(t, dbPath)
	sess := session.New(session.WithID("file-1"), session.WithTitle("persisted"))
	require.NoError(t, store.AddSession(ctx, sess))
	require.NoError(t, store.Close())

	reopened := OpenFile(t, dbPath)
	got, err := reopened.GetSession(ctx, "file-1")
	require.NoError(t, err)
	assert.Equal(t, "persisted", got.Title)

	orphan := session.New(session.WithID("file-orphan"), session.WithParentID("missing-parent"))
	require.Error(t, reopened.AddSession(ctx, orphan))
}
