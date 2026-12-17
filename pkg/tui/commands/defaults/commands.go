package defaults

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/chatgpt"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/feedback"
	"github.com/docker/docker-agent/pkg/harness"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tui/commands"
	"github.com/docker/docker-agent/pkg/tui/components/toolcommon"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

func builtInSessionCommands() []commands.Item {
	cmds := []commands.Item{
		{
			ID:           "session.clear",
			Label:        "Clear",
			SlashCommand: "/clear",
			Description:  "Clear the current tab and start a new session",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.ClearSessionMsg{})
			},
		},
		{
			ID:           "session.attach",
			Label:        "Attach",
			SlashCommand: "/attach",
			Description:  "Attach a file to your message (usage: /attach [path])",
			Category:     "Session",
			Immediate:    true,
			Execute: func(arg string) tea.Cmd {
				return core.CmdHandler(messages.AttachFileMsg{FilePath: arg})
			},
		},
		{
			ID:           "session.compact",
			Label:        "Compact",
			SlashCommand: "/compact",
			Description:  "Summarize the current conversation (usage: /compact [additional instructions])",
			Category:     "Session",
			Immediate:    true,
			Execute: func(arg string) tea.Cmd {
				return core.CmdHandler(messages.CompactSessionMsg{AdditionalPrompt: arg})
			},
		},
		{
			ID:           "session.clipboard",
			Label:        "Copy",
			SlashCommand: "/copy",
			Description:  "Copy the current conversation to the clipboard",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.CopySessionToClipboardMsg{})
			},
		},
		{
			ID:           "session.copy_last_response",
			Label:        "Copy Last Response",
			SlashCommand: "/copy-last",
			Description:  "Copy the last assistant message to the clipboard",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.CopyLastResponseToClipboardMsg{})
			},
		},
		{
			ID:           "session.undo",
			Label:        "Undo",
			SlashCommand: "/undo",
			Description:  "Restore file changes from the latest snapshot",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.UndoSnapshotMsg{})
			},
		},
		{
			ID:           "session.snapshots",
			Label:        "Snapshots",
			SlashCommand: "/snapshots",
			Description:  "List captured snapshots",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.ShowSnapshotsDialogMsg{})
			},
		},
		{
			ID:           "session.context",
			Label:        "Context",
			SlashCommand: "/context",
			Description:  "Show what is consuming the context window, by category",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.ShowContextDialogMsg{})
			},
		},
		{
			ID:           "session.drop",
			Label:        "Drop",
			SlashCommand: "/drop",
			Description:  "Remove an attached file from the session context (usage: /drop [path])",
			Category:     "Session",
			Immediate:    true,
			Execute: func(arg string) tea.Cmd {
				if arg = strings.TrimSpace(arg); arg != "" {
					return core.CmdHandler(messages.DropAttachedFileMsg{Path: arg})
				}
				// Without an argument, the /context dialog is the inventory
				// from which attachments can be reviewed and dropped.
				return core.CmdHandler(messages.ShowContextDialogMsg{})
			},
		},
		{
			ID:           "session.cost",
			Label:        "Cost",
			SlashCommand: "/cost",
			Description:  "Show detailed cost breakdown for this session",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.ShowCostDialogMsg{})
			},
		},
		{
			ID:           "session.effort",
			Label:        "Effort",
			SlashCommand: "/effort",
			Description:  "Set the reasoning effort of the current model (usage: /effort [level])",
			Category:     "Session",
			Immediate:    true,
			Execute: func(arg string) tea.Cmd {
				return core.CmdHandler(messages.SetThinkingLevelMsg{Level: strings.TrimSpace(arg)})
			},
		},
		{
			ID:           "session.eval",
			Label:        "Eval",
			SlashCommand: "/eval",
			Description:  "Create an evaluation report (usage: /eval [filename])",
			Category:     "Session",
			Immediate:    true,
			Execute: func(arg string) tea.Cmd {
				return core.CmdHandler(messages.EvalSessionMsg{Filename: arg})
			},
		},
		{
			ID:           "session.fork",
			Label:        "Fork",
			SlashCommand: "/fork",
			Description:  "Fork the current session into a new tab",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.ForkSessionMsg{})
			},
		},
		{
			ID:           "session.btw",
			Label:        "By the way",
			SlashCommand: "/btw",
			Description:  "Ask a side question without affecting the conversation (usage: /btw [question])",
			Category:     "Session",
			Immediate:    true,
			Execute: func(arg string) tea.Cmd {
				return core.CmdHandler(messages.AskSideQuestionMsg{Question: strings.TrimSpace(arg)})
			},
		},
		{
			ID:           "session.exit",
			Label:        "Exit",
			SlashCommand: "/exit",
			Description:  "Exit the application",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.ExitSessionMsg{})
			},
		},
		{
			ID:           "session.quit",
			Label:        "Quit",
			SlashCommand: "/quit",
			Description:  "Quit the application (alias for /exit)",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.ExitSessionMsg{})
			},
		},
		{
			ID:           "session.q",
			Label:        "Quit",
			SlashCommand: "/q",
			Hidden:       true,
			Description:  "Quit the application (alias for /exit)",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.ExitSessionMsg{})
			},
		},
		{
			ID:           "session.export",
			Label:        "Export",
			SlashCommand: "/export",
			Description:  "Export the session as HTML (usage: /export [filename])",
			Category:     "Session",
			Immediate:    true,
			Execute: func(arg string) tea.Cmd {
				return core.CmdHandler(messages.ExportSessionMsg{Filename: arg})
			},
		},
		{
			ID:           "session.login",
			Label:        "Login",
			SlashCommand: "/login",
			Description:  "Sign in to a supported model provider (usage: /login [provider])",
			Category:     "Session",
			Immediate:    true,
			Execute: func(arg string) tea.Cmd {
				return core.CmdHandler(messages.OpenLoginDialogMsg{Provider: strings.TrimSpace(arg)})
			},
			CompleteArgument: loginProviderCandidates,
		},
		{
			ID:           "session.logout",
			Label:        "Logout",
			SlashCommand: "/logout",
			Description:  "Sign out locally from a supported model provider (usage: /logout [provider])",
			Category:     "Session",
			Immediate:    true,
			Execute: func(arg string) tea.Cmd {
				return core.CmdHandler(messages.OpenLogoutDialogMsg{Provider: strings.TrimSpace(arg)})
			},
			CompleteArgument: loginProviderCandidates,
		},
		{
			ID:           "session.model",
			Label:        "Model",
			SlashCommand: "/model",
			Description:  "Change the model for the current agent",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.OpenModelPickerMsg{})
			},
		},
		{
			ID:           "session.new",
			Label:        "New",
			SlashCommand: "/new",
			Description:  "Start a new conversation (usage: /new [dir])",
			Category:     "Session",
			Immediate:    true,
			Execute: func(arg string) tea.Cmd {
				return core.CmdHandler(messages.NewSessionMsg{WorkingDir: strings.TrimSpace(arg)})
			},
		},
		{
			ID:           "session.pause",
			Label:        "Pause",
			SlashCommand: "/pause",
			Description:  "Pause/resume the runtime loop after the current request",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.TogglePauseMsg{})
			},
		},
		{
			ID:           "session.permissions",
			Label:        "Permissions",
			SlashCommand: "/permissions",
			Description:  "Show tool permission rules for this session",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.ShowPermissionsDialogMsg{})
			},
		},
		{
			ID:           "session.plans",
			Label:        "Plans",
			SlashCommand: "/plans",
			Description:  "Browse and manage shared plans and this session's plan",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.ShowPlanBrowserMsg{})
			},
		},
		{
			ID:           "session.history",
			Label:        "Sessions",
			SlashCommand: "/sessions",
			Description:  "Browse and load past sessions",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.OpenSessionBrowserMsg{})
			},
		},
		{
			ID:           "session.shell",
			Label:        "Shell",
			SlashCommand: "/shell",
			Description:  "Start a shell",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.StartShellMsg{})
			},
		},
		{
			ID:           "session.star",
			Label:        "Star",
			SlashCommand: "/star",
			Description:  "Toggle star on current session",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.ToggleSessionStarMsg{})
			},
		},

		{
			ID:           "session.tools",
			Label:        "Tools",
			SlashCommand: "/tools",
			Description:  "Show every toolset (with lifecycle state) and the tools they expose",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.ShowToolsDialogMsg{})
			},
		},
		{
			ID:           "session.skills",
			Label:        "Skills",
			SlashCommand: "/skills",
			Description:  "List skills available to the current agent",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.ShowSkillsDialogMsg{})
			},
		},
		{
			ID:           "session.toolset.restart",
			Label:        "Restart Toolset",
			SlashCommand: "/toolset-restart",
			Description:  "Force a supervisor-driven restart of one toolset (usage: /toolset-restart <name>)",
			Category:     "Session",
			Immediate:    true,
			Execute: func(arg string) tea.Cmd {
				name := strings.TrimSpace(arg)
				return core.CmdHandler(messages.RestartToolsetMsg{Name: name})
			},
		},
		{
			ID:           "session.title",
			Label:        "Title",
			SlashCommand: "/title",
			Description:  "Set or regenerate session title (usage: /title [new title])",
			Category:     "Session",
			Immediate:    true,
			Execute: func(arg string) tea.Cmd {
				arg = strings.TrimSpace(arg)
				if arg == "" {
					// No argument: regenerate title
					return core.CmdHandler(messages.RegenerateTitleMsg{})
				}
				// With argument: set title
				return core.CmdHandler(messages.SetSessionTitleMsg{Title: arg})
			},
		},
		{
			ID:           "session.yolo",
			Label:        "Yolo",
			SlashCommand: "/yolo",
			Description:  "Toggle automatic approval of tool calls",
			Category:     "Session",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.ToggleYoloMsg{})
			},
		},
	}

	return cmds
}

