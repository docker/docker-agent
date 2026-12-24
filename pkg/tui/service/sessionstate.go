package service

import (
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/tui/types"
	"github.com/docker/docker-agent/pkg/userconfig"
)

// PauseState describes how /pause is currently affecting the runtime loop
// for a session, so the TUI can show whether the system is winding down a
// roundtrip before pausing or fully paused.
type PauseState int

const (
	// PauseNone means the runtime is not paused.
	PauseNone PauseState = iota
	// PausePausing means /pause was requested but the runtime is still
	// finishing the in-flight LLM request and its tool calls.
	PausePausing
	// PausePaused means the runtime has reached an iteration boundary and is
	// idle until the user resumes.
	PausePaused
)

// SessionStateReader provides read-only access to session state.
// Components that only need to read state should depend on this interface
// rather than the full SessionState, following the principle of least privilege.
type SessionStateReader interface {
	SplitDiffView() bool
	ExpandThinking() bool
	YoloMode() bool
	HideToolResults() bool
	CurrentAgentName() string
	PreviousMessage() *types.Message
	SessionTitle() string
	AvailableAgents() []runtime.AgentDetails
	GetCurrentAgent() runtime.AgentDetails
	PauseState() PauseState
}

// Verify SessionState implements SessionStateReader
var _ SessionStateReader = (*SessionState)(nil)

// SessionState holds shared state across the TUI application.
// This provides a centralized location for state that needs to be
// accessible by multiple components.
type SessionState struct {
	splitDiffView   bool
	expandThinking  bool
	yoloMode        bool
	hideToolResults bool
	sessionTitle    string
	titleOrder      session.TitleOrder

	previousMessage  *types.Message
	currentAgentName string
	availableAgents  []runtime.AgentDetails
	pauseState       PauseState

	// agentUsage holds the latest token-usage snapshot per agent name,
	// fed by TokenUsageEvents (including those of sub-sessions and
	// background agent tasks). It backs the per-agent context display in
	// the sidebar roster and the agent-details dialog.
	agentUsage map[string]runtime.Usage

	// sessionCost holds, per session ID, the latest cumulative cost snapshot
	// less any restored cost it includes (see restoredCostIn),
	// and sessionAgent attributes each of those sessions to the agent that
	// most recently emitted usage for it. Together they back AgentCost:
	// summing the latest snapshot per distinct session adds multiple
	// sub/background sessions of one agent without double-counting the
	// repeated cumulative snapshots a single session emits.
	sessionCost  map[string]float64
	sessionAgent map[string]string

	// Restored-session cost baseline, seeded by SeedRestoredCosts:
	// restoredAgentCost holds the per-agent historical totals reconstructed
	// from the restored session tree, restoredBaseline the tree's full cost
	// (attributed and unattributed alike) for each session in it. A live
	// cumulative snapshot of a restored session subsumes its restored subtree,
	// so only the cost beyond the baseline is new; every other live session
	// counts in full.
	restoredBaseline  map[string]restoredSession
	restoredAgentCost map[string]float64
}

// restoredSession is one session of a restored tree: its parent in that tree
// (empty for the root) and its full cost, sub-sessions included.
type restoredSession struct {
	parentID string
	cost     float64
}

func NewSessionState(s *session.Session) *SessionState {
	settings := userconfig.Get()
	state := &SessionState{
		splitDiffView:  settings.GetSplitDiffView(),
		expandThinking: settings.GetExpandThinking(),
	}
	if s != nil {
		state.yoloMode = s.IsToolsApproved()
		state.hideToolResults = s.HideToolResults
		st := s.TitleState()
		state.sessionTitle = st.Title
		if st.Title != "" {
			state.titleOrder = session.TitleOrder{
				Version: st.Version,
				Source:  st.Source,
				Title:   st.Title,
			}
		}
	}
	return state
}

func (s *SessionState) SplitDiffView() bool {
	return s.splitDiffView
}

func (s *SessionState) ExpandThinking() bool {
	if s == nil {
		return true
	}
	return s.expandThinking
}

func (s *SessionState) SetExpandThinking(expandThinking bool) {
	s.expandThinking = expandThinking
}

