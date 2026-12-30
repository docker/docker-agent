package root

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/app"
	boardtui "github.com/docker/docker-agent/pkg/board/tui"
	"github.com/docker/docker-agent/pkg/bootstrap"
	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/config"
	latestcfg "github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/hooks/builtins"
	"github.com/docker/docker-agent/pkg/input"
	"github.com/docker/docker-agent/pkg/leantui"
	"github.com/docker/docker-agent/pkg/model/provider/dmr"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/permissions"
	"github.com/docker/docker-agent/pkg/profiling"
	"github.com/docker/docker-agent/pkg/runregistry"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/sandbox"
	"github.com/docker/docker-agent/pkg/server"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/teamloader"
	loaderdefaults "github.com/docker/docker-agent/pkg/teamloader/defaults"
	"github.com/docker/docker-agent/pkg/telemetry"
	"github.com/docker/docker-agent/pkg/tour"
	"github.com/docker/docker-agent/pkg/tui"
	tuiimage "github.com/docker/docker-agent/pkg/tui/image"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/userconfig"
	"github.com/docker/docker-agent/pkg/worktree"
)

// worktreeAutoName is the value stored when --worktree is given without an
// explicit name (cobra's NoOptDefVal). It also doubles as the reserved name a
// user can pass explicitly (--worktree=auto) to request a generated name; with
// cobra's optional-value flags the two are indistinguishable by design.
const worktreeAutoName = "auto"

var projectDefaultAgentFiles = []string{"docker-agent.yaml", "docker-agent.yml", "docker-agent.hcl"}

type runExecFlags struct {
	agentName   string
	autoApprove bool
	safety      string
	// safetyChanged / yoloChanged record whether --safety / --yolo were
	// explicitly passed on the command line. Explicit flags are the only
	// safety sources allowed to override a resumed session's stored mode;
	// alias options and user settings are defaults that never do.
	safetyChanged bool
	yoloChanged   bool
	// defaultSafety is the user-owned safety default resolved from alias
	// options and user settings (alias wins; within each scope safety wins
	// over the legacy yolo/YOLO flag). Never populated from CLI flags or
	// author YAML.
	defaultSafety session.SafetyPolicy
	// workingDirChanged records whether a non-empty --working-dir was
	// explicitly passed on the command line. Captured before worktree and
	// resume handling mutate runConfig.WorkingDir; only an explicit flag
	// makes generic new-session actions in the TUI reuse the initial
	// session's directory instead of opening the picker.
	workingDirChanged bool
	attachmentPath    string
	remoteAddress     string
	remoteAuthToken   string
	modelOverrides    []string
	effortOverrides   []string
	promptFiles       []string
	dryRun            bool
	runConfig         config.RuntimeConfig
	sessionDB         string
	sessionID         string
	recordPath        string
	fakeResponses     string
	fakeStreamDelay   int
	exitAfterResponse bool
	cpuProfile        string
	memProfile        string
	forceTUI          bool
	tour              bool
	interactiveLogin  bool
	sandbox           bool
	sandboxTemplate   string
	sandboxOptions    sandbox.Options
	noKit             bool
	agentPickerSpec   string
	worktree          bool
	worktreeName      string
	worktreePR        string
	worktreeBase      string
	sessionReadOnly   bool
	resumeInstanceID  string

	// Exec only
	exec          bool
	hideToolCalls bool
	outputJSON    bool
	last          bool
	diagnostics   *cli.Printer

	// Run only
	hideToolResults bool
	lean            bool
	leanChanged     bool
	appName         string
	sidebar         bool
	listenAddr      string
	// sessionWorkingDirRoot confines the working_dir of sessions created
	// through the --listen control plane; empty means unrestricted (see
	// server.WithSessionWorkingDirRoot).
	sessionWorkingDirRoot string
	onEventSpecs          []string
	disabledCommands      []string
	theme                 string

	// globalPermissions holds the user-level global permission checker built
	// from user config settings. Nil when no global permissions are configured.
	globalPermissions *permissions.Checker
	snapshotsEnabled  bool

	// snapshotController is the [builtins.SnapshotController] for the
	// initial App: it is wired into the initial runtime as an
	// auto-injector and into the App via app.WithSnapshotController so
	// /undo, /snapshots, /reset drive the same instance that captures
	// the checkpoints. Sub-runtimes created by [createSessionSpawner]
	// build their own controller (and registry) so each spawned
	// session has independent snapshot state; that controller is local
	// to the spawner closure and never reaches this field.
	snapshotController builtins.SnapshotController

	// listenSM is the SessionManager behind the --listen control plane, set
	// by startSessionCoordinator. When present, sessions spawned later (TUI
	// tabs) attach to it instead of a private manager, so control-plane
	// clients can observe and drive every tab of the run — not just the
	// initial session. Nil when --listen is off.
	listenSM *server.SessionManager

	// runRegistry writes the --listen discovery record. Nil means the
	// process-wide runregistry.Default(); tests inject a temp-dir registry so
	// they never advertise a fake live run in (or leave a stale record in) the
	// user's real registry.
	runRegistry *runregistry.Registry
}

// discoveryRegistry returns the registry used for --listen discovery records.
func (f *runExecFlags) discoveryRegistry() *runregistry.Registry {
	if f.runRegistry != nil {
		return f.runRegistry
	}
	return runregistry.Default()
}

type runCmdOption func(*runExecFlags)

func newRunCmd(opts ...runCmdOption) *cobra.Command {
	var flags runExecFlags

	cmd := &cobra.Command{
		Use:   "run [<agent-file>|<registry-ref>] [message]...",
		Short: "Run an agent",
		Long:  "Run an agent with the specified configuration and prompt",
		Example: `  docker-agent run ./agent.yaml
  docker-agent run ./team.yaml --agent root
  docker-agent run # project config or built-in default agent
  docker-agent run default # built-in coding agent
  docker-agent run minimal # small general-purpose configuration
  docker-agent run ./echo.yaml "INSTRUCTIONS"
  docker-agent run ./echo.yaml "First question" "Follow-up question"
  echo "INSTRUCTIONS" | docker-agent run ./echo.yaml -
  docker-agent run ./agent.yaml --record  # Records session + generates a TUI e2e test`,
		GroupID:           "core",
		ValidArgsFunction: completeRunExec,
		Args:              cobra.ArbitraryArgs,
		RunE:              flags.runRunCommand,
	}

	addRunOrExecFlags(cmd, &flags)
	addRuntimeConfigFlags(cmd, &flags.runConfig)

	for _, opt := range opts {
		opt(&flags)
	}

	return cmd
}

