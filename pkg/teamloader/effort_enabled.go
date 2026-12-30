//go:build !js || !wasm || !docker_agent_wasm_small

package teamloader

import (
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
)

const effortOverridesEnabled = true

type effortLoadOptions struct {
	resolveEffort func(*latest.Config) (map[string]string, error)
}

type effortLoadResult struct {
	// AgentEffortOverrides maps agent names to explicit CLI effort overrides.
	AgentEffortOverrides map[string]string
}

// WithEffortOverrides overrides agents' thinking effort from CLI specs ([agent=]<level>).
func WithEffortOverrides(overrides []string) Opt {
	return func(opts *loadOptions) error {
		if len(overrides) == 0 {
			opts.resolveEffort = nil
			return nil
		}
		opts.resolveEffort = func(cfg *latest.Config) (map[string]string, error) {
			return config.ResolveEffortOverrides(cfg, overrides)
		}
		return nil
	}
}

func resolveEffortOverrides(o *effortLoadOptions, cfg *latest.Config) (map[string]string, error) {
	if o.resolveEffort == nil {
		return nil, nil
	}
	return o.resolveEffort(cfg)
}

func resultEffortState(overrides map[string]string) effortLoadResult {
	return effortLoadResult{AgentEffortOverrides: overrides}
}
