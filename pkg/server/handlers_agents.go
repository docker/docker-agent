package server

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	"github.com/labstack/echo/v4"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/config/legacy"
)

func (s *Server) getAgents(c echo.Context) error {
	// A failing source must not hide healthy agents from callers.
	agents := []api.Agent{}
	for k, agentSource := range s.sm.Sources {
		slog.Debug("API source", "source", agentSource.Name())

		cfg, err := config.Load(c.Request().Context(), agentSource, config.WithVersions(legacy.Register))
		if err != nil {
			slog.Error("Failed to load config from API source", "key", k, "error", err)
			continue
		}

		agent, ok := agentsAPIEntry(k, cfg)
		if !ok {
			slog.Warn("No agents found in config from API source", "key", k)
			continue
		}
		agents = append(agents, agent)
	}

	slices.SortFunc(agents, func(a, b api.Agent) int {
		return cmp.Compare(a.Name, b.Name)
	})

	return c.JSON(http.StatusOK, agents)
}

// agentsAPIEntry summarizes a loaded config into the api.Agent listing
// entry for /api/agents. The len(cfg.Agents)==0 check MUST run before any
// access to cfg.Agents (e.g. First()), which panics on an empty slice: this
// guards the handler even though validateConfig already rejects agent-less
// configs at load time (defense in depth against a bypass or future
// regression in that check).
func agentsAPIEntry(name string, cfg *latest.Config) (api.Agent, bool) {
	if len(cfg.Agents) == 0 {
		return api.Agent{}, false
	}
	defaultAgent, ok := cfg.Agents.Lookup("root")
	if !ok {
		defaultAgent = cfg.Agents[0]
	}
	var commands []string
	if len(defaultAgent.Commands) > 0 {
		commands = make([]string, 0, len(defaultAgent.Commands))
		for k := range defaultAgent.Commands {
			commands = append(commands, k)
		}
		slices.Sort(commands)
	}
	return api.Agent{
		Name:        name,
		Multi:       len(cfg.Agents) > 1,
		Description: defaultAgent.Description,
		Commands:    commands,
	}, true
}

func (s *Server) getAgentConfig(c echo.Context) error {
	cfg, err := s.sm.LoadAgentConfig(c.Request().Context(), c.Param("id"))
	if err != nil {
		return agentSourceHTTPError("failed to load agent source", err)
	}
	return c.JSON(http.StatusOK, cfg)
}

func agentSourceHTTPError(operation string, err error) error {
	switch {
	case errors.Is(err, ErrAgentNotFound):
		return echo.NewHTTPError(http.StatusNotFound, err.Error())
	case errors.Is(err, ErrAgentSourceUnavailable):
		return echo.NewHTTPError(http.StatusBadGateway, fmt.Sprintf("%s: %v", operation, err))
	default:
		return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("%s: %v", operation, err))
	}
}

func (s *Server) getAgentToolCount(c echo.Context) error {
	count, err := s.sm.GetAgentToolCount(c.Request().Context(), c.Param("id"), c.Param("agent_name"))
	if err != nil {
		return agentSourceHTTPError("failed to get agent tool count", err)
	}

	return c.JSON(http.StatusOK, map[string]int{"available_tools": count})
}
