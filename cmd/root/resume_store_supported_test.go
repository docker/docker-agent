//go:build linux || (darwin && cgo)

package root

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/programresume"
)

const resumeInstanceStoreSupported = true

func requireTestInstanceStore(t *testing.T, dataDir string) *programresume.InstanceStore {
	t.Helper()
	store, err := programresume.OpenInstanceStore(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}
