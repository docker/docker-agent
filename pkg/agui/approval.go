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

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/permissions"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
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
	rt runner
	// team holds the run's toolsets: the server's, or a copy of its own.
	team   *team.Team
	sess   *session.Session
	ctx    context.Context //nolint:containedctx // the run's own context, detached from the request
	cancel context.CancelFunc
	events <-chan runtime.Event
	// elicitations are the requests of the run's session not yet raised.
	elicitations *elicitations
	// gate holds the run's model calls while it is parked.
	gate *pauseGate
	// state is the shared state of the run; nil when the server has none.
	state *sharedState
	// context is the application context the run shows to the model.
	context *runContext
	// release frees the thread and the shutdown slot of the run, once.
	release func()
}

// pauseGate holds the model calls of a parked run's session until a request
// streams it again: a tool that stops waiting while the client sees the run
// paused must not let the run go on unseen.
type pauseGate struct {
	// sessionID is the run's session; other sessions (background agents) go on.
	sessionID string

	mu sync.Mutex
	// resumed is closed when the run streams again; nil while it streams.
	resumed chan struct{}
}

func (g *pauseGate) pause() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.resumed == nil {
		g.resumed = make(chan struct{})
	}
}

func (g *pauseGate) resume() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.resumed != nil {
		close(g.resumed)
		g.resumed = nil
	}
}

// hold is a message transform: the runtime runs it before each model call.
// A canceled run is released and fails the call itself.
func (g *pauseGate) hold(ctx context.Context, in *hooks.Input, msgs []chat.Message) ([]chat.Message, error) {
	if in.SessionID != g.sessionID {
		return msgs, nil
	}
	g.wait(ctx)
	return msgs, nil
}

// wait returns once the run is not paused, or ctx is done.
func (g *pauseGate) wait(ctx context.Context) {
	if g == nil {
		return
	}
	g.mu.Lock()
	resumed := g.resumed
	g.mu.Unlock()
	if resumed != nil {
		select {
		case <-resumed:
		case <-ctx.Done():
		}
	}
}

// pendingApproval is a tool call that needs approval.
type pendingApproval struct {
	interruptID string
	call        tools.ToolCall
	// toolCallID is the wire ID of call.
	toolCallID string
	// grant is the permission pattern approve-in-context stores; "" disables it.
	grant string
}

// parkedRun is a run paused on its interrupts: a tool call that needs
// approval, elicitations, or both.
type parkedRun struct {
	*liveRun

	threadID     string
	approval     *pendingApproval
	elicitations []*pendingElicitation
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
	endElicitations(p.liveRun)
	p.release()
}

// interruptIDs returns the IDs of the interrupts of the run.
func (p *parkedRun) interruptIDs() []string {
	var ids []string
	if p.approval != nil {
		ids = append(ids, p.approval.interruptID)
	}
	for _, e := range p.elicitations {
		ids = append(ids, e.interruptID)
	}
	return ids
}

func (p *parkedRun) interrupts() []types.Interrupt {
	var out []types.Interrupt
	if p.approval != nil {
		out = append(out, p.approval.interrupt(p.expiresAt))
	}
	for _, e := range p.elicitations {
		out = append(out, e.interrupt(p.expiresAt))
	}
	return out
}

func (p *pendingApproval) interrupt(expiresAt time.Time) types.Interrupt {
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
		ExpiresAt:      expiresAt.UTC().Format(time.RFC3339),
		Metadata:       metadata,
	}
}

// expiredInterrupt remembers the interrupts of a run dropped by the TTL, so
// a late resume is told they expired and abandoning them answers its calls.
type expiredInterrupt struct {
	ids   []string
	until time.Time
	// pending are the calls the client saw that the run left unanswered.
	pending *pausedCalls
}

