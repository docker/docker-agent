//go:build !docker_agent_wasm_small

package paths

import "strings"

// pathKey folds case on the platforms whose filesystems compare paths
// case-insensitively, so aliases of the same root are detected.
func pathKey(p string) string {
	if currentOS == "darwin" || currentOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}
