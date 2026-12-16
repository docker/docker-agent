//go:build js && wasm && docker_agent_wasm_small

package todo

// ConversationListsEnabled is false in the small browser build, to fit its size
// budget: a browser session builds its own toolsets, so their lists are its own.
const ConversationListsEnabled = false
