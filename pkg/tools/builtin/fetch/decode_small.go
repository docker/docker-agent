//go:build js && wasm && docker_agent_wasm_small

package fetch

// decodeBody returns the body unchanged in the small browser build: the
// encoding tables don't fit its size budget.
func decodeBody(body []byte, _ string) string {
	return string(body)
}
