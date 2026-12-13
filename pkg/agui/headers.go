package agui

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"slices"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/upstream"
)

// headerUse is what the team's toolsets read of a request's headers.
type headerUse struct {
	// names are the headers ${headers.NAME} placeholders name.
	names []string
	// forwards is set when a toolset may read a header.
	forwards bool
	// exact is set when the toolsets read no header but names: an imported
	// agent keeps no config to inspect, and an expression may name none.
	exact bool
}

func forwardedHeaders(t *team.Team) headerUse {
	use := headerUse{exact: true}
	for _, name := range t.AgentNames() {
		cfg, ok := t.AgentConfig(name)
		if !ok {
			use.forwards, use.exact = true, false
			continue
		}
		toolsets := cfg.Toolsets
		// Fork skills load toolsets the agent's config does not list.
		if a, err := t.Agent(name); err == nil {
			toolsets = slices.Concat(toolsets, a.SkillToolsetConfigs())
		}
		for i := range toolsets {
			for _, headers := range toolsetHeaders(&toolsets[i]) {
				for k, v := range headers {
					if !upstream.HasPlaceholder(v) {
						continue
					}
					use.forwards = true
					found, exact := upstream.PlaceholderNames(map[string]string{k: v})
					if !exact {
						use.exact = false
					}
					for _, h := range found {
						if !slices.Contains(use.names, h) {
							use.names = append(use.names, h)
						}
					}
				}
			}
		}
	}
	return use
}

func toolsetHeaders(ts *latest.Toolset) []map[string]string {
	return []map[string]string{ts.Headers, ts.Remote.Headers, ts.APIConfig.Headers}
}

// forwardHeaders stores the request headers the toolsets read for them. With a
// token, Authorization holds the server's own credential: it is never forwarded.
func forwardHeaders(use headerUse, authToken string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := r.Header.Clone()
			if use.exact {
				h = http.Header{}
				for _, name := range use.names {
					if v := r.Header.Values(name); len(v) > 0 {
						h[name] = slices.Clone(v)
					}
				}
			}
			if authToken != "" {
				h.Del("Authorization")
			}
			next.ServeHTTP(w, r.WithContext(upstream.WithHeaders(r.Context(), h)))
		})
	}
}

// warnUnforwardedAuthorization tells the operator that ${headers.Authorization}
// resolves to nothing while the server requires a token.
func warnUnforwardedAuthorization(ctx context.Context, logger *slog.Logger, names []string, authToken string) {
	if authToken != "" && slices.Contains(names, "Authorization") {
		logger.WarnContext(ctx, "AG-UI: --auth-token is set, so ${headers.Authorization} is never forwarded to toolsets; send the credential in another header")
	}
}

// warnIgnoredCache tells the operator that the response cache is off while
// toolsets read request headers: a cached reply could reach another caller.
func warnIgnoredCache(ctx context.Context, logger *slog.Logger, t *team.Team, use headerUse) {
	if !use.forwards {
		return
	}
	for _, a := range teamAgents(t) {
		if a.Cache() != nil {
			logger.WarnContext(ctx, "AG-UI: the response cache is disabled because toolsets read request headers", "agent", a.Name())
		}
	}
}

// teamAgents returns the agents of t and every agent they link to.
func teamAgents(t *team.Team) []*agent.Agent {
	var queue, all []*agent.Agent
	for _, name := range t.AgentNames() {
		if a, err := t.Agent(name); err == nil {
			queue = append(queue, a)
		}
	}
	seen := make(map[*agent.Agent]bool)
	for len(queue) > 0 {
		a := queue[0]
		queue = queue[1:]
		if a == nil || seen[a] {
			continue
		}
		seen[a] = true
		all = append(all, a)
		queue = append(queue, a.SubAgents()...)
		queue = append(queue, a.Handoffs()...)
		queue = append(queue, a.ForceHandoff())
	}
	return all
}

// corsHeaders are the headers allowed origins may send: the protocol's and
// the ones toolsets forward.
func corsHeaders(forwarded []string) []string {
	set := map[string]bool{"Authorization": true, "Content-Type": true, "Accept": true}
	for _, h := range forwarded {
		set[h] = true
	}
	return slices.Sorted(maps.Keys(set))
}