func addRunOrExecFlags(cmd *cobra.Command, flags *runExecFlags) {
	cmd.PersistentFlags().StringVarP(&flags.agentName, "agent", "a", "", "Name of the agent to run (defaults to the team's first agent)")
	cmd.PersistentFlags().BoolVar(&flags.autoApprove, "yolo", false, "Automatically approve all tool calls without prompting (same as --safety autonomous)")
	cmd.PersistentFlags().StringVar(&flags.safety, "safety", "", "Safety mode for tool approval: strict (ask for everything), balanced (auto-approve safe calls), restricted (auto-approve safe calls, deny the rest — for unattended runs), or autonomous (approve everything)")
	cmd.PersistentFlags().BoolVar(&flags.hideToolResults, "hide-tool-results", false, "Hide tool call results")
	cmd.PersistentFlags().StringVar(&flags.attachmentPath, "attach", "", "Attach an image file to the message")
	cmd.PersistentFlags().StringArrayVar(&flags.promptFiles, "prompt-file", nil, "Append file contents to the prompt (repeatable)")
	cmd.PersistentFlags().StringArrayVar(&flags.modelOverrides, "model", nil, "Override agent model: [agent=]provider/model (repeatable)")
	cmd.PersistentFlags().StringArrayVar(&flags.effortOverrides, "effort", nil, "Override agent thinking effort: [agent=]<level> (repeatable)")
	_ = cmd.RegisterFlagCompletionFunc("effort", completeEffort)
	cmd.PersistentFlags().BoolVar(&flags.dryRun, "dry-run", false, "Initialize the agent without executing anything")
	cmd.PersistentFlags().StringVar(&flags.remoteAddress, "remote", "", "Use remote runtime with specified address")
	cmd.PersistentFlags().StringVar(&flags.remoteAuthToken, "remote-auth-token", "", "Bearer token for --remote (defaults to DOCKER_AGENT_REMOTE_AUTH_TOKEN)")
	cmd.PersistentFlags().StringVarP(&flags.sessionDB, "session-db", "s", "", "Path to the session database (default: <data-dir>/session.db)")
	cmd.PersistentFlags().StringVar(&flags.sessionID, "session", "", "Continue from a previous session by ID or relative offset (e.g., -1 for last session). An explicit ID that does not exist yet is created with that ID.")
	cmd.PersistentFlags().StringVar(&flags.resumeInstanceID, "resume-instance", "", "Resume a previously reported interactive terminal instance by ID")
	cmd.PersistentFlags().StringVar(&flags.fakeResponses, "fake", "", "Replay AI responses from cassette file (for testing)")
	cmd.PersistentFlags().IntVar(&flags.fakeStreamDelay, "fake-stream", 0, "Simulate streaming with delay in ms between chunks (default 15ms if no value given)")
	cmd.Flag("fake-stream").NoOptDefVal = "15" // --fake-stream without value uses 15ms
	cmd.PersistentFlags().StringVar(&flags.recordPath, "record", "", "Record AI API interactions to cassette file and generate a TUI e2e test from the session (auto-generates filename if empty)")
	cmd.PersistentFlags().Lookup("record").NoOptDefVal = "true"
	cmd.PersistentFlags().BoolVar(&flags.exitAfterResponse, "exit-after-response", false, "Exit TUI after first assistant response completes")
	_ = cmd.PersistentFlags().MarkHidden("exit-after-response")
	cmd.PersistentFlags().StringVar(&flags.listenAddr, "listen", "", "Expose this run's control plane on the given address (e.g. 127.0.0.1:0)")
	_ = cmd.PersistentFlags().MarkHidden("listen")
	cmd.PersistentFlags().StringVar(&flags.sessionWorkingDirRoot, "session-workingdir-root", "", "Restrict the working_dir of sessions created via the --listen control plane to this directory and its descendants (empty = no restriction)")
	_ = cmd.PersistentFlags().MarkHidden("session-workingdir-root")
	cmd.PersistentFlags().StringArrayVar(&flags.onEventSpecs, "on-event", nil, "Run shell command on event: --on-event <type>=<cmd> (or *=<cmd> for any). Repeatable.")
	cmd.PersistentFlags().StringVar(&flags.cpuProfile, "cpuprofile", "", "Write CPU profile to file")
	_ = cmd.PersistentFlags().MarkHidden("cpuprofile")
	cmd.PersistentFlags().StringVar(&flags.memProfile, "memprofile", "", "Write memory profile to file")
	_ = cmd.PersistentFlags().MarkHidden("memprofile")
	cmd.PersistentFlags().BoolVar(&flags.forceTUI, "force-tui", false, "Force TUI mode even when not in a terminal")
	_ = cmd.PersistentFlags().MarkHidden("force-tui")
	cmd.PersistentFlags().BoolVar(&flags.tour, "tour", false, "Start the interactive getting-started tour in the TUI")
	_ = cmd.PersistentFlags().MarkHidden("tour")
	cmd.PersistentFlags().BoolVar(&flags.lean, "lean", false, "Use a simplified TUI with minimal chrome")
	cmd.PersistentFlags().StringVar(&flags.appName, "app-name", "", "Application name shown in the TUI in place of \"docker agent\"")
	cmd.PersistentFlags().StringSliceVar(&flags.disabledCommands, "disable-commands", nil, "Comma-separated list of slash commands to hide and disable in the TUI (e.g. /cost,/eval,/model)")
	cmd.PersistentFlags().BoolVar(&flags.sidebar, "sidebar", true, "Show the sidebar in the TUI (set --sidebar=false to hide it)")
	cmd.PersistentFlags().StringVar(&flags.theme, "theme", "", "Preselect a TUI theme by name, or \"auto\" to match the terminal's light/dark background (overrides the theme from user config; ignored outside the interactive TUI)")
	_ = cmd.RegisterFlagCompletionFunc("theme", completeTheme)
	cmd.PersistentFlags().BoolVar(&flags.sandbox, "sandbox", false, "Run the agent inside a Docker sandbox using sbx")
	cmd.PersistentFlags().StringVar(&flags.sandboxTemplate, "template", "docker/docker-agent-sbx-templates:latest", "Local sandbox OCI image, or cloud template name with --cloud")
	cmd.PersistentFlags().BoolVar(&flags.noKit, "no-kit", false, "Do not stage a docker-agent kit (skills, prompt files) when running in a sandbox")
	cmd.PersistentFlags().BoolVar(&flags.sandboxOptions.Cloud, "cloud", false, "Use a cloud sandbox (implies --sandbox; no host files or credentials are uploaded)")
	cmd.PersistentFlags().StringVar(&flags.sandboxOptions.Workload, "sandbox-kit", "", "Sandbox workload kit reference (directory, ZIP, git, or OCI; must provide docker-agent)")
	cmd.PersistentFlags().StringArrayVar(&flags.sandboxOptions.Kits, "kit", nil, "Additional sandbox mixin kit reference (repeatable)")
	cmd.PersistentFlags().StringArrayVar(&flags.sandboxOptions.KitArgs, "kit-arg", nil, "Sandbox kit argument KEY=VALUE (repeatable)")
	cmd.PersistentFlags().DurationVar(&flags.sandboxOptions.TTL, "sandbox-ttl", time.Hour, "Cloud sandbox time-to-live; stopped on expiry")
	cmd.MarkFlagsMutuallyExclusive("template", "sandbox-kit")
	cmd.PersistentFlags().StringVar(&flags.agentPickerSpec, "agent-picker", "", "Show a full-screen picker to choose an agent before launching. Optional comma-separated list of agent refs; \"defaults\" (or no value) offers the built-in agents plus any configs in ~/.agents")
	cmd.PersistentFlags().Lookup("agent-picker").NoOptDefVal = agentPickerDefaultsSpec
	cmd.PersistentFlags().StringVarP(&flags.worktreeName, "worktree", "w", "", "Run the agent in a fresh git worktree of the working directory (isolates changes from your checkout). Optionally name it: --worktree=my-name")
	cmd.PersistentFlags().Lookup("worktree").NoOptDefVal = worktreeAutoName
	cmd.PersistentFlags().StringVar(&flags.worktreePR, "worktree-pr", "", "Run the agent in a git worktree checked out on an existing GitHub pull request (number or URL). Continues the PR's branch; requires the GitHub CLI (gh).")
	cmd.PersistentFlags().StringVar(&flags.worktreeBase, "worktree-base", "", "Branch the --worktree from this ref instead of the current HEAD (e.g. main, origin/main). A remote-tracking ref is fetched first so the worktree starts from the latest remote state.")
	cmd.PersistentFlags().BoolVar(&flags.sessionReadOnly, "session-read-only", false, "Open the session in read-only mode (view conversation history but prevent new messages)")
	cmd.MarkFlagsMutuallyExclusive("fake", "record")
	cmd.MarkFlagsMutuallyExclusive("remote", "sandbox")
	cmd.MarkFlagsMutuallyExclusive("remote", "session-db")
	cmd.MarkFlagsMutuallyExclusive("remote", "session")
	cmd.MarkFlagsMutuallyExclusive("remote", "record")
	cmd.MarkFlagsMutuallyExclusive("remote", "fake")
	cmd.MarkFlagsMutuallyExclusive("remote", "effort")
	// A worktree is a local directory: it has no meaning for a remote runtime
	// and is not wired through the sandbox boundary.
	cmd.MarkFlagsMutuallyExclusive("remote", "worktree")
	cmd.MarkFlagsMutuallyExclusive("sandbox", "worktree")
	cmd.MarkFlagsMutuallyExclusive("remote", "worktree-pr")
	cmd.MarkFlagsMutuallyExclusive("sandbox", "worktree-pr")
	cmd.MarkFlagsMutuallyExclusive("worktree", "worktree-pr")
	// --worktree-base picks the start-point of the branch --worktree creates,
	// so it is meaningless for a PR worktree (which continues the PR's branch)
	// or a remote/sandbox run (which has no local worktree).
	cmd.MarkFlagsMutuallyExclusive("worktree-base", "worktree-pr")
	cmd.MarkFlagsMutuallyExclusive("remote", "worktree-base")
	cmd.MarkFlagsMutuallyExclusive("sandbox", "worktree-base")
	for _, flag := range []string{"remote", "worktree", "worktree-pr", "worktree-base"} {
		cmd.MarkFlagsMutuallyExclusive("cloud", flag)
	}

	// --exec only
	cmd.PersistentFlags().BoolVar(&flags.exec, "exec", false, "Execute without a TUI")
	cmd.PersistentFlags().BoolVar(&flags.hideToolCalls, "hide-tool-calls", false, "Hide the tool calls in the output")
	cmd.PersistentFlags().BoolVar(&flags.outputJSON, "json", false, "Output results in JSON format")
	cmd.PersistentFlags().BoolVar(&flags.last, "last", false, "Print only the final agent answer (requires --exec); with --json, emit a JSON value")
}