func builtInSettingsCommands() []commands.Item {
	return []commands.Item{
		{
			ID:           "settings.open",
			Label:        "Settings",
			SlashCommand: "/settings",
			Description:  "Manage appearance, behavior, and notification preferences",
			Category:     "Settings",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.OpenSettingsDialogMsg{})
			},
		},
	}
}

func builtInHelpCommands() []commands.Item {
	return []commands.Item{
		{
			ID:           "help.getting-started",
			Label:        "Getting Started Tour",
			SlashCommand: "/getting-started",
			Description:  "Learn docker agent by doing, a 2-minute interactive tour",
			Category:     "Help",
			Immediate:    true,
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.StartTourMsg{})
			},
		},
	}
}

func builtInFeedbackCommands() []commands.Item {
	return []commands.Item{
		{
			ID:          "feedback.feedback",
			Label:       "Give Feedback",
			Description: "Provide feedback about docker agent",
			Category:    "Feedback",
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.OpenURLMsg{URL: feedback.Link})
			},
		},
		{
			ID:          "feedback.bug",
			Label:       "Report Bug",
			Description: "Report a bug or issue",
			Category:    "Feedback",
			Execute: func(string) tea.Cmd {
				return core.CmdHandler(messages.OpenURLMsg{URL: "https://github.com/docker/docker-agent/issues/new/choose"})
			},
		},
	}
}

