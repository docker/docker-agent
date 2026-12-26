package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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
// store does not keep, and change what the session lets the run do and the
// models its agents were switched to. They do not change where the run
// stands: the agent the conversation is with and the run's iteration limit
// come from its record, whatever opts say.
//
// An agent whose switched model cannot be applied goes on with its configured
// one, and the stream says so with a [WarningEvent].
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
	sess, storedModels, err := r.sessionAt(ctx, sessionID, cp)
	if err != nil {
		return nil, nil, err
	}
	if run.Crashes >= maxRunCrashes {
		return nil, nil, r.giveUp(ctx, sess, storedModels, cp.Session.ModelOverrides, fmt.Errorf("the run of session %q died %d times in a row at the same step and was given up", sessionID, run.Crashes))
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
	if err := r.restoreAgent(ctx, sess, cp); err != nil {
		return nil, nil, r.giveUp(ctx, sess, storedModels, cp.Session.ModelOverrides, fmt.Errorf("the run of session %q cannot be continued: %w", sessionID, err))
	}
	cp.warnings = r.restoreModels(ctx, sess, storedModels, cp.Session.ModelOverrides, false)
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
	sess, storedModels, err := r.sessionAt(ctx, sessionID, cp)
	if err != nil {
		return err
	}
	return r.discardAt(ctx, sess, storedModels, cp.Session.ModelOverrides)
}

// sessionAt loads a session whose conversation the store has cut back to the
// checkpoint, and takes what the session says of the conversation back with
// it. It also returns the model overrides the store held, which a step that
// never finished can have changed.
func (r *DurableRuntime) sessionAt(ctx context.Context, sessionID string, cp *checkpoint) (*session.Session, map[string]string, error) {
	sess, err := r.sessionStore.GetSession(ctx, sessionID)
	if err != nil {
		return nil, nil, fmt.Errorf("loading session %q: %w", sessionID, err)
	}
	storedModels := modelOverridesOf(sess)
	cp.Session.restore(sess)
	return sess, storedModels, nil
}

// giveUp ends the run of sess, which cannot be continued, and returns why.
func (r *DurableRuntime) giveUp(ctx context.Context, sess *session.Session, stored, checkpointed map[string]string, why error) error {
	overrides := checkpointed
	if overrides == nil {
		overrides = stored
	}
	_, customModels := sess.ModelStateSnapshot()
	sess.ReplaceModelState(overrides, customModels)
	if err := r.discardAt(ctx, sess, stored, checkpointed); err != nil {
		return errors.Join(why, err)
	}
	return why
}

func (r *DurableRuntime) discardAt(ctx context.Context, sess *session.Session, stored, checkpointed map[string]string) error {
	if err := r.endRun(ctx, sess); err != nil {
		return err
	}
	r.restoreModels(ctx, sess, stored, checkpointed, true)
	return nil
}

