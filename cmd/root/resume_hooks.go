package root

import (
	"errors"
	"fmt"
	"os"

	"github.com/goccy/go-yaml"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/userconfig"
)

// resumeHooks validates only the hooks section strictly; unrelated user settings
// remain forward-compatible with newer config versions.
func resumeHooks() (*latest.HooksConfig, error) {
	configPath := userconfig.Path()
	var data []byte
	if _, err := os.Lstat(configPath); errors.Is(err, os.ErrNotExist) {
		// Genuinely absent config.yaml; still validate hooks.d below.
	} else if err != nil {
		return nil, fmt.Errorf("reading user hooks: %w", err)
	} else {
		data, err = os.ReadFile(configPath)
		if err != nil {
			return nil, fmt.Errorf("reading user hooks: %w", err)
		}
	}
	var sections struct {
		Settings struct {
			Hooks yaml.RawMessage `yaml:"hooks"`
		} `yaml:"settings"`
	}
	if len(data) > 0 {
		if err := yaml.Unmarshal(data, &sections); err != nil {
			return nil, fmt.Errorf("reading user hooks: %w", err)
		}
	}
	var userHooks *latest.HooksConfig
	if len(sections.Settings.Hooks) > 0 {
		var hooks latest.HooksConfig
		if err := yaml.UnmarshalWithOptions(sections.Settings.Hooks, &hooks, yaml.Strict()); err != nil {
			return nil, fmt.Errorf("invalid user hooks: %w", err)
		}
		if err := hooks.Validate(); err != nil {
			return nil, fmt.Errorf("invalid user hooks: %w", err)
		}
		userHooks = &hooks
	}
	dropIns, err := config.LoadHookDropInsStrict()
	if err != nil {
		return nil, err
	}
	return config.MergeHooks(userHooks, dropIns), nil
}
