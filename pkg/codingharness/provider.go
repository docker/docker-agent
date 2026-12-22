package codingharness

import (
	"errors"
	"fmt"

	baseharness "github.com/rumpl/harness"
	"github.com/rumpl/harness/antigravity"
	"github.com/rumpl/harness/claudecode"
	"github.com/rumpl/harness/codex"
	"github.com/rumpl/harness/commandcode"
	"github.com/rumpl/harness/opencode"
	"github.com/rumpl/harness/pi"

	"github.com/docker/docker-agent/pkg/config/latest"
)

const (
	TypeClaudeCode  = "claude-code"
	TypeCodex       = "codex"
	TypePi          = "pi"
	TypeOpenCode    = "opencode"
	TypeCommandCode = "command-code"
	TypeAntigravity = "antigravity"
)

func NewProvider(cfg *latest.HarnessConfig) (baseharness.Provider, error) {
	if cfg == nil {
		return nil, errors.New("harness config is nil")
	}

	switch cfg.Type {
	case TypeClaudeCode:
		return newClaudeCodeProvider(cfg), nil
	case TypeCodex:
		return newCodexProvider(cfg), nil
	case TypePi:
		return newPiProvider(cfg), nil
	case TypeOpenCode:
		return newOpenCodeProvider(cfg), nil
	case TypeCommandCode:
		return newCommandCodeProvider(cfg), nil
	case TypeAntigravity:
		return newAntigravityProvider(cfg), nil
	default:
		return nil, fmt.Errorf("unsupported harness type %q", cfg.Type)
	}
}

func newClaudeCodeProvider(cfg *latest.HarnessConfig) baseharness.Provider {
	var opts []claudecode.Option
	if cfg.Effort != "" {
		opts = append(opts, claudecode.WithEffort(claudecode.Effort(cfg.Effort)))
	}
	return claudecode.New(cfg.Model, opts...)
}

func newCodexProvider(cfg *latest.HarnessConfig) baseharness.Provider {
	var opts []codex.Option
	if cfg.Effort != "" {
		opts = append(opts, codex.WithEffort(baseharness.Effort(cfg.Effort)))
	}
	return codex.New(cfg.Model, opts...)
}

func newPiProvider(cfg *latest.HarnessConfig) baseharness.Provider {
	var opts []pi.Option
	if cfg.Effort != "" {
		opts = append(opts, pi.WithEffort(baseharness.Effort(cfg.Effort)))
	}
	return pi.New(cfg.Model, opts...)
}

func newCommandCodeProvider(cfg *latest.HarnessConfig) baseharness.Provider {
	var opts []commandcode.Option
	if cfg.Effort != "" {
		opts = append(opts, commandcode.WithEffort(cfg.Effort))
	}
	return commandcode.New(cfg.Model, opts...)
}

func newAntigravityProvider(cfg *latest.HarnessConfig) baseharness.Provider {
	var opts []antigravity.Option
	if cfg.Effort != "" {
		opts = append(opts, antigravity.WithEffort(antigravity.Effort(cfg.Effort)))
	}
	return antigravity.New(cfg.Model, opts...)
}

func newOpenCodeProvider(cfg *latest.HarnessConfig) baseharness.Provider {
	var opts []opencode.Option
	if cfg.Agent != "" {
		opts = append(opts, opencode.WithAgent(cfg.Agent))
	}
	if cfg.Thinking {
		opts = append(opts, opencode.WithThinking())
	}
	return opencode.New(cfg.Model, opts...)
}