// approvals holds the runs paused on interrupts, keyed by threadId: a thread
// has at most one run. A resume must answer every interrupt of that run.
type approvals struct {
	// enabled raises an interrupt for a tool call that needs approval.
	enabled bool
	// elicitation raises an interrupt for an elicitation.
	elicitation bool
	ttl         time.Duration
	hold        time.Duration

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

// interrupting reports whether the server raises any interrupt.
func (a *approvals) interrupting() bool {
	return a.enabled || a.elicitation
}

// newApproval describes call, which needs approval, as an interrupt.
func newApproval(ctx context.Context, call tools.ToolCall, toolCallID string) *pendingApproval {
	return &pendingApproval{
		interruptID: "interrupt-" + uuid.NewV4().String(),
		call:        call,
		toolCallID:  toolCallID,
		grant:       permissions.ScopedPermissionPattern(ctx, call),
	}
}

// newParkedRun describes run, paused on its interrupts, as a parked run.
func (a *approvals) newParkedRun(run *liveRun, threadID string, approval *pendingApproval, asked []*pendingElicitation, pending pausedCalls) *parkedRun {
	return &parkedRun{
		liveRun:      run,
		threadID:     threadID,
		approval:     approval,
		elicitations: asked,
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
	return ok && slices.Contains(e.ids, id)
}

// abandonedOf returns the calls the expired interrupts of threadID that
// entries abandon left unanswered, and the entries naming no interrupt the
// server knows. The interrupts stay until dropAbandoned: a request rejected
// later leaves them for its retry.
func (a *approvals) abandonedOf(threadID string, entries []resumeEntry) (pausedCalls, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.expired[threadID]
	var pending pausedCalls
	var unknown []string
	for _, entry := range entries {
		if ok && slices.Contains(e.ids, entry.interruptID) {
			pending = *e.pending
			continue
		}
		unknown = append(unknown, entry.interruptID)
	}
	return pending, unknown
}

// dropAbandoned removes the expired interrupts of threadID that entries
// abandon, once the request abandoning them is accepted.
func (a *approvals) dropAbandoned(threadID string, entries []resumeEntry) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.expired[threadID]
	if !ok {
		return
	}
	for _, entry := range entries {
		if slices.Contains(e.ids, entry.interruptID) {
			delete(a.expired, threadID)
			return
		}
	}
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
	a.expired[run.threadID] = expiredInterrupt{ids: run.interruptIDs(), until: now.Add(a.ttl), pending: run.pendingCalls}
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
// parked on its thread: every interrupt answered, each payload valid for its
// interrupt. It changes nothing.
func checkResume(run *parkedRun, entries []resumeEntry) error {
	var unknown []string
	answered := make(map[string]bool, len(entries))
	for _, e := range entries {
		var err error
		switch elicitation := run.elicitation(e.interruptID); {
		case run.approval != nil && e.interruptID == run.approval.interruptID:
			err = run.approval.check(e)
		case elicitation != nil && e.cancelled:
		case elicitation != nil && run.liveRun.elicitations.isRetired(elicitation):
			// The answer would be lost: the client must know.
			err = notAnswerable(e.interruptID)
		case elicitation != nil:
			err = elicitation.check(e.elicitation)
		default:
			unknown = append(unknown, e.interruptID)
			continue
		}
		if err != nil {
			return err
		}
		answered[e.interruptID] = true
	}
	if len(unknown) > 0 {
		return badResume(fmt.Sprintf("resume: unknown interruptId %q for this threadId", unknown[0]))
	}
	for _, id := range run.interruptIDs() {
		if !answered[id] {
			return badResume(fmt.Sprintf("resume: interrupt %s is not addressed", id))
		}
	}
	return nil
}

// elicitation returns the elicitation interrupt id of the run.
func (p *parkedRun) elicitation(id string) *pendingElicitation {
	for _, e := range p.elicitations {
		if e.interruptID == id {
			return e
		}
	}
	return nil
}

// check validates a resume entry answering the tool approval.
func (p *pendingApproval) check(e resumeEntry) error {
	if e.cancelled {
		return nil
	}
	if e.elicitation != nil {
		return badResume(fmt.Sprintf("resume: interrupt %s expects a tool approval decision", p.interruptID))
	}
	if allowed := toolapproval.AllowedDecisions(p.grant); !slices.Contains(allowed, e.decision) {
		return badResume(fmt.Sprintf("resume: decision %q not allowed for interrupt %s; expected [%s]", e.decision, p.interruptID, strings.Join(allowed, ", ")))
	}
	switch {
	case e.grant == nil:
	case p.grant == "":
		// The schema of this interrupt has no grant property.
		return badResume(fmt.Sprintf("resume: interrupt %s offers no grant", p.interruptID))
	case *e.grant != p.grant:
		return badResume(fmt.Sprintf("resume: grant %q does not match the grant of interrupt %s", *e.grant, p.interruptID))
	}
	return nil
}

func notAnswerable(interruptID string) error {
	return badResume(fmt.Sprintf("resume: interrupt %s can no longer be answered: its tool stopped waiting; cancel it to continue", interruptID))
}

func badResume(message string) error {
	return &resumeError{status: http.StatusBadRequest, message: message}
}

// resumeRequest maps the entry resolving the tool approval to the runtime
// decision.
func (p *pendingApproval) resumeRequest(entries []resumeEntry) runtime.ResumeRequest {
	for _, e := range entries {
		if e.interruptID != p.interruptID {
			continue
		}
		if e.cancelled {
			return runtime.ResumeReject("the user cancelled the approval request")
		}
		return toolapproval.ResumeRequest(e.decision, e.reason, p.grant)
	}
	return runtime.ResumeReject("")
}
