//go:build !linux && !(darwin && cgo)

package root

import (
	"testing"

	"github.com/docker/docker-agent/pkg/programresume"
)

const resumeInstanceStoreSupported = false

func requireTestInstanceStore(t *testing.T, dataDir string) *programresume.InstanceStore {
	t.Helper()
	store, err := programresume.OpenInstanceStore(dataDir)
	if err != nil {
		t.Skipf("instance store unsupported on this build/platform: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}
