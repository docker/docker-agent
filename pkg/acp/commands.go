package acp

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coder/acp-go-sdk"

	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
)

var executableCommand = regexp.MustCompile("!([a-zA-Z0-9_]+\\(|`)")

func supportedCommand(cmd types.Command) bool {
	return cmd.URL == "" && !strings.Contains(cmd.Instruction, "${") && !executableCommand.MatchString(cmd.Instruction)
}

func commandInput(hint string) *acp.AvailableCommandInput {
	return &acp.AvailableCommandInput{Unstructured: &acp.UnstructuredCommandInput{Hint: hint}}
}

type sessionCommandRuntime interface {
	SessionAgentCommands(ctx context.Context, sess *session.Session) types.Commands
	SessionAgentSkillsToolset(sess *session.Session) *skillstool.ToolSet
	ReadSessionAgentInlineSkillContent(ctx context.Context, sess *session.Session, name, ref string) (string, error)
}

func configuredCommands(ctx context.Context, s *Session) types.Commands {
	if rt, ok := s.rt.(sessionCommandRuntime); ok && s.sess != nil {
		return rt.SessionAgentCommands(ctx, s.sess)
	}
	return s.rt.CurrentAgentInfo(ctx).Commands
}

func availableCommands(configured types.Commands, st *skillstool.ToolSet) []acp.AvailableCommand {
	commands := []acp.AvailableCommand{
		{Name: "compact", Description: "Summarize and compact session history", Input: commandInput("Optional compaction instructions")},
		{Name: "usage", Description: "Display current context token usage and session cost"},
	}
	skills := inlineSkillCommands(st)
	for name := range configured {
		delete(skills, name)
	}
	names := make([]string, 0, len(configured)+len(skills))
	for name, cmd := range configured {
		if name == "" || (strings.Contains(name, "/") || strings.IndexFunc(name, unicode.IsSpace) >= 0) || name == "new" || name == "compact" || name == "usage" || !supportedCommand(cmd) {
			continue
		}
		names = append(names, name)
	}
	for name := range skills {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		description := skills[name]
		if cmd, ok := configured[name]; ok {
			description = cmd.DisplayText()
		}
		commands = append(commands, acp.AvailableCommand{Name: name, Description: description, Input: commandInput("Optional arguments")})
	}
	return commands
}

func commandSkillToolset(s *Session) *skillstool.ToolSet {
	var st *skillstool.ToolSet
	if rt, ok := s.rt.(sessionCommandRuntime); ok && s.sess != nil {
		st = rt.SessionAgentSkillsToolset(s.sess)
	} else if sr, ok := s.rt.(runtime.SkillsRuntime); ok {
		st = sr.CurrentAgentSkillsToolset()
	}
	return st
}

func inlineSkillCommands(st *skillstool.ToolSet) map[string]string {
	if st == nil {
		return nil
	}
	commands := make(map[string]string)
	for _, skill := range st.CommandSkills() {
		if skill.IsFork() || skill.Name == "" || strings.Contains(skill.Name, "/") || strings.IndexFunc(skill.Name, unicode.IsSpace) >= 0 {
			continue
		}
		switch skill.Name {
		case "new", "compact", "usage":
			continue
		}
		commands[skill.Name] = skill.Description
	}
	return commands
}

func (a *Agent) emitAvailableCommands(ctx context.Context, s *Session) error {
	if a.conn == nil || s.rt == nil {
		return nil
	}
	s.commandMu.Lock()
	defer s.commandMu.Unlock()
	if s.commandsClosed() {
		return nil
	}
	s.commandGeneration++
	generation := s.commandGeneration
	st := commandSkillToolset(s)
	configured := maps.Clone(configuredCommands(ctx, s))
	if st != nil {
		st.RefreshCommandSkills(ctx, s.id, func() {
			s.commandMu.Lock()
			defer s.commandMu.Unlock()
			if s.commandGeneration != generation || s.commandsClosed() {
				return
			}
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			if err := a.sendAvailableCommands(ctx, s, configured, st); err != nil {
				slog.DebugContext(ctx, "Failed to emit refreshed skill commands", "error", err)
			}
		})
	}
	return a.sendAvailableCommands(ctx, s, configured, st)
}

func (s *Session) commandsClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (a *Agent) sendAvailableCommands(ctx context.Context, s *Session, configured types.Commands, st *skillstool.ToolSet) error {
	return a.sendUpdate(ctx, s.id, acp.SessionUpdate{AvailableCommandsUpdate: &acp.SessionAvailableCommandsUpdate{
		SessionUpdate: "available_commands_update", AvailableCommands: availableCommands(configured, st),
	}})
}