func (f *runExecFlags) runRunCommand(cmd *cobra.Command, args []string) (commandErr error) {
	ctx := cmd.Context()

	if f.exec {
		telemetry.TrackCommand(ctx, "exec", args)
		defer func() { // do not inline this defer so that commandErr is not resolved early
			telemetry.TrackCommandError(ctx, "exec", args, commandErr)
		}()
	} else {
		telemetry.TrackCommand(ctx, "run", args)
		defer func() { // do not inline this defer so that commandErr is not resolved early
			telemetry.TrackCommandError(ctx, "run", args, commandErr)
		}()
	}

	if f.remoteAuthToken != "" && f.remoteAddress == "" {
		return errors.New("--remote-auth-token requires --remote")
	}
	if f.last && !f.exec {
		return errors.New("--last requires --exec")
	}
	f.diagnostics = cli.NewPrinter(cmd.ErrOrStderr())
	if f.last {
		ctx = dmr.WithPullOutput(ctx, cmd.ErrOrStderr())
	}

	// Validate an explicit --theme value early so a typo fails fast with a
	// helpful message instead of silently falling back to the default theme
	// once the TUI starts.
	if f.theme != "" {
		if err := validateTheme(f.theme); err != nil {
			return err
		}
	}

	if err := validateSafetyFlag(f.safety); err != nil {
		return err
	}
	if err := config.ValidateEffortOverrides(f.effortOverrides); err != nil {
		return err
	}
	f.safetyChanged = cmd.Flags().Changed("safety")
	f.yoloChanged = cmd.Flags().Changed("yolo")
	// Captured here because runOrExec later overwrites runConfig.WorkingDir
	// for worktrees and resumed sessions.
	f.workingDirChanged = cmd.Flags().Changed("working-dir") && f.runConfig.WorkingDir != ""

	// A --session-workingdir-root that trims to empty (e.g. an unresolved
	// shell variable) must fail loudly instead of silently disabling the
	// containment the operator asked for.
	if err := validateSessionWorkingDirRoot(f.sessionWorkingDirRoot); err != nil {
		return err
	}

	useTUI := !f.exec && (f.forceTUI || isatty.IsTerminal(os.Stdout.Fd()))
	f.leanChanged = cmd.Flags().Changed("lean")

	if f.resumeInstanceID != "" {
		if err := f.validateResumeInstanceInvocation(cmd, args, useTUI); err != nil {
			return err
		}
		return f.runResumeInstance(ctx, dataDirExplicitlyConfigured(cmd))
	}

	// When --agent-picker is set, show a full-screen picker up front and use
	// the chosen ref as the agent to run. Resolving it here (before sandbox
	// and alias resolution) means the selected agent's own sandbox/alias
	// defaults are honoured exactly as if it had been passed positionally.
	// The picker is interactive, so it requires a TUI.
	if cmd.Flags().Changed("agent-picker") {
		if !useTUI {
			return errors.New("--agent-picker requires an interactive terminal and cannot be used with --exec")
		}
		refs := parseAgentPickerRefs(f.agentPickerSpec)
		applyTheme(f.theme)
		// Seed the picker's "Lean Mode" checkbox with the lean state the run
		// would otherwise use (--lean, or the user-config default applied in
		// applyUserSettings) so the checkbox never lies about the run mode.
		initialLean := f.lean || (!f.leanChanged && userconfig.Get().Lean && !f.tour)
		chosen, lean, err := selectAgentRef(ctx, refs, f.runConfig.EnvProvider(), initialLean, f.runConfig.Flavors)
		if err != nil {
			if errors.Is(err, errAgentPickerCancelled) {
				cli.NewPrinter(cmd.OutOrStdout()).Println("Agent selection cancelled.")
				return nil
			}
			if errors.Is(err, errAgentPickerStartBoard) {
				// Intentionally tracked in addition to the "run" event above:
				// the user asked for a run but ended up on the board.
				telemetry.TrackCommand(ctx, "board", nil)
				return boardtui.Run(ctx)
			}
			return err
		}
		// The checkbox is the user's explicit choice: it wins over both the
		// --lean flag and the user-config lean default.
		f.lean = lean
		f.leanChanged = true
		// With --agent-picker the agent comes from the picker, so any
		// positional args are messages. Prepend the chosen ref so the rest
		// of the pipeline (which expects args[0] to be the agent) is happy.
		args = prependAgentRef(chosen, args)
	}

	var discoveredProjectConfig bool
	if !f.sandboxOptions.Cloud {
		args, discoveredProjectConfig = f.discoverRunAgentArgs(args)
	}

	// Resolve alias / runtime-declared sandbox opt-in before dispatch.
	// An explicit --sandbox=<bool> on the CLI always wins, so we only
	// consult the lower-priority sources when the flag wasn't set.
	if !cmd.Flags().Changed("sandbox") && !f.sandboxOptions.Cloud {
		f.sandbox, _ = resolveSandboxDefault(ctx, firstArg(args), f.sandbox, f.runConfig.Flavors)
	}

	out := cli.NewPrinter(cmd.OutOrStdout())
	if discoveredProjectConfig {
		if f.last {
			fmt.Fprintln(cmd.ErrOrStderr(), "Using project config: "+args[0])
		} else {
			out.Println("Using project config: " + args[0])
		}
	}

	if f.sandboxOptions.Cloud {
		if cmd.Flags().Changed("sandbox") && !f.sandbox {
			return errors.New("--cloud cannot be combined with --sandbox=false")
		}
		f.sandbox = true
	}
	if err := validateSandboxOptions(cmd, f.sandbox, f.sandboxOptions); err != nil {
		return err
	}
	if f.sandbox {
		if cmd.Flags().Changed("worktree") || cmd.Flags().Changed("worktree-pr") {
			return errors.New("--worktree/--worktree-pr cannot be combined with a sandboxed run")
		}
		if cmd.Flags().Changed("template") || (!f.sandboxOptions.Cloud && f.sandboxOptions.Workload == "") {
			f.sandboxOptions.Template = f.sandboxTemplate
		}
		return runInSandbox(ctx, cmd, args, &f.runConfig, f.noKit, f.sandboxOptions)
	}

	// --worktree was provided (with or without a value). The string flag lets
	// users name the worktree (--worktree=my-name); without a value cobra
	// stores the sentinel that triggers a random name.
	f.worktree = cmd.Flags().Changed("worktree")

	// --worktree-base only selects the start-point of the branch --worktree
	// creates; on its own it would silently do nothing, so reject it.
	if f.worktreeBase != "" && !f.worktree {
		return errors.New("--worktree-base requires --worktree")
	}

	// When an interactive run cannot find any usable model, offer the setup
	// wizard instead of leaving the user alone with the error.
	ctx = f.withProgramResume(ctx, cmd, args, useTUI)
	err := f.runOrExec(ctx, out, args, useTUI)
	return f.offerSetupOnNoModel(ctx, cmd, out, args, useTUI, err)
}

