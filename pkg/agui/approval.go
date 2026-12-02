package agui

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"

	"github.com/docker/docker-agent/pkg/permissions"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/toolapproval"
	"github.com/docker/docker-agent/pkg/tools"
)

const (
	// defaultApprovalTTL bounds how long a run waits for its interrupt to be
	// resolved before it is canceled.
	defaultApprovalTTL = time.Hour

	approvalJanitorInterval = time.Minute

	// defaultInterruptHold bounds how long an interrupt waits for the calls of
	// its batch still running: one of them may itself wait for an approval.
	defaultInterruptHold = 5 * time.Second

	interruptReasonToolCall = "tool_call"

	// grantScope names where an approve-in-context grant applies.
	grantScope = "thread (threadId)"

	// toolExecutionKey marks a server-owned tool: the client must not answer
	// the call itself.
	toolExecutionKey = "ag-ui:tool-execution"
)

// liveRun is a runtime and the event stream of its run. Whoever holds it owns
// the run: the request streaming it, or the registry while it is parked.
type liveRun struct {
	rt     runner
	sess   *session.Session
	ctx    context.Context //nolint:containedctx // the run's own context, detached from the request
	cancel context.CancelFunc
	events <-chan runtime.Event
	// release frees the thread and the shutdown slot of the run, once.
	release func()
}

// parkedRun is a run paused on a tool call that needs approval.
type parkedRun struct {
	*liveRun

	threadID    string
	interruptID string
	call        tools.ToolCall
	// toolCallID is the wire ID of call.
	toolCallID string
	// grant is the permission pattern approve-in-context stores; "" disables it.
	grant string
	// pendingCalls are the tool calls of the run that have no result yet.
	pendingCalls *pausedCalls
	expiresAt    time.Time
}

// cancelAndDrain cancels the run. A pending call that ran keeps its result
// for the run that abandons the interrupt: that run waits for the thread,
// released once drained.
func (p *parkedRun) cancelAndDrain() {
	p.cancel()
	for event := range p.events {
		p.pendingCalls.record(event)
	}
	p.release()
}

func (p *parkedRun) interrupt() types.Interrupt {
	responseSchema := toolapproval.ResponseSchema(p.grant, grantScope)
	properties := responseSchema["properties"].(map[string]any)
	// What is validated is what is advertised: no other field is accepted.
	responseSchema["additionalProperties"] = false
	metadata := types.Metadata{
		toolExecutionKey: "server",
		"toolName":       p.call.Function.Name,
		// Raw: the arguments may not decode, and some tools repair and run them.
		"arguments": p.call.Function.Arguments,
	}
	if p.grant != "" {
		properties["grant"] = map[string]any{
			"type":        "string",
			"const":       p.grant,
			"description": "Optional: the permission pattern approve-in-context stores",
		}
		metadata["grant"] = p.grant
		metadata["grantLabel"] = "allow " + permissions.PatternLabel(p.grant) + " in this thread"
	}
	return types.Interrupt{
		ID:             p.interruptID,
		Reason:         interruptReasonToolCall,
		Message:        fmt.Sprintf("Tool %q requires approval", p.call.Function.Name),
		ToolCallID:     p.toolCallID,
		ResponseSchema: responseSchema,
		ExpiresAt:      p.expiresAt.UTC().Format(time.RFC3339),
		Metadata:       metadata,
	}
}

// expiredInterrupt remembers an interrupt dropped by the TTL, so a late
// resume is told it expired and abandoning it answers its calls.
type expiredInterrupt struct {
	id    string
	until time.Time
	// pending are the calls the client saw that the run left unanswered.
	pending *pausedCalls
}

// approvals holds the runs paused on a tool call, keyed by threadId: a thread
// has at most one run. A resume must name the interrupt of that run.
type approvals struct {
	enabled bool
	ttl     time.Duration
	hold    time.Duration

	mu      sync.Mutex
	runs    map[string]*parkedRun
	expired map[string]expiredInterrupt
	closed  bool
}

func newApprovals(enabled bool) *approvals {
	return &approvals{
		enabled: enabled,
		ttl:     defaultApprovalTTL,
		hold:    defaultInterruptHold,
		runs:    make(map[string]*parkedRun),
		expired: make(map[string]expiredInterrupt),
	}
}

// newParkedRun describes run, paused on call, as a parked run.
func (a *approvals) newParkedRun(ctx context.Context, run *liveRun, threadID string, call tools.ToolCall, toolCallID string, pending pausedCalls) *parkedRun {
	return &parkedRun{
		liveRun:      run,
		threadID:     threadID,
		interruptID:  "interrupt-" + uuid.NewV4().String(),
		call:         call,
		toolCallID:   toolCallID,
		grant:        permissions.ScopedPermissionPattern(ctx, call),
		pendingCalls: &pending,
		expiresAt:    time.Now().Add(a.ttl),
	}
}

// park stores run until its interrupt is resolved. It returns false once the
// server is shutting down: the caller still owns the run.
func (a *approvals) park(run *parkedRun) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return false
	}
	a.runs[run.threadID] = run
	delete(a.expired, run.threadID)
	return true
}

// pending returns the run parked on threadID.
func (a *approvals) pending(threadID string) (*parkedRun, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	run, ok := a.runs[threadID]
	return run, ok
}

