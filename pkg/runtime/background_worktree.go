package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
	"github.com/docker/docker-agent/pkg/worktree"
)

// backgroundWorktree is the isolated checkout a background task works in.
type backgroundWorktree struct {
	tree         *worktree.Worktree
	instructions string
}

// worktreePrompt is inheritable context, not ownership of an execution runtime.
type worktreePrompt struct {
	setupContext          string
	isolationInstructions string
}

func (w *backgroundWorktree) prompt() worktreePrompt {
	wt := w.tree
	return worktreePrompt{setupContext: w.instructions, isolationInstructions: fmt.Sprintf("You are working in an isolated git worktree at %s on branch %s, based on commit %s. Resolve repository-relative files inside this checkout. Translate repository paths from the original checkout at %s to this checkout; do not treat source-checkout paths in the task as edit targets. Attached files are read-only inputs at their original paths. Do not edit or merge into the original checkout. Commit your completed changes on this branch, following the project signing policy, and report the branch and commit IDs to the calling agent. The calling agent will review and merge your changes. Uncommitted changes from the original checkout are not present.", wt.Dir, wt.Branch, wt.BaseCommit, wt.SourceDir)}
}

// prepareBackgroundWorktree creates a background task's isolated checkout,
// and the runtime the task runs on there, with a team of its own.
func (d *delegationRunner) prepareBackgroundWorktree(ctx context.Context, params agenttool.RunParams) (*backgroundWorktree, *LocalRuntime, error) {
	r := d.rt
	ctx = tools.WithoutInteractivePrompts(ctx)
	target, err := r.team.Agent(params.AgentName)
	if err != nil {
		return nil, nil, err
	}
	if target.HasHarness() {
		return nil, nil, fmt.Errorf("external harness agent %q does not support isolated background worktrees", params.AgentName)
	}
	var lookup session.Lookup
	if r.sessionStore != nil {
		lookup = r.sessionStore.GetSession
	}
	dir, err := session.ResolveWorkingDir(ctx, params.ParentSession, lookup)
	if err != nil {
		return nil, nil, fmt.Errorf("creating background worktree: %w", err)
	}
	wt, err := worktree.Create(ctx, dir, "agent-"+uuid.NewV4().String(), worktree.WithRoot(d.worktreeRoot))
	if err != nil {
		return nil, nil, fmt.Errorf("creating background worktree: %w", err)
	}
	if params.OnWorktree != nil {
		params.OnWorktree(wt)
	}
	for _, warning := range wt.Warnings {
		slog.WarnContext(ctx, warning, "worktree", wt.Dir)
	}
	// Keep the checkout even on setup failure: hooks may already have written files.
	fail := func(err error) (*backgroundWorktree, *LocalRuntime, error) {
		return nil, nil, fmt.Errorf("background worktree retained at %s (branch %s): %w", wt.Dir, wt.Branch, err)
	}
	var instructions string
	if executor := r.hooks.exec(target); executor != nil && executor.Has(hooks.EventWorktreeCreate) {
		result, err := executor.ForWorkingDir(wt.Dir).Dispatch(ctx, hooks.EventWorktreeCreate, &hooks.Input{
			AgentName: params.AgentName, Cwd: wt.Dir, ParentSessionID: params.ParentSession.ID,
			WorktreePath: wt.Dir, WorktreeBranch: wt.Branch, WorktreeSourceDir: wt.SourceDir,
		})
		if err != nil {
			return fail(err)
		}
		if !result.Allowed {
			return fail(fmt.Errorf("worktree_create hook blocked the task: %s", result.Message))
		}
		instructions = result.AdditionalContext
		if params.OnContent != nil && result.SystemMessage != "" {
			params.OnContent(result.SystemMessage)
		}
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	isolatedTeam, err := r.team.ForWorkingDir(ctx, wt.Dir)
	if err != nil {
		return fail(err)
	}
	for _, name := range isolatedTeam.AgentNames() {
		a, _ := isolatedTeam.Agent(name)
		// Response-cache keys do not include the delegated task or checkout.
		agent.WithCache(nil)(a)
	}
	// Nobody answers an isolated task's questions; it refuses nested tasks.
	isolated, err := d.deriveBackground(ctx, isolatedTeam, params.AgentName,
		WithWorkingDir(wt.Dir), WithNonInteractive(true))
	if err != nil {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if stopErr := isolatedTeam.Dispose(stopCtx); stopErr != nil {
			slog.WarnContext(ctx, "Failed to stop isolated toolsets", "error", stopErr)
		}
		return fail(err)
	}
	isolated.delegation.isolatedWorktree = true
	workspace := &backgroundWorktree{tree: wt, instructions: instructions}
	isolated.delegation.worktreePrompt = workspace.prompt()
	return workspace, isolated, nil
}
