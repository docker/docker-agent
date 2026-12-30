package config

import (
	"fmt"
	"strings"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/effort"
)

type parsedEffortOverride struct {
	agent string
	level string
}

// ValidateEffortOverrides validates CLI effort override specs ([agent=]<level>)
// without requiring a loaded config.
func ValidateEffortOverrides(overrides []string) error {
	_, err := parseEffortOverrides(overrides)
	return err
}

// ResolveEffortOverrides parses CLI effort overrides and resolves them to a
// per-agent map of normalized effort levels (agent name -> effort).
// Unscoped overrides apply to all agents; later entries win.
func ResolveEffortOverrides(cfg *latest.Config, overrides []string) (map[string]string, error) {
	if len(overrides) == 0 {
		return nil, nil
	}

	parsed, err := parseEffortOverrides(overrides)
	if err != nil {
		return nil, err
	}

	resolved := make(map[string]string, len(cfg.Agents))
	for _, o := range parsed {
		if o.agent != "" {
			if _, ok := cfg.Agents.Lookup(o.agent); !ok {
				return nil, fmt.Errorf("unknown agent '%s'", o.agent)
			}
			resolved[o.agent] = o.level
		} else {
			for _, a := range cfg.Agents {
				resolved[a.Name] = o.level
			}
		}
	}

	for _, a := range cfg.Agents {
		level, ok := resolved[a.Name]
		if !ok || a.Harness == nil {
			continue
		}
		h := *a.Harness
		h.Effort = level
		candidate := latest.Config{Agents: latest.Agents{{Name: a.Name, Harness: &h}}}
		if err := candidate.Validate(); err != nil {
			return nil, err
		}
	}

	return resolved, nil
}

func parseEffortOverrides(overrides []string) ([]parsedEffortOverride, error) {
	var parsed []parsedEffortOverride
	for _, raw := range overrides {
		if err := parseSingleEffortOverride(raw, &parsed); err != nil {
			return nil, err
		}
	}
	return parsed, nil
}

func parseSingleEffortOverride(override string, out *[]parsedEffortOverride) error {
	trimmed := strings.TrimSpace(override)
	if trimmed == "" {
		return fmt.Errorf("empty effort: must be one of %s", effort.ValidNames())
	}

	// Mirror ApplyModelOverrides: split comma-packed "agent=level,other=level"
	// only when every segment carries the "agent=" form.
	if strings.Contains(trimmed, ",") {
		for part := range strings.SplitSeq(trimmed, ",") {
			if _, _, ok := strings.Cut(part, "="); !ok {
				return fmt.Errorf("invalid effort %q: must be one of %s", trimmed, effort.ValidNames())
			}
		}
		for part := range strings.SplitSeq(trimmed, ",") {
			if err := parseSingleEffortOverride(part, out); err != nil {
				return err
			}
		}
		return nil
	}

	agentName, rawLevel, hasAgent := strings.Cut(trimmed, "=")
	if hasAgent {
		agentName = strings.TrimSpace(agentName)
		if agentName == "" {
			return fmt.Errorf("empty agent name in effort override: %s", trimmed)
		}
		rawLevel = strings.TrimSpace(rawLevel)
		if rawLevel == "" {
			return fmt.Errorf("empty effort in override %q: must be one of %s", trimmed, effort.ValidNames())
		}
		if !effort.IsValid(rawLevel) {
			return fmt.Errorf("invalid effort %q: must be one of %s", rawLevel, effort.ValidNames())
		}
		*out = append(*out, parsedEffortOverride{
			agent: agentName,
			level: strings.ToLower(rawLevel),
		})
		return nil
	}

	if !effort.IsValid(trimmed) {
		return fmt.Errorf("invalid effort %q: must be one of %s", trimmed, effort.ValidNames())
	}
	*out = append(*out, parsedEffortOverride{
		level: strings.ToLower(trimmed),
	})
	return nil
}