func (f *runExecFlags) runOrExec(ctx context.Context, out *cli.Printer, args []string, useTUI bool) error {
	statusOut := out
	if f.last {
		statusOut = f.diagnostics
		if statusOut == nil {
			statusOut = cli.NewPrinter(os.Stderr)
		}
	}
	slog.DebugContext(ctx, "Starting agent", "agent", f.agentName)

	// Start profiling if requested
	stopProfiling, err := profiling.Start(f.cpuProfile, f.memProfile)
	if err != nil {
		return err
	}
	defer func() {
		if err := stopProfiling(); err != nil {
			slog.ErrorContext(ctx, "Profiling cleanup failed", "error", err)
		}
	}()

	agentFileName := firstArg(args)

	// Load the user config once and fail loudly: falling back to defaults
	// here would silently drop the user's settings (safety, permissions,
	// hooks) and alias options, and an invalid settings/alias safety value
	// must surface as a clear validation error, not a quiet reset.
	userCfg, err := userconfig.Load()
	if err != nil {
		return fmt.Errorf("loading user config: %w", err)
	}

	// Apply global user settings first (lowest priority)
	// User settings only apply if the flag wasn't explicitly set by the user
	userSettings := userCfg.GetSettings()
	f.applyUserSettings(ctx, userSettings)
	f.runConfig.GlobalHooks = nil
	if programResumeFromContext(ctx) != nil {
		if globalHooks, hooksErr := resumeHooks(); hooksErr == nil {
			f.runConfig.GlobalHooks = globalHooks
		} else {
			// The ordinary run may continue, but must not advertise an unsafe resume.
			ctx = context.WithValue(ctx, resumeReporterKey{}, (*resumeReporter)(nil))
		}
	}
	if programResumeFromContext(ctx) == nil {
		f.runConfig.GlobalHooks = config.MergeHooks(userSettings.GlobalHooks(), config.LoadHookDropIns())
	}

	// Apply alias options if this is an alias reference
	// Alias options only apply if the flag wasn't explicitly set by the user
	if alias := aliasOptions(userCfg, agentFileName); alias != nil {
		f.applyAliasOptions(ctx, alias)
	}

	// Build global permissions checker from user config settings.
	if userSettings.Permissions != nil {
		f.globalPermissions = permissions.NewChecker(userSettings.Permissions)
	}

	// Start fake proxy if --fake is specified
	fakeCleanup, err := setupFakeProxy(ctx, f.fakeResponses, f.fakeStreamDelay, &f.runConfig)
	if err != nil {
		return err
	}
	defer func() {
		if err := fakeCleanup(); err != nil {
			slog.ErrorContext(ctx, "Failed to cleanup fake proxy", "error", err)
		}
	}()

	// Record AI API interactions to a cassette file if --record flag is specified.
	cassettePath, recordCleanup, err := setupRecordingProxy(ctx, f.recordPath, &f.runConfig)
	if err != nil {
		return err
	}
	if cassettePath != "" {
		defer func() {
			if err := recordCleanup(); err != nil {
				slog.ErrorContext(ctx, "Failed to cleanup recording proxy", "error", err)
			}
		}()
		statusOut.Println("Recording mode enabled, cassette: " + cassettePath)
	}

	f.interactiveLogin = f.canDeferChatGPTAuth(useTUI, args)

	b, err := f.selectBackend(agentFileName)
	if err != nil {
		return err
	}
	defer func() {
		if err := b.Close(); err != nil {
			slog.ErrorContext(ctx, "Failed to close backend", "error", err)
		}
	}()

	if f.dryRun {
		// A dry run initializes the team but runs nothing, so it never
		// creates a worktree.
		loadResult, err := b.LoadTeam(ctx, b.LoadTeamRequest())
		if err != nil {
			return err
		}
		if loadResult != nil {
			stopToolSets(ctx, loadResult.Team)
		}
		statusOut.Println("Dry run mode enabled. Agent initialized but will not execute.")
		return nil
	}

	// Create the worktree BEFORE loading the team. Toolsets capture the
	// working directory when they are built, so the worktree must already be
	// the working directory by then for every tool — the shell included — to
	// operate inside it rather than the user's checkout.
	//
	// The base directory is the process working directory, which already
	// reflects --working-dir: addGatewayFlags' PersistentPreRunE chdirs there
	// before the run. That is what lets --worktree and --working-dir compose —
	// --working-dir selects the repository the worktree is branched from.
	baseDir, _ := os.Getwd()

	// Resuming an existing session: reattach to its saved directory when it
	// still exists so the shell and every other tool operate inside it again,
	// without the caller re-passing --worktree. A session cannot move to a new
	// worktree: its history refers to files in its own directory, so reject
	// --worktree/--worktree-pr before any worktree creation even if the saved
	// directory is gone or empty.
	resumeDir, resuming, err := b.ResumeWorkingDir(ctx)
	if err != nil {
		return err
	}
	if f.worktree || f.worktreePR != "" {
		if resuming || session.IsRelativeSessionRef(f.sessionID) {
			return resumeWorktreeError(resumeDir)
		}
	} else if resuming && isExistingDir(resumeDir) {
		baseDir = resumeDir
		f.runConfig.WorkingDir = resumeDir
	}

	loadResult, createdWorktree, wd, err := f.loadTeamInWorktree(ctx, b, baseDir, args)
	if err != nil {
		return err
	}
	if createdWorktree != nil {
		printWorktreeStatus(statusOut, createdWorktree)
		// loadResult is nil for the remote backend; worktrees are mutually
		// exclusive with --remote so this is belt-and-suspenders, matching
		// the nil-guard used for cleanup throughout this function.
		if loadResult != nil {
			if err := f.dispatchWorktreeCreate(ctx, statusOut, loadResult.Team, createdWorktree); err != nil {
				stopToolSets(ctx, loadResult.Team)
				return err
			}
		}
	}
	rt, sess, cleanup, err := b.CreateSession(ctx, loadResult, f.createSessionRequest(wd))
	if err != nil {
		return err
	}
	// The closure (not the func value) is deferred: startSessionCoordinator may
	// wrap cleanup with the attach detach callback below, so the deferred call
	// must read cleanup when it runs.
	defer func() { cleanup() }() //nolint:gocritic // deferUnlambda would capture cleanup before the detach wrapper is installed

	if !useTUI {
		// Non-interactive (--exec) runs never clean up the worktree: there
		// is no safe moment to prompt, and silently discarding work would
		// be surprising. The worktree is left in place for later inspection.
		return f.handleExecMode(ctx, out, rt, sess, args)
	}

	// startSessionCoordinator wires the App's own RunStream calls into the
	// same busy guard RunSession/AddMessage/UpdateMessage use, so a
	// concurrent REST call is correctly rejected with 409 instead of racing
	// the TUI's live stream (#3590); see app.WithStreamGuard.
	coordinatorOpt, detachCoordinator, err := f.startSessionCoordinator(ctx, out, rt, sess)
	if err != nil {
		return err
	}
	// The initial tab attaches its runtime to the control plane (--listen) or to
	// the recall manager like a spawned tab, so closing it must detach before its
	// runtime is torn down: otherwise the manager keeps the runtime, session,
	// attach context and event log for the process lifetime (#4909).
	if detachCoordinator != nil {
		cleanup = detachOnClose(cleanup, detachCoordinator)
	}

	applyTheme(f.theme)
	opts, err := f.buildAppOpts(args)
	if err != nil {
		return err
	}
	if coordinatorOpt != nil {
		opts = append(opts, coordinatorOpt)
	}

	eventHooks, err := parseOnEventFlags(f.onEventSpecs)
	if err != nil {
		return err
	}
	if hookOpt := withEventHooks(eventHooks); hookOpt != nil {
		opts = append(opts, hookOpt)
	}

	tuiOptions := f.tuiOpts(args)
	if cassettePath != "" || f.fakeResponses != "" {
		tuiOptions = append(tuiOptions, tui.WithCassetteMode())
	}
	if resume := programResumeFromContext(ctx); resume != nil && !f.lean && cassettePath == "" && f.fakeResponses == "" {
		if err := resume.openStore(); err == nil {
			defer resume.closeStore()
			tuiOptions = append(tuiOptions, tui.WithProgramResume(resume.update, resume.clear, resume.resumed))
		}
	}
	if dir := f.explicitDefaultWorkingDir(sess); dir != "" {
		tuiOptions = append(tuiOptions, tui.WithDefaultWorkingDir(dir))
	}

	var runErr error
	switch {
	case f.lean:
		runErr = f.runLeanTUI(ctx, rt, sess, cleanup, args, opts...)
	case cassettePath != "":
		wrap, finish := recordTUITest(ctx, out, cassettePath, agentFileName)
		runErr = runTUIWrapped(ctx, rt, sess, b.Spawner(rt), cleanup, tuiOptions, wrap, opts...)
		finish()
	default:
		runErr = runTUI(ctx, rt, sess, b.Spawner(rt), cleanup, tuiOptions, opts...)
	}
	if runErr != nil {
		// On a TUI error we deliberately leave the worktree in place rather
		// than risk discarding work after an abnormal exit.
		return runErr
	}

	// The interactive session is over. Offer to clean up the worktree we
	// created for it (never a pre-existing one, since Create only makes new
	// worktrees). Shut the session down first so tools release any file
	// handles inside the worktree before we try to remove it; cleanup is
	// idempotent, so the deferred call above becomes a no-op.
	//
	// A fresh context is used because the TUI may have exited via a
	// canceled ctx (Ctrl-C), which would otherwise abort the prompt and
	// the git commands.
	if createdWorktree != nil {
		cleanup()
		f.cleanupWorktree(context.WithoutCancel(ctx), out, createdWorktree)
	}
	return nil
}

func (f *runExecFlags) discoverRunAgentArgs(args []string) ([]string, bool) {
	if len(args) > 0 || f.remoteAddress != "" {
		return args, false
	}
	if name, ok := discoverProjectDefaultAgentFile(); ok {
		return prependAgentRef(name, args), true
	}
	return args, false
}

func discoverProjectDefaultAgentFile() (string, bool) {
	for _, name := range projectDefaultAgentFiles {
		info, err := os.Stat(name)
		if err == nil && !info.IsDir() {
			return name, true
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			// Surface unreadable or otherwise broken project configs instead of
			// silently falling through to a later candidate or the built-in default.
			return name, true
		}
	}
	return "", false
}

// loadTeamInWorktree creates the requested worktree (if any) and then loads
// the team with the worktree as its working directory. The ordering matters:
// toolsets capture runConfig.WorkingDir when they are constructed during
// LoadTeam, so the worktree must be settled first for every tool — the shell
// included — to operate inside the worktree instead of the user's checkout.
//
// It returns the loaded team, the created worktree (nil when neither
// --worktree nor --worktree-pr was given) and the working directory to run in
// (the worktree's directory when one was created, otherwise wd unchanged).
func (f *runExecFlags) applyUserSettings(ctx context.Context, userSettings *userconfig.Settings) {
	if userSettings.HideToolResults && !f.hideToolResults {
		f.hideToolResults = true
		slog.DebugContext(ctx, "Applying user settings", "hide_tool_results", true)
	}
	if userSettings.YOLO && !f.yoloChanged && !f.autoApprove {
		f.autoApprove = true
		slog.DebugContext(ctx, "Applying user settings", "YOLO", true)
	}
	if s := f.scopedSafetyDefault(userSettings.Safety, userSettings.YOLO); s != "" {
		f.defaultSafety = s
		slog.DebugContext(ctx, "Applying user settings", "safety", string(s))
	}
	// The tour needs the full TUI's overlay support, so a lean default from
	// user config is not applied when the tour was requested.
	if userSettings.Lean && !f.leanChanged && !f.lean && !f.tour {
		f.lean = true
		slog.DebugContext(ctx, "Applying user settings", "lean", true)
	}
	if userSettings.SnapshotsEnabled() {
		f.snapshotsEnabled = true
		slog.DebugContext(ctx, "Applying user settings", "snapshot", true)
	}
}

