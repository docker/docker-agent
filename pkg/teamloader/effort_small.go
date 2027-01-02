//go:build js && wasm && docker_agent_wasm_small

package teamloader

import "github.com/docker/docker-agent/pkg/config/latest"

const effortOverridesEnabled = false

type effortLoadOptions = struct{}

type effortLoadResult = struct{}

// WithEffortOverrides is a no-op in the wasm-small profile.
func WithEffortOverrides([]string) Opt {
	return func(*loadOptions) error { return nil }
}

func resolveEffortOverrides(*effortLoadOptions, *latest.Config) (map[string]string, error) {
	return nil, nil
}

func resultEffortState(map[string]string) effortLoadResult {
	return effortLoadResult{}
}
