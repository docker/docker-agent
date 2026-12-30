package teamloader

import (
	"context"
	"os"
	"testing"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/gateway"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/modelsdev/embedded"
	"github.com/docker/docker-agent/pkg/testutil"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunWithTempHome(m.Run))
}

// testCatalog seeds a fake MCP catalog so teamloader tests that load configs
// with MCP `ref:` toolsets run without a live network call.
var testCatalog = gateway.Catalog{
	// A local (subprocess-based) server entry.
	"local-server": {
		Type: "server",
	},
	// A remote (no subprocess) server entry — used to test that
	// working_dir is rejected at runtime for ref-based remote MCPs.
	"remote-server": {
		Type: "remote",
		Remote: gateway.Remote{
			URL:           "https://mcp.example.com/sse",
			TransportType: "sse",
		},
	},
}

// catalogContext returns a context carrying a static gateway loader serving
// testCatalog, so calls reaching gateway.ServerSpec / RequiredEnvVars resolve
// against it instead of fetching the live Docker catalog. This replaces the
// former package-global override and keeps the tests free of shared mutable
// state.
func catalogContext(t *testing.T) context.Context {
	t.Helper()
	return gateway.WithLoader(t.Context(), gateway.NewStaticLoader(testCatalog))
}

// testModelsDevStore returns an in-memory models.dev store backed by the
// embedded snapshot so teamloader tests never hit models.dev over the network.
func testModelsDevStore() *modelsdev.Store {
	return modelsdev.NewDatabaseStore(embedded.Snapshot())
}

// offlineRuntimeConfig returns a RuntimeConfig backed by testModelsDevStore.
func offlineRuntimeConfig() *config.RuntimeConfig {
	return &config.RuntimeConfig{
		ModelsDevStoreOverride: testModelsDevStore(),
	}
}
