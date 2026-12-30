package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

// ErrSuspended is the cancellation cause a host gives a run's context to stop
// the run without ending it: its record stays, so
// [DurableRuntime.ContinueStream] can take the run up again later. Any other
// cancellation ends the run.
var ErrSuspended = errors.New("run suspended")

// maxRunCrashes bounds how often a run that keeps dying at the same step is
// taken up again.
const maxRunCrashes = 5

// checkpointVersion is bumped when a checkpoint written by an earlier version
// can no longer be read.
const checkpointVersion = 1

// DurableRuntime runs agents as [LocalRuntime] does, with a different
// contract towards the session store:
//
//   - A run is on record from before it does anything slow until it is over.
//     The record says where the run stands: after each of its steps, which
//     store what they produce as they go, the runtime saves the run's state.
//   - A run that cannot be recorded does not go on. Where a [LocalRuntime]
//     logs a store error and carries on, a durable run stops, and its record
//     stays where it last stood.
//   - A run whose record outlives the process, or whose host suspended it
//     with [ErrSuspended], is taken up at the step it was cut off in by
//     [DurableRuntime.ContinueStream].
//
// Only root runs are recorded. A sub-agent that was working when its run was
// cut off is a tool call of that run, and is treated as one.
//
// A runtime has one current agent, which every session that is not pinned to
// an agent follows, here as on a [LocalRuntime]. A host that runs several
// sessions at once on one runtime pins them with [session.WithAgentName]:
// what a record keeps of a pinned session's agent is the session's own.
type DurableRuntime struct {
	*LocalRuntime
}

// NewDurableRuntime creates a runtime that records its runs in the session
// store given with [WithSessionStore], which must be a [session.RunStore].
func NewDurableRuntime(ctx context.Context, agents *team.Team, opts ...Opt) (*DurableRuntime, error) {
	local, err := NewLocalRuntime(ctx, agents, opts...)
	if err != nil {
		return nil, err
	}
	runs, ok := local.sessionStore.(session.RunStore)
	if !ok {
		return nil, errors.Join(errors.New("a durable runtime needs a session store that records runs"), local.Close())
	}
	local.runs = runs
	return &DurableRuntime{LocalRuntime: local}, nil
}

