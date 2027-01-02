package agent

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/internal/sessioncleanup"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/worktree"
)

const (
	ToolNameRunBackgroundAgent   = "run_background_agent"
	ToolNameListBackgroundAgents = "list_background_agents"
	ToolNameViewBackgroundAgent  = "view_background_agent"
	ToolNameStopBackgroundAgent  = "stop_background_agent"
	ToolNameWaitBackgroundAgents = "wait_background_agents"
)

const (
	// maxConcurrentTasks is the maximum number of simultaneously running background agent tasks.
	maxConcurrentTasks = 20
	// maxTotalTasks caps total stored tasks (running + completed) to prevent unbounded memory growth.
	maxTotalTasks = 100
	// maxOutputBytes caps the live output buffer per task, mirroring the shell tool's limit.
	maxOutputBytes = 10 * 1024 * 1024 // 10 MB
)

// CreateToolSet is used by the tools registry.
func CreateToolSet() (tools.ToolSet, error) {
	return New(), nil
}

// RunBackgroundAgentArgs specifies the parameters for dispatching a sub-agent task asynchronously.
type RunBackgroundAgentArgs struct {
	Worktree       bool   `json:"worktree,omitempty" jsonschema:"Run in a new isolated git worktree branched from the calling session current HEAD. Uncommitted changes are not copied. The worktree and branch are retained for the caller to inspect and merge."`
	Agent          string `json:"agent" jsonschema:"The name of the sub-agent to run in the background."`
	Task           string `json:"task" jsonschema:"A clear and concise description of the task the agent should achieve."`
	ExpectedOutput string `json:"expected_output,omitempty" jsonschema:"The expected output from the agent (optional)."`
}

// ViewBackgroundAgentArgs specifies the task ID to inspect.
type ViewBackgroundAgentArgs struct {
	TaskID string `json:"task_id" jsonschema:"The ID of the background agent task to view."`
}

// StopBackgroundAgentArgs specifies the task ID to cancel.
type StopBackgroundAgentArgs struct {
	TaskID string `json:"task_id" jsonschema:"The ID of the background agent task to stop."`
}

// RunParams holds the parameters for running a sub-agent.
type RunParams struct {
	Worktree       bool
	OnWorktree     func(*worktree.Worktree)
	AgentName      string
	Task           string
	ExpectedOutput string
	ParentSession  *session.Session
	OnContent      func(content string)
}

// RunResult holds the outcome of a sub-agent execution.
type RunResult struct {
	Result string // final assistant message on completion
	ErrMsg string // error detail if failed
}

// Runner abstracts the runtime dependency for background agent execution.
//
// Runners may additionally implement [SessionSubAgentResolver]; HandleRun
// prefers it for target validation. The legacy CurrentAgentSubAgentNames
// method stays required so existing out-of-tree Runner implementations
// remain source-compatible.
type Runner interface {
	// CurrentAgentSubAgentNames returns the names of the current agent's sub-agents.
	CurrentAgentSubAgentNames() []string
	// RunAgent starts a sub-agent and blocks until completion or cancellation.
	RunAgent(ctx context.Context, params RunParams) *RunResult
}

// SessionSubAgentResolver is an optional interface a [Runner] may implement
// to resolve dispatchable sub-agents from the calling session instead of
// shared current-agent state. A pinned background session resolves to its
// pinned agent, so a nested run_background_agent dispatched from a detached
// background task validates against the actual caller, not whatever the
// concurrent foreground loop's current agent points at (#3886).
// LocalRuntime implements it.
type SessionSubAgentResolver interface {
	// SubAgentNames returns the names of the sub-agents the given session's
	// agent may dispatch to.
	SubAgentNames(sess *session.Session) []string
}

// TaskRetainer is an optional interface a [Runner] may implement to retain
// per-run resources (such as a durable run's live budget) synchronously when a
// background task is admitted, before its detached goroutine starts. The
// returned release function is deferred inside the task goroutine.
type TaskRetainer interface {
	RetainTask(ctx context.Context) func()
}