func (s *SessionState) ToggleSplitDiffView() {
	s.splitDiffView = !s.splitDiffView
}

func (s *SessionState) SetSplitDiffView(enabled bool) {
	s.splitDiffView = enabled
}

func (s *SessionState) YoloMode() bool {
	return s.yoloMode
}

func (s *SessionState) SetYoloMode(yoloMode bool) {
	s.yoloMode = yoloMode
}

func (s *SessionState) HideToolResults() bool {
	return s.hideToolResults
}

func (s *SessionState) ToggleHideToolResults() {
	s.hideToolResults = !s.hideToolResults
}

func (s *SessionState) SetHideToolResults(hideToolResults bool) {
	s.hideToolResults = hideToolResults
}

func (s *SessionState) CurrentAgentName() string {
	return s.currentAgentName
}

func (s *SessionState) SetCurrentAgentName(currentAgentName string) {
	s.currentAgentName = currentAgentName
}

func (s *SessionState) PreviousMessage() *types.Message {
	return s.previousMessage
}

func (s *SessionState) SetPreviousMessage(previousMessage *types.Message) {
	s.previousMessage = previousMessage
}

func (s *SessionState) SessionTitle() string {
	return s.sessionTitle
}

func (s *SessionState) SetSessionTitle(sessionTitle string) {
	s.sessionTitle = sessionTitle
	if sessionTitle == "" {
		s.titleOrder = session.TitleOrder{}
	}
}

// ApplyTitleEvent applies an incoming SessionTitleEvent if not superseded.
func (s *SessionState) ApplyTitleEvent(ev *runtime.SessionTitleEvent) bool {
	if s == nil || ev == nil || ev.Title == "" {
		return false
	}
	if !s.titleOrder.Accept(ev.Title, ev.Version, ev.Source) {
		return false
	}
	s.sessionTitle = ev.Title
	return true
}

func (s *SessionState) AvailableAgents() []runtime.AgentDetails {
	return s.availableAgents
}

func (s *SessionState) SetAvailableAgents(availableAgents []runtime.AgentDetails) {
	s.availableAgents = availableAgents

	names := make([]string, len(availableAgents))
	for i, a := range availableAgents {
		names[i] = a.Name
	}
	styles.SetAgentOrder(names)
}

func (s *SessionState) PauseState() PauseState {
	if s == nil {
		return PauseNone
	}
	return s.pauseState
}

func (s *SessionState) SetPauseState(state PauseState) {
	s.pauseState = state
}

func (s *SessionState) GetCurrentAgent() runtime.AgentDetails {
	for _, agent := range s.availableAgents {
		if agent.Name == s.currentAgentName {
			return agent
		}
	}

	return runtime.AgentDetails{}
}

// SetAgentUsage records the latest token-usage snapshot for the named agent
// and attributes the session's cumulative cost to it. Each snapshot carries
// cumulative totals for the session that emitted it, so the last write always
// reflects that session's current context usage and cost.
//
// Attribution is last-writer-wins per session: when a session's events start
// carrying a different agent name (an in-session handoff), the whole
// session's cumulative cost moves to the new agent. The snapshots carry no
// per-agent split of a shared session, so this keeps the total honest (never
// double-counted) at the price of crediting the session's earlier spend to
// the agent that finished it.
func (s *SessionState) SetAgentUsage(sessionID, agentName string, usage runtime.Usage) {
	if agentName == "" {
		return
	}
	if s.agentUsage == nil {
		s.agentUsage = make(map[string]runtime.Usage)
	}
	s.agentUsage[agentName] = usage
	if sessionID == "" {
		return
	}
	if s.sessionCost == nil {
		s.sessionCost = make(map[string]float64)
		s.sessionAgent = make(map[string]string)
	}
	s.sessionAgent[sessionID] = agentName
	s.sessionCost[sessionID] = max(0, usage.Cost-s.restoredCostIn(sessionID))
}

