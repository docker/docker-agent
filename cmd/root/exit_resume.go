package root

import (
	"context"
	"os"
	"strings"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui"
)

type exitResumeOptions struct {
	isPlugin  bool
	agentRef  string
	agentName string
	sessionDB string
	dataDir   string
	configDir string

	sessionID string
}

var exitResumeTTYCheck = func() bool {
	return isatty.IsTerminal(os.Stdout.Fd())
}

type exitSessions []string

func (ids *exitSessions) capture(snapshot tui.ProgramResumeSnapshot) {
	for i, tab := range snapshot.Tabs {
		if i == snapshot.ActiveIndex {
			*ids = append([]string{tab.SessionID}, (*ids)...)
		} else {
			*ids = append(*ids, tab.SessionID)
		}
	}
}

func captureExitResumeOptions(cmd *cobra.Command, agentRef string) exitResumeOptions {
	if agentRef == "default" {
		agentRef = ""
	}
	explicit := func(name string) string {
		if flag := cmd.Flag(name); flag != nil && flag.Changed {
			return flag.Value.String()
		}
		return ""
	}
	return exitResumeOptions{
		isPlugin:  os.Getenv("DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND") != "",
		agentRef:  agentRef,
		agentName: explicit("agent"),
		sessionDB: explicit("session-db"),
		dataDir:   explicit("data-dir"),
		configDir: explicit("config-dir"),
	}
}

func (f *runExecFlags) shouldPrintExitResume(useTUI bool, cassettePath string, worktreeRemoved bool) bool {
	// The CLI rejects --remote together with --session.
	if !useTUI || f.remoteAddress != "" || f.dryRun || f.tour || f.fakeResponses != "" || cassettePath != "" || f.exitAfterResponse || f.sessionReadOnly || worktreeRemoved {
		return false
	}
	return exitResumeTTYCheck()
}

func selectPersistedSessionID(ctx context.Context, store session.Store, candidates []string) string {
	if store == nil {
		return ""
	}
	lookupCtx := context.WithoutCancel(ctx)
	for _, id := range candidates {
		if id == "" {
			continue
		}
		if s, err := store.GetSession(lookupCtx, id); err == nil && s != nil {
			return id
		}
	}
	return ""
}

func buildExitResumeCommand(opts exitResumeOptions) string {
	var parts []string
	if opts.isPlugin {
		parts = append(parts, "docker", "agent", "run")
	} else {
		parts = append(parts, "docker-agent", "run")
	}
	if opts.agentRef != "" {
		parts = append(parts, shellQuote(opts.agentRef))
	}
	if opts.agentName != "" {
		parts = append(parts, "--agent", shellQuote(opts.agentName))
	}
	if opts.sessionDB != "" {
		parts = append(parts, "--session-db", shellQuote(opts.sessionDB))
	}
	if opts.dataDir != "" {
		parts = append(parts, "--data-dir", shellQuote(opts.dataDir))
	}
	if opts.configDir != "" {
		parts = append(parts, "--config-dir", shellQuote(opts.configDir))
	}

	parts = append(parts, "--session", shellQuote(opts.sessionID))
	return strings.Join(parts, " ")
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := range len(s) {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			strings.ContainsRune("./_:=@+-", rune(c)) {
			continue
		}
		safe = false
		break
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func printExitResumeNotice(ctx context.Context, out *cli.Printer, store session.Store, opts exitResumeOptions, candidates []string) {
	if out == nil {
		return
	}
	sessionID := selectPersistedSessionID(ctx, store, candidates)
	if sessionID == "" {
		return
	}
	opts.sessionID = sessionID
	out.Println("\nResume this session with:\n" + buildExitResumeCommand(opts))
}