// ContinueStream takes up the run of a session that was cut off, at the step
// it was cut off in, and returns the session as the store holds it along with
// the run's events. The stored conversation is first cut back to the run's
// last finished step: what a step that never finished had stored is redone.
//
// The store keeps the conversation, not everything a host sets on a session
// before running it. opts are applied to the session once it is loaded and
// stands as it did at the run's last finished step, so they can set what the
// store does not keep, and change what the session lets the run do. They do
// not change where the run stands: the agent the conversation is with and
// the run's iteration limit come from its record, whatever opts say.
//
// It returns an error, and no stream, when:
//
//   - the session has no run on record ([session.ErrNotFound]);
//   - this version cannot read the run's record. The store is left exactly as
//     it was, so a version that can read the record can still continue the run;
//   - the run died too many times in a row at the same step, or the team lacks
//     an agent it needs. The run is given up: the conversation stays cut back
//     and the record is dropped.
//
// A record does not say whether its run is still under way. The host calls
// this, or [DurableRuntime.DiscardRun], only for a session that has no
// stream open: the conversation would be cut back under a run in progress.
func (r *DurableRuntime) ContinueStream(ctx context.Context, sessionID string, opts ...session.Opt) (*session.Session, <-chan Event, error) {
	var cp *checkpoint
	run, err := r.runs.ResumeRun(ctx, sessionID, func(run session.Run) error {
		var err error
		if cp, err = readCheckpoint(run); err != nil {
			return fmt.Errorf("reading its record: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("continuing the run of session %q: %w", sessionID, err)
	}
	unpin := r.pinSessionToolsetScope(ctx, sessionID)
	sess, stored, err := r.sessionAt(ctx, sessionID, cp)
	if err != nil {
		unpin(nil)
		return nil, nil, err
	}
	defer unpin(sess)
	if run.Crashes >= maxRunCrashes {
		r.mergeStoredToolsetState(ctx, sess, stored)
		return nil, nil, r.giveUp(ctx, sess, fmt.Errorf("the run of session %q died %d times in a row at the same step and was given up", sessionID, run.Crashes))
	}
	if retryOf := cp.State.RetryOf; retryOf != "" {
		// An overflow can leave streamed rows at the checkpoint. The model
		// step is still pending, and the live conversation never included them.
		sess.Messages = slices.DeleteFunc(sess.Messages, func(item session.Item) bool {
			if !item.IsMessage() {
				return false
			}
			return session.StreamRetryRoot(&item.Message.Message) == retryOf
		})
	}
	for _, opt := range opts {
		opt(sess)
	}
	// After the retry rows are gone, so the history entry is anchored on what
	// the run continues from, and after the options, so toolsets they add to
	// the session take part.
	r.mergeStoredToolsetState(ctx, sess, stored)
	if err := r.restoreAgent(ctx, sess, cp); err != nil {
		return nil, nil, r.giveUp(ctx, sess, fmt.Errorf("the run of session %q cannot be continued: %w", sessionID, err))
	}
	return sess, r.runStream(ctx, sess, defaultIdleStreamRetryPolicy(), cp), nil
}

// DiscardRun gives up the run of a session that was cut off, for a host that
// will not continue it. The session is left at the run's last finished step,
// as ContinueStream finds it, so it can be loaded and run again without what
// the unfinished step left in it. A record this version cannot read is dropped
// too, but only the conversation is put back: the record is all that says how
// the rest of the session stood.
func (r *DurableRuntime) DiscardRun(ctx context.Context, sessionID string) error {
	run, err := r.runs.ResumeRun(ctx, sessionID, nil)
	if err != nil {
		return fmt.Errorf("discarding the run of session %q: %w", sessionID, err)
	}
	cp, err := readCheckpoint(run)
	if err != nil {
		// A record that cannot be read says nothing of the session. The
		// conversation is cut back all the same, and the record can go.
		return r.runs.EndRun(ctx, sessionID)
	}
	unpin := r.pinSessionToolsetScope(ctx, sessionID)
	sess, stored, err := r.sessionAt(ctx, sessionID, cp)
	if err != nil {
		unpin(nil)
		return err
	}
	defer unpin(sess)
	r.mergeStoredToolsetState(ctx, sess, stored)
	return r.endRunKeepingCommands(ctx, sess)
}

// sessionAt loads a session whose conversation the store has cut back to the
// checkpoint, and takes what the session says of the conversation back with
// it. It also returns the toolset attributes the store held, which the caller
// passes to mergeStoredToolsetState before it stores the session, once the
// conversation is final: the merge records a history entry anchored on it.
func (r *DurableRuntime) sessionAt(ctx context.Context, sessionID string, cp *checkpoint) (*session.Session, map[string]string, error) {
	sess, err := r.sessionStore.GetSession(ctx, sessionID)
	if err != nil {
		return nil, nil, fmt.Errorf("loading session %q: %w", sessionID, err)
	}
	stored := toolsetAttributesOf(sess.AttributesSnapshot())
	cp.Session.restore(sess)
	return sess, stored, nil
}

// giveUp ends the run of sess, which cannot be continued, and returns why.
func (r *DurableRuntime) giveUp(ctx context.Context, sess *session.Session, why error) error {
	if err := r.endRunKeepingCommands(ctx, sess); err != nil {
		return errors.Join(why, err)
	}
	return why
}

// endRunKeepingCommands ends the run of sess, which holds the run's state as
// its checkpoint left it, keeping what slash commands activated in the live
// scope meanwhile and rolling back token/instruction-context metadata to the
// checkpoint values rather than letting monotonic turn guards keep discarded
// step metadata. The record goes last: until the store holds the session, the
// record is all that says where it stood.
func (r *LocalRuntime) endRunKeepingCommands(ctx context.Context, sess *session.Session) error {
	return r.storeWithLiveToolsetState(ctx, sess, true, func(bool) error {
		if err := session.RollbackTurnMetadata(ctx, r.sessionStore, sess, true); err != nil {
			return fmt.Errorf("storing session %q: %w", sess.ID, err)
		}
		if err := r.runs.EndRun(ctx, sess.ID); err != nil {
			return fmt.Errorf("dropping the run record of session %q: %w", sess.ID, err)
		}
		return nil
	})
}

// endRunToolsetAttributes persists only runtime-managed toolset attributes
// (without overwriting unrelated session columns such as Starred) before
// dropping the run record.
func (r *LocalRuntime) endRunToolsetAttributes(ctx context.Context, sess *session.Session) error {
	if err := r.persistToolsetAttributes(ctx, sess); err != nil {
		return fmt.Errorf("storing session %q: %w", sess.ID, err)
	}
	if err := r.runs.EndRun(ctx, sess.ID); err != nil {
		return fmt.Errorf("dropping the run record of session %q: %w", sess.ID, err)
	}
	return nil
}

// readCheckpoint decodes where a run stands, and refuses a checkpoint this
// version cannot take a run up from.
func readCheckpoint(run session.Run) (*checkpoint, error) {
	var cp checkpoint
	if err := json.Unmarshal(run.Checkpoint, &cp); err != nil {
		return nil, err
	}
	if cp.Version != checkpointVersion {
		return nil, fmt.Errorf("it was written by another version (%d, this one reads %d)", cp.Version, checkpointVersion)
	}
	switch cp.Phase {
	case phaseStarting, phaseModel:
	case phaseTools, phaseAnswered:
		if cp.Answer == nil {
			return nil, fmt.Errorf("it stands at step %q without the answer that step works with", cp.Phase)
		}
	default:
		return nil, fmt.Errorf("it stands at an unknown step %q", cp.Phase)
	}
	return &cp, nil
}

// turnAgent returns the agent of the turn a stream starts in. That is the
// agent the conversation is with, except for a run taken up past a turn's
// model step: the turn is still the agent's that made its tool calls,
// wherever those calls have sent the conversation since.
func (r *LocalRuntime) turnAgent(sess *session.Session, resume *checkpoint) *agent.Agent {
	if resume != nil && resume.Answer != nil {
		if owner, err := r.team.Agent(resume.Answer.Agent); err == nil {
			return owner
		}
	}
	return r.resolveSessionAgent(sess)
}

// sessionState is what a session holds besides its conversation that a run
// changes as it goes, and that the store's copy of the session cannot be
// trusted for when the run is taken up:
//
//   - where its instruction context stands in the conversation, and how
//     large the conversation is taken to be, which decides when it is
//     compacted. The store is told of both as the run goes, and a step that
//     never finished can leave them ahead of the conversation it is cut
//     back to;
//   - what its user has let it do: the safety mode they opted into and the
//     tools they allowed from then on, when asked to confirm a call. The
//     store is not told of those by the run at all.
type sessionState struct {
	InstructionContext *session.InstructionContextState `json:"instruction_context,omitempty"`
	InputTokens        int64                            `json:"input_tokens,omitempty"`
	OutputTokens       int64                            `json:"output_tokens,omitempty"`
	Cost               float64                          `json:"cost,omitempty"`
	HasCost            bool                             `json:"has_cost,omitempty"`
	SafetyPolicy       session.SafetyPolicy             `json:"safety_policy,omitempty"`
	PriorSafetyPolicy  session.SafetyPolicy             `json:"prior_safety_policy,omitempty"`
	Permissions        *session.PermissionsConfig       `json:"permissions,omitempty"`
	Attributes         map[string]string                `json:"attributes,omitempty"`
	HasToolsetState    bool                             `json:"has_toolset_state,omitempty"`
}

func toolsetAttributesOf(attrs map[string]string) map[string]string {
	var filtered map[string]string
	for k, v := range attrs {
		if !session.IsToolsetAttributeKey(k) {
			continue
		}
		if filtered == nil {
			filtered = make(map[string]string)
		}
		filtered[k] = v
	}
	return filtered
}

func sessionStateOf(sess *session.Session) sessionState {
	state := sessionState{
		InstructionContext: sess.InstructionContextSnapshot(),
		SafetyPolicy:       sess.GetSafetyPolicy(),
		PriorSafetyPolicy:  sess.GetPriorSafetyPolicy(),
		Permissions:        sess.ClonePermissions(),
		Attributes:         toolsetAttributesOf(sess.AttributesSnapshot()),
		HasCost:            true,
		HasToolsetState:    true,
	}
	state.InputTokens, state.OutputTokens, state.Cost = sess.TokensAndCost()
	return state
}

func (state sessionState) restore(sess *session.Session) {
	sess.InstructionContext = state.InstructionContext
	if state.HasCost {
		sess.SetTokensAndCost(state.InputTokens, state.OutputTokens, state.Cost)
	} else {
		sess.SetUsage(state.InputTokens, state.OutputTokens)
		sess.SyncCost()
	}
	sess.RestoreSafetyState(state.SafetyPolicy, state.PriorSafetyPolicy)
	sess.SetPermissions(state.Permissions)
	toolsetAttrs := toolsetAttributesOf(state.Attributes)
	if state.HasToolsetState || len(toolsetAttrs) > 0 {
		sess.ReplaceToolsetAttributes(toolsetAttrs)
	}
}

// agentState is what puts a conversation with an agent: the runtime's current
// agent, and what the session holds over it. The store keeps none of it.
type agentState struct {
	// Current is the runtime's current agent.
	Current string `json:"current"`
	// Pinned is the agent the session is pinned to, if it is.
	Pinned string `json:"pinned,omitempty"`
	// Handoffs says the session keeps its handoffs to itself, and Handoff
	// names the agent it was handed to, if it was.
	Handoffs bool   `json:"handoffs,omitempty"`
	Handoff  string `json:"handoff,omitempty"`
	// Routed says the conversation is routed by hooks, and Route names the
	// agent a hook routed it to, if one did.
	Routed bool   `json:"routed,omitempty"`
	Route  string `json:"route,omitempty"`
}

// agentStateOf returns what puts sess's conversation with an agent, given
// the runtime's current agent as the conversation knows it.
func agentStateOf(sess *session.Session, current string) agentState {
	return agentState{
		Current:  current,
		Pinned:   sess.AgentName,
		Handoffs: sess.AllowsAgentHandoffs(),
		Handoff:  sess.HandoffAgent(),
		Routed:   sess.Routed(),
		Route:    sess.RouteAgent(),
	}
}

// restoreAgent puts the conversation back with the agent it was with when
// the checkpoint was taken. It fails when the team no longer has an agent
// the run needs: that one, or the one whose turn the run is taken up in.
func (r *DurableRuntime) restoreAgent(ctx context.Context, sess *session.Session, cp *checkpoint) error {
	state := cp.Agent
	needed := []string{state.Pinned, state.Handoff, state.Route}
	if cp.Answer != nil {
		needed = append(needed, cp.Answer.Agent)
	}
	for _, name := range needed {
		if name == "" {
			continue
		}
		if _, err := r.team.Agent(name); err != nil {
			return err
		}
	}
	// The pin is the record's, also when the record has none: a session
	// that is not pinned follows the runtime's agent.
	session.WithAgentName(state.Pinned)(sess)
	if state.Pinned == "" {
		if err := r.SetCurrentAgent(ctx, state.Current); err != nil {
			return err
		}
	}
	if state.Handoffs {
		session.WithAgentHandoffs()(sess)
		sess.TryAgentHandoff(state.Handoff)
	}
	if state.Routed {
		sess.SetRouted()
		sess.SetRouteAgent(state.Route)
	}
	return nil
}

// checkpoint is where a run stands after one of its steps: the step it takes
// next, and everything that step needs that is not in the transcript.
type checkpoint struct {
	Version int `json:"version"`
	// Phase is the step the run takes next.
	Phase runPhase `json:"phase"`
	// Agent says which agent the conversation is with.
	Agent agentState `json:"agent"`
	// Session is what the session says of the conversation the checkpoint
	// stands for.
	Session sessionState `json:"session"`
	// State is what the run carries from one step to the next.
	State runState `json:"state"`
	// Answer is what the model step of the turn in progress left for the
	// steps after it. It is nil when the next step is to ask the model.
	Answer *modelAnswer `json:"answer,omitempty"`
	// Calls is what the dispatcher's journal keeps of the tool calls of
	// Answer.
	Calls map[string]toolexec.CallRecord `json:"calls,omitempty"`
}

// runRecord is the record a stream keeps of its run. A nil record keeps
// nothing: it is what a runtime that is not durable works with, and every
// method is a no-op on it.
type runRecord struct {
	r    *LocalRuntime
	sess *session.Session
	// lost is the first error that kept part of the run's transcript out of
	// the store. It is not guarded by mu: transcript writes happen while mu
	// is held.
	lost atomic.Pointer[error]

	// mu guards the fields below: the tool calls of a batch run in parallel
	// and each of them is noted as it starts and as it finishes.
	mu sync.Mutex
	cp checkpoint
	// failed is why the record stopped following the run. From then on
	// nothing more is saved, and the run stops.
	failed       error
	toolsetDirty bool
}

// newRunRecord returns the record this stream keeps of sess's run, or nil
// when the runtime keeps none. resume is the checkpoint the run is taken up
// from, if it is.
func (r *LocalRuntime) newRunRecord(sess *session.Session, resume *checkpoint) *runRecord {
	if r.runs == nil || sess.IsSubSession() {
		return nil
	}
	rec := &runRecord{
		r:    r,
		sess: sess,
		cp:   checkpoint{Version: checkpointVersion, Phase: phaseStarting},
	}
	if resume != nil {
		rec.cp = *resume
		rec.toolsetDirty = resume.Session.HasToolsetState || len(toolsetAttributesOf(resume.Session.Attributes)) > 0
	}
	return rec
}

type runRecordKey struct{}

// withRunRecord gives the stream's own code the record of its run. Every
// stream sets it, to nil when it keeps no record, so a sub-agent's stream
// never finds its parent's.
func withRunRecord(ctx context.Context, rec *runRecord) context.Context {
	return context.WithValue(ctx, runRecordKey{}, rec)
}

func runRecordFrom(ctx context.Context) *runRecord {
	rec, _ := ctx.Value(runRecordKey{}).(*runRecord)
	return rec
}

// begin puts a new run on record, before it does anything slow, and stores
// what it starts from in the same write: the session, and the conversation
// the store does not hold yet. The write is bounded but not cancelled with
// the run: a run suspended as it starts is on record too.
func (rec *runRecord) begin(ctx context.Context, input *session.Message) error {
	if rec == nil {
		return nil
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.cp.Agent.Current = rec.r.currentAgentName()
	data, err := rec.marshal()
	if err != nil {
		return rec.fail(ctx, err)
	}
	writeCtx, cancel := rec.r.recordContext(ctx)
	defer cancel()
	if err := rec.r.runs.BeginRun(writeCtx, rec.sess, input, data); err != nil {
		return rec.fail(ctx, err)
	}
	return nil
}

// commit records that the run has finished a step and takes phase next,
// given the answer of the turn in progress if there is one.
func (rec *runRecord) commit(ctx context.Context, phase runPhase, ls *loopState, answer *modelAnswer) error {
	if rec == nil {
		return nil
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.cp.Phase = phase
	// Between steps no sub-agent is at work: the runtime's current agent is
	// the conversation's.
	rec.cp.Agent.Current = rec.r.currentAgentName()
	rec.cp.State = ls.runState
	rec.cp.Answer = nil
	if answer != nil {
		// The steps to come change the answer they are given.
		kept := *answer
		rec.cp.Answer = &kept
	}
	rec.cp.Calls = nil
	return rec.save(ctx)
}

// save stores the checkpoint, unless part of the transcript it stands for
// never reached the store. A cancelled run saves nothing more: its record
// stays at its last step.
func (rec *runRecord) save(ctx context.Context) error {
	if rec.failed != nil {
		return rec.failed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := rec.transcriptLost(); err != nil {
		return rec.fail(ctx, err)
	}
	data, err := rec.marshal()
	if err != nil {
		return rec.fail(ctx, err)
	}
	if err := rec.r.runs.SaveRun(ctx, rec.sess.ID, data); err != nil {
		return rec.fail(ctx, err)
	}
	return nil
}

// marshal encodes the checkpoint with what the session holds now: what it
// says of the agent the conversation is with, and of the conversation.
// The runtime's current agent is not read here. While tool calls run it can
// be a sub-agent at work, which the conversation is not handed to.
func (rec *runRecord) marshal() ([]byte, error) {
	rec.cp.Agent = agentStateOf(rec.sess, rec.cp.Agent.Current)
	rec.cp.Session = sessionStateOf(rec.sess)
	return json.Marshal(rec.cp)
}

// currentAgentIs notes that sess's conversation was handed to the agent
// name by making it the runtime's current agent. The next save keeps it.
func (rec *runRecord) currentAgentIs(sess *session.Session, name string) {
	if rec == nil || rec.sess != sess {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.cp.Agent.Current = name
}

// finishCall has record put in the session the result of a tool call the
// runtime answers itself, and notes the call as finished, unless it already
// is. A failure stops the run, like any other of the record's.
func (rec *runRecord) finishCall(ctx context.Context, callID string, record func()) {
	if rec == nil {
		record()
		return
	}
	if rec.Call(callID).Progress == toolexec.CallFinished {
		return
	}
	_ = rec.CallFinished(ctx, callID, toolexec.CallOutcome{}, record)
}

// fail remembers why the record stopped following the run. A write that
// the run's own context cut short, cancelled or out of time, is no failure
// of the store's: that run is over, and its record is not kept for it.
func (rec *runRecord) fail(ctx context.Context, err error) error {
	if rec.failed == nil && ctx.Err() == nil {
		rec.failed = err
	}
	return err
}

// lose remembers that err kept part of the run's transcript out of the store.
func (rec *runRecord) lose(err error) {
	if rec != nil && err != nil {
		rec.lost.CompareAndSwap(nil, &err)
	}
}

// transcriptLost returns the first error that kept part of the run's
// transcript out of the store, if one did.
func (rec *runRecord) transcriptLost() error {
	if lost := rec.lost.Load(); lost != nil {
		return *lost
	}
	return nil
}

// failure returns why the record stopped following the run, if it did.
func (rec *runRecord) failure() error {
	if rec == nil {
		return nil
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return rec.failed
}

// journal returns the record as the journal of the run's tool calls.
func (rec *runRecord) journal() toolexec.Journal {
	if rec == nil {
		return nil
	}
	return rec
}

// Call implements [toolexec.Journal].
func (rec *runRecord) Call(callID string) toolexec.CallRecord {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return rec.cp.Calls[callID]
}

// CallStarted implements [toolexec.Journal].
func (rec *runRecord) CallStarted(ctx context.Context, callID string, call tools.ToolCall) error {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.cp.Calls[callID].Progress == toolexec.CallStarted {
		// A call that is run again got no further than it had: the record
		// stands, and so does the count of the times the run died here.
		return rec.failed
	}
	return rec.noteCall(ctx, callID, toolexec.CallRecord{Progress: toolexec.CallStarted, Call: &call})
}

func (rec *runRecord) commitToolsetCallLocked(ctx context.Context, callID string) {
	if rec.r == nil || rec.sess == nil || callID == "" {
		return
	}
	rec.r.commitToolsetCallState(ctx, rec.sess, rec.r.turnAgent(rec.sess, &rec.cp), callID)
}

func (rec *runRecord) discardToolsetCallLocked(ctx context.Context, callID string) {
	if rec.r == nil || rec.sess == nil || callID == "" {
		return
	}
	rec.r.discardToolsetCallState(ctx, rec.sess, rec.r.turnAgent(rec.sess, &rec.cp), callID)
}

func (rec *runRecord) saveToolsetStateLocked(ctx context.Context) {
	if rec.r == nil || rec.sess == nil {
		return
	}
	if rec.r.saveAgentToolsetState(ctx, rec.sess, rec.r.turnAgent(rec.sess, &rec.cp), false) {
		rec.toolsetDirty = true
	}
}

// end drops the record of a run that is over, storing the live scope's
// toolset state so a slash command's later activation is not overwritten.
func (rec *runRecord) end(ctx context.Context) error {
	rec.mu.Lock()
	dirty := rec.toolsetDirty
	rec.mu.Unlock()
	return rec.r.storeWithLiveToolsetState(ctx, rec.sess, false, func(changed bool) error {
		if dirty || changed {
			return rec.r.endRunToolsetAttributes(ctx, rec.sess)
		}
		return rec.r.runs.EndRun(ctx, rec.sess.ID)
	})
}

// CallRecorded implements [toolexec.Journal]. The record is locked while the
// result goes to the session, so every checkpoint holds the results of
// exactly the calls it says have theirs.
func (rec *runRecord) CallRecorded(ctx context.Context, callID string, result *tools.ToolCallResult, record func()) error {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	record()
	if rec.failed == nil && ctx.Err() == nil {
		rec.commitToolsetCallLocked(ctx, callID)
		rec.saveToolsetStateLocked(ctx)
	}
	return rec.noteCall(ctx, callID, toolexec.CallRecord{
		Progress: toolexec.CallRecorded,
		Call:     rec.cp.Calls[callID].Call,
		Result:   result,
	})
}

// CallFinished implements [toolexec.Journal].
func (rec *runRecord) CallFinished(ctx context.Context, callID string, outcome toolexec.CallOutcome, record func()) error {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if record != nil {
		record()
	}
	// What the call changed in a toolset stays if the session holds the
	// tool's result, even from a run cancelled since.
	if rec.failed != nil || outcome.Canceled || outcome.ResultReplaced {
		rec.discardToolsetCallLocked(ctx, callID)
	} else {
		rec.commitToolsetCallLocked(ctx, callID)
		rec.saveToolsetStateLocked(ctx)
	}
	return rec.noteCall(ctx, callID, toolexec.CallRecord{Progress: toolexec.CallFinished, Outcome: outcome})
}

// noteCall saves what the journal keeps of a call. The caller holds rec.mu.
func (rec *runRecord) noteCall(ctx context.Context, callID string, call toolexec.CallRecord) error {
	if rec.cp.Calls == nil {
		rec.cp.Calls = make(map[string]toolexec.CallRecord)
	}
	rec.cp.Calls[callID] = call
	return rec.save(ctx)
}

// settle drops the record of a run that is over, once the store holds all
// the run emitted. It keeps the record of a run its host suspended, noting
// that it did not crash, and of a run the store could not follow to its end:
// both can be continued. It returns what kept it from settling a run that
// got to its end: that run's record stays too, and its host is to know.
func (rec *runRecord) settle(ctx context.Context) error {
	if rec == nil {
		return nil
	}
	suspended := errors.Is(context.Cause(ctx), ErrSuspended)
	cancelled := ctx.Err() != nil
	ctx, cancel := rec.r.recordContext(ctx)
	defer cancel()

	var err error
	switch {
	case suspended:
		err = rec.r.runs.SuspendRun(ctx, rec.sess.ID)
	case rec.failure() != nil:
		// Whoever stops listening once the run has reported its error, the
		// record stays: the run can be taken up from where it last stood.
		return nil
	case cancelled:
		// A run its host cancelled is over, whatever of it reached the store.
		err = rec.end(ctx)
	default:
		// Until the store holds the run's last words, the record is what
		// lets the run be found again.
		if err = rec.transcriptLost(); err == nil {
			err = rec.end(ctx)
		}
		return err
	}
	if err != nil {
		// The run was stopped: there is no one left to tell.
		slog.WarnContext(ctx, "Failed to settle run record", "session_id", rec.sess.ID, "suspended", suspended, "error", err)
	}
	return nil
}

// recordContext returns the context a run's record is written with when the
// write must not be cancelled with the run, only bounded.
func (r *LocalRuntime) recordContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), r.streamStoppedTimeout())
}

// stopUnrecorded reports that the run stops because its progress could not
// be recorded, and returns the reason it ends with. A cancelled run is
// stopping already and has nothing to report.
func (r *LocalRuntime) stopUnrecorded(ctx context.Context, sess *session.Session, a *agent.Agent, err error, events EventSink) string {
	if ctx.Err() != nil {
		return turnEndReasonCanceled
	}
	msg := fmt.Sprintf("The run stopped because its progress could not be recorded: %v", err)
	slog.ErrorContext(ctx, "Run record failed", "agent", a.Name(), "session_id", sess.ID, "error", err)
	r.emitError(ctx, sess, "", msg, events)
	r.hooks.notifyError(ctx, a, sess.ID, msg)
	return turnEndReasonError
}
