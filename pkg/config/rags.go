package config

import (
	"fmt"
	"maps"
	"slices"

	"github.com/docker/docker-agent/pkg/config/latest"
)

// resolveRAGDefinitions resolves RAG definition references in agent toolsets
// and in the top-level toolsets section, which fork skills read directly.
// When a toolset of type "rag" has a ref that matches a key in the
// top-level rag section, the toolset is expanded with the definition's properties.
// Any properties set directly on the toolset override the definition properties.
func resolveRAGDefinitions(cfg *latest.Config) error {
	for i := range cfg.Agents {
		agent := &cfg.Agents[i]
		for j := range agent.Toolsets {
			if err := resolveRAGRef(cfg, &agent.Toolsets[j], fmt.Sprintf("agent '%s'", agent.Name)); err != nil {
				return err
			}
		}
	}

	for _, name := range slices.Sorted(maps.Keys(cfg.Toolsets)) {
		ts := cfg.Toolsets[name]
		if err := resolveRAGRef(cfg, &ts, fmt.Sprintf("toolset '%s'", name)); err != nil {
			return err
		}
		cfg.Toolsets[name] = ts
	}

	return nil
}

// resolveRAGRef expands ts in place. owner identifies the toolset's location
// in error messages (e.g. "agent 'foo'").
func resolveRAGRef(cfg *latest.Config, ts *latest.Toolset, owner string) error {
	if ts.Type != "rag" || ts.Ref == "" {
		return nil
	}

	def, ok := cfg.RAG[ts.Ref]
	if !ok {
		return fmt.Errorf("%s references non-existent RAG definition '%s'", owner, ts.Ref)
	}

	applyRAGDefaults(ts, &def.Toolset, ts.Ref)
	return nil
}

// applyRAGDefaults fills empty fields in ts from def. Toolset values win.
func applyRAGDefaults(ts, def *latest.Toolset, refName string) {
	// Clear the ref since it's been resolved
	ts.Ref = ""

	if ts.RAGConfig == nil {
		ts.RAGConfig = def.RAGConfig
	}
	applyToolsetDefaults(ts, def)
	// If name is still empty after applying defaults from the definition,
	// use the ref key (e.g., "rag1") so that multiple RAG tools get unique
	// tool names instead of all defaulting to "rag".
	if ts.Name == "" {
		ts.Name = refName
	}
}