// applyAliasOptions applies an alias's bundled runtime options. Like user
// settings they are defaults: an explicitly-passed flag wins. They are
// applied after applyUserSettings so an alias's own choices (including its
// safety default) take priority over the global settings.
func (f *runExecFlags) applyAliasOptions(ctx context.Context, alias *userconfig.Alias) {
	slog.DebugContext(ctx, "Applying alias options", "yolo", alias.Yolo, "safety", string(alias.Safety), "model", alias.Model, "hide_tool_results", alias.HideToolResults, "sandbox", alias.Sandbox)
	if alias.Yolo && !f.yoloChanged && !f.autoApprove {
		f.autoApprove = true
	}
	// The alias's safety default (safety option, or legacy yolo →
	// autonomous) outranks the user-settings default applied before it.
	if s := f.scopedSafetyDefault(alias.Safety, alias.Yolo); s != "" {
		f.defaultSafety = s
	}
	if alias.Model != "" && len(f.modelOverrides) == 0 {
		f.modelOverrides = append(f.modelOverrides, alias.Model)
	}
	if alias.HideToolResults && !f.hideToolResults {
		f.hideToolResults = true
	}
	// alias.Sandbox is consumed earlier in runRunCommand before
	// dispatch; reaching runOrExec means the sandbox decision
	// resolved to false (or the user opted out via --sandbox=false),
	// so flipping it here would be a no-op.
}

// aliasOptions resolves the alias options for an agent reference from an
// already-loaded user config, mirroring sources.ResolveAlias: the empty
// reference maps to the "default" alias, and an alias without options is
// not returned.
func aliasOptions(cfg *userconfig.Config, agentFileName string) *userconfig.Alias {
	alias, ok := cfg.GetAlias(cmp.Or(agentFileName, "default"))
	if !ok || !alias.HasOptions() {
		return nil
	}
	return alias
}

func printWorktreeStatus(out *cli.Printer, wt *worktree.Worktree) {
	out.Println("Using git worktree: " + wt.Dir + " (branch " + wt.Branch + ")")
	for _, warning := range wt.Warnings {
		out.Println("Warning: " + warning)
	}
}

func (f *runExecFlags) loadTeamInWorktree(ctx context.Context, b backend, wd string, args []string) (*teamloader.LoadResult, *worktree.Worktree, string, error) {
	createdWorktree, err := f.setupWorktree(ctx, wd)
	if err != nil {
		return nil, nil, wd, err
	}
	if createdWorktree != nil {
		wd = createdWorktree.Dir
		f.runConfig.WorkingDir = createdWorktree.Dir
	}

	loadResult, err := b.LoadTeam(ctx, b.LoadTeamRequest())
	if err == nil && loadResult != nil && f.interactiveLogin && setupOfferAvailable(f.exec, os.Getenv) {
		if err = f.startupLoginError(ctx, loadResult.Team, args); err != nil {
			stopToolSets(ctx, loadResult.Team)
		}
	}
	if err != nil {
		// The worktree was created before the load; tear it down so a load
		// failure doesn't leave an orphaned worktree behind. A fresh context
		// is used because the load may have failed on a cancelled ctx (Ctrl-C),
		// which would otherwise kill the git removal subprocess and orphan the
		// worktree.
		if createdWorktree != nil {
			if rmErr := createdWorktree.Remove(context.WithoutCancel(ctx)); rmErr != nil {
				slog.WarnContext(ctx, "Failed to remove worktree after load error", "dir", createdWorktree.Dir, "error", rmErr)
			}
		}
		return nil, nil, wd, err
	}
	return loadResult, createdWorktree, wd, nil
}

func isExistingDir(path string) bool {
	if path == "" {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

func resumeWorktreeError(resumeDir string) error {
	if resumeDir == "" {
		return errors.New("cannot resume a session in a new worktree: run it again without --worktree or --worktree-pr")
	}
	if isExistingDir(resumeDir) {
		return fmt.Errorf("cannot resume a session in a new worktree: it continues in %s, run it again without --worktree or --worktree-pr", resumeDir)
	}
	return fmt.Errorf("cannot resume a session in a new worktree: its directory %s is no longer available, start a new session without --session", resumeDir)
}

// setupWorktree creates the git worktree requested by --worktree or
// --worktree-pr, returning nil when neither was given. The returned worktree
// (when non-nil) becomes the session's working directory and is cleaned up
// when an interactive run ends.
func (f *runExecFlags) setupWorktree(ctx context.Context, wd string) (*worktree.Worktree, error) {
	switch {
	case f.worktreePR != "":
		wt, err := worktree.CreatePR(ctx, wd, f.worktreePR)
		if err != nil {
			switch {
			case errors.Is(err, worktree.ErrNotGitRepository):
				return nil, fmt.Errorf("--worktree-pr requires %s to be inside a git repository", wd)
			case errors.Is(err, worktree.ErrInvalidPRRef):
				return nil, fmt.Errorf("invalid --worktree-pr value: %w", err)
			case errors.Is(err, worktree.ErrGHNotFound):
				return nil, fmt.Errorf("--worktree-pr requires the GitHub CLI: %w", err)
			default:
				return nil, err
			}
		}
		return wt, nil

	case f.worktree:
		name := f.worktreeName
		if name == worktreeAutoName {
			name = ""
		}
		wt, err := worktree.Create(ctx, wd, name, worktree.WithBase(f.worktreeBase))
		if err != nil {
			switch {
			case errors.Is(err, worktree.ErrNotGitRepository):
				return nil, fmt.Errorf("--worktree requires %s to be inside a git repository", wd)
			case errors.Is(err, worktree.ErrInvalidName):
				return nil, fmt.Errorf("invalid --worktree name: %w", err)
			case errors.Is(err, worktree.ErrInvalidBase):
				return nil, fmt.Errorf("invalid --worktree-base: %w", err)
			default:
				return nil, err
			}
		}
		return wt, nil

	default:
		return nil, nil
	}
}

// cleanupWorktree removes a worktree created for an interactive run once it
// ends. A clean worktree (no uncommitted changes, untracked files, or new
// commits) is removed automatically. A dirty one is kept unless the user
// explicitly asks to remove it, so work is never discarded silently.
// Failures are reported but never abort the command — the run already
// succeeded.
func (f *runExecFlags) cleanupWorktree(ctx context.Context, out *cli.Printer, wt *worktree.Worktree) {
	st, err := wt.Status(ctx)
	if err != nil {
		out.Println("Could not inspect git worktree " + wt.Dir + ": " + err.Error())
		out.Println("Leaving it in place. Remove it manually with: git -C " + wt.SourceDir + " worktree remove " + wt.Dir)
		return
	}

	if st.IsDirty() {
		if !promptRemoveDirtyWorktree(ctx, out, wt, st) {
			out.Println("Keeping git worktree " + wt.Dir + " (branch " + wt.Branch + ").")
			return
		}
	}

	if err := wt.Remove(ctx); err != nil {
		out.Println("Failed to remove git worktree " + wt.Dir + ": " + err.Error())
		return
	}
	branch := "branch "
	if wt.KeepBranch {
		branch = "kept branch "
	}
	out.Println("Removed git worktree " + wt.Dir + " (" + branch + wt.Branch + ").")
}

// promptRemoveDirtyWorktree asks the user whether to discard a worktree that
// still holds work. It defaults to keeping (returns false) on any non-yes
// answer or read error, so uncommitted work is never lost by accident.
func promptRemoveDirtyWorktree(ctx context.Context, out *cli.Printer, wt *worktree.Worktree, st worktree.Status) bool {
	var held []string
	if st.Modified {
		held = append(held, "uncommitted changes")
	}
	if st.Untracked {
		held = append(held, "untracked files")
	}
	if st.NewCommits {
		held = append(held, "new commits")
	}

	out.Println("\nThe git worktree " + wt.Dir + " (branch " + wt.Branch + ") still has " + strings.Join(held, ", ") + ".")
	if wt.KeepBranch {
		out.Println("  y: delete the worktree and all work that is not committed to branch " + wt.Branch)
	} else {
		out.Println("  y: delete the worktree, its branch, and all of this work")
	}
	out.Println("  N: keep them so you can return later")
	out.Print("Delete this worktree and discard the work? (y/N) ")

	response, err := input.ReadLine(ctx, os.Stdin)
	if err != nil {
		return false
	}
	response = strings.TrimSpace(strings.ToLower(response))
	return response == "y" || response == "yes"
}

// dispatchWorktreeCreate fires the worktree_create hooks of the agent the
// run targets, just after the worktree is created and before the session
// exists. Unlike every other event, this is dispatched from the CLI rather
// than the run loop: the worktree (and the working directory the runtime,
// session, tools and snapshot machinery all capture) must be settled first.
// Hooks run inside the new worktree so setup commands (copy .env, install
// deps) operate on the fresh checkout. A blocking verdict aborts the run.
func (f *runExecFlags) dispatchWorktreeCreate(ctx context.Context, out *cli.Printer, t *team.Team, wt *worktree.Worktree) error {
	agt, err := t.AgentOrDefault(f.agentName)
	if err != nil {
		return err
	}
	hooksCfg := agt.Hooks()
	if hooksCfg == nil {
		return nil
	}

	executor := hooks.NewExecutor(hooksCfg, wt.Dir, os.Environ())
	if !executor.Has(hooks.EventWorktreeCreate) {
		return nil
	}

	result, err := executor.Dispatch(ctx, hooks.EventWorktreeCreate, &hooks.Input{
		AgentName:         agt.Name(),
		Cwd:               wt.Dir,
		WorktreePath:      wt.Dir,
		WorktreeBranch:    wt.Branch,
		WorktreeSourceDir: wt.SourceDir,
	})
	if err != nil {
		return fmt.Errorf("running worktree_create hooks: %w", err)
	}
	if result.SystemMessage != "" {
		out.Println(result.SystemMessage)
	}
	if result.AdditionalContext != "" {
		out.Println(result.AdditionalContext)
	}
	if !result.Allowed {
		msg := result.Message
		if msg == "" {
			msg = "a worktree_create hook blocked the run"
		}
		return fmt.Errorf("worktree_create hook aborted the run: %s", msg)
	}
	return nil
}

func (f *runExecFlags) canDeferChatGPTAuth(useTUI bool, args []string) bool {
	if !useTUI || f.lean || f.dryRun || f.recordPath != "" || f.fakeResponses != "" {
		return false
	}
	disabled := func(name string) bool {
		return slices.ContainsFunc(f.disabledCommands, func(key string) bool {
			return strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(key), "/"), name)
		})
	}
	// Startup logout must be able to remove corrupt credentials even without /login.
	return !disabled("login") || (startupCommand(args) == "/logout" && !disabled("logout"))
}