// expiredID reports whether id is an interrupt of threadID dropped by the TTL.
func (a *approvals) expiredID(threadID, id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.expired[threadID]
	return ok && e.id == id
}

// takeAbandoned removes the interrupt of threadID that entries abandon, if it
// expired, and returns the calls it left unanswered and the entries naming
// no interrupt the server knows.
func (a *approvals) takeAbandoned(threadID string, entries []resumeEntry) (pausedCalls, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.expired[threadID]
	var pending pausedCalls
	var unknown []string
	for _, entry := range entries {
		if ok && entry.interruptID == e.id {
			pending = *e.pending
			delete(a.expired, threadID)
			continue
		}
		unknown = append(unknown, entry.interruptID)
	}
	return pending, unknown
}

// take removes run from the registry, if it is still parked and not past its
// expiry: the caller then owns it. An expired run is expired instead, and
// the caller must drain it.
func (a *approvals) take(run *parkedRun, now time.Time) (taken, expired bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runs[run.threadID] != run {
		return false, false
	}
	if now.After(run.expiresAt) {
		a.expireLocked(run, now)
		return false, true
	}
	delete(a.runs, run.threadID)
	return true, false
}

// expireDue expires run if it is still parked past its expiry. The caller
// must then drain it.
func (a *approvals) expireDue(run *parkedRun, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runs[run.threadID] != run || !now.After(run.expiresAt) {
		return false
	}
	a.expireLocked(run, now)
	return true
}

func (a *approvals) expireLocked(run *parkedRun, now time.Time) {
	delete(a.runs, run.threadID)
	a.expired[run.threadID] = expiredInterrupt{id: run.interruptID, until: now.Add(a.ttl), pending: run.pendingCalls}
}

// janitor cancels the runs whose interrupt expired, until ctx ends.
func (a *approvals) janitor(ctx context.Context) {
	ticker := time.NewTicker(approvalJanitorInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			// A run slow to drain must not hold back the next ticks.
			go a.evictExpired(now)
		}
	}
}

func (a *approvals) evictExpired(now time.Time) {
	var evicted []*parkedRun
	a.mu.Lock()
	for threadID, e := range a.expired {
		if now.After(e.until) {
			delete(a.expired, threadID)
		}
	}
	for _, run := range a.runs {
		if now.After(run.expiresAt) {
			a.expireLocked(run, now)
			evicted = append(evicted, run)
		}
	}
	a.mu.Unlock()
	// The thread stays busy until its run has stored the canceled call. Each
	// run drains on its own: a slow one must not hold the others' threads.
	var wg sync.WaitGroup
	for _, run := range evicted {
		wg.Go(run.cancelAndDrain)
	}
	wg.Wait()
}

// shutdown cancels the parked runs; parking fails from now on. Each run frees
// its shutdown slot once drained, which the server waits for.
func (a *approvals) shutdown() {
	a.mu.Lock()
	a.closed = true
	runs := a.runs
	a.runs = make(map[string]*parkedRun)
	a.mu.Unlock()
	for _, run := range runs {
		go run.cancelAndDrain()
	}
}

// resumeError is a resume the server refuses, with its HTTP status.
type resumeError struct {
	status  int
	message string
}

func (e *resumeError) Error() string { return e.message }

// checkResume validates the resume entries of a request against the run
// parked on its thread. It changes nothing.
func checkResume(run *parkedRun, entries []resumeEntry) error {
	var unknown []string
	answered := false
	for _, e := range entries {
		if e.interruptID != run.interruptID {
			unknown = append(unknown, e.interruptID)
			continue
		}
		answered = true
		if e.cancelled {
			continue
		}
		if allowed := toolapproval.AllowedDecisions(run.grant); !slices.Contains(allowed, e.decision) {
			return badResume(fmt.Sprintf("resume: decision %q not allowed for interrupt %s; expected [%s]", e.decision, run.interruptID, strings.Join(allowed, ", ")))
		}
		switch {
		case e.grant == nil:
		case run.grant == "":
			// The schema of this interrupt has no grant property.
			return badResume(fmt.Sprintf("resume: interrupt %s offers no grant", run.interruptID))
		case *e.grant != run.grant:
			return badResume(fmt.Sprintf("resume: grant %q does not match the grant of interrupt %s", *e.grant, run.interruptID))
		}
	}
	if len(unknown) > 0 {
		return badResume(fmt.Sprintf("resume: unknown interruptId %q for this threadId", unknown[0]))
	}
	if !answered {
		return badResume(fmt.Sprintf("resume: interrupt %s is not addressed", run.interruptID))
	}
	return nil
}

func badResume(message string) error {
	return &resumeError{status: http.StatusBadRequest, message: message}
}

// resumeRequest maps the entry resolving run to the runtime decision.
func resumeRequest(run *parkedRun, entries []resumeEntry) runtime.ResumeRequest {
	for _, e := range entries {
		if e.interruptID != run.interruptID {
			continue
		}
		if e.cancelled {
			return runtime.ResumeReject("the user cancelled the approval request")
		}
		return toolapproval.ResumeRequest(e.decision, e.reason, run.grant)
	}
	return runtime.ResumeReject("")
}
