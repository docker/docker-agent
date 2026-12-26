//go:build js && wasm && docker_agent_wasm_small

package runtime

// durableModelRecoveryEnabled is false in the small browser build, which uses
// LocalRuntime with InMemorySessionStore and never runs DurableRuntime.
const durableModelRecoveryEnabled = false