func startupCommand(args []string) string {
	if len(args) < 2 {
		return ""
	}
	name, _, _ := strings.Cut(strings.TrimSpace(args[1]), " ")
	return name
}

func (f *runExecFlags) loadAgentFrom(ctx context.Context, req runtime.LoadTeamRequest) (*teamloader.LoadResult, error) {
	opts := append(loaderdefaults.Opts(), teamloader.WithModelOverrides(req.ModelOverrides))
	if len(req.EffortOverrides) > 0 {
		opts = append(opts, teamloader.WithEffortOverrides(req.EffortOverrides))
	}
	if f.interactiveLogin {
		opts = append(opts, teamloader.WithModelOptions(options.WithDeferredChatGPTAuth()))
	}
	if len(req.PromptFiles) > 0 {
		opts = append(opts, teamloader.WithPromptFiles(req.PromptFiles))
	}
	return teamloader.LoadWithConfig(ctx, req.Source, req.RunConfig, opts...)
}

// runtimeOpts returns the runtime options derived from the current flags,
// the loaded team and the runtime configuration. The session store and the
// current agent name are passed in because they're resolved by callers from
// different sources (e.g. the spawner uses the same store as the parent).
func (f *runExecFlags) runtimeOpts(loadResult *teamloader.LoadResult, runConfig *config.RuntimeConfig, sessStore session.Store, agentName string) []runtime.Opt {
	loadedOpts := bootstrap.RuntimeOpts(loadResult, runConfig)
	opts := []runtime.Opt{
		runtime.WithSessionStore(sessStore),
		runtime.WithCurrentAgent(agentName),
		runtime.WithWorkingDir(runConfig.WorkingDir),
		runtime.WithTracer(otel.Tracer(AppName)),
	}
	if f.interactiveLogin {
		opts = append(opts, runtime.WithDeferredChatGPTAuth())
	}
	return append(opts, loadedOpts...)
}

// builtinRuntimeOpts wires user-setting-controlled builtins into a runtime.
// Returns the [runtime.Opt]s that hand the registry and the
// [builtins.SnapshotController] auto-injector to the runtime, plus
// the controller itself for the embedder to pass to the App via
// [app.WithSnapshotController]. Keep-awake hooks are always installed and read
// the user preference at each run. The snapshot controller is nil when disabled.
//
// A fresh registry is created here rather than reused across runtimes
// so the spawner-created sub-runtimes get their own snapshot state
// (each spawned session has independent /undo history).
func (f *runExecFlags) builtinRuntimeOpts() ([]runtime.Opt, builtins.SnapshotController, error) {
	reg := hooks.NewRegistry()
	awake, err := builtins.RegisterKeepAwake(reg, func() bool { return userconfig.Get().GetKeepAwake() })
	if err != nil {
		return nil, nil, fmt.Errorf("register keep-awake builtin: %w", err)
	}
	opts := []runtime.Opt{runtime.WithHooksRegistry(reg), runtime.WithAutoInjector(awake)}
	if !f.snapshotsEnabled {
		return opts, nil, nil
	}
	ctrl, err := builtins.RegisterSnapshot(reg, true)
	if err != nil {
		return nil, nil, fmt.Errorf("register snapshot builtin: %w", err)
	}
	return append(opts, runtime.WithAutoInjector(ctrl)), ctrl, nil
}

func (f *runExecFlags) createLocalRuntimeAndSession(ctx context.Context, loadResult *teamloader.LoadResult, req runtime.CreateSessionRequest, sessStore session.Store) (runtime.Runtime, *session.Session, error) {
	t := loadResult.Team

	// Merge user-level global permissions into the team's checker so the
	// runtime receives a single, already-merged permission set.
	if req.GlobalPermissions != nil && !req.GlobalPermissions.IsEmpty() {
		t.SetPermissions(permissions.Merge(t.Permissions(), req.GlobalPermissions))
	}

	agt, err := t.AgentOrDefault(req.AgentName)
	if err != nil {
		return nil, nil, err
	}
	agentName := agt.Name()

	rtOpts, ctrl, err := f.builtinRuntimeOpts()
	if err != nil {
		return nil, nil, err
	}
	runtimeOpts := append(f.runtimeOpts(loadResult, &f.runConfig, sessStore, agentName), rtOpts...)
	localRt, err := runtime.New(ctx, t, runtimeOpts...)
	if err != nil {
		return nil, nil, fmt.Errorf("creating runtime: %w", err)
	}
	f.snapshotController = ctrl

	var sess *session.Session
	if req.ResumeSessionID != "" {
		// Resolve relative session references (e.g., "-1" for last session)
		resolvedID, err := session.ResolveSessionID(ctx, sessStore, req.ResumeSessionID)
		if err != nil {
			return nil, nil, fmt.Errorf("resolving session %q: %w", req.ResumeSessionID, err)
		}

		// Load existing session
		sess, err = sessStore.GetSession(ctx, resolvedID)
		switch {
		case err == nil:
			// Only an explicit CLI flag (--safety / --yolo, both resolved
			// into req.SafetyPolicy with --safety winning) may override the
			// mode a resumed session carries: alias options, user settings
			// and author-declared YAML defaults are defaults for NEW
			// sessions and must never replace persisted state. The override
			// goes through the option (not a raw field write) so the legacy
			// ToolsApproved flag and the mode stay in sync. Without an
			// explicit flag the stored state is left untouched — a plain
			// resume must not reset ToolsApproved out from under a stored
			// autonomous policy.
			if req.SafetyExplicit && req.SafetyPolicy != "" {
				session.WithSafetyPolicy(req.SafetyPolicy)(sess)
			}
			sess.HideToolResults = req.HideToolResults
			session.WithAgentLimits(agt)(sess)

			// Apply any stored model overrides from the session, preserving explicit CLI --effort overrides.
			if err := applyStoredModelOverrides(ctx, localRt, sess, loadResult.AgentEffortOverrides); err != nil {
				return nil, nil, err
			}

			slog.DebugContext(ctx, "Loaded existing session", "session_id", resolvedID, "session_ref", req.ResumeSessionID, "agent", agentName)
		case errors.Is(err, session.ErrNotFound) && !session.IsRelativeSessionRef(req.ResumeSessionID):
			// An explicit, caller-chosen ID that doesn't exist yet: create the
			// session with that ID rather than failing. This lets a supervisor
			// (e.g. a board reconnecting to a dead agent) own the ID up front and
			// reuse it across runs — the first run creates, later runs resume.
			// A relative ref (-1, -2, ...) never lands here: it must resolve
			// against existing sessions.
			sess = session.New(append(f.buildSessionOpts(agt, t, req), session.WithID(resolvedID))...)
			slog.DebugContext(ctx, "Creating session with caller-supplied ID", "session_id", resolvedID, "agent", agentName)
		default:
			return nil, nil, fmt.Errorf("loading session %q: %w", resolvedID, err)
		}
	} else {
		sess = session.New(f.buildSessionOpts(agt, t, req)...)
		// Session is stored lazily on first UpdateSession call (when content is added)
		// This avoids creating empty sessions in the database
		slog.DebugContext(ctx, "Using local runtime", "agent", agentName)
	}

	return localRt, sess, nil
}

