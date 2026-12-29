package root

import (
	"context"
	"os"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/creator"
	"github.com/docker/docker-agent/pkg/programstatus"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/telemetry"
	"github.com/docker/docker-agent/pkg/tui"
	tuibanner "github.com/docker/docker-agent/pkg/tui/banner"
	tuiimage "github.com/docker/docker-agent/pkg/tui/image"
	tuiinput "github.com/docker/docker-agent/pkg/tui/input"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/userconfig"
)

type newFlags struct {
	modelParam         string
	maxIterationsParam int
	runConfig          config.RuntimeConfig
}

func newNewCmd() *cobra.Command {
	var flags newFlags

	cmd := &cobra.Command{
		Use:   "new [description]",
		Short: "Create a new agent configuration",
		Long: `Create a new agent configuration interactively.

The agent builder will ask questions about what you want the agent to do,
then generate a YAML configuration file you can use with 'docker-agent run'.

Optionally provide a description as an argument to skip the initial prompt.`,
		Example: `  docker-agent new
  docker-agent new "a web scraper that extracts product prices"
  docker-agent new --model openai/gpt-4o "a code reviewer agent"`,
		GroupID: "advanced",
		RunE:    flags.runNewCommand,
	}

	cmd.PersistentFlags().StringVar(&flags.modelParam, "model", "", "Model to use, optionally as provider/model where provider is one of: anthropic, openai, google, dmr, or a custom provider from `docker agent setup`. If omitted, provider is auto-selected based on available credentials or gateway")
	cmd.PersistentFlags().IntVar(&flags.maxIterationsParam, "max-iterations", 0, "Maximum number of agentic loop iterations to prevent infinite loops (default: 20 for DMR, unlimited for other providers)")
	addRuntimeConfigFlags(cmd, &flags.runConfig)

	return cmd
}

func (f *newFlags) runNewCommand(cmd *cobra.Command, args []string) (commandErr error) {
	ctx := cmd.Context()
	telemetry.TrackCommand(ctx, "new", args)
	defer func() { // do not inline this defer so that commandErr is not resolved early
		telemetry.TrackCommandError(ctx, "new", args, commandErr)
	}()

	loadResult, err := creator.Load(ctx, &f.runConfig, f.modelParam)
	if err != nil {
		return err
	}
	t := loadResult.Team
	defer stopToolSets(ctx, t)

	rt, err := runtime.New(ctx, t,
		runtime.WithProviderRegistry(loadResult.ProviderRegistry),
		runtime.WithModelsDevFallback(f.runConfig.ModelsDevFallback),
		runtime.WithTracer(otel.Tracer(AppName)),
	)
	if err != nil {
		return err
	}

	var appOpts []app.Opt
	// The creator runs in the user's checkout and writes the generated agent
	// YAML there; capture that workspace as the session's provenance.
	workingDir, err := session.CaptureLocalWorkingDir(f.runConfig.WorkingDir)
	if err != nil {
		return err
	}
	sessOpts := []session.Opt{
		session.WithTitle("New agent"),
		session.WithMaxIterations(newSessionMaxIterations(f.maxIterationsParam, t)),
		session.WithToolsApproved(true),
		session.WithWorkingDir(workingDir),
	}
	if len(args) > 0 {
		arg := strings.Join(args, " ")
		sessOpts = append(sessOpts, session.WithUserMessage(arg))
		appOpts = append(appOpts, app.WithFirstMessage(arg))
	}

	sess := session.New(sessOpts...)

	// The agent builder shares the run TUI, so honour the user's configured
	// theme (including "auto") the same way `docker-agent run` does.
	applyTheme("")

	return runTUI(ctx, rt, sess, nil, nil, nil, appOpts...)
}

// dmrDefaultMaxIterations is the omitted --max-iterations guard for a DMR
// creator model. Local models loop more often; 0 stays unlimited elsewhere.
const dmrDefaultMaxIterations = 20

// newSessionMaxIterations keeps an explicit non-zero flag. Zero selects the
// DMR guard above and stays unlimited for every other provider.
func newSessionMaxIterations(explicit int, t *team.Team) int {
	if explicit != 0 {
		return explicit
	}
	for _, name := range creatorModelProviders(t) {
		if strings.EqualFold(name, "dmr") {
			return dmrDefaultMaxIterations
		}
	}
	return 0
}

// creatorModelProviders lists the providers on the creator's default agent.
func creatorModelProviders(t *team.Team) []string {
	if t == nil {
		return nil
	}
	agt, err := t.DefaultAgent()
	if err != nil || agt == nil {
		return nil
	}
	models := agt.EffectiveModels()
	names := make([]string, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		if name := model.ID().Provider; name != "" {
			names = append(names, name)
		}
	}
	return names
}

