package config

import "github.com/docker/docker-agent/pkg/config/latest"

// applyToolsetDefaults inherits fields shared by MCP and RAG references.
func applyToolsetDefaults(ts, def *latest.Toolset) {
	if ts.Name == "" {
		ts.Name = def.Name
	}
	if ts.Instruction == "" {
		ts.Instruction = def.Instruction
	}
	if len(ts.Tools) == 0 {
		ts.Tools = def.Tools
	}
	if ts.Defer.IsEmpty() {
		ts.Defer = def.Defer
	}
}