func applyStoredModelOverrides(ctx context.Context, rt runtime.Runtime, sess *session.Session, effortOverrides map[string]string) error {
	ms, ok := rt.(runtime.ModelSwitcher)
	if overrides, _ := sess.ModelStateSnapshot(); len(overrides) > 0 && ok && ms.SupportsModelSwitching() {
		for agentName, modelRef := range overrides {
			if err := runtime.SetAgentModelWithEffort(ctx, rt, agentName, modelRef, effortOverrides[agentName]); err != nil {
				if errors.Is(err, dmr.ErrEffortOverrideUnsupported) {
					return err
				}
				slog.WarnContext(ctx, "Failed to apply stored model override", "agent", agentName, "model", modelRef, "error", err)
			}
		}
	}
	return nil
}

func (f *runExecFlags) handleExecMode(ctx context.Context, out *cli.Printer, rt runtime.Runtime, sess *session.Session, args []string) error {
	if f.sessionReadOnly {
		return errors.New("--session-read-only cannot be used with --exec: there is nothing to display without a TUI")
	}

	// args[0] is the agent file; args[1:] are user messages for multi-turn conversation
	var userMessages []string
	if len(args) > 1 {
		userMessages = args[1:]
	}

	err := cli.Run(ctx, out, f.execCLIConfig(sess), rt, sess, userMessages)
	if cliErr, ok := errors.AsType[cli.RuntimeError](err); ok {
		return RuntimeError{Err: cliErr.Err}
	}
	return err
}

// execCLIConfig builds the cli.Config for a non-TUI (--exec) run.
// AutoApprove is derived from the session's resolved safety mode rather
// than the raw --yolo flag: when a legacy yolo boolean and a typed safety
// default coexist (settings/alias), the typed mode wins for the session,
// and max-iteration auto-extension must match that resolved mode.
func (f *runExecFlags) execCLIConfig(sess *session.Session) cli.Config {
	return cli.Config{
		AppName:        AppName,
		AttachmentPath: f.attachmentPath,
		HideToolCalls:  f.hideToolCalls,
		OutputJSON:     f.outputJSON,
		Last:           f.last,
		AutoApprove:    sess.GetSafetyPolicy() == session.SafetyPolicyAutonomous,
	}
}

func readInitialMessage(args []string) (*string, error) {
	if len(args) < 2 {
		return nil, nil
	}

	if args[1] == "-" {
		buf, err := io.ReadAll(os.Stdin)
		if err != nil {
			return nil, fmt.Errorf("failed to read from stdin: %w", err)
		}
		return new(string(buf)), nil
	}

	return &args[1], nil
}

// tuiOpts returns the TUI options derived from the current flags. args are
// the run command's positional arguments, used to detect an initial message.
func (f *runExecFlags) tuiOpts(args []string) []tui.Option {
	var opts []tui.Option
	// Keep saved tabs from replacing an explicit --session or a new worktree checkout.
	if f.sessionID != "" || f.worktree || f.worktreePR != "" {
		opts = append(opts, tui.WithExplicitSession())
	}
	if f.lean {
		opts = append(opts, tui.WithLeanMode())
	}
	if f.appName != "" {
		opts = append(opts, tui.WithAppName(f.appName))
	}
	if len(f.disabledCommands) > 0 {
		opts = append(opts, tui.WithDisabledCommands(f.disabledCommands))
	}
	if !f.sidebar {
		opts = append(opts, tui.WithHideSidebar())
	}
	switch {
	case f.tour:
		opts = append(opts, tui.WithTourStart())
	case f.shouldOfferTour(args):
		opts = append(opts, tui.WithTourOffer(telemetry.GetTelemetryEnabled()))
	}
	return opts
}

// explicitDefaultWorkingDir returns the working directory generic new-session
// actions in the TUI should default to instead of opening the picker, or ""
// when --working-dir was not explicitly supplied on this invocation. It
// mirrors runTUIWrapped's resolution of the initial tab's directory (session
// working dir, then process CWD) so new tabs open exactly where the initial
// session did — the worktree or resume directory, not the raw flag value.
func (f *runExecFlags) explicitDefaultWorkingDir(sess *session.Session) string {
	if !f.workingDirChanged {
		return ""
	}
	if sess.WorkingDir != "" {
		return sess.WorkingDir
	}
	wd, _ := os.Getwd()
	return wd
}

// shouldOfferTour reports whether this interactive run should show the
// first-run dialog offering the getting-started tour. Automation and
// replay/record contexts never see the offer, and neither does a run that
// already carries an initial message (the user clearly has a task in mind);
// DOCKER_AGENT_NO_TOUR=1 suppresses it for scripted environments. The
// explicit --tour flag (or the getting-started command) bypasses the offer
// and starts the tour directly.
func (f *runExecFlags) shouldOfferTour(args []string) bool {
	if f.lean || f.exitAfterResponse || f.sessionReadOnly || f.recordPath != "" || f.fakeResponses != "" || f.resumeInstanceID != "" {
		return false
	}
	if len(args) > 1 {
		return false
	}
	return tour.ShouldOffer(os.Getenv)
}

// runLeanTUI builds the App and drives the standalone lean TUI, used when
// --lean is set. Unlike the full TUI it renders to the normal terminal buffer
// (no alternate screen) and sends the first/queued messages itself rather than
// through the App's bubbletea command pipeline.
func (f *runExecFlags) runLeanTUI(ctx context.Context, rt runtime.Runtime, sess *session.Session, cleanup func(), args []string, opts ...app.Opt) error {
	opts = appendTitleGeneratorOpt(ctx, rt, opts)
	a := app.New(ctx, rt, sess, opts...)

	firstMessage, err := readInitialMessage(args)
	if err != nil {
		return err
	}
	var queued []string
	if len(args) > 2 {
		queued = args[2:]
	}
	if cleanup == nil {
		cleanup = func() {}
	}

	// Prefer the session's working directory so the lean status bar shows
	// where the tools operate — e.g. the worktree from --worktree, not the
	// process CWD it was launched from.
	wd := sess.WorkingDir
	if wd == "" {
		wd, _ = os.Getwd()
	}
	renderImages := userconfig.Get().GetRenderImages() && tuiimage.SupportsKittyGraphics(os.Stdin, os.Stdout)
	showBanner := userconfig.Get().GetShowBanner()
	return leantui.Run(ctx, leantui.Config{
		App:                    a,
		WorkingDir:             wd,
		Cleanup:                cleanup,
		FirstMessage:           firstMessage,
		FirstMessageAttachment: f.attachmentPath,
		QueuedMessages:         queued,
		AppName:                f.appName,
		DisabledCommands:       f.disabledCommands,
		RenderImages:           &renderImages,
		ShowBanner:             &showBanner,
	})
}

func (f *runExecFlags) buildAppOpts(args []string) ([]app.Opt, error) {
	firstMessage, err := readInitialMessage(args)
	if err != nil {
		return nil, err
	}

	var opts []app.Opt
	if firstMessage != nil {
		opts = append(opts, app.WithFirstMessage(*firstMessage))
	} else if f.attachmentPath != "" {
		// When --attach is used without an explicit message, provide a default
		// so that SendFirstMessage processes the attachment.
		defaultMsg := ""
		opts = append(opts, app.WithFirstMessage(defaultMsg))
	}
	if len(args) > 2 {
		opts = append(opts, app.WithQueuedMessages(args[2:]))
	}
	if f.attachmentPath != "" {
		opts = append(opts, app.WithFirstMessageAttachment(f.attachmentPath))
	}
	if f.exitAfterResponse {
		opts = append(opts, app.WithExitAfterFirstResponse())
	}
	if f.snapshotController != nil {
		opts = append(opts, app.WithSnapshotController(f.snapshotController))
	}
	if f.sessionReadOnly {
		opts = append(opts, app.WithReadOnly())
	}
	return opts, nil
}

// buildSessionOpts returns the canonical set of session options derived from
// CLI flags and agent configuration. Both the initial session and spawned
// sessions use this method so their options never drift apart.
func (f *runExecFlags) buildSessionOpts(agt *agent.Agent, t *team.Team, req runtime.CreateSessionRequest) []session.Opt {
	return []session.Opt{
		session.WithAgentLimits(agt),
		// WithToolsApproved before WithSafetyPolicy so a resolved safety
		// policy wins over the legacy yolo boolean; an empty policy is a
		// no-op and leaves the yolo-derived state alone.
		session.WithToolsApproved(req.ToolsApproved),
		session.WithSafetyPolicy(effectiveNewSessionSafety(req, agt, t)),
		session.WithHideToolResults(req.HideToolResults),
		session.WithWorkingDir(req.WorkingDir),
	}
}

// effectiveNewSessionSafety resolves the safety mode a FRESH session starts
// with. The user-owned request value (explicit CLI flags, alias options,
// user settings — already resolved in that order by createSessionRequest)
// always wins; only when the user expressed no preference at all do the
// author-declared YAML defaults apply: the selected agent's safety first,
// then the config-wide runtime.safety. Author configs — local, URL, or OCI
// — can therefore never override a user choice. Resumed sessions never go
// through this resolution; their stored mode is handled separately.
func effectiveNewSessionSafety(req runtime.CreateSessionRequest, agt *agent.Agent, t *team.Team) session.SafetyPolicy {
	if req.SafetyPolicy != "" {
		return req.SafetyPolicy
	}
	if req.ToolsApproved {
		// Legacy user-owned yolo without a resolved policy: WithToolsApproved
		// already pins autonomous; author defaults must not downgrade it.
		return ""
	}
	if agt != nil {
		if s := agt.Safety(); s != "" {
			return session.SafetyPolicy(s)
		}
	}
	if t != nil {
		if s := t.RuntimeSafety(); s != "" {
			return session.SafetyPolicy(s)
		}
	}
	return ""
}