func runTUI(ctx context.Context, rt runtime.Runtime, sess *session.Session, spawner tui.SessionSpawner, cleanup func(), tuiOpts []tui.Option, opts ...app.Opt) error {
	return runTUIWrapped(ctx, rt, sess, spawner, cleanup, tuiOpts, nil, opts...)
}

func appendTitleGeneratorOpt(ctx context.Context, rt runtime.Runtime, opts []app.Opt) []app.Opt {
	if tp, ok := rt.(runtime.TitleGeneratorProvider); ok {
		if gen := tp.TitleGenerator(ctx); gen != nil {
			opts = append(opts, app.WithTitleGenerator(gen))
		}
	}
	return opts
}

// runTUIWrapped is runTUI with an optional model wrapper, used by --record to
// interpose the input recorder between the terminal and the real model.
func runTUIWrapped(ctx context.Context, rt runtime.Runtime, sess *session.Session, spawner tui.SessionSpawner, cleanup func(), tuiOpts []tui.Option, wrap func(tea.Model) tea.Model, opts ...app.Opt) error {
	opts = appendTitleGeneratorOpt(ctx, rt, opts)

	a := app.New(ctx, rt, sess, opts...)

	if cleanup == nil {
		cleanup = func() {}
	}
	// Prefer the session's working directory so the TUI (and features keyed
	// off it, like /shell) operate where the tools do — e.g. the worktree
	// created by --worktree, not the process CWD it was launched from.
	wd := sess.WorkingDir
	if wd == "" {
		wd, _ = os.Getwd()
	}
	imageWriter := tuiimage.NewWriter(os.Stdout)
	imageWriter.SetEnabled(userconfig.Get().GetRenderImages())
	imageWriter.SetSupported(imageWriter.Enabled() && tuiimage.SupportsKittyGraphics(os.Stdin, os.Stdout))
	tuiimage.SetRenderingEnabled(imageWriter.RenderingEnabled())
	tuiOpts = append(tuiOpts, tui.WithImageWriter(imageWriter))
	if bannerAnimationSupported(os.Stdout) {
		tuiOpts = append(tuiOpts, tui.WithStartupBannerAnimation())
		if tuibanner.Season(time.Now()) {
			tuiOpts = append(tuiOpts, tui.WithBannerSnow())
		}
	}
	if isatty.IsTerminal(os.Stdin.Fd()) && isatty.IsTerminal(os.Stdout.Fd()) {
		reporter := &programstatus.Reporter{}
		tuiOpts = append(tuiOpts, tui.WithProgramStatusProbe(reporter))
		defer reporter.Finish(os.Stdout)
	}
	fullscreenModel := tui.New(ctx, spawner, a, wd, cleanup, tuiOpts...)
	coalescer := tuiinput.NewWheelCoalescer()
	filter := func(_ tea.Model, msg tea.Msg) tea.Msg {
		msg = tui.FilterTerminalHandoff(fullscreenModel, msg)
		wheelMsg, ok := msg.(tea.MouseWheelMsg)
		if !ok {
			return msg
		}
		if coalescer.Handle(wheelMsg) {
			return nil
		}
		return msg
	}

	model := fullscreenModel
	if wrap != nil {
		model = wrap(model)
	}

	p := tea.NewProgram(model, tea.WithContext(ctx), tea.WithFilter(filter), tea.WithOutput(imageWriter))
	coalescer.SetSender(p.Send)

	if m, ok := model.(interface{ SetProgram(p *tea.Program) }); ok {
		m.SetProgram(p)
	}

	_, err := p.Run()
	resetLightDarkReports()
	return err
}

// resetLightDarkReports clears DEC mode 2031 after the TUI program exits
// while the auto theme is active, covering exits that bypass the model's own
// quit path (context cancellation, forced shutdown). A duplicate reset is
// harmless and invisible, and nothing is written when the auto theme was
// never enabled.
func resetLightDarkReports() {
	if !styles.AutoThemeEnabled() {
		return
	}
	_, _ = os.Stdout.WriteString(ansi.ResetModeLightDark)
}

func bannerAnimationSupported(output *os.File) bool {
	if output == nil || !isatty.IsTerminal(output.Fd()) || os.Getenv("DOCKER_AGENT_REDUCE_MOTION") != "" || os.Getenv("NO_COLOR") != "" || os.Getenv("CLICOLOR") == "0" || os.Getenv("TERM") == "dumb" {
		return false
	}
	return colorprofile.Detect(output, os.Environ()) == colorprofile.TrueColor
}