// visibleOnly returns items that are not hidden.
func visibleOnly(items []commands.Item) []commands.Item {
	visible := make([]commands.Item, 0, len(items))
	for _, item := range items {
		if !item.Hidden {
			visible = append(visible, item)
		}
	}
	return visible
}

// sortByLabel returns items sorted alphabetically by label.
func sortByLabel(items []commands.Item) []commands.Item {
	slices.SortFunc(items, func(a, b commands.Item) int {
		return strings.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label))
	})
	return items
}

// snapshotCommandIDs is the set of IDs that depend on the snapshot feature.
// They are stripped from the palette and the slash-command parser when
// snapshots are turned off.
var snapshotCommandIDs = map[string]bool{
	"session.undo":      true,
	"session.snapshots": true,
}

// removeByIDs returns items whose IDs are not in ids.
func removeByIDs(items []commands.Item, ids map[string]bool) []commands.Item {
	out := make([]commands.Item, 0, len(items))
	for _, item := range items {
		if !ids[item.ID] {
			out = append(out, item)
		}
	}
	return out
}

// newAgentCommandItem builds the command-palette / slash-command commands.Item for a
// single agent command. SlashCommand and Immediate are set so the command
// dispatches from the keyboard (not only from the palette); Execute forwards
// the slash command, with any argument appended, to the agent as an
// AgentCommandMsg.
func newAgentCommandItem(commandName string, cmd types.Command) commands.Item {
	return commands.Item{
		ID:           "agent.command." + commandName,
		Label:        commandName,
		Description:  toolcommon.TruncateText(cmd.DisplayText(), 60),
		Category:     "Agent Commands",
		SlashCommand: "/" + commandName,
		Immediate:    true,
		Execute: func(arg string) tea.Cmd {
			input := "/" + commandName
			if arg = strings.TrimSpace(arg); arg != "" {
				input += " " + arg
			}
			return core.CmdHandler(messages.AgentCommandMsg{Command: input})
		},
	}
}

