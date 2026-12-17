// Package serveteam loads the team and safety policy for HTTP agent servers.
package serveteam

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/sources"
	"github.com/docker/docker-agent/pkg/servesafety"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/teamloader"
	loaderdefaults "github.com/docker/docker-agent/pkg/teamloader/defaults"
)

type Loaded struct {
	Team      *team.Team
	AgentName string
	Safety    servesafety.Resolved
}

// Load resolves the selected agent's safety policy once at startup.
// The caller owns the toolsets until all requests have drained.
func Load(ctx context.Context, filename, agentName string, cfg *config.RuntimeConfig, cli session.SafetyPolicy, onSafety func(servesafety.Resolved)) (*Loaded, error) {
	src, err := sources.Resolve(filename, nil)
	if err != nil {
		return nil, err
	}
	t, err := teamloader.Load(ctx, src, cfg, loaderdefaults.Opts()...)
	if err != nil {
		return nil, fmt.Errorf("failed to load agents: %w", err)
	}
	loaded := &Loaded{Team: t}
	ready := false
	defer func() {
		if !ready {
			loaded.Stop(ctx)
		}
	}()
	selected, err := t.AgentOrDefault(agentName)
	if err != nil {
		return nil, fmt.Errorf("failed to get agent: %w", err)
	}
	loaded.AgentName = selected.Name()
	loaded.Safety, err = servesafety.Resolve(cli, string(selected.Safety()), string(t.RuntimeSafety()))
	if err != nil {
		return nil, fmt.Errorf("resolve serve safety policy: %w", err)
	}
	if onSafety != nil {
		onSafety(loaded.Safety)
	}
	ready = true
	return loaded, nil
}

func (l *Loaded) Stop(ctx context.Context) {
	if err := l.Team.StopToolSets(ctx); err != nil {
		slog.ErrorContext(ctx, "Failed to stop tool sets", "error", err)
	}
}