// explicitCLISafety returns the safety mode explicitly requested on the
// command line, or empty when neither --safety nor --yolo was passed.
// --safety wins over --yolo; an explicit --yolo=false expresses no mode
// (it only suppresses yolo defaults from alias options and user settings).
func (f *runExecFlags) explicitCLISafety() session.SafetyPolicy {
	if f.safetyChanged && f.safety != "" {
		return session.SafetyPolicy(f.safety)
	}
	if f.yoloChanged && f.autoApprove {
		return session.SafetyPolicyAutonomous
	}
	return ""
}

// userSafetyPolicy resolves the user-owned safety mode for this run:
// explicit CLI flags first, then the alias/settings default. Empty means
// the user expressed no preference and author-declared YAML defaults may
// apply to fresh sessions.
func (f *runExecFlags) userSafetyPolicy() session.SafetyPolicy {
	if s := f.explicitCLISafety(); s != "" {
		return s
	}
	return f.defaultSafety
}

// scopedSafetyDefault resolves one scope's (user settings or alias)
// safety default: the typed safety field wins over the legacy yolo
// boolean at the same scope, and the legacy boolean is ignored entirely
// once --yolo was explicitly passed — --yolo=true is already an explicit
// CLI mode, and --yolo=false must not be resurrected by a lower-scope
// yolo default.
func (f *runExecFlags) scopedSafetyDefault(safety latestcfg.SafetyMode, legacyYolo bool) session.SafetyPolicy {
	if safety != "" {
		return session.SafetyPolicy(safety)
	}
	if legacyYolo && !f.yoloChanged {
		return session.SafetyPolicyAutonomous
	}
	return ""
}

// createSessionSpawner creates a function that can spawn new sessions with different working directories.
func (f *runExecFlags) createSessionSpawner(agentSource config.Source, sessStore session.Store) tui.SessionSpawner {
	return func(spawnCtx context.Context, workingDir string) (*app.App, *session.Session, func(), error) {
		// The spawn dialog may hand us a relative or empty path; pin the
		// spawned session's workspace provenance to an absolute root now,
		// before anything below captures it.
		workingDir, err := session.CaptureLocalWorkingDir(workingDir)
		if err != nil {
			return nil, nil, nil, err
		}

		// Create a copy of the runtime config with the new working directory
		runConfigCopy := f.runConfig.Clone()
		runConfigCopy.WorkingDir = workingDir

		// Load team with the new working directory, honouring every flag the
		// initial load already honours (model overrides AND prompt files).
		loadReq := f.loadTeamRequest(agentSource)
		loadReq.RunConfig = runConfigCopy
		loadResult, err := f.loadAgentFrom(spawnCtx, loadReq)
		if err != nil {
			return nil, nil, nil, err
		}

		t := loadResult.Team
		agt, err := t.AgentOrDefault(f.agentName)
		if err != nil {
			return nil, nil, nil, err
		}

		// Merge global permissions into the team's checker
		if f.globalPermissions != nil && !f.globalPermissions.IsEmpty() {
			t.SetPermissions(permissions.Merge(t.Permissions(), f.globalPermissions))
		}

		rtOpts, ctrl, err := f.builtinRuntimeOpts()
		if err != nil {
			return nil, nil, nil, err
		}
		runtimeOpts := append(f.runtimeOpts(loadResult, runConfigCopy, sessStore, agt.Name()), rtOpts...)
		localRt, err := runtime.New(spawnCtx, t, runtimeOpts...)
		if err != nil {
			return nil, nil, nil, err
		}

		// Create a new session
		spawnReq := f.createSessionRequest(workingDir)
		spawnReq.AgentName = agt.Name()
		newSess := session.New(f.buildSessionOpts(agt, t, spawnReq)...)

		// Create the app
		appOpts := appendTitleGeneratorOpt(spawnCtx, localRt, nil)
		if ctrl != nil {
			appOpts = append(appOpts, app.WithSnapshotController(ctrl))
		}
		coordinatorOpt, detachRuntime := f.recallCoordinatorOpt(spawnCtx, localRt, newSess)
		if coordinatorOpt != nil {
			appOpts = append(appOpts, coordinatorOpt)
		}

		// Create cleanup function
		cleanup := detachOnClose(func() { closeRuntime(spawnCtx, t, localRt) }, detachRuntime)

		a := app.New(spawnCtx, localRt, newSess, appOpts...)

		return a, newSess, cleanup, nil
	}
}

// toolStopper is the subset of *team.Team needed by stopToolSets.
type toolStopper interface {
	StopToolSets(ctx context.Context) error
}

// stopToolSets gracefully stops all tool sets with a bounded timeout so
// that cleanup cannot block indefinitely. It detaches from ctx's
// cancellation (cleanup often runs after the caller's ctx is already done,
// e.g. on shutdown or tab close) while keeping ctx's trace context.
func stopToolSets(ctx context.Context, t toolStopper) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := t.StopToolSets(ctx); err != nil {
		slog.ErrorContext(ctx, "Failed to stop tool sets", "error", err)
	}
}

// closeRuntime stops the tools while the runtime closes. Only Close stops the
// background agents, which must not go on while a slow tool shuts down.
func closeRuntime(ctx context.Context, t toolStopper, rt io.Closer) {
	closed := make(chan error, 1)
	go func() { closed <- rt.Close() }()
	stopToolSets(ctx, t)
	if err := <-closed; err != nil {
		slog.ErrorContext(ctx, "Failed to close runtime", "error", err)
	}
}

// validateSafetyFlag rejects non-canonical --safety values consistently across commands.
func validateSafetyFlag(value string) error {
	switch session.SafetyPolicy(value) {
	case "", session.SafetyPolicyStrict, session.SafetyPolicyBalanced, session.SafetyPolicyRestricted, session.SafetyPolicyAutonomous:
		return nil
	default:
		return fmt.Errorf("invalid --safety value %q (valid: strict, balanced, restricted, autonomous)", value)
	}
}

// validateTheme reports whether ref names a loadable theme. It is used to
// fail fast on an explicit --theme value, listing the available themes so the
// user can correct a typo. The "auto" sentinel is accepted as-is: it resolves
// to a concrete theme at apply time.
func validateTheme(ref string) error {
	if ref == styles.AutoThemeRef {
		return nil
	}
	if _, err := styles.LoadTheme(ref); err != nil {
		if refs, listErr := styles.ListThemeRefs(); listErr == nil && len(refs) > 0 {
			refs = append([]string{styles.AutoThemeRef}, refs...)
			return fmt.Errorf("unknown theme %q; available themes: %s", ref, strings.Join(refs, ", "))
		}
		return fmt.Errorf("unknown theme %q: %w", ref, err)
	}
	return nil
}

// applyTheme applies the theme, resolving it from the --theme flag, then the
// user config, then the built-in default. The "auto" sentinel resolves to the
// configured light/dark theme pair based on the terminal background, queried
// synchronously (OSC 11) before the TUI starts so the first frame already has
// the right polarity.
func applyTheme(themeOverride string) {
	// Resolve theme from --theme flag > user config > built-in default
	themeRef := styles.DefaultThemeRef
	if userSettings := userconfig.Get(); userSettings.Theme != "" {
		themeRef = userSettings.Theme
	}
	if themeOverride != "" {
		themeRef = themeOverride
	}

	if themeRef == styles.AutoThemeRef {
		styles.SetAutoThemeEnabled(true)
		styles.SetTerminalDark(detectDarkTerminalBackground())
		themeRef = styles.ResolveThemeRef(themeRef)
	} else {
		styles.SetAutoThemeEnabled(false)
	}

	theme, err := styles.LoadTheme(themeRef)
	if err != nil {
		slog.Warn("Failed to load theme, using default", "theme", themeRef, "error", err)
		theme = styles.DefaultTheme()
	}

	styles.ApplyTheme(theme)
	slog.Debug("Applied theme", "theme_ref", themeRef, "theme_name", theme.Name)
}

// detectDarkTerminalBackground reports whether the terminal background is
// dark, falling back to dark when it cannot tell (non-TTY, pipes, CI, or a
// terminal that never answers). The query is TTY-gated so non-interactive
// runs emit no escape sequences at all; lipgloss bounds the wait internally
// and terminates early on the DA1 fallback answer that virtually every
// terminal sends.
func detectDarkTerminalBackground() bool {
	return terminalHasDarkBackground(os.Stdin, os.Stdout)
}

// terminalHasDarkBackground implements detectDarkTerminalBackground against
// explicit files so tests can drive the OSC 11 round-trip with a pty pair.
func terminalHasDarkBackground(in, out *os.File) bool {
	if !isatty.IsTerminal(in.Fd()) || !isatty.IsTerminal(out.Fd()) {
		return true
	}
	return lipgloss.HasDarkBackground(in, out)
}
