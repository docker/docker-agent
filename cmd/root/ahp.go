package root

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/docker/docker-agent/pkg/ahphost"
	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/servesafety"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/telemetry"
)

type ahpFlags struct {
	agentName      string
	listenAddr     string
	safety         string
	authToken      string
	insecureNoAuth bool
	runConfig      config.RuntimeConfig
}

func newAHPCmd() *cobra.Command {
	var flags ahpFlags

	cmd := &cobra.Command{
		Use:   "ahp <agent-file>|<registry-ref>",
		Short: "Start an agent as an AHP (Agent Host Protocol) server",
		Long: `Start a WebSocket server that exposes the agents through the Agent Host
Protocol. Each agent of the team is an agent provider; clients create
sessions and chats, stream turns, and approve tool calls, with state
synchronized across every connected client.`,
		Example: `  docker-agent serve ahp ./agent.yaml
  docker-agent serve ahp ./team.yaml --agent reviewer
  docker-agent serve ahp myorg/agent:tag --listen 127.0.0.1:9090 --safety balanced`,
		Args: cobra.ExactArgs(1),
		RunE: flags.runAHPCommand,
	}

	cmd.Flags().StringVarP(&flags.agentName, "agent", "a", "", "Name of the agent to serve (all agents if not specified)")
	cmd.Flags().StringVarP(&flags.listenAddr, "listen", "l", "127.0.0.1:8085", "Address to listen on")
	cmd.Flags().StringVar(&flags.safety, "safety", "", "Tool safety policy (strict, balanced, restricted, autonomous)")
	cmd.Flags().StringVar(&flags.authToken, "auth-token", "", "Bearer token required to open a connection")
	cmd.Flags().BoolVar(&flags.insecureNoAuth, "insecure-no-auth", false, "Allow unauthenticated non-loopback binding (insecure)")
	addRuntimeConfigFlags(cmd, &flags.runConfig)

	return cmd
}

func (f *ahpFlags) runAHPCommand(cmd *cobra.Command, args []string) (commandErr error) {
	ctx := cmd.Context()
	telemetry.TrackCommand(ctx, "serve", append([]string{"ahp"}, args...))
	defer func() { // do not inline this defer so that commandErr is not resolved early
		telemetry.TrackCommandError(ctx, "serve", append([]string{"ahp"}, args...), commandErr)
	}()

	if err := validateSafetyFlag(f.safety); err != nil {
		return err
	}
	if !isLoopbackListenAddr(f.listenAddr) && f.authToken == "" && !f.insecureNoAuth {
		return errors.New("non-loopback AHP listeners require --auth-token or --insecure-no-auth")
	}

	out := cli.NewPrinter(cmd.OutOrStdout())

	ln, cleanup, err := newListener(ctx, f.listenAddr)
	if err != nil {
		return err
	}
	defer cleanup()

	out.Println("Listening on", ln.Addr().String())
	out.Println("AHP endpoint: ws://" + ln.Addr().String())
	return ahphost.Run(ctx, args[0], ahphost.Options{
		AgentName: f.agentName,
		RunConfig: &f.runConfig,
		CLISafety: session.SafetyPolicy(f.safety),
		AuthToken: f.authToken,
		OnSafetyPolicy: func(agent string, resolved servesafety.Resolved) {
			out.Printf("Tool safety policy of %s: %s (source: %s)\n", agent, resolved.Policy, resolved.Source)
		},
	}, ln)
}
