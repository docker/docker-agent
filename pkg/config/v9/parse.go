package v9

import (
	"fmt"

	"github.com/goccy/go-yaml"

	"github.com/docker/docker-agent/pkg/config/types"
	previous "github.com/docker/docker-agent/pkg/config/v8"
)

func Register(parsers map[string]func([]byte) (any, error), upgraders *[]func(any, []byte) (any, error)) {
	parsers[Version] = func(d []byte) (any, error) { return parse(d) }
	*upgraders = append(*upgraders, upgradeIfNeeded)
}

func parse(data []byte) (Config, error) {
	var cfg Config
	err := yaml.UnmarshalWithOptions(data, &cfg, yaml.Strict())
	return cfg, err
}

func upgradeIfNeeded(c any, raw []byte) (any, error) {
	old, ok := c.(previous.Config)
	if !ok {
		return c, nil
	}

	var config Config
	types.CloneThroughJSON(old, &config)

	// v8 stores redact_secrets as a plain bool with omitempty, so an explicit
	// false is lost in the clone to v9, where nil means the default (on).
	// Recover explicitly set values from the raw v8 document.
	var rawConfig struct {
		Agents map[string]struct {
			RedactSecrets *bool `yaml:"redact_secrets"`
		} `yaml:"agents"`
	}
	if err := yaml.Unmarshal(raw, &rawConfig); err != nil {
		return nil, fmt.Errorf("reading v8 redact_secrets: %w", err)
	}
	for i := range config.Agents {
		if agent, ok := rawConfig.Agents[config.Agents[i].Name]; ok && agent.RedactSecrets != nil {
			config.Agents[i].RedactSecrets = agent.RedactSecrets
		}
	}

	return config, nil
}