// restoredCostIn returns the restored cost that a live snapshot of sessionID
// includes. A resumed sub-session reports its own subtree, so its ancestors no
// longer include that part.
func (s *SessionState) restoredCostIn(sessionID string) float64 {
	restored, ok := s.restoredBaseline[sessionID]
	if !ok {
		return 0
	}
	cost := restored.cost
	for id := range s.sessionCost {
		if id != sessionID && s.nearestLiveAncestor(id, sessionID) == sessionID {
			cost -= s.restoredBaseline[id].cost
		}
	}
	return cost
}

// nearestLiveAncestor returns the closest restored ancestor of id that is
// target or has reported live usage, or "".
func (s *SessionState) nearestLiveAncestor(id, target string) string {
	for parent := s.restoredBaseline[id].parentID; parent != ""; parent = s.restoredBaseline[parent].parentID {
		if _, live := s.sessionCost[parent]; live || parent == target {
			return parent
		}
	}
	return ""
}

// AgentUsage returns the latest token-usage snapshot recorded for the named
// agent, and whether one exists (an agent that has not run yet has none).
func (s *SessionState) AgentUsage(agentName string) (runtime.Usage, bool) {
	usage, ok := s.agentUsage[agentName]
	return usage, ok
}

// AgentCost returns the cumulative cost currently attributed to the named
// agent — its restored historical total (see SeedRestoredCosts) plus every
// live session attributed to it — and whether any cost is attributable to
// it. A false result means none is (the agent never ran and has no restored
// spend, or an in-session handoff moved its sessions to another agent) —
// distinct from a true result with a zero total, which means the agent ran
// at no cost.
func (s *SessionState) AgentCost(agentName string) (float64, bool) {
	total, attributed := s.restoredAgentCost[agentName]
	for id, owner := range s.sessionAgent {
		if owner != agentName {
			continue
		}
		total += s.sessionCost[id]
		attributed = true
	}
	return total, attributed
}

// SeedRestoredCosts resets the per-agent usage/cost state and installs the
// per-agent historical cost reconstructed from a restored session's tree:
// per-message costs summed by AgentName, recursing into embedded
// sub-sessions. Replace semantics keep repeated loads and session switches
// honest — nothing recorded for a previously shown session survives. Costs
// that carry no agent identity (compaction summaries, agent-less messages)
// are deliberately left unattributed: they stay part of the aggregate
// baseline but never appear on an agent. Per-agent context snapshots are not
// fabricated either; every agent reads as unknown until it runs again.
func (s *SessionState) SeedRestoredCosts(sess *session.Session) {
	s.agentUsage = nil
	s.sessionCost = nil
	s.sessionAgent = nil
	s.restoredBaseline = nil
	s.restoredAgentCost = nil
	if sess == nil {
		return
	}
	costs := make(map[string]float64)
	collectAgentCosts(sess, costs)
	s.restoredBaseline = make(map[string]restoredSession)
	s.collectBaselines(sess, "")
	s.restoredAgentCost = costs
}

func (s *SessionState) collectBaselines(sess *session.Session, parentID string) {
	s.restoredBaseline[sess.ID] = restoredSession{parentID: parentID, cost: sess.TotalCost()}
	for _, item := range sess.MessagesSnapshot() {
		if item.IsSubSession() {
			s.collectBaselines(item.SubSession, sess.ID)
		}
	}
}

// collectAgentCosts sums the persisted per-message costs by agent name across
// the session tree, mirroring the /cost dialog's per-message aggregation:
// only non-system messages with usage data count (so an agent that ran at
// zero cost is attributed $0, distinct from never-ran), and messages without
// an agent name stay unattributed.
func collectAgentCosts(sess *session.Session, costs map[string]float64) {
	for _, item := range sess.MessagesSnapshot() {
		switch {
		case item.IsMessage():
			msg := item.Message
			if msg.AgentName == "" || msg.Message.Role == chat.MessageRoleSystem || msg.Message.Usage == nil {
				continue
			}
			costs[msg.AgentName] += msg.Message.Cost
		case item.Evaluation != nil:
			if e := item.Evaluation; e.AgentName != "" && e.Cost != nil {
				costs[e.AgentName] += *e.Cost
			}
		case item.IsSubSession():
			collectAgentCosts(item.SubSession, costs)
		}
	}
}