// taskStatus represents the lifecycle state of a background agent task.
type taskStatus int32

const (
	taskRunning taskStatus = iota
	taskCompleted
	taskStopped
	taskFailed
)

// String returns a human-readable name for the status.
func (s taskStatus) String() string {
	switch s {
	case taskRunning:
		return "running"
	case taskCompleted:
		return "completed"
	case taskStopped:
		return "stopped"
	case taskFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// task tracks a single background sub-agent execution.
type task struct {
	id              string
	agentName       string
	parentSessionID string

	cancel    context.CancelFunc
	done      chan struct{} // Closed after execution and cleanup, not when cancellation is requested.
	startTime time.Time
	status    atomic.Int32
	result    string
	errMsg    string

	// outputMu protects output, outputBytes, viewCount, and lastViewedOutputBytes.
	worktree              *worktree.Worktree // guarded by outputMu
	outputMu              sync.RWMutex
	output                strings.Builder
	outputBytes           int
	viewCount             int
	lastViewedOutputBytes int
}

func (t *task) loadStatus() taskStatus {
	return taskStatus(t.status.Load())
}

func (t *task) storeStatus(s taskStatus) {
	t.status.Store(int32(s))
}

func (t *task) finish(next taskStatus) bool {
	return t.status.CompareAndSwap(int32(taskRunning), int32(next))
}

// writeOutput appends content to the task's live output buffer, respecting the
// maxOutputBytes cap. It is safe for concurrent use.
func (t *task) writeOutput(content string) {
	t.outputMu.Lock()
	defer t.outputMu.Unlock()

	if t.outputBytes < maxOutputBytes {
		n, _ := t.output.WriteString(content)
		t.outputBytes += n
	}
}

// formatView builds the human-readable output section for HandleView.
// It covers all terminal and in-progress states. The caller supplies the
// pre-loaded status and elapsed duration.
func (t *task) formatView(status taskStatus, elapsed time.Duration) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Task ID: %s\n", t.id)
	fmt.Fprintf(&out, "Agent:   %s\n", t.agentName)
	fmt.Fprintf(&out, "Status:  %s\n", status)
	fmt.Fprintf(&out, "Runtime: %s\n", elapsed)
	out.WriteString(t.worktreeSummary())
	out.WriteString("\n--- Output ---\n")

	switch status {
	case taskCompleted:
		if t.result != "" {
			out.WriteString(t.result)
		} else {
			out.WriteString("<no output>")
		}

	case taskFailed:
		out.WriteString("<task failed>")
		if t.errMsg != "" {
			fmt.Fprintf(&out, "\nError: %s", t.errMsg)
		}

	case taskStopped:
		out.WriteString("<task was stopped>")

	default: // taskRunning (or any unexpected value)
		t.outputMu.Lock()
		progress := t.output.String()
		truncated := t.outputBytes >= maxOutputBytes
		currentBytes := t.outputBytes

		if currentBytes == t.lastViewedOutputBytes {
			t.viewCount++
		} else {
			t.viewCount = 1
			t.lastViewedOutputBytes = currentBytes
		}
		viewCount := t.viewCount
		t.outputMu.Unlock()

		if progress != "" {
			out.WriteString(progress)
			if truncated {
				out.WriteString("\n\n[output truncated at 10MB limit — still running...]")
			} else {
				out.WriteString("\n\n[still running...]")
			}
		} else {
			out.WriteString("<no output yet — still running>")
		}
		if viewCount > 1 {
			fmt.Fprintf(&out, "\n\n[No new output since last check — poll #%d]", viewCount)
		}
	}

	return out.String()
}

func (t *task) setWorktree(wt *worktree.Worktree) {
	t.outputMu.Lock()
	defer t.outputMu.Unlock()
	if wt != nil {
		t.worktree = new(*wt)
	}
}

func (t *task) worktreeSnapshot() *worktree.Worktree {
	t.outputMu.RLock()
	defer t.outputMu.RUnlock()
	if t.worktree == nil {
		return nil
	}
	return new(*t.worktree)
}

func (t *task) worktreeSummary() string {
	if wt := t.worktreeSnapshot(); wt != nil {
		var summary strings.Builder
		fmt.Fprintf(&summary, "Worktree: %s\nBranch:   %s\nBase:     %s\nRetained for inspection and merging; only committed changes can be merged.\n", wt.Dir, wt.Branch, wt.BaseCommit)
		for _, warning := range wt.Warnings {
			fmt.Fprintf(&summary, "Warning: %s\n", warning)
		}
		return summary.String()
	}
	return ""
}

// Handler owns all background agent tasks and provides tool handlers.
type Handler struct {
	runner Runner
	wg     sync.WaitGroup
	tasks  *concurrent.Map[string, *task]

	admissionMu sync.Mutex
	activeTasks int
	stopping    bool
}

// NewHandler creates a new Handler with the given Runner.
func NewHandler(runner Runner) *Handler {
	return &Handler{
		runner: runner,
		tasks:  concurrent.NewMap[string, *task](),
	}
}

func newTaskID() string {
	return "agent_task_" + uuid.NewV4().String()
}

func (h *Handler) runningTaskCount() int {
	var count int
	h.tasks.Range(func(_ string, t *task) bool {
		if t.loadStatus() == taskRunning {
			count++
		}
		return true
	})
	return count
}

func (h *Handler) totalTaskCount() int {
	return h.tasks.Length()
}

func (h *Handler) pruneCompleted() {
	h.admissionMu.Lock()
	defer h.admissionMu.Unlock()
	h.pruneCompletedLocked()
}

func (h *Handler) pruneCompletedLocked() {
	var toDelete []string
	h.tasks.Range(func(id string, t *task) bool {
		select {
		case <-t.done:
			toDelete = append(toDelete, id)
		default:
		}
		return true
	})
	for _, id := range toDelete {
		h.tasks.Delete(id)
	}
}

// subAgentNames resolves the sub-agents the calling session's agent may
// dispatch to. The session-aware resolver is preferred when the Runner
// implements it (LocalRuntime does, so nested background dispatch validates
// against the pinned caller — #3886); the legacy shared current-agent method
// is the compatibility fallback for Runners that predate
// SessionSubAgentResolver.
func (h *Handler) subAgentNames(sess *session.Session) []string {
	if resolver, ok := h.runner.(SessionSubAgentResolver); ok {
		return resolver.SubAgentNames(sess)
	}
	return h.runner.CurrentAgentSubAgentNames()
}

// HandleRun starts a sub-agent task asynchronously and returns a task ID immediately.
func (h *Handler) HandleRun(ctx context.Context, sess *session.Session, toolCall tools.ToolCall) (*tools.ToolCallResult, error) {
	var params RunBackgroundAgentArgs
	if err := tools.UnmarshalToolArguments(ctx, toolCall, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}

	if strings.TrimSpace(params.Agent) == "" {
		return tools.ResultError("agent name must not be empty"), nil
	}
	if strings.TrimSpace(params.Task) == "" {
		return tools.ResultError("task must not be empty"), nil
	}

	subAgentNames := h.subAgentNames(sess)
	if !slices.Contains(subAgentNames, params.Agent) {
		if len(subAgentNames) > 0 {
			return tools.ResultError(fmt.Sprintf("agent %q is not in the sub-agents list. Available: %s", params.Agent, strings.Join(subAgentNames, ", "))), nil
		}
		return tools.ResultError(fmt.Sprintf("agent %q is not in the sub-agents list. This agent has no sub-agents configured.", params.Agent)), nil
	}

	// Admission, insertion, and pruning are one transaction. StopAll uses the
	// same lock to prevent Wait racing a new WaitGroup task.
	h.admissionMu.Lock()
	if h.stopping {
		h.admissionMu.Unlock()
		return tools.ResultError("background agent handler is stopping"), nil
	}
	if h.activeTasks >= maxConcurrentTasks {
		h.admissionMu.Unlock()
		return tools.ResultError(fmt.Sprintf("maximum concurrent background agent tasks (%d) reached; stop or wait for existing tasks to complete", maxConcurrentTasks)), nil
	}
	if h.totalTaskCount() >= maxTotalTasks {
		h.pruneCompletedLocked()
		if h.totalTaskCount() >= maxTotalTasks {
			h.admissionMu.Unlock()
			return tools.ResultError(fmt.Sprintf("maximum total background agent tasks (%d) reached; view and discard old tasks first", maxTotalTasks)), nil
		}
	}
	h.activeTasks++

	taskID := newTaskID()

	// Use WithoutCancel so the background task is not killed when the
	// parent message context is cancelled (e.g. the user sends a new
	// message in the TUI). The task can still be explicitly stopped
	// via HandleStop which calls cancel().
	taskCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))

	// Capture a link to the current trace so the background task's
	// new root trace can be navigated back to the spawning agent in
	// observability-svc. The parent span context comes from the
	// active `runtime.tool.call` span; the link survives even after
	// that span ends, while a child-span relationship would not.
	parentSpanContext := trace.SpanContextFromContext(ctx)

	var parentSessionID string
	if sess != nil {
		parentSessionID = sess.ID
	}

	t := &task{
		id:              taskID,
		agentName:       params.Agent,
		parentSessionID: parentSessionID,
		cancel:          cancel,
		done:            make(chan struct{}),
		startTime:       time.Now(),
	}
	t.storeStatus(taskRunning)
	h.tasks.Store(taskID, t)

	releaseSession := sessioncleanup.Retain(ctx)
	var releaseTask func()
	if retainer, ok := h.runner.(TaskRetainer); ok {
		releaseTask = retainer.RetainTask(ctx)
	}
	h.wg.Go(func() {
		defer close(t.done)
		defer h.releaseAdmission()
		if releaseTask != nil {
			defer releaseTask()
		}
		defer releaseSession()
		defer cancel()

		// Each background task starts its own trace (WithNewRoot)
		// because it outlives the spawning request — making it a
		// child would leave a span open after the parent ended.
		// A span link preserves navigability from the spawning
		// trace to the background task.
		spanAttrs := []attribute.KeyValue{
			attribute.String("cagent.background_agent.task_id", taskID),
			attribute.String("cagent.background_agent.agent", params.Agent),
		}
		// Stamp gen_ai.conversation.id directly: WithNewRoot resets the
		// span context but baggage flows through context.WithoutCancel,
		// so the id is reachable yet would not appear as a span attr
		// without an explicit lift.
		if convID := genai.ConversationIDFromContext(taskCtx); convID != "" {
			spanAttrs = append(spanAttrs, attribute.String(genai.AttrConversationID, convID))
		}
		startOpts := []trace.SpanStartOption{
			trace.WithSpanKind(trace.SpanKindInternal),
			trace.WithNewRoot(),
			trace.WithAttributes(spanAttrs...),
		}
		if parentSpanContext.IsValid() {
			startOpts = append(startOpts, trace.WithLinks(trace.Link{
				SpanContext: parentSpanContext,
				Attributes: []attribute.KeyValue{
					attribute.String("cagent.link.kind", "spawned_from"),
				},
			}))
		}
		// Static span name; the agent name lives in the
		// `cagent.background_agent.agent` attribute. Putting the
		// user-defined agent name into the span name itself would
		// blow up Tempo's operation-name index when many agents are
		// configured.
		tracedCtx, span := otel.Tracer("github.com/docker/docker-agent/pkg/tools/builtin/agent").Start(
			taskCtx,
			"background_agent.run",
			startOpts...,
		)
		defer span.End()

		slog.DebugContext(tracedCtx, "Starting background agent task", "task_id", taskID, "agent", params.Agent)

		result := h.runner.RunAgent(tracedCtx, RunParams{
			Worktree:       params.Worktree,
			OnWorktree:     t.setWorktree,
			AgentName:      params.Agent,
			Task:           params.Task,
			ExpectedOutput: params.ExpectedOutput,
			ParentSession:  sess,
			OnContent:      t.writeOutput,
		})

		if result.ErrMsg != "" {
			t.errMsg = result.ErrMsg
			if !t.finish(taskFailed) {
				return
			}
			span.SetStatus(codes.Error, result.ErrMsg)
			span.SetAttributes(
				attribute.String("error.type", "agent_error"),
				attribute.String("cagent.background_agent.outcome", "failed"),
			)
			slog.DebugContext(tracedCtx, "Background agent task failed", "task_id", taskID, "agent", params.Agent, "error", result.ErrMsg)
			return
		}

		if tracedCtx.Err() != nil && t.loadStatus() == taskRunning {
			t.storeStatus(taskStopped)
			span.SetAttributes(attribute.String("cagent.background_agent.outcome", "stopped"))
			slog.DebugContext(tracedCtx, "Background agent task stopped", "task_id", taskID)
			return
		}

		// Write result before CAS so readers who observe taskCompleted
		// always see the populated result field.
		t.result = result.Result
		if t.finish(taskCompleted) {
			span.SetAttributes(attribute.String("cagent.background_agent.outcome", "completed"))
			slog.DebugContext(tracedCtx, "Background agent task completed", "task_id", taskID, "agent", params.Agent)
		}
	})
	h.admissionMu.Unlock()

	return tools.ResultSuccess(fmt.Sprintf("Background agent task started with ID: %s\nAgent: %s\nTask: %s",
		taskID, params.Agent, params.Task)), nil
}

