// Package agents serves the agents of a team as the backend of an AHP host:
// each agent is an agent provider, each chat a conversation with it.
package agents

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"go.opentelemetry.io/otel"

	"github.com/docker/docker-agent/pkg/ahphost/chats"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/modelsdev/embedded"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/servesafety"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/teamloader"
	loaderdefaults "github.com/docker/docker-agent/pkg/teamloader/defaults"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/version"
)

// Options are what New serves.
type Options struct {
	Source    config.Source
	RunConfig *config.RuntimeConfig
	// AgentName limits the backend to one agent of the team.
	AgentName string
	CLISafety session.SafetyPolicy
	// OnSafety, if set, learns the safety policy each agent's sessions get at most.
	OnSafety func(name string, resolved servesafety.Resolved)
}

// Backend serves the agents of a team. Each conversation loads a team of
// its own, in its working directory, so its agents' models and toolsets
// are its alone.
type Backend struct {
	source    config.Source
	runConfig *config.RuntimeConfig
	agents    []ahptypes.AgentInfo
	safety    map[string]servesafety.Resolved
	// loading serializes loads: a source's content and its encrypted
	// config must come from the same read.
	loading sync.Mutex
}

// New describes the team's agents from a load in workingDir.
func New(ctx context.Context, workingDir string, opts Options) (*Backend, error) {
	b := &Backend{source: opts.Source, runConfig: cmp.Or(opts.RunConfig, &config.RuntimeConfig{}), safety: make(map[string]servesafety.Resolved)}
	loaded, err := b.load(ctx, workingDir)
	if err != nil {
		return nil, fmt.Errorf("failed to load agents: %w", err)
	}
	defer stopToolSets(ctx, loaded.Team)

	t := loaded.Team
	names := t.AgentNames()
	if opts.AgentName != "" {
		a, err := t.Agent(opts.AgentName)
		if err != nil {
			return nil, err
		}
		names = []string{a.Name()}
	} else if a, err := t.DefaultAgent(); err == nil {
		// The default agent is the default provider: list it first.
		names = append([]string{a.Name()}, slices.DeleteFunc(slices.Clone(names), func(n string) bool { return n == a.Name() })...)
	}
	for _, name := range names {
		a, err := t.Agent(name)
		if err != nil {
			return nil, err
		}
		resolved, err := servesafety.Resolve(opts.CLISafety, string(a.Safety()), string(t.RuntimeSafety()))
		if err != nil {
			return nil, fmt.Errorf("resolve serve safety policy of agent %s: %w", name, err)
		}
		if opts.OnSafety != nil {
			opts.OnSafety(name, resolved)
		}
		b.safety[name] = resolved
		info := agentInfo(name, a.Description())
		info.Models = configuredModels(name, loaded.Models)
		b.agents = append(b.agents, info)
	}
	if len(b.agents) == 0 {
		return nil, errors.New("the team has no agents")
	}
	return b, nil
}

func (b *Backend) load(ctx context.Context, workingDir string) (*teamloader.LoadResult, error) {
	b.loading.Lock()
	defer b.loading.Unlock()
	opts := append(loaderdefaults.Opts(), teamloader.WithWorkingDir(workingDir))
	return teamloader.LoadWithConfig(ctx, b.source, b.runConfig, opts...)
}

// stopToolSets stops a team's tool sets, even once ctx is cancelled.
func stopToolSets(ctx context.Context, t *team.Team) {
	if err := t.StopToolSets(context.WithoutCancel(ctx)); err != nil {
		slog.WarnContext(ctx, "Failed to stop an AHP conversation's tool sets", "error", err)
	}
}

// configuredModels lists the models of the configuration, which agents may
// switch to. IDs are the configuration's model names.
func configuredModels(provider string, models map[string]latest.ModelConfig) []ahptypes.SessionModelInfo {
	out := []ahptypes.SessionModelInfo{}
	for _, name := range slices.Sorted(maps.Keys(models)) {
		cfg := models[name]
		info := ahptypes.SessionModelInfo{Id: name, Provider: provider, Name: cmp.Or(cfg.DisplayOrModel(), name)}
		if cfg.Provider != "" {
			info.Vendor = new(cfg.Provider)
		}
		out = append(out, info)
	}
	return out
}

