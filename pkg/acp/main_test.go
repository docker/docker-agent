package acp

import (
	"os"
	"testing"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/modelsdev/embedded"
	"github.com/docker/docker-agent/pkg/testutil"
)

var testEmptyModelsStore = modelsdev.NewDatabaseStore(&modelsdev.Database{})

func testRuntimeConfig() *config.RuntimeConfig {
	return &config.RuntimeConfig{ModelsDevStoreOverride: testEmptyModelsStore}
}

func testEmbeddedModelsStore() *modelsdev.Store {
	return modelsdev.NewDatabaseStore(embedded.Snapshot())
}

func TestMain(m *testing.M) {
	os.Exit(testutil.RunWithTempHome(m.Run))
}
