package root

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/sources"
	"github.com/docker/docker-agent/pkg/environment"
	pathx "github.com/docker/docker-agent/pkg/path"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui"
	"github.com/docker/docker-agent/pkg/userconfig"
)

type exitResumeOptions struct {
	isPlugin   bool
	agentRef   string
	agentName  string
	workingDir string
	sessionDB  string
	dataDir    string
	configDir  string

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
	explicit := func(name string) string {
		if flag := cmd.Flag(name); flag != nil && flag.Changed {
			return flag.Value.String()
		}
		return ""
	}
	// setupWorkingDirectory has already chdir'd before capture runs, so
	// resolving relative paths here anchors them to the directory they used.
	return exitResumeOptions{
		isPlugin:  os.Getenv("DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND") != "",
		agentRef:  resolveExitResumeAgentRef(agentRef),
		agentName: explicit("agent"),
		sessionDB: resolveExitResumePath(explicit("session-db"), true),
		dataDir:   resolveExitResumePath(explicit("data-dir"), true),
		configDir: resolveExitResumePath(explicit("config-dir"), false),
	}
}

func resolveExitResumeAgentRef(agentRef string) string {
	if agentRef == "" ||
		config.IsURLReference(agentRef) ||
		strings.HasPrefix(agentRef, "/dev/fd/") {
		return agentRef
	}
	if cfg, err := userconfig.Load(); err == nil {
		if _, isAlias := cfg.GetAlias(agentRef); isAlias {
			return agentRef
		}
	}
	if slices.Contains(sources.BuiltinAgentNames(), agentRef) || config.IsOCIReference(agentRef) {
		return agentRef
	}
	if abs, err := filepath.Abs(agentRef); err == nil {
		return abs
	}
	return agentRef
}

func resolveExitResumePath(value string, expandHome bool) string {
	if value == "" {
		return ""
	}
	resolved := value
	if expandHome {
		if expanded, err := pathx.ExpandHomeDir(value); err == nil {
			resolved = expanded
		}
	}
	if abs, err := filepath.Abs(resolved); err == nil {
		return abs
	}
	return resolved
}

func (f *runExecFlags) shouldPrintExitResume(useTUI bool, cassettePath string, worktreeRemoved bool) bool {
	// The CLI rejects --remote together with --session, and a sandbox VM's
	// session store is not accessible from the host terminal.
	if !useTUI || f.remoteAddress != "" || f.dryRun || f.tour || f.fakeResponses != "" || cassettePath != "" || f.exitAfterResponse || f.sessionReadOnly || worktreeRemoved || environment.InSandbox() {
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
	return buildExitResumeCommandForOS(opts, runtime.GOOS)
}

func buildExitResumeCommandForOS(opts exitResumeOptions, goos string) string {
	quote := func(s string) string { return shellQuoteForOS(s, goos) }
	var parts []string
	if opts.isPlugin {
		parts = append(parts, "docker", "agent", "run")
	} else {
		parts = append(parts, "docker-agent", "run")
	}
	if opts.agentRef != "" {
		parts = append(parts, quote(opts.agentRef))
	}
	if opts.agentName != "" {
		parts = append(parts, "--agent", quote(opts.agentName))
	}
	if opts.workingDir != "" {
		parts = append(parts, "--working-dir", quote(opts.workingDir))
	}
	if opts.sessionDB != "" {
		parts = append(parts, "--session-db", quote(opts.sessionDB))
	}
	if opts.dataDir != "" {
		parts = append(parts, "--data-dir", quote(opts.dataDir))
	}
	if opts.configDir != "" {
		parts = append(parts, "--config-dir", quote(opts.configDir))
	}

	parts = append(parts, "--session", quote(opts.sessionID))
	return strings.Join(parts, " ")
}

func shellQuoteForOS(s, goos string) string {
	if goos == "windows" {
		return quoteWindowsArg(s)
	}
	return quotePOSIXArg(s)
}

func quotePOSIXArg(s string) string {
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

// quoteWindowsArg uses double quotes so spaces and apostrophes stay literal in
// both cmd.exe and PowerShell, doubling backslashes per CommandLineToArgvW.
func quoteWindowsArg(s string) string {
	if s == "" {
		return `""`
	}
	safe := true
	for i := range len(s) {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			strings.ContainsRune(`./_:=+-\`, rune(c)) || (c == '@' && i > 0) {
			continue
		}
		safe = false
		break
	}
	if safe {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	backslashes := 0
	for i := range len(s) {
		switch s[i] {
		case '\\':
			backslashes++
		case '"':
			for range backslashes*2 + 1 {
				b.WriteByte('\\')
			}
			b.WriteByte('"')
			backslashes = 0
		default:
			for range backslashes {
				b.WriteByte('\\')
			}
			b.WriteByte(s[i])
			backslashes = 0
		}
	}
	for range backslashes * 2 {
		b.WriteByte('\\')
	}
	b.WriteByte('"')
	return b.String()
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
