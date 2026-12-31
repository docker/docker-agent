package codingharness

import (
	"context"
	"errors"

	baseharness "github.com/rumpl/harness"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/harness"
)

// Factory builds the runtime driver for a `harness:` configuration using this
// package's Claude Code, Codex, Pi, OpenCode, Command Code, and Antigravity
// implementations. Register it with runtime.RegisterHarness(codingharness.Factory);
// the CLI and loaderdefaults.Opts do so, embedders that build teams in code and
// use harness agents must do it themselves.
func Factory(cfg *latest.HarnessConfig) (harness.Provider, error) {
	p, err := NewProvider(cfg)
	if err != nil {
		return nil, err
	}
	switch cfg.Type {
	case TypeClaudeCode:
		return claudeCodeProvider{provider: provider{p}}, nil
	default:
		return provider{p}, nil
	}
}

// provider adapts a rumpl/harness Provider to harness.Provider.
type provider struct {
	baseharness.Provider
}

func (p provider) SupportedEffortLevels(ctx context.Context) (harness.EffortCapabilities, error) {
	if harness.NonBlockingDiscovery(ctx) {
		ctx = baseharness.WithNonBlockingDiscovery(ctx)
	}
	caps, err := baseharness.SupportedEffortLevels(ctx, p.Provider)
	if err != nil {
		if errors.Is(err, baseharness.ErrDiscoveryPending) {
			return harness.EffortCapabilities{}, harness.ErrDiscoveryPending
		}
		return harness.EffortCapabilities{}, err
	}
	var levels []effort.Level
	if len(caps.Levels) > 0 {
		levels = make([]effort.Level, len(caps.Levels))
		for i, l := range caps.Levels {
			levels[i] = effort.Level(l)
		}
	}
	return harness.EffortCapabilities{
		Levels:  levels,
		Current: effort.Level(caps.Current),
	}, nil
}

func (p provider) Run(ctx context.Context, prompt string, handle func(harness.Event)) error {
	return baseharness.Run(inWorkingDir(ctx), p.Provider, prompt, adapt(handle))
}

func (p provider) Resume(ctx context.Context, sessionID, prompt string, handle func(harness.Event)) error {
	return baseharness.Resume(inWorkingDir(ctx), p.Provider, sessionID, prompt, adapt(handle))
}

// inWorkingDir hands the turn's directory over to the library that starts the CLI.
func inWorkingDir(ctx context.Context) context.Context {
	return baseharness.WithWorkingDir(ctx, harness.WorkingDir(ctx))
}

func adapt(handle func(harness.Event)) func(baseharness.Event) {
	return func(ev baseharness.Event) {
		out := harness.Event{
			Type:       harness.EventType(ev.Type),
			Text:       ev.Text,
			Result:     ev.Result,
			SessionID:  ev.SessionID,
			ToolID:     ev.ToolID,
			ToolName:   ev.ToolName,
			ToolArgs:   ev.ToolArgs,
			ToolOutput: ev.ToolOutput,
			ToolError:  ev.ToolError,
			Reasoning:  ev.Reasoning,
		}
		if ev.Usage != nil {
			out.Usage = &harness.Usage{
				InputTokens:              ev.Usage.InputTokens,
				OutputTokens:             ev.Usage.OutputTokens,
				CacheReadInputTokens:     ev.Usage.CacheReadInputTokens,
				CacheCreationInputTokens: ev.Usage.CacheCreationInputTokens,
				TotalCostUSD:             ev.Usage.TotalCostUSD,
			}
		}
		handle(out)
	}
}
