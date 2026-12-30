package a2a

import (
	"os"
	"testing"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/modelsdev/embedded"
	"github.com/docker/docker-agent/pkg/testutil"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunWithTempHome(m.Run))
}

func offlineRuntimeConfig() *config.RuntimeConfig {
	return &config.RuntimeConfig{
		EnvProviderOverride:    environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "DUMMY"}),
		ModelsDevStoreOverride: modelsdev.NewDatabaseStore(embedded.Snapshot()),
	}
}
