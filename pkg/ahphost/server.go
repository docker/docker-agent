// Package ahphost serves a team's agents over the Agent Host Protocol
// (https://microsoft.github.io/agent-host-protocol/). The protocol engine
// runs the capabilities this package assembles: sessions and chats, files,
// terminals, workspace trust and telemetry.
package ahphost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/agents"
	"github.com/docker/docker-agent/pkg/ahphost/chats"
	"github.com/docker/docker-agent/pkg/ahphost/files"
	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
	"github.com/docker/docker-agent/pkg/ahphost/telemetry"
	"github.com/docker/docker-agent/pkg/ahphost/terminals"
	"github.com/docker/docker-agent/pkg/ahphost/trust"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/sources"
	"github.com/docker/docker-agent/pkg/httpsec"
	"github.com/docker/docker-agent/pkg/servesafety"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/version"
)

// telemetryInterval is how often telemetry batches reach subscribers.
const telemetryInterval = 2 * time.Second

type Options struct {
	// AgentName limits the host to one agent of the team.
	AgentName      string
	RunConfig      *config.RuntimeConfig
	CLISafety      session.SafetyPolicy
	OnSafetyPolicy func(agent string, resolved servesafety.Resolved)
	// AuthToken is the bearer token the WebSocket upgrade must carry.
	AuthToken string
}

// feature is a capability of the host: the commands and actions it serves.
type feature interface {
	Register(s *protocol.Server)
}

// newServer assembles the host's capabilities around a backend's agents.
func newServer(backend chats.Backend, workingDir string) *protocol.Server {
	s := protocol.NewServer(&ahptypes.Implementation{Name: version.AppName, Version: new(version.Version)})
	hub := s.Hub()
	folders := trust.New(hub)
	sessions := chats.New(hub, backend, workingDir, folders)
	for _, f := range []feature{
		folders,
		sessions,
		files.New(hub, folders),
		terminals.New(hub, workingDir, folders, sessions),
	} {
		f.Register(s)
	}
	s.OnInitialize(func(r *ahptypes.InitializeResult) {
		r.Environment = &ahptypes.HostEnvironment{PathStyle: new(wire.PathStyle())}
	})
	return s
}

func Run(ctx context.Context, agentFilename string, options Options, ln net.Listener) error {
	slog.DebugContext(ctx, "Starting AHP server", "source", agentFilename, "addr", ln.Addr().String())

	agentSource, err := sources.Resolve(agentFilename, nil)
	if err != nil {
		return err
	}
	var configuredWd string
	if options.RunConfig != nil {
		configuredWd = options.RunConfig.WorkingDir
	}
	workingDir, err := session.CaptureLocalWorkingDir(configuredWd)
	if err != nil {
		return err
	}
	backend, err := agents.New(ctx, workingDir, agents.Options{
		Source: agentSource, RunConfig: options.RunConfig, AgentName: options.AgentName,
		CLISafety: options.CLISafety, OnSafety: options.OnSafetyPolicy,
	})
	if err != nil {
		return err
	}

	s := newServer(backend, workingDir)
	defer s.Close(context.WithoutCancel(ctx))
	relay, err := telemetry.Start(ctx, s.Hub(), telemetryInterval)
	if err != nil {
		return fmt.Errorf("start telemetry relay: %w", err)
	}
	relay.Register(s)
	return serve(ctx, &http.Server{Handler: handler(ctx, s, options.AuthToken, ln.Addr()), ReadHeaderTimeout: 30 * time.Second}, ln)
}

// handler serves AHP connections behind the host's authentication.
func handler(ctx context.Context, s *protocol.Server, authToken string, addr net.Addr) http.Handler {
	h := s.Handler(ctx)
	if authToken != "" {
		h = httpsec.BearerAuth(authToken)(h)
	}
	// Without a token, only the Host check stops a DNS-rebinding page.
	if tcp, ok := addr.(*net.TCPAddr); ok && tcp.IP.IsLoopback() && authToken == "" {
		h = httpsec.LoopbackHost(h)
	}
	return h
}

func serve(ctx context.Context, httpServer *http.Server, ln net.Listener) error {
	stop := context.AfterFunc(ctx, func() { _ = httpServer.Close() })
	defer stop()
	err := httpServer.Serve(ln)
	if err != nil && !errors.Is(err, http.ErrServerClosed) && ctx.Err() == nil {
		return err
	}
	return nil
}
