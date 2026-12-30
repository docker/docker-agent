// Package legacy provides opt-in parsing and migration of historical config versions.
package legacy

import (
	"maps"
	"slices"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/config/types"
	v0 "github.com/docker/docker-agent/pkg/config/v0"
	v1 "github.com/docker/docker-agent/pkg/config/v1"
	v10 "github.com/docker/docker-agent/pkg/config/v10"
	v11 "github.com/docker/docker-agent/pkg/config/v11"
	v12 "github.com/docker/docker-agent/pkg/config/v12"
	v13 "github.com/docker/docker-agent/pkg/config/v13"
	v14 "github.com/docker/docker-agent/pkg/config/v14"
	v15 "github.com/docker/docker-agent/pkg/config/v15"
	v2 "github.com/docker/docker-agent/pkg/config/v2"
	v3 "github.com/docker/docker-agent/pkg/config/v3"
	v4 "github.com/docker/docker-agent/pkg/config/v4"
	v5 "github.com/docker/docker-agent/pkg/config/v5"
	v6 "github.com/docker/docker-agent/pkg/config/v6"
	v7 "github.com/docker/docker-agent/pkg/config/v7"
	v8 "github.com/docker/docker-agent/pkg/config/v8"
	v9 "github.com/docker/docker-agent/pkg/config/v9"
)

// Register adds the frozen parsers and their ordered migrations to latest.
// Pass it to config.WithVersions or teamloader.WithConfigVersions.
func Register(parsers map[string]func([]byte) (any, error), upgraders *[]func(any, []byte) (any, error)) {
	v0.Register(parsers, upgraders)
	v1.Register(parsers, upgraders)
	v2.Register(parsers, upgraders)
	v3.Register(parsers, upgraders)
	v4.Register(parsers, upgraders)
	v5.Register(parsers, upgraders)
	v6.Register(parsers, upgraders)
	v7.Register(parsers, upgraders)
	v8.Register(parsers, upgraders)
	v9.Register(parsers, upgraders)
	v10.Register(parsers, upgraders)
	v11.Register(parsers, upgraders)
	v12.Register(parsers, upgraders)
	v13.Register(parsers, upgraders)
	v14.Register(parsers, upgraders)
	v15.Register(parsers, upgraders)
	*upgraders = append(*upgraders, upgradeToLatest)
}

func upgradeToLatest(c any, _ []byte) (any, error) {
	old, ok := c.(v15.Config)
	if !ok {
		return c, nil
	}
	var config latest.Config
	// The frozen parser has already decoded these numbers. Preserve their
	// effective ints when the final JSON clone serializes large floats.
	old = canonicalizeRAGIntegers(old)
	if err := types.TryCloneThroughJSON(old, &config); err != nil {
		return nil, err
	}
	return config, nil
}

func canonicalizeRAGIntegers(old v15.Config) v15.Config {
	old.Agents = slices.Clone(old.Agents)
	for i := range old.Agents {
		agent := &old.Agents[i]
		agent.Toolsets = slices.Clone(agent.Toolsets)
		for j := range agent.Toolsets {
			agent.Toolsets[j].RAGConfig = canonicalizeRAGConfig(agent.Toolsets[j].RAGConfig)
		}
	}
	old.Toolsets = maps.Clone(old.Toolsets)
	for name, toolset := range old.Toolsets {
		toolset.RAGConfig = canonicalizeRAGConfig(toolset.RAGConfig)
		old.Toolsets[name] = toolset
	}
	old.RAG = maps.Clone(old.RAG)
	for name, toolset := range old.RAG {
		toolset.RAGConfig = canonicalizeRAGConfig(toolset.RAGConfig)
		old.RAG[name] = toolset
	}
	return old
}

func canonicalizeRAGConfig(rag *v15.RAGConfig) *v15.RAGConfig {
	if rag == nil {
		return nil
	}
	result := *rag
	result.Strategies = slices.Clone(rag.Strategies)
	for i := range result.Strategies {
		strategy := &result.Strategies[i]
		strategy.Params = maps.Clone(strategy.Params)
		for name, value := range strategy.Params {
			strategy.Params[name] = types.CanonicalRAGEmbeddingInteger(strategy.Type, name, value)
		}
	}
	return &result
}
