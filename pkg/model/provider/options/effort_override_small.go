//go:build js && wasm && docker_agent_wasm_small

package options

// EffortOverrideEnabled is false in the wasm-small profile.
const EffortOverrideEnabled = false

type effortOverrideField = struct{}

// EffortOverride returns "" in the wasm-small profile, which does not expose
// CLI effort overrides.
func EffortOverride(*ModelOptions) string { return "" }

// WithEffortOverride is a no-op in the wasm-small profile.
func WithEffortOverride(string) Opt { return func(*ModelOptions) {} }

func appendEffortOverrideOption(out []Opt, _ ModelOptions) []Opt { return out }