// endRun stores sess, which stands at its run's last finished step, and
// drops the run's record. The record goes last: until the store holds the
// session, the record is all that says where it stood.
func (r *DurableRuntime) endRun(ctx context.Context, sess *session.Session) error {
	if err := r.sessionStore.UpdateSession(ctx, sess); err != nil {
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
//     store is not told of those by the run at all;
//   - the models its agents were switched to. The store is told in the middle
//     of the tool call that switches, which may never finish.
type sessionState struct {
	InstructionContext *session.InstructionContextState `json:"instruction_context,omitempty"`
	InputTokens        int64                            `json:"input_tokens,omitempty"`
	OutputTokens       int64                            `json:"output_tokens,omitempty"`
	SafetyPolicy       session.SafetyPolicy             `json:"safety_policy,omitempty"`
	Permissions        *session.PermissionsConfig       `json:"permissions,omitempty"`
	// ModelOverrides is nil in a checkpoint that predates the field, and
	// empty when no agent was switched.
	ModelOverrides map[string]string `json:"model_overrides,omitzero"`
}

// sessionStateOf leaves out the model overrides: those of a tool call still
// under way are the session's already.
func sessionStateOf(sess *session.Session) sessionState {
	state := sessionState{
		InstructionContext: sess.InstructionContextSnapshot(),
		SafetyPolicy:       sess.GetSafetyPolicy(),
		Permissions:        sess.ClonePermissions(),
	}
	state.InputTokens, state.OutputTokens = sess.Usage()
	return state
}

func (state sessionState) restore(sess *session.Session) {
	sess.InstructionContext = state.InstructionContext
	sess.SetUsage(state.InputTokens, state.OutputTokens)
	sess.SetSafetyPolicy(state.SafetyPolicy)
	sess.SetPermissions(state.Permissions)
	if state.ModelOverrides != nil {
		_, customModels := sess.ModelStateSnapshot()
		sess.ReplaceModelState(state.ModelOverrides, customModels)
	}
}

// modelOverridesOf returns a copy of sess's model overrides that is never nil.
func modelOverridesOf(sess *session.Session) map[string]string {
	overrides, _ := sess.ModelStateSnapshot()
	if overrides == nil {
		overrides = map[string]string{}
	}
	return overrides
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

// restoreModels puts the agents on the models sess says they were switched
// to, and returns a warning for each switch that cannot be applied: that agent
// goes on with its configured model. An agent left on a model by an earlier
// stretch of this run goes back to its configured one when sess no longer
// says so, unless another session has since switched it. Discarding a run
// also leaves another session's override in place when the checkpoint has
// its own selection for that agent.
func (r *DurableRuntime) restoreModels(ctx context.Context, sess *session.Session, stored, checkpointed map[string]string, discard bool) []Event {
	r.modelSwitchMu.Lock()
	defer r.modelSwitchMu.Unlock()

	delete(r.pendingModelSwitches, sess.ID)
	wanted := modelOverridesOf(sess)
	stale := make(map[string]struct{})
	for name := range stored {
		stale[name] = struct{}{}
	}
	for name := range checkpointed {
		stale[name] = struct{}{}
	}
	for name, sessionID := range r.switchedFor {
		if sessionID == sess.ID {
			stale[name] = struct{}{}
		}
	}
	ownedByAnother := func(name string) bool {
		owner := r.switchedFor[name]
		return owner != "" && owner != sess.ID
	}
	for name := range stale {
		if _, ok := wanted[name]; !ok && !ownedByAnother(name) {
			r.clearModelOverride(name)
		}
	}

	var warnings []Event
	for _, name := range slices.Sorted(maps.Keys(wanted)) {
		if discard && ownedByAnother(name) {
			continue
		}
		if _, err := r.setAgentModelInternal(ctx, name, wanted[name]); err != nil {
			r.clearModelOverride(name)
			slog.WarnContext(ctx, "Failed to apply model override from run record", "session_id", sess.ID, "agent", name, "model", wanted[name], "error", err)
			warnings = append(warnings, Warning(fmt.Sprintf("Failed to apply model override for agent %q: %v", name, err), name))
			continue
		}
		r.switchedFor[name] = sess.ID
	}
	return warnings
}

// clearModelOverride works without a model switcher. The caller holds modelSwitchMu.
func (r *DurableRuntime) clearModelOverride(agentName string) {
	if a, err := r.team.Agent(agentName); err == nil {
		a.SetModelOverride()
	}
	delete(r.switchedFor, agentName)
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

	// warnings are what taking the run up has to tell. The stream emits them,
	// since nobody reads it before ContinueStream returns.
	warnings []Event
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
	failed error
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
	}
	root := r.root()
	root.modelSwitchMu.Lock()
	defer root.modelSwitchMu.Unlock()
	rec.cp.Session.ModelOverrides = root.settledModelOverrides(sess)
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

// captureModelCheckpoint snapshots settled selections while rec.mu is held.
// Acquire modelSwitchMu only after recording any result that can emit events.
func (rec *runRecord) captureModelCheckpoint(ctx context.Context, callID string) {
	root := rec.r.root()
	root.modelSwitchMu.Lock()
	defer root.modelSwitchMu.Unlock()
	if callID != "" && ctx.Err() == nil {
		root.settleModelSwitches(rec.sess.ID, modelSwitchCall{rec: rec, id: callID})
	}
	rec.cp.Session.ModelOverrides = root.settledModelOverrides(rec.sess)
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
	rec.captureModelCheckpoint(ctx, "")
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
// be a sub-agent at work, which the conversation is not handed to. Neither are
// the model overrides: they can be those of a call that never finishes.
func (rec *runRecord) marshal() ([]byte, error) {
	rec.cp.Agent = agentStateOf(rec.sess, rec.cp.Agent.Current)
	overrides := rec.cp.Session.ModelOverrides
	rec.cp.Session = sessionStateOf(rec.sess)
	rec.cp.Session.ModelOverrides = overrides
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

// CallRecorded implements [toolexec.Journal]. The record is locked while the
// result goes to the session, so every checkpoint holds the results of
// exactly the calls it says have theirs.
func (rec *runRecord) CallRecorded(ctx context.Context, callID string, result *tools.ToolCallResult, record func()) error {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	record()
	rec.captureModelCheckpoint(ctx, callID)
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
	rec.captureModelCheckpoint(ctx, callID)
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

func (rec *runRecord) end(ctx context.Context) error {
	if err := rec.r.runs.EndRun(ctx, rec.sess.ID); err != nil {
		return err
	}
	rec.r.settleEndedModelSwitches(rec.sess.ID, modelSwitchCall{rec: rec})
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
	r.notifyError(ctx, a, sess.ID, msg)
	return turnEndReasonError
}
