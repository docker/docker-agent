package config

import (
	"strings"

	"github.com/docker/docker-agent/pkg/config/latest"
)

// EffectiveTitleModelRef resolves the title-generation model reference for an
// agent: the `title_model` of the first of the agent's configured models that
// sets it. It returns "" when none is set (title generation then reuses the
// agent's own model). The reference may be a named model from the models
// section or an inline "provider/model" spec.
//
// This is the single source of truth for title-model precedence: the
// teamloader uses it to instantiate the model, and the config pipeline uses it
// for `first_available` reachability.
func EffectiveTitleModelRef(cfg *latest.Config, a *latest.AgentConfig) string {
	for name := range strings.SplitSeq(a.Model, ",") {
		if modelCfg, ok := cfg.Models[name]; ok && modelCfg.TitleModel != "" {
			return modelCfg.TitleModel
		}
	}
	return ""
}