// newMCPPromptItem builds the command-palette / slash-command commands.Item for a single
// MCP prompt. SlashCommand and Immediate are set so the prompt dispatches from
// the keyboard (not only from the palette dialog); Execute maps a non-empty
// argument string to the prompt's first declared argument, and otherwise runs
// with empty arguments (no required args) or opens the input dialog (a required
// argument is missing).
func newMCPPromptItem(promptName string, promptInfo tools.PromptInfo) commands.Item {
	// Build description with argument info
	description := promptInfo.Description
	if len(promptInfo.Arguments) > 0 {
		// Count required arguments
		requiredCount := 0
		for _, arg := range promptInfo.Arguments {
			if arg.Required {
				requiredCount++
			}
		}

		if requiredCount > 0 {
			if description != "" {
				description += " "
			}
			if requiredCount == 1 {
				description += "(1 required arg)"
			} else {
				description += fmt.Sprintf("(%d required args)", requiredCount)
			}
		}
	}

	// Truncate long descriptions to fit on one line
	description = toolcommon.TruncateText(description, 55)

	return commands.Item{
		ID:           "mcp.prompt." + promptName,
		Label:        promptName,
		Description:  description,
		Category:     "MCP Prompts",
		SlashCommand: "/" + promptName,
		Immediate:    true,
		Execute: func(arg string) tea.Cmd {
			arg = strings.TrimSpace(arg)

			// Slash command with argument: map to the first declared prompt argument.
			if arg != "" && len(promptInfo.Arguments) > 0 {
				return core.CmdHandler(messages.MCPPromptMsg{
					PromptName: promptName,
					Arguments:  map[string]string{promptInfo.Arguments[0].Name: arg},
				})
			}

			// No arg provided (palette click or slash with no arg): original behavior.
			hasRequiredArgs := false
			for _, a := range promptInfo.Arguments {
				if a.Required {
					hasRequiredArgs = true
					break
				}
			}

			if !hasRequiredArgs {
				// Execute prompt with empty arguments
				return core.CmdHandler(messages.MCPPromptMsg{
					PromptName: promptName,
					Arguments:  make(map[string]string),
				})
			}
			// Show parameter input dialog for prompts with required arguments
			return core.CmdHandler(messages.ShowMCPPromptInputMsg{
				PromptName: promptName,
				PromptInfo: promptInfo,
			})
		},
	}
}

// toolsetStatusSource is the minimal surface toolsetRestartCandidates needs.
// *app.App satisfies it; tests can supply a stub instead of constructing a
// full application.
type toolsetStatusSource interface {
	CurrentAgentToolsetStatuses() []tools.ToolsetStatus
}

