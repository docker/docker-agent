package runtime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sqliteutil"
)

const memorySQLiteDSN = ":memory:?_pragma=foreign_keys(1)"

var sqliteMemoryTemplateCache struct {
	once sync.Once
	data []byte
	err  error
}

// sqliteMemoryTemplate runs SQLite session migrations once per test process in
// an in-memory database and caches its serialized bytes.
func sqliteMemoryTemplate(t *testing.T) []byte {
	t.Helper()

	sqliteMemoryTemplateCache.once.Do(func() {
		ctx := context.WithoutCancel(t.Context())
		db, err := sql.Open("sqlite", memorySQLiteDSN)
		if err != nil {
			sqliteMemoryTemplateCache.err = err
			return
		}
		defer db.Close()
		db.SetMaxOpenConns(1)

		if _, err := session.NewSQLiteSessionStoreFromDB(ctx, db); err != nil {
			sqliteMemoryTemplateCache.err = err
			return
		}

		conn, err := db.Conn(ctx)
		if err != nil {
			sqliteMemoryTemplateCache.err = err
			return
		}
		defer conn.Close()

		sqliteMemoryTemplateCache.err = conn.Raw(func(driverConn any) error {
			serializer, ok := driverConn.(interface{ Serialize() ([]byte, error) })
			if !ok {
				return fmt.Errorf("sqlite driver connection %T does not support Serialize", driverConn)
			}
			data, err := serializer.Serialize()
			if err != nil {
				return err
			}
			sqliteMemoryTemplateCache.data = data
			return nil
		})
	})
	require.NoError(t, sqliteMemoryTemplateCache.err)
	return sqliteMemoryTemplateCache.data
}

// openMemorySQLiteStoreWithDB returns a SQLiteSessionStore and its underlying
// *sql.DB backed by an in-memory database seeded from the once-per-process
// migrated template.
func openMemorySQLiteStoreWithDB(t *testing.T) (*session.SQLiteSessionStore, *sql.DB) {
	t.Helper()
	template := sqliteMemoryTemplate(t)

	db, err := sql.Open("sqlite", memorySQLiteDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)

	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	err = conn.Raw(func(driverConn any) error {
		deserializer, ok := driverConn.(interface{ Deserialize(buf []byte) error })
		if !ok {
			return fmt.Errorf("sqlite driver connection %T does not support Deserialize", driverConn)
		}
		return deserializer.Deserialize(template)
	})
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	store, err := session.NewSQLiteSessionStoreFromDB(t.Context(), db)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store, db
}

// openMemorySQLiteStore returns an in-memory SQLiteSessionStore seeded from the
// once-per-process migrated template.
func openMemorySQLiteStore(t *testing.T) *session.SQLiteSessionStore {
	t.Helper()
	store, _ := openMemorySQLiteStoreWithDB(t)
	return store
}

var sqliteFileTemplateCache struct {
	once sync.Once
	data []byte
	err  error
}

// sqliteFileTemplate runs SQLite session migrations once per test process into
// a file database and caches the resulting bytes.
func sqliteFileTemplate(t *testing.T) []byte {
	t.Helper()

	sqliteFileTemplateCache.once.Do(func() {
		ctx := context.WithoutCancel(t.Context())
		dbPath := filepath.Join(t.TempDir(), "template.db")
		db, err := sqliteutil.OpenDB(ctx, dbPath)
		if err != nil {
			sqliteFileTemplateCache.err = err
			return
		}
		if _, err := db.ExecContext(ctx, "PRAGMA synchronous = OFF"); err != nil {
			_ = db.Close()
			sqliteFileTemplateCache.err = err
			return
		}
		store, err := session.NewSQLiteSessionStoreFromDB(ctx, db)
		if err != nil {
			_ = db.Close()
			sqliteFileTemplateCache.err = err
			return
		}
		if _, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			_ = store.Close()
			sqliteFileTemplateCache.err = err
			return
		}
		if err := store.Close(); err != nil {
			sqliteFileTemplateCache.err = err
			return
		}
		sqliteFileTemplateCache.data, sqliteFileTemplateCache.err = os.ReadFile(dbPath)
	})
	require.NoError(t, sqliteFileTemplateCache.err)
	return sqliteFileTemplateCache.data
}

// seedSQLiteFile writes the pre-migrated template database to path if path does
// not already exist, leaving existing files untouched for reopen tests.
func seedSQLiteFile(t *testing.T, path string) {
	t.Helper()

	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, sqliteFileTemplate(t), 0o600))
}

// openFileSQLiteStore opens a file-backed SQLiteSessionStore seeded from the
// once-per-process migrated template with synchronous=OFF for fast test I/O.
func openFileSQLiteStore(t *testing.T, path string) *session.SQLiteSessionStore {
	t.Helper()

	seedSQLiteFile(t, path)

	db, err := sqliteutil.OpenDB(t.Context(), path)
	require.NoError(t, err)
	if _, err := db.ExecContext(t.Context(), "PRAGMA synchronous = OFF"); err != nil {
		_ = db.Close()
		require.NoError(t, err)
	}

	store, err := session.NewSQLiteSessionStoreFromDB(t.Context(), db)
	if err != nil {
		_ = db.Close()
		require.NoError(t, err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestOpenMemorySQLiteStore(t *testing.T) {
	t.Parallel()

	store := openMemorySQLiteStore(t)

	sess := session.New(session.WithTitle("hello"))
	sess.AddMessage(session.UserMessage("ping"))
	require.NoError(t, store.AddSession(t.Context(), sess))

	got, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	assert.Equal(t, "hello", got.Title)
	require.Len(t, got.Messages, 1)

	orphan := session.New(session.WithParentID("missing-parent-id"))
	err = store.AddSession(t.Context(), orphan)
	require.Error(t, err, "foreign_keys(1) must reject an orphan sub-session")
}

func TestOpenFileSQLiteStoreReopen(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	first := openFileSQLiteStore(t, dbPath)

	sess := session.New(session.WithTitle("persisted"))
	sess.AddMessage(session.UserMessage("saved"))
	require.NoError(t, first.AddSession(t.Context(), sess))
	require.NoError(t, first.Close())

	reopened := openFileSQLiteStore(t, dbPath)
	got, err := reopened.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	assert.Equal(t, "persisted", got.Title)
	require.Len(t, got.Messages, 1)

	orphan := session.New(session.WithParentID("missing-parent-id"))
	err = reopened.AddSession(t.Context(), orphan)
	require.Error(t, err, "foreign_keys(1) must reject an orphan sub-session")
}
