package a2a

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/modelsdev/embedded"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/testutil"
)

var (
	sessionDBTemplateOnce sync.Once
	sessionDBTemplate     []byte
	errSessionDBTemplate  error
)

func newTestSessionDB(t *testing.T) string {
	t.Helper()
	sessionDBTemplateOnce.Do(func() {
		path := filepath.Join(t.TempDir(), "sessions.db")
		store, err := sqlitestore.New(t.Context(), path)
		if err != nil {
			errSessionDBTemplate = err
			return
		}
		if err := store.Close(); err != nil {
			errSessionDBTemplate = err
			return
		}
		sessionDBTemplate, errSessionDBTemplate = os.ReadFile(path)
	})
	require.NoError(t, errSessionDBTemplate)

	dst := filepath.Join(t.TempDir(), "sessions.db")
	require.NoError(t, os.WriteFile(dst, sessionDBTemplate, 0o600))
	return dst
}

func TestMain(m *testing.M) {
	os.Exit(testutil.RunWithTempHome(m.Run))
}

func offlineRuntimeConfig() *config.RuntimeConfig {
	return &config.RuntimeConfig{
		EnvProviderOverride:    environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "DUMMY"}),
		ModelsDevStoreOverride: modelsdev.NewDatabaseStore(embedded.Snapshot()),
	}
}