func agentInfo(name, description string) ahptypes.AgentInfo {
	return ahptypes.AgentInfo{Provider: name, DisplayName: name, Description: description, Models: []ahptypes.SessionModelInfo{}}
}

func (b *Backend) Agents() []ahptypes.AgentInfo { return slices.Clone(b.agents) }

func (b *Backend) DefaultProvider() string { return b.agents[0].Provider }

func (b *Backend) Safety(provider string) session.SafetyPolicy { return b.safety[provider].Policy }

func (b *Backend) NewChat(ctx context.Context, provider, workingDir string) (chats.Conversation, error) {
	loaded, err := b.load(ctx, workingDir)
	if err != nil {
		return nil, fmt.Errorf("load agents: %w", err)
	}
	a, err := loaded.Team.Agent(provider)
	if err != nil {
		stopToolSets(ctx, loaded.Team)
		return nil, err
	}
	sess := session.New(
		session.WithMaxIterations(a.MaxIterations()),
		session.WithMaxConsecutiveToolCalls(a.MaxConsecutiveToolCalls()),
		session.WithMaxOldToolCallTokens(a.MaxOldToolCallTokens()),
		session.WithMaxToolResultTokens(a.MaxToolResultTokens()),
		session.WithSafetyPolicy(b.safety[provider].Policy),
		session.WithWorkingDir(workingDir),
	)
	return b.chatOn(ctx, loaded, provider, workingDir, sess)
}

// branch starts a conversation, on a team of its own, with a copy of a history.
func (b *Backend) branch(ctx context.Context, provider, workingDir string, sess *session.Session) (*teamChat, error) {
	loaded, err := b.load(ctx, workingDir)
	if err != nil {
		return nil, fmt.Errorf("load agents: %w", err)
	}
	return b.chatOn(ctx, loaded, provider, workingDir, sess)
}

// chatOn starts an agent runtime on a conversation history. The
// conversation owns the loaded team, and stops it when it closes.
func (b *Backend) chatOn(ctx context.Context, loaded *teamloader.LoadResult, provider, workingDir string, sess *session.Session) (*teamChat, error) {
	switcher := &modelcatalog.Config{
		Models: loaded.Models, Providers: loaded.Providers, ProviderRegistry: loaded.ProviderRegistry,
		AgentDefaultModels: loaded.AgentDefaultModels, ModelsGateway: b.runConfig.ModelsGateway,
		EncryptedConfig: loaded.EncryptedConfig, EnvProvider: b.runConfig.EnvProvider(),
	}
	if store, err := b.runConfig.ModelsDevStore(); err == nil {
		switcher.ModelsStore = store
	}
	rt, err := runtime.New(ctx, loaded.Team,
		runtime.WithCurrentAgent(provider),
		runtime.WithProviderRegistry(loaded.ProviderRegistry),
		runtime.WithModelSwitcherConfig(switcher),
		runtime.WithModelsDevFallback(embedded.Snapshot),
		runtime.WithWorkingDir(workingDir),
		// Background agents' questions are declined: no turn shows them.
		runtime.WithForegroundElicitationOnly(),
		// Same tracer scope as the CLI, or runtime spans are no-ops.
		runtime.WithTracer(otel.Tracer(version.AppName)),
	)
	if err != nil {
		stopToolSets(ctx, loaded.Team)
		return nil, fmt.Errorf("create runtime: %w", err)
	}
	// Not carried over by a branch: set on every history.
	clients := &clientTools{}
	sess.ExtraToolSets = []tools.ToolSet{clients}
	sess.NonInteractive = true
	// Calls the policy asks about wait for chat/toolCallConfirmed.
	sess.ToolApproval = true
	return &teamChat{backend: b, team: loaded.Team, provider: provider, workingDir: workingDir, rt: rt, sess: sess, clients: clients}, nil
}

// clientTools is the toolset of a chat's agent made of the tools its
// session's active clients declare. The set changes as clients come and go.
type clientTools struct {
	mu    sync.Mutex
	tools []tools.Tool
}

func (c *clientTools) Tools(context.Context) ([]tools.Tool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tools, nil
}

func (c *clientTools) set(list []tools.Tool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tools = list
}