// RunningTask is a read-only snapshot of an active background sub-agent task.
type RunningTask struct {
	ID              string
	AgentName       string
	ParentSessionID string
	StartTime       time.Time
}

// RunningTasks returns a deterministic snapshot of currently running background agent tasks.
func (h *Handler) RunningTasks() []RunningTask {
	if h == nil {
		return nil
	}

	var running []RunningTask
	h.tasks.Range(func(_ string, t *task) bool {
		if t.loadStatus() == taskRunning {
			running = append(running, RunningTask{
				ID:              t.id,
				AgentName:       t.agentName,
				ParentSessionID: t.parentSessionID,
				StartTime:       t.startTime,
			})
		}
		return true
	})

	slices.SortFunc(running, func(a, b RunningTask) int {
		if c := a.StartTime.Compare(b.StartTime); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return running
}

// HasActiveTasks includes admitted tasks that have not started or finished draining.
func (h *Handler) HasActiveTasks() bool {
	h.admissionMu.Lock()
	defer h.admissionMu.Unlock()
	return h.activeTasks != 0
}

func (h *Handler) releaseAdmission() {
	h.admissionMu.Lock()
	defer h.admissionMu.Unlock()
	h.activeTasks--
}

// HandleList lists all background agent tasks.
func (h *Handler) HandleList(_ context.Context, _ *session.Session, _ tools.ToolCall) (*tools.ToolCallResult, error) {
	var out strings.Builder
	out.WriteString("Background Agent Tasks:\n\n")

	var count int
	h.tasks.Range(func(_ string, t *task) bool {
		count++
		elapsed := time.Since(t.startTime).Round(time.Second)
		fmt.Fprintf(&out, "ID: %s\n", t.id)
		fmt.Fprintf(&out, "  Agent:   %s\n", t.agentName)
		fmt.Fprintf(&out, "  Status:  %s\n", t.loadStatus())
		fmt.Fprintf(&out, "  Runtime: %s\n", elapsed)
		out.WriteString(t.worktreeSummary())
		out.WriteString("\n")
		return true
	})

	if count == 0 {
		out.WriteString("No background agent tasks found.\n")
	}

	return tools.ResultSuccess(out.String()), nil
}

// HandleView returns the output and status of a specific background agent task.
func (h *Handler) HandleView(ctx context.Context, _ *session.Session, toolCall tools.ToolCall) (*tools.ToolCallResult, error) {
	var params ViewBackgroundAgentArgs
	if err := tools.UnmarshalToolArguments(ctx, toolCall, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}

	t, exists := h.tasks.Load(params.TaskID)
	if !exists {
		return tools.ResultError("task not found: " + params.TaskID), nil
	}

	status := t.loadStatus()
	elapsed := time.Since(t.startTime).Round(time.Second)

	return tools.ResultSuccess(t.formatView(status, elapsed)), nil
}

// HandleStop cancels a running background agent task.
func (h *Handler) HandleStop(ctx context.Context, _ *session.Session, toolCall tools.ToolCall) (*tools.ToolCallResult, error) {
	var params StopBackgroundAgentArgs
	if err := tools.UnmarshalToolArguments(ctx, toolCall, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}

	t, exists := h.tasks.Load(params.TaskID)
	if !exists {
		return tools.ResultError("task not found: " + params.TaskID), nil
	}

	if !t.finish(taskStopped) {
		return tools.ResultError(fmt.Sprintf("task %s is not running (status: %s)", params.TaskID, t.loadStatus())), nil
	}

	t.cancel()

	return tools.ResultSuccess(fmt.Sprintf("Background agent task %s stopped.", params.TaskID)), nil
}

// StopAll cancels all running tasks and waits for their goroutines to exit.
// Called during runtime shutdown to ensure clean teardown.
func (h *Handler) StopAll() {
	var cancels []context.CancelFunc
	h.admissionMu.Lock()
	h.stopping = true
	h.tasks.Range(func(_ string, t *task) bool {
		if t.finish(taskStopped) {
			cancels = append(cancels, t.cancel)
		}
		return true
	})
	h.admissionMu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	h.wg.Wait()
}

// RegisterHandlers adds all background agent tool handlers to the given
// dispatch map, keyed by tool name.
func (h *Handler) RegisterHandlers(register func(name string, fn func(context.Context, *session.Session, tools.ToolCall) (*tools.ToolCallResult, error))) {
	register(ToolNameRunBackgroundAgent, h.HandleRun)
	register(ToolNameListBackgroundAgents, h.HandleList)
	register(ToolNameViewBackgroundAgent, h.HandleView)
	register(ToolNameStopBackgroundAgent, h.HandleStop)
	register(ToolNameWaitBackgroundAgents, h.HandleWait)
}

// New returns a lightweight ToolSet for registering background agent
// tool definitions and instructions. It does not require a Runner and is
// suitable for use in the teamloader registry.
func New() tools.ToolSet {
	return &ToolSet{}
}

// ToolSet provides tool definitions and instructions without a Runner.
type ToolSet struct{}

func (t *ToolSet) Tools(context.Context) ([]tools.Tool, error) {
	return backgroundAgentTools(), nil
}

func (t *ToolSet) Instructions() string {
	return `# Background Agent Tasks

Use background agent tasks to dispatch work to sub-agents concurrently.

- **run_background_agent**: Start a command and return its task ID. Native sub-agents inherit the current session's safety policy and permissions; calls requiring confirmation are denied because background tasks are non-interactive. External harnesses enforce their own permission model.
- **list_background_agents**: Show all tasks with status and runtime
- **view_background_agent**: Get output and status of a task by task_id
- **stop_background_agent**: Terminate a task by task_id
- **wait_background_agents**: Join specified tasks and collect their results. Prefer this over polling; a timeout leaves the tasks running.

**Worktree isolation**: Use worktree: true for concurrent coding tasks in a git repository or an existing git worktree. Each task gets a separate checkout and branch from the caller's current HEAD; uncommitted changes are not copied. Relative paths resolve inside the new checkout. For isolated tasks, describe files relative to the repository rather than passing paths into the original checkout. Have each agent commit its changes (respecting the project's signing policy), then wait for all tasks, inspect the reported branches, and merge them one at a time in the parent checkout. Resolve conflicts and run tests at the top level. No automatic commit or merge is performed. Worktrees are retained even on failure or cancellation; remove them only after integrating or deliberately discarding their work. This is checkout isolation, not a security sandbox. Dispatch all background worktree tasks from the top-level orchestrator; nested background dispatch is not supported inside isolated tasks. External harness agents do not currently support this option.

**Notes**: Output capped at 10MB per task. All tasks auto-terminate when the agent stops.`
}

func backgroundAgentTools() []tools.Tool {
	return []tools.Tool{
		{
			Name:           ToolNameRunBackgroundAgent,
			RuntimeHandler: ToolNameRunBackgroundAgent,
			Category:       "transfer",
			Description: `Start a sub-agent task in the background and return immediately with a task ID.
Use this to dispatch work to multiple sub-agents concurrently. Native sub-agents inherit the current
session's safety policy and permissions; calls requiring confirmation are denied because background
tasks are non-interactive. External harnesses enforce their own permission model. Check progress with
view_background_agent, or join tasks and collect results with wait_background_agents instead of polling.
Set worktree to true to isolate coding changes on a separate git branch and checkout. The caller must
inspect and merge committed changes explicitly; worktrees are retained. External harnesses are not supported.`,
			Parameters:  tools.MustSchemaFor[RunBackgroundAgentArgs](),
			Annotations: tools.ToolAnnotations{Title: "Run Background Agent"},
		},
		{
			Name:           ToolNameListBackgroundAgents,
			RuntimeHandler: ToolNameListBackgroundAgents,
			Category:       "transfer",
			Description:    `List all background agent tasks with their status and runtime.`,
			Annotations: tools.ToolAnnotations{
				Title:        "List Background Agents",
				ReadOnlyHint: true,
			},
		},
		{
			Name:           ToolNameViewBackgroundAgent,
			RuntimeHandler: ToolNameViewBackgroundAgent,
			Category:       "transfer",
			Description:    `View the output and status of a specific background agent task by task ID. Returns live buffered output if still running, or the final result if complete.`,
			Parameters:     tools.MustSchemaFor[ViewBackgroundAgentArgs](),
			Annotations: tools.ToolAnnotations{
				Title:        "View Background Agent",
				ReadOnlyHint: true,
			},
		},
		{
			Name:           ToolNameWaitBackgroundAgents,
			RuntimeHandler: ToolNameWaitBackgroundAgents,
			Category:       "transfer",
			Description:    `Wait for all specified background agent tasks to finish and return their statuses and bounded outputs in task_ids order. Use this to join concurrent tasks instead of polling. Failed or stopped tasks do not end the wait early. Already-finished tasks return immediately. The timeout is shared by the whole group; timeout or cancellation of the wait does not stop the tasks. Check all_done before continuing dependent work; use view_background_agent for truncated output.`,
			Parameters:     tools.MustSchemaFor[WaitBackgroundAgentsArgs](),
			Annotations: tools.ToolAnnotations{
				Title:        "Wait for Background Agents",
				ReadOnlyHint: true,
			},
		},
		{
			Name:           ToolNameStopBackgroundAgent,
			RuntimeHandler: ToolNameStopBackgroundAgent,
			Category:       "transfer",
			Description:    `Stop a running background agent task by task ID.`,
			Parameters:     tools.MustSchemaFor[StopBackgroundAgentArgs](),
			Annotations: tools.ToolAnnotations{
				Title: "Stop Background Agent",
			},
		},
	}
}