// toolsetRestartCandidates returns one commands.ArgumentCandidate per toolset of the
// current agent, in declaration order, deduplicated by name (preferring the
// restartable entry when duplicate names disagree — display names are not
// guaranteed unique, mirroring runtime.RestartToolset's own matching).
// Non-restartable toolsets are marked Disabled rather than omitted, so the
// popup teaches users the full toolset inventory and why a restart isn't
// offered for some of them.
func toolsetRestartCandidates(source toolsetStatusSource) []commands.ArgumentCandidate {
	statuses := source.CurrentAgentToolsetStatuses()
	byName := make(map[string]tools.ToolsetStatus, len(statuses))
	order := make([]string, 0, len(statuses))
	for _, s := range statuses {
		if s.Name == "" {
			continue
		}
		if existing, ok := byName[s.Name]; !ok {
			byName[s.Name] = s
			order = append(order, s.Name)
		} else if !existing.Restartable && s.Restartable {
			byName[s.Name] = s
		}
	}

	candidates := make([]commands.ArgumentCandidate, 0, len(order))
	for _, name := range order {
		s := byName[name]
		candidates = append(candidates, commands.ArgumentCandidate{
			Label:       s.Name,
			Description: cmp.Or(s.Kind, "Built-in") + " · " + s.State.String(),
			Disabled:    !s.Restartable,
		})
	}
	return candidates
}

// attachToolsetRestartCompletion wires the toolset-name argument completer
// onto the /toolset-restart item. Attached post-hoc (rather than inline in
// builtInSessionCommands) so that function stays free of any status-source
// dependency.
func attachToolsetRestartCompletion(items []commands.Item, source toolsetStatusSource) {
	for i := range items {
		if items[i].ID != "session.toolset.restart" {
			continue
		}
		items[i].CompleteArgument = func() []commands.ArgumentCandidate {
			return toolsetRestartCandidates(source)
		}
		return
	}
}

// effortLevelsSource is the minimal surface effortCandidates needs. *app.App
// satisfies it; tests can supply a stub instead of constructing a full
// application.
type effortLevelsSource interface {
	CurrentAgentThinkingLevels(ctx context.Context) []effort.Level
}

// effortCandidates returns one commands.ArgumentCandidate per thinking-effort level
// the current agent's active model supports, in the source's canonical
// order. Unlike toolsetRestartCandidates, unsupported levels are never
// listed (let alone Disabled): SetAgentThinkingLevel hard-rejects any level
// outside this set, so offering it would complete-then-fail. A source with
// no resolvable levels (remote runtime, non-reasoning model) yields no
// candidates, and the popup simply doesn't open.
func effortCandidates(ctx context.Context, source effortLevelsSource) []commands.ArgumentCandidate {
	// CompleteArgument runs synchronously on the TUI update loop; request
	// non-blocking harness discovery so a cold cache never stalls keypresses.
	levels := source.CurrentAgentThinkingLevels(harness.WithNonBlockingDiscovery(ctx))
	candidates := make([]commands.ArgumentCandidate, 0, len(levels))
	for _, level := range levels {
		candidates = append(candidates, commands.ArgumentCandidate{Label: string(level)})
	}
	return candidates
}

// attachEffortCompletion wires the effort-level argument completer onto the
// /effort item. Attached post-hoc (rather than inline in
// builtInSessionCommands) so that function stays free of any
// effort-levels-source dependency. ctx is the long-lived TUI context, closed
// over by the completer so it can re-resolve the model on every call.
func attachEffortCompletion(items []commands.Item, ctx context.Context, source effortLevelsSource) {
	for i := range items {
		if items[i].ID != "session.effort" {
			continue
		}
		items[i].CompleteArgument = func() []commands.ArgumentCandidate {
			return effortCandidates(ctx, source)
		}
		return
	}
}

// attachedFilesSource is the minimal surface dropCandidates needs. *app.App
// satisfies it; tests can supply a stub instead of constructing a full
// application.
type attachedFilesSource interface {
	AttachedFiles() []string
}

// dropCandidates returns one commands.ArgumentCandidate per file currently attached to
// the session, in attachment order. Labels are the exact recorded (absolute)
// paths: completing them hits the exact-match branch of resolveAttachedFile,
// and paths containing spaces stay safe because the completion Value carries
// the full command line, not just the label. Every attached file is
// droppable, so Disabled never applies here.
func dropCandidates(source attachedFilesSource) []commands.ArgumentCandidate {
	attached := source.AttachedFiles()
	candidates := make([]commands.ArgumentCandidate, 0, len(attached))
	for _, path := range attached {
		candidates = append(candidates, commands.ArgumentCandidate{Label: path})
	}
	return candidates
}

