package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/skills"
	"github.com/docker/docker-agent/pkg/tools"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

// CurrentAgentSkills returns the available skills if skills are enabled for the current agent.
func (a *App) CurrentAgentSkills(ctx context.Context) []skills.Skill {
	sr, ok := a.runtime.(runtime.SkillsRuntime)
	if !ok {
		return nil
	}
	st := sr.CurrentAgentSkillsToolset()
	if st == nil {
		return nil
	}
	return st.Skills(ctx)
}

func (a *App) lookupSkillCommand(ctx context.Context, input string) (runtime.SkillsRuntime, skills.Skill, string, bool) {
	if !strings.HasPrefix(input, "/") {
		return nil, skills.Skill{}, "", false
	}

	sr, ok := a.runtime.(runtime.SkillsRuntime)
	if !ok {
		return nil, skills.Skill{}, "", false
	}
	st := sr.CurrentAgentSkillsToolset()
	if st == nil {
		return nil, skills.Skill{}, "", false
	}

	cmd, arg, _ := strings.Cut(input[1:], " ")
	arg = strings.TrimSpace(arg)

	for _, skill := range st.Skills(ctx) {
		if skill.Name == cmd {
			return sr, skill, arg, true
		}
	}

	return nil, skills.Skill{}, "", false
}

// ResolveSkillCommand checks if the input matches a skill slash command (e.g. /skill-name args).
// If matched, it reads the skill content and returns the resolved prompt. Otherwise returns "".
//
// Fork-mode skills are NOT resolved here; chat dispatches them via
// SkillCommandFork + RunSkillFork to keep the parent transcript clean.
func (a *App) ResolveSkillCommand(ctx context.Context, input string) (string, error) {
	sr, skill, arg, ok := a.lookupSkillCommand(ctx, input)
	if !ok {
		return "", nil
	}

	if skill.IsFork() {
		// Fall through to ResolveCommand for non-chat callers; the
		// chat layer already routed fork-mode skills via
		// SkillCommandFork before reaching this point.
		return "", nil
	}

	// NopRuntime refuses the commands the body embeds instead of running
	// them: input resolution is synchronous inside the UI loop, so there is
	// no way to raise an approval prompt here. Each refusal is inlined in
	// the content the agent receives, and the agent can still run the
	// command itself through its own (gated) shell tool.
	content, err := sr.ReadSkillContent(ctx, a.session, skill.Name)
	if err != nil {
		return "", fmt.Errorf("reading skill %q: %w", skill.Name, err)
	}

	if arg != "" {
		return fmt.Sprintf("Use the following skill.\n\nUser's request: %s\n\n<skill name=%q>\n%s\n</skill>", arg, skill.Name, content), nil
	}
	return fmt.Sprintf("Use the following skill.\n\n<skill name=%q>\n%s\n</skill>", skill.Name, content), nil
}

// SkillCommandFork returns (skillName, task, true) when input is a slash
// command for a `context: fork` skill, otherwise (_, _, false). Chat layers
// must call this before ResolveInput and route to RunSkillFork on a hit.
func (a *App) SkillCommandFork(ctx context.Context, input string) (skillName, task string, ok bool) {
	_, skill, arg, found := a.lookupSkillCommand(ctx, input)
	if !found || !skill.IsFork() {
		return "", "", false
	}
	return skill.Name, arg, true
}

// RunSkillFork dispatches a fork-mode skill in an isolated sub-session of
// the current parent. The parent gains a SubSession item once the runtime
// opens the child; the sub-session's first user message is the expanded
// SKILL.md body. Companion of SkillCommandFork.
func (a *App) RunSkillFork(ctx context.Context, cancel context.CancelFunc, skillName, task string, _ []messages.Attachment) {
	ctx = a.operationContext(ctx)
	ctx = a.ensureEventContext(ctx)
	a.cancel = cancel
	// Snapshot the session like Run does: the goroutines below outlive any
	// concurrent ReplaceSession and must keep working against this session.
	sess := a.session

	// Mirrors App.Run's drain loop: forward events to the App bus and
	// always let StreamStoppedEvent through, even after ctx cancellation,
	// so the supervisor marks the session idle.
	go func() {
		events := make(chan runtime.Event, defaultRuntimeEventBuffer)
		var failed atomic.Bool
		go func() {
			defer close(events)
			var (
				result *tools.ToolCallResult
				err    error
			)
			if sr, ok := a.runtime.(runtime.SkillsRuntime); ok {
				result, err = sr.RunSkillFork(ctx, sess, skillstool.RunSkillArgs{
					Name: skillName,
					Task: task,
				}, runtime.NewChannelSink(events))
			} else {
				err = runtime.ErrUnsupported
			}
			switch {
			case errors.Is(err, runtime.ErrUnsupported):
				slog.WarnContext(ctx, "Runtime does not support fork-mode skills; skill not executed", "skill", skillName)
				failed.Store(true)
				a.sendEvent(ctx, runtime.Error(fmt.Sprintf("Skill %q cannot run: this runtime does not support fork-mode skills.", skillName)))
			case err != nil:
				slog.ErrorContext(ctx, "Failed to run fork-mode skill", "skill", skillName, "error", err)
				failed.Store(true)
				a.sendEvent(ctx, runtime.Error(fmt.Sprintf("Skill %q failed: %v", skillName, err)))
			case result != nil && result.IsError:
				failed.Store(true)
				a.sendEvent(ctx, runtime.Error(result.Output))
			}
		}()

		// sawStop tracks ANY StreamStoppedEvent forwarded here — unlike
		// forwardRunStreamEvents' root-only rule (#4136), every event on this
		// channel belongs to the fork's own sub-session, so a root-session
		// check would always be false here and synthesize a spurious
		// duplicate stop on every fork run, successful or not.
		var (
			sawStop       bool
			lastSessionID string
			agentName     string
		)
		for event := range events {
			if scoped, ok := event.(runtime.SessionScoped); ok {
				if id := scoped.GetSessionID(); id != "" {
					lastSessionID = id
				}
			}
			if name := event.GetAgentName(); name != "" {
				agentName = name
			}
			if _, ok := event.(*runtime.StreamStoppedEvent); ok {
				sawStop = true
			}

			if ctx.Err() != nil {
				if _, ok := event.(*runtime.StreamStoppedEvent); ok {
					// ctx is cancelled; detach cancellation but keep its trace
					// context so the stop event still reaches subscribers.
					a.sendEvent(context.WithoutCancel(ctx), event)
				}
				continue
			}
			a.sendEvent(ctx, event)
		}

		if !sawStop {
			a.synthesizeStreamStopped(ctx, cmp.Or(lastSessionID, sess.ID), agentName, failed.Load())
		}
	}()
}

// ResolveInput resolves the user input by trying skill commands first,
// then agent commands. Returns the resolved content ready to send to the agent.
func (a *App) ResolveInput(ctx context.Context, input string) string {
	return a.ResolveInputForSession(ctx, a.session, input)
}

// ResolveInputForSession is ResolveInput for input typed in sess, which the
// app may have left by the time the input is resolved.
func (a *App) ResolveInputForSession(ctx context.Context, sess *session.Session, input string) string {
	if resolved, err := a.ResolveSkillCommand(ctx, input); err != nil {
		return fmt.Sprintf("Error loading skill: %v", err)
	} else if resolved != "" {
		return resolved
	}

	return runtime.ResolveSessionCommand(ctx, a.runtime, sess, input)
}
