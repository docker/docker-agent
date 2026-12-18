package root

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/docker/docker-agent/pkg/agui"
	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/httpsec"
	"github.com/docker/docker-agent/pkg/servesafety"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/telemetry"
)

type aguiFlags struct {
	agentName      string
	listenAddr     string
	sessionDB      string
	safety         string
	authToken      string
	corsOrigin     string
	insecureNoAuth bool
	toolApproval   bool
	elicitation    bool
	sharedState    bool
	maxRequestSize int64
	runConfig      config.RuntimeConfig
}

func newAGUICmd() *cobra.Command {
	var flags aguiFlags

	cmd := &cobra.Command{
		Use:   "ag-ui <agent-file>|<registry-ref>",
		Short: "Start an agent as an AG-UI server",
		Long: `Start an HTTP server that exposes the agent through the AG-UI protocol:
POST a RunAgentInput to /ag-ui and the run is streamed back as AG-UI events
over Server-Sent Events, for any AG-UI client SDK to consume.`,
		Example: `  docker-agent serve ag-ui ./agent.yaml
  docker-agent serve ag-ui ./team.yaml --agent reviewer
  docker-agent serve ag-ui myorg/agent:tag --listen 127.0.0.1:9090`,
		Args: cobra.ExactArgs(1),
		RunE: flags.runAGUICommand,
	}

	cmd.Flags().StringVarP(&flags.agentName, "agent", "a", "", "Name of the agent to run (defaults to the team's first agent)")
	cmd.Flags().StringVarP(&flags.listenAddr, "listen", "l", "127.0.0.1:8084", "Address to listen on")
	cmd.Flags().StringVarP(&flags.sessionDB, "session-db", "s", "", "Path to the session database (default: <data-dir>/session.db)")
	cmd.Flags().StringVar(&flags.safety, "safety", "", "Tool safety policy (strict, balanced, restricted, autonomous)")
	cmd.Flags().StringVar(&flags.authToken, "auth-token", "", "Bearer token required for all AG-UI requests")
	cmd.Flags().StringVar(&flags.corsOrigin, "cors-origin", "", "Allowed browser origin(s), comma-separated; empty disables CORS")
	cmd.Flags().BoolVar(&flags.insecureNoAuth, "insecure-no-auth", false, "Allow unauthenticated non-loopback binding (insecure)")
	cmd.Flags().BoolVar(&flags.toolApproval, "tool-approval", false, "Let clients approve or reject tool calls through AG-UI interrupts (default: deny)")
	cmd.Flags().BoolVar(&flags.elicitation, "elicitation", false, "Let clients answer the agent's MCP elicitations through AG-UI interrupts (default: decline)")
	cmd.Flags().BoolVar(&flags.sharedState, "shared-state", false, "Give the agent the client's shared state, and tools to change it (default: the state is ignored)")
	cmd.Flags().Int64Var(&flags.maxRequestSize, "max-request-size", 32<<20, "Maximum request body size in bytes; larger requests are rejected with HTTP 413")
	addRuntimeConfigFlags(cmd, &flags.runConfig)

	return cmd
}

func (f *aguiFlags) runAGUICommand(cmd *cobra.Command, args []string) (commandErr error) {
	ctx := cmd.Context()
	telemetry.TrackCommand(ctx, "serve", append([]string{"ag-ui"}, args...))
	defer func() { // do not inline this defer so that commandErr is not resolved early
		telemetry.TrackCommandError(ctx, "serve", append([]string{"ag-ui"}, args...), commandErr)
	}()

	if err := validateSafetyFlag(f.safety); err != nil {
		return err
	}
	if f.maxRequestSize <= 0 {
		return errors.New("--max-request-size must be positive")
	}
	if f.corsOrigin != "" {
		if _, err := httpsec.ParseOrigins(f.corsOrigin); err != nil {
			return fmt.Errorf("invalid --cors-origin: %w", err)
		}
	}
	if !isLoopbackListenAddr(f.listenAddr) && f.authToken == "" && !f.insecureNoAuth {
		return errors.New("non-loopback AG-UI listeners require --auth-token or --insecure-no-auth")
	}

	out := cli.NewPrinter(cmd.OutOrStdout())

	ln, cleanup, err := newListener(ctx, f.listenAddr)
	if err != nil {
		return err
	}
	defer cleanup()

	out.Println("Listening on", ln.Addr().String())
	out.Println("AG-UI endpoint: http://" + ln.Addr().String() + agui.Path)
	return agui.Run(ctx, args[0], f.agentName, sessionDBPath(f.sessionDB), &f.runConfig, ln, agui.RunOptions{
		CLISafety:       session.SafetyPolicy(f.safety),
		AuthToken:       f.authToken,
		CORSOrigin:      f.corsOrigin,
		ToolApproval:    f.toolApproval,
		Elicitation:     f.elicitation,
		MaxRequestBytes: f.maxRequestSize,
		SharedState:     f.sharedState,
		OnSafetyPolicy:  reportAGUISafety(out, f.toolApproval, f.sharedState),
	})
}

func reportAGUISafety(out *cli.Printer, toolApproval, sharedState bool) func(servesafety.Resolved) {
	return func(resolved servesafety.Resolved) {
		out.Printf("Tool safety policy: %s (source: %s)\n", resolved.Policy, resolved.Source)
		if toolApproval {
			if warning := toolApprovalWarning(resolved.Policy); warning != "" {
				out.Println(warning)
			}
		}
		// Strict asks about every call, read-only ones included.
		if sharedState && !toolApproval && resolved.Policy == session.SafetyPolicyStrict {
			out.Println("Warning: --shared-state has no effect with the strict safety policy without --tool-approval: every state change asks for approval, and is denied. Add --tool-approval, or use --safety balanced.")
		}
	}
}

// toolApprovalWarning explains why --tool-approval raises no interrupt under
// a policy that never asks.
func toolApprovalWarning(policy session.SafetyPolicy) string {
	switch policy {
	case session.SafetyPolicyRestricted:
		return "Warning: --tool-approval has no effect with the restricted safety policy: calls that need approval are denied, not interrupted. Use --safety balanced or strict."
	case session.SafetyPolicyAutonomous:
		return "Warning: --tool-approval has no effect with the autonomous safety policy: every call runs without approval. Use --safety balanced or strict."
	}
	return ""
}
