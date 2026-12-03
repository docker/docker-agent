//go:build !js || !wasm || !docker_agent_wasm_small

package todo

// ConversationListsEnabled reports whether this build keeps todo lists with
// the conversation when the runtime offers to.
const ConversationListsEnabled = true