// attachDropCompletion wires the attached-file argument completer onto the
// /drop item. Attached post-hoc (rather than inline in
// builtInSessionCommands) so that function stays free of any
// attached-files-source dependency.
func attachDropCompletion(items []commands.Item, source attachedFilesSource) {
	for i := range items {
		if items[i].ID != "session.drop" {
			continue
		}
		items[i].CompleteArgument = func() []commands.ArgumentCandidate {
			return dropCandidates(source)
		}
		return
	}
}

// loginProviderCandidates returns the providers supported by /login for
// slash-command argument completion. Today only ChatGPT (legacy Codex OAuth)
// is implemented.
func loginProviderCandidates() []commands.ArgumentCandidate {
	return []commands.ArgumentCandidate{
		{
			Label:       chatgpt.ProviderName,
			Description: "ChatGPT account (legacy Codex OAuth)",
		},
	}
}

// BuildCommandCategories builds the list of command categories for the command palette
func BuildCommandCategories(ctx context.Context, application *app.App) []commands.Category {
	// Get session commands and filter based on model capabilities
	sessionCommands := builtInSessionCommands()
	if !application.SnapshotsEnabled() {
		sessionCommands = removeByIDs(sessionCommands, snapshotCommandIDs)
	}
	attachToolsetRestartCompletion(sessionCommands, application)
	attachEffortCompletion(sessionCommands, ctx, application)
	attachDropCompletion(sessionCommands, application)

	categories := []commands.Category{
		{
			Name:     "Session",
			Commands: sessionCommands,
		},
	}

	agentCommands := application.CurrentAgentCommands(ctx)
	if len(agentCommands) > 0 {
		items := make([]commands.Item, 0, len(agentCommands))
		for name, cmd := range agentCommands {
			items = append(items, newAgentCommandItem(name, cmd))
		}

		categories = append(categories, commands.Category{
			Name:     "Agent Commands",
			Commands: items,
		})
	}

	mcpPrompts := application.CurrentMCPPrompts(ctx)
	if len(mcpPrompts) > 0 {
		mcpCommands := make([]commands.Item, 0, len(mcpPrompts))
		for promptName, promptInfo := range mcpPrompts {
			mcpCommands = append(mcpCommands, newMCPPromptItem(promptName, promptInfo))
		}

		categories = append(categories, commands.Category{
			Name:     "MCP Prompts",
			Commands: mcpCommands,
		})
	}

	// Add skill commands if skills are enabled for the current agent
	skillsList := application.CurrentAgentSkills(ctx)
	if len(skillsList) > 0 {
		skillCommands := make([]commands.Item, 0, len(skillsList))
		for _, skill := range skillsList {
			skillName := skill.Name
			description := toolcommon.TruncateText(skill.Description, 55)

			skillCommands = append(skillCommands, commands.Item{
				ID:           "skill." + skillName,
				Label:        skillName,
				Description:  description,
				Category:     "Skills",
				SlashCommand: "/" + skillName,
				Immediate:    true,
				Execute: func(arg string) tea.Cmd {
					input := "/" + skillName
					if arg = strings.TrimSpace(arg); arg != "" {
						input += " " + arg
					}
					return core.CmdHandler(messages.SendMsg{Content: input, BypassQueue: true})
				},
			})
		}

		categories = append(categories, commands.Category{
			Name:     "Skills",
			Commands: skillCommands,
		})
	}

	// Settings, Help, and Feedback are always last, in that order.
	categories = append(categories,
		commands.Category{
			Name:     "Settings",
			Commands: builtInSettingsCommands(),
		},
		commands.Category{
			Name:     "Help",
			Commands: builtInHelpCommands(),
		},
		commands.Category{
			Name:     "Feedback",
			Commands: builtInFeedbackCommands(),
		},
	)

	// Filter out hidden commands and sort by label in all categories.
	for i := range categories {
		categories[i].Commands = sortByLabel(visibleOnly(categories[i].Commands))
		// All defaults use core.CmdHandler. Custom commands may perform I/O.
		for j := range categories[i].Commands {
			categories[i].Commands[j].MessageOnly = true
		}
	}

	return categories
}