func (a *Agent) refreshCommands(ctx context.Context, s *Session) {
	if err := a.emitAvailableCommands(ctx, s); err != nil {
		slog.DebugContext(ctx, "Failed to emit available commands", "error", err)
	}
}

type slashCommand struct {
	name        string
	args        string
	attachments []acp.ContentBlock
}

// parseSlashCommand only interprets directly supplied leading text, never attached resource contents.
func parseSlashCommand(prompt []acp.ContentBlock) (slashCommand, bool) {
	var leading strings.Builder
	count := 0
	for _, block := range prompt {
		if block.Text == nil {
			break
		}
		leading.WriteString(block.Text.Text)
		count++
	}
	name, ok := strings.CutPrefix(leading.String(), "/")
	if !ok {
		return slashCommand{}, false
	}
	args := ""
	if i := strings.IndexFunc(name, unicode.IsSpace); i >= 0 {
		_, width := utf8.DecodeRuneInString(name[i:])
		args = name[i+width:]
		name = name[:i]
	}
	return slashCommand{name: name, args: args, attachments: prompt[count:]}, true
}

// isCommand reports whether dispatchCommand would treat prompt as a command.
func isCommand(ctx context.Context, s *Session, prompt []acp.ContentBlock) bool {
	parsed, ok := parseSlashCommand(prompt)
	if !ok {
		return false
	}
	switch parsed.name {
	case "new", "usage", "compact":
		return true
	}
	if _, ok := configuredCommands(ctx, s)[parsed.name]; ok {
		return true
	}
	_, ok = inlineSkillCommands(commandSkillToolset(s))[parsed.name]
	return ok
}

func (a *Agent) dispatchCommand(ctx context.Context, s *Session, prompt []acp.ContentBlock) ([]acp.ContentBlock, bool, error) {
	parsed, ok := parseSlashCommand(prompt)
	if !ok {
		return prompt, false, nil
	}
	name, args, attachments := parsed.name, parsed.args, parsed.attachments
	switch name {
	case "new":
		return nil, true, acp.NewInvalidParams("/new is not supported; use session/new to start a new conversation")
	case "usage", "compact":
		if len(attachments) != 0 || (name == "usage" && strings.TrimSpace(args) != "") {
			return nil, true, acp.NewInvalidParams("/" + name + " does not accept attachments or these arguments")
		}
		a.refreshCommands(ctx, s)
		if name == "usage" {
			return nil, true, a.showUsage(ctx, s)
		}
		return nil, true, a.compactSession(ctx, s, strings.TrimSpace(args))
	}

	cmd, ok := configuredCommands(ctx, s)[name]
	if !ok {
		st := commandSkillToolset(s)
		if st == nil || name == "" || strings.Contains(name, "/") || strings.IndexFunc(name, unicode.IsSpace) >= 0 {
			return prompt, false, nil
		}
		ref, ok := st.CommandSkillRef(name)
		if !ok {
			return prompt, false, nil
		}
		var content string
		var err error
		if rt, ok := s.rt.(sessionCommandRuntime); ok && s.sess != nil {
			content, err = rt.ReadSessionAgentInlineSkillContent(ctx, s.sess, name, ref)
		} else if sr, ok := s.rt.(runtime.SkillsRuntime); ok {
			content, err = sr.ReadSkillContent(ctx, s.sess, ref)
		} else {
			err = runtime.ErrUnsupported
		}
		if err != nil {
			return nil, true, fmt.Errorf("reading skill %q: %w", name, err)
		}
		request := "Use the following skill.\n\n"
		if args = strings.TrimSpace(args); args != "" {
			request += "User's request: " + args + "\n\n"
		}
		resolved := fmt.Sprintf("%s<skill name=%q>\n%s\n</skill>", request, name, content)
		return append([]acp.ContentBlock{acp.TextBlock(resolved)}, attachments...), false, nil
	}
	if !supportedCommand(cmd) {
		return nil, true, acp.NewInvalidParams("this command requires URL opening or dynamic expansion, which ACP does not support")
	}
	resolved := cmd.Instruction
	if args != "" {
		if resolved != "" {
			resolved += " "
		}
		resolved += args
	}
	if cmd.Agent != "" {
		s.commandMu.Lock()
		err := s.rt.SetCurrentAgent(ctx, cmd.Agent)
		if err == nil {
			s.commandGeneration++
		}
		s.commandMu.Unlock()
		if err != nil {
			return nil, true, acp.NewInvalidParams(fmt.Sprintf("cannot switch agent: %s", err))
		}
		a.refreshCommands(ctx, s)
		a.refreshConfiguration(ctx, s)
	}
	if resolved == "" && len(attachments) == 0 {
		return nil, true, nil
	}
	result := make([]acp.ContentBlock, 0, 1+len(attachments))
	if resolved != "" {
		result = append(result, acp.TextBlock(resolved))
	}
	return append(result, attachments...), false, nil
}

