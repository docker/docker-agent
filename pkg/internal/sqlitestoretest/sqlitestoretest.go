package sqlitestoretest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sqliteutil"
)

func mustNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

var memoryTemplateCache struct {
	once sync.Once
	data []byte
	err  error
}

// memoryTemplate runs SQLite session migrations once per test process in an
// in-memory database and caches its serialized bytes for OpenMemory.
func memoryTemplate(t *testing.T) []byte {
	t.Helper()

	memoryTemplateCache.once.Do(func() {
		ctx := context.WithoutCancel(t.Context())
		db, err := sql.Open("sqlite", ":memory:?_pragma=foreign_keys(1)")
		if err != nil {
			memoryTemplateCache.err = err
			return
		}
		defer db.Close()
		db.SetMaxOpenConns(1)

		if _, err := session.NewSQLiteSessionStoreFromDB(ctx, db); err != nil {
			memoryTemplateCache.err = err
			return
		}

		conn, err := db.Conn(ctx)
		if err != nil {
			memoryTemplateCache.err = err
			return
		}
		defer conn.Close()

		memoryTemplateCache.err = conn.Raw(func(driverConn any) error {
			serializer, ok := driverConn.(interface{ Serialize() ([]byte, error) })
			if !ok {
				return fmt.Errorf("sqlite driver connection %T does not support Serialize", driverConn)
			}
			data, err := serializer.Serialize()
			if err != nil {
				return err
			}
			memoryTemplateCache.data = data
			return nil
		})
	})
	mustNoError(t, memoryTemplateCache.err)
	return memoryTemplateCache.data
}

// OpenMemory returns a SQLiteSessionStore backed by an in-memory database
// seeded from the once-per-process migrated template and registers a t.Cleanup
// that closes it.
func OpenMemory(t *testing.T) *session.SQLiteSessionStore {
	t.Helper()

	template := memoryTemplate(t)

	db, err := sql.Open("sqlite", ":memory:?_pragma=foreign_keys(1)")
	mustNoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)

	conn, err := db.Conn(t.Context())
	mustNoError(t, err)
	err = conn.Raw(func(driverConn any) error {
		deserializer, ok := driverConn.(interface{ Deserialize(buf []byte) error })
		if !ok {
			return fmt.Errorf("sqlite driver connection %T does not support Deserialize", driverConn)
		}
		return deserializer.Deserialize(template)
	})
	mustNoError(t, err)
	mustNoError(t, conn.Close())

	store, err := session.NewSQLiteSessionStoreFromDB(t.Context(), db)
	mustNoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

var fileTemplateCache struct {
	once sync.Once
	data []byte
	err  error
}

// fileTemplate runs SQLite session migrations once per test process into a
// temp database and caches the checkpointed file bytes for SeedFile.
func fileTemplate(t *testing.T) []byte {
	t.Helper()

	fileTemplateCache.once.Do(func() {
		ctx := context.WithoutCancel(t.Context())
		dbPath := filepath.Join(t.TempDir(), "template.db")
		db, err := sqliteutil.OpenDB(ctx, dbPath)
		if err != nil {
			fileTemplateCache.err = err
			return
		}
		if _, err := db.ExecContext(ctx, "PRAGMA synchronous = OFF"); err != nil {
			_ = db.Close()
			fileTemplateCache.err = err
			return
		}
		store, err := session.NewSQLiteSessionStoreFromDB(ctx, db)
		if err != nil {
			_ = db.Close()
			fileTemplateCache.err = err
			return
		}
		if _, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			_ = store.Close()
			fileTemplateCache.err = err
			return
		}
		if err := store.Close(); err != nil {
			fileTemplateCache.err = err
			return
		}
		fileTemplateCache.data, fileTemplateCache.err = os.ReadFile(dbPath)
	})
	mustNoError(t, fileTemplateCache.err)
	return fileTemplateCache.data
}

// SeedFile copies the pre-migrated SQLite template to path when path does not
// yet exist. Existing files (such as reopen tests) are left untouched.
func SeedFile(t *testing.T, path string) {
	t.Helper()

	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return
	}
	mustNoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	mustNoError(t, os.WriteFile(path, fileTemplate(t), 0o600))
}

// OpenFile opens a file-backed SQLiteSessionStore at path, seeding the schema
// if path does not yet exist and disabling per-commit fsyncs while preserving
// WAL, locking, and reopen semantics.
func OpenFile(t *testing.T, path string) *session.SQLiteSessionStore {
	t.Helper()

	SeedFile(t, path)

	db, err := sqliteutil.OpenDB(t.Context(), path)
	mustNoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	// Skip FlushFileBuffers / fsync on ephemeral test DBs while keeping WAL
	// and reopen behavior intact.
	_, err = db.ExecContext(t.Context(), "PRAGMA synchronous = OFF")
	mustNoError(t, err)

	store, err := session.NewSQLiteSessionStoreFromDB(t.Context(), db)
	mustNoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}
