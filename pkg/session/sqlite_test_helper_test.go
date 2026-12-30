package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/sqliteutil"
)

var sqliteFileTemplateCache struct {
	once sync.Once
	data []byte
	err  error
}

// sqliteFileTemplate runs SQLite session migrations once per test process and
// caches the resulting database bytes so file-backed tests skip repeated DDL
// transactions and fsyncs.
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
		store, err := NewSQLiteSessionStoreFromDB(ctx, db)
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

// seedSQLiteDBForTest copies the pre-migrated template database to path when
// path does not yet exist. Existing files (reopen and upgrade tests) are left
// untouched.
func seedSQLiteDBForTest(t *testing.T, path string) {
	t.Helper()

	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, sqliteFileTemplate(t), 0o600))
}

// newSQLiteStoreForTest opens a file-backed SQLite store the same way
// sqlitestore.New does on its happy path. In-package tests cannot import
// pkg/session/sqlitestore without an import cycle, and none of them exercise
// its backup/recovery logic (that is tested in sqlitestore itself).
func newSQLiteStoreForTest(t *testing.T, path string) (Store, error) {
	t.Helper()

	seedSQLiteDBForTest(t, path)

	db, err := sqliteutil.OpenDB(t.Context(), path)
	if err != nil {
		return nil, err
	}
	// Disable per-commit fsync/FlushFileBuffers on ephemeral test DBs while
	// keeping WAL, locking, and reopen behavior intact.
	if _, err := db.ExecContext(t.Context(), "PRAGMA synchronous = OFF"); err != nil {
		require.NoError(t, db.Close())
		return nil, err
	}

	store, err := NewSQLiteSessionStoreFromDB(t.Context(), db)
	if err != nil {
		require.NoError(t, db.Close())
		return nil, err
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, nil
}
