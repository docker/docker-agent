package root

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
)

var (
	testSessionDBTemplateOnce  sync.Once
	testSessionDBTemplateBytes []byte
	errTestSessionDBTemplate   error
)

// seedTestSessionDB writes a pre-migrated empty SQLite session database to
// dbPath so tests skip running the full DDL migration sequence on every DB.
func seedTestSessionDB(t *testing.T, dbPath string) string {
	t.Helper()
	testSessionDBTemplateOnce.Do(func() {
		templatePath := filepath.Join(t.TempDir(), "template.db")
		store, err := sqlitestore.New(t.Context(), templatePath)
		if err != nil {
			errTestSessionDBTemplate = err
			return
		}
		if err := store.Close(); err != nil {
			errTestSessionDBTemplate = err
			return
		}
		testSessionDBTemplateBytes, errTestSessionDBTemplate = os.ReadFile(templatePath)
	})
	require.NoError(t, errTestSessionDBTemplate)
	require.NoError(t, os.WriteFile(dbPath, testSessionDBTemplateBytes, 0o600))
	return dbPath
}

func openTestSessionStore(t *testing.T, dbPath string) session.Store {
	t.Helper()
	seedTestSessionDB(t, dbPath)
	store, err := sqlitestore.New(t.Context(), dbPath)
	require.NoError(t, err)
	return store
}