func (a *Agent) showUsage(ctx context.Context, s *Session) error {
	usage := s.currentUsage(s.rt.CurrentAgentName(ctx))
	limit := usage.ContextLimit
	if err := a.emitUsage(ctx, s.id, usage); err != nil {
		return err
	}
	capacity := "context limit unknown"
	if limit > 0 {
		capacity = fmt.Sprintf("last reported limit %d", limit)
	}
	return a.sendUpdate(ctx, s.id, acp.UpdateAgentMessageText(fmt.Sprintf("Current context: %d tokens (%s). Session cost: $%.6f USD.", usage.ContextLength, capacity, usage.Cost)))
}

func (a *Agent) emitUsage(ctx context.Context, sid string, usage *runtime.Usage) error {
	if usage == nil || usage.ContextLimit <= 0 {
		return nil
	}
	update := acp.SessionUsageUpdate{SessionUpdate: "usage_update", Size: usage.ContextLimit, Used: usage.ContextLength}
	if usage.Cost > 0 {
		update.Cost = &acp.Cost{Amount: usage.Cost, Currency: "USD"}
	}
	return a.sendUpdate(ctx, sid, acp.SessionUpdate{UsageUpdate: &update})
}

func (a *Agent) compactSession(ctx context.Context, s *Session, instruction string) error {
	compactCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	var resultErr error
	var pendingCompactions []string
	outcome := runtime.CompactionOutcomeSkipped
	s.rt.Summarize(compactCtx, s.sess, instruction, runtime.EventSinkFunc(func(event runtime.Event) {
		mu.Lock()
		defer mu.Unlock()
		var usage *runtime.Usage
		if e, ok := event.(*runtime.TokenUsageEvent); ok {
			usage = s.recordUsage(e)
		}
		if resultErr != nil {
			return
		}
		if compactCtx.Err() != nil {
			if e, ok := event.(*runtime.SessionSummaryEvent); ok && e.SessionID == s.sess.ID && e.CompactionID != "" {
				pendingCompactions = append(pendingCompactions, e.CompactionID)
			}
			return
		}
		// Untagged events are root-scoped by convention (see app.isRootSessionEvent).
		if scoped, ok := event.(runtime.SessionScoped); ok && scoped.GetSessionID() != "" && scoped.GetSessionID() != s.sess.ID {
			return
		}
		switch e := event.(type) {
		case *runtime.ErrorEvent:
			resultErr = runtimePromptError(s.sess.ID, "compaction_failed", e.Error)
		case *runtime.SessionCompactionEvent:
			if e.Status == "completed" {
				outcome = e.Outcome
			}
		case *runtime.SessionSummaryEvent:
			if e.SessionID == s.sess.ID && e.CompactionID != "" {
				if err := a.emitCompactionCompleted(compactCtx, s.id, e.CompactionID); err != nil {
					if ctx.Err() != nil {
						pendingCompactions = append(pendingCompactions, e.CompactionID)
					} else {
						resultErr = err
					}
				}
			}
		case *runtime.TokenUsageEvent:
			resultErr = a.emitUsage(compactCtx, s.id, usage)
		case *runtime.WarningEvent:
			resultErr = a.sendWarning(compactCtx, s.id, e.Message, "Warning: "+e.Message)
		}
		if resultErr != nil {
			cancel()
		}
	}))
	mu.Lock()
	defer mu.Unlock()
	if resultErr != nil {
		return resultErr
	}
	if len(pendingCompactions) > 0 {
		cleanupCtx, stopCleanup := context.WithTimeout(context.WithoutCancel(ctx), a.compactionTeardownBudget())
		defer stopCleanup()
		for _, id := range pendingCompactions {
			if err := a.emitCompactionCompleted(cleanupCtx, s.id, id); err != nil {
				slog.DebugContext(cleanupCtx, "Failed to emit committed compaction marker during teardown", "session_id", s.id, "error", err)
				break
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	message := "Compaction skipped."
	switch outcome {
	case runtime.CompactionOutcomeApplied, "":
		message = "Session history compacted."
	case runtime.CompactionOutcomeFailed:
		return runtimePromptError(s.sess.ID, "compaction_failed", "Session compaction failed")
	}
	return a.sendUpdate(ctx, s.id, acp.UpdateAgentMessageText(message))
}
