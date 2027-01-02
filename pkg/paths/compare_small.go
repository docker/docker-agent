//go:build docker_agent_wasm_small

package paths

// pathKey keeps the small profile free of case-folding logic; js/wasm paths
// are case-sensitive.
func pathKey(p string) string { return p }
