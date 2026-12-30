package agui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

const (
	// callsAttribute holds the tool calls of the last run that streamed any:
	// a later run maps the wire IDs the client answers to runtime calls.
	// Threads created before it existed lack it, even when empty.
	callsAttribute = "ag-ui.tool-calls"

	unansweredToolResult = "the application did not answer this tool call"
)

// errStoreAnswers is a failure to store tool results: the run does not start.
var errStoreAnswers = errors.New("failed to store the tool results")

// markRecorded marks a new thread as one whose streamed calls are recorded.
func markRecorded(sess *session.Session) {
	sess.SetAttribute(callsAttribute, "[]")
}

// recordsCalls reports whether the thread records its streamed calls. Older
// servers streamed calls they never stored: sub-session calls, retracted or
// unanswered calls.
func recordsCalls(sess *session.Session) bool {
	_, ok := sess.AttributesSnapshot()[callsAttribute]
	return ok
}

// storedCalls returns the tool calls the thread recorded.
func storedCalls(sess *session.Session) []callRecord {
	raw, ok := sess.AttributesSnapshot()[callsAttribute]
	if !ok {
		return nil
	}
	var records []callRecord
	if err := json.Unmarshal([]byte(raw), &records); err != nil {
		slog.Warn("Ignoring unreadable AG-UI tool calls", "session_id", sess.ID, "error", err)
	}
	return records
}

// trackCalls gives the run of tr the wire IDs of the thread and of the
// client's history, and stores its calls. Wire IDs are unique on the thread:
// @ag-ui/client merges a call into an earlier message with the same ID.
func (s *server) trackCalls(ctx context.Context, tr *translator, sess *session.Session, clientIDs []string) {
	for _, r := range storedCalls(sess) {
		tr.wireIDs[r.Wire] = true
	}
	for _, wire := range legacyWireIDs(sess) {
		tr.wireIDs[wire] = true
	}
	for _, wire := range clientIDs {
		tr.wireIDs[wire] = true
	}
	tr.saveCalls = s.callSaver(ctx, sess)
}

// legacyWireIDs returns the wire IDs a server without call records may have
// streamed for the calls of the thread: X for the first call X of a run, then
// X-2, X-3... Counting over the whole thread covers every run.
func legacyWireIDs(sess *session.Session) []string {
	seen := make(map[string]int)
	var out []string
	for _, m := range sess.GetAllMessages() {
		for _, tc := range m.Message.ToolCalls {
			if tc.ID == "" {
				continue
			}
			seen[tc.ID]++
			if n := seen[tc.ID]; n == 1 {
				out = append(out, tc.ID)
			} else {
				out = append(out, fmt.Sprintf("%s-%d", tc.ID, n))
			}
		}
	}
	return out
}

// callSaver adds the calls of a run to those of its session, in memory and
// in the store: the runtime may save the session again after the run.
func (s *server) callSaver(ctx context.Context, sess *session.Session) func([]callRecord) error {
	ctx = context.WithoutCancel(ctx)
	return func(records []callRecord) error {
		// A resumed run stores the calls of its paused run again.
		kept := slices.DeleteFunc(storedCalls(sess), func(r callRecord) bool {
			return slices.ContainsFunc(records, func(n callRecord) bool { return n.Wire == r.Wire })
		})
		raw, err := json.Marshal(append(kept, records...))
		if err != nil {
			return err
		}
		sess.SetAttribute(callsAttribute, string(raw))
		return session.UpdateTurnMetadata(ctx, s.store, sess.Clone(), false)
	}
}

// pendingCall is a frontend call that waits for the client's result.
type pendingCall struct {
	wire  string
	id    string
	name  string
	agent string
	// result is the stored result of a call that has one.
	result string
}

// answers are the tool results of a run, matched against the frontend calls
// pending on the thread.
type answers struct {
	// results answer every pending call: an unanswered call gets an error.
	// The client's answers come last, so a failed write always leaves one of
	// them pending for the retry.
	results    []*session.Message
	unanswered []pendingCall
	// answered lists the wire IDs of the pending calls the client answered.
	answered []string
	// given counts the pending calls the client answered.
	given int
	// history: the input had tool messages, all already stored.
	history bool
	// agent continues the turn when the run has no new prompt: the agent
	// whose calls the results answer.
	agent string
	// restream lists the calls of the turn whose stored result the client
	// may not have: an earlier attempt stored it, then failed.
	restream []pendingCall
	// warnings name the content parts of the input the run skips.
	warnings []string
}

// matchToolResults maps the tool messages of the input to the frontend calls
// pending on the thread: those of its last assistant message without a result.
// It changes nothing.
func matchToolResults(sess *session.Session, results []toolMessage) (*answers, error) {
	pending, done, stored := pendingFrontendCalls(sess)
	// No frontend call can be pending on such a thread.
	legacy := !recordsCalls(sess)
	byWire := make(map[string]callRecord)
	for _, r := range storedCalls(sess) {
		byWire[r.Wire] = r
	}

	given := make(map[string]toolMessage)
	for _, m := range results {
		r, known := byWire[m.toolCallID]
		isPending := known && slices.ContainsFunc(pending, func(p pendingCall) bool { return p.wire == m.toolCallID })
		switch {
		case isPending:
			given[m.toolCallID] = m
		case known && (!r.Frontend || stored[r.ID]), !known && (legacy || stored[m.toolCallID]):
			// A result already stored, resent as history.
		case !known:
			return nil, fmt.Errorf("messages: tool call %q is unknown on this thread", m.toolCallID)
		default:
			return nil, fmt.Errorf("messages: tool call %q is not pending", m.toolCallID)
		}
	}

	out := &answers{given: len(given), history: len(results) > 0 && len(given) == 0}
	var clientResults []*session.Message
	for _, p := range pending {
		m, ok := given[p.wire]
		if !ok {
			out.unanswered = append(out.unanswered, p)
			out.results = append(out.results, frontendResult(p.agent, p.id, unansweredToolResult, true))
			continue
		}
		out.answered = append(out.answered, p.wire)
		content, multi, warnings := m.materialize()
		out.warnings = append(out.warnings, warnings...)
		result := frontendResult(p.agent, p.id, content, m.isError)
		result.Message.MultiContent = multi
		clientResults = append(clientResults, result)
	}
	out.results = append(out.results, clientResults...)
	for _, p := range done {
		if !slices.ContainsFunc(results, func(m toolMessage) bool { return m.toolCallID == p.wire }) {
			out.restream = append(out.restream, p)
		}
	}
	return out, nil
}

// turnAgent returns the agent of the last assistant message of the thread.
func turnAgent(sess *session.Session) string {
	for _, m := range slices.Backward(sess.OwnMessages()) {
		if m.Message.Role == chat.MessageRoleAssistant {
			return m.AgentName
		}
	}
	return ""
}

// materialize returns the result the message gives its call: its text, and
// the parts the model gets when a media part is used.
func (m toolMessage) materialize() (string, []chat.MessagePart, []string) {
	var a attachments
	text := a.add(m.index, m.parts)
	if m.isError {
		text = strings.TrimSpace(text + "\n\n" + "Error: " + m.errorText)
	}
	if !a.used {
		if strings.TrimSpace(text) == "" {
			text = emptyToolResult
		}
		return text, nil, a.warnings
	}
	// Text first, as chat.BuildToolResultMultiContent lays tool results out.
	multi := []chat.MessagePart{{Type: chat.MessagePartTypeText, Text: text}}
	for _, part := range a.parts {
		if part.Type == chat.MessagePartTypeDocument {
			multi = append(multi, part)
		}
	}
	return text, multi, a.warnings
}

func frontendResult(agentName, callID, content string, isError bool) *session.Message {
	return session.NewAgentMessage(agentName, &chat.Message{
		Role:       chat.MessageRoleTool,
		ToolCallID: callID,
		Content:    content,
		IsError:    isError,
	})
}

// pendingFrontendCalls returns the frontend calls of the last assistant
// message of the thread that have no result, those that have one, and the IDs
// of every stored tool result.
func pendingFrontendCalls(sess *session.Session) (pending, done []pendingCall, stored map[string]bool) {
	answered, stored := make(map[string]string), make(map[string]bool)
	// Sub-sessions hold no frontend call: their results are in the records.
	msgs := sess.OwnMessages()
	last := -1
	for i, m := range msgs {
		switch m.Message.Role {
		case chat.MessageRoleAssistant:
			last = i
			clear(answered)
		case chat.MessageRoleTool:
			answered[m.Message.ToolCallID] = m.Message.Content
			stored[m.Message.ToolCallID] = true
		}
	}
	if last < 0 {
		return nil, nil, stored
	}
	// A runtime ID may come back in a later turn: the latest record wins.
	owner := msgs[last].AgentName
	frontend := make(map[string]string)
	for _, r := range storedCalls(sess) {
		switch {
		case r.Agent != owner:
		case r.Frontend:
			frontend[r.ID] = r.Wire
		default:
			delete(frontend, r.ID)
		}
	}
	for _, tc := range msgs[last].Message.ToolCalls {
		wire, ok := frontend[tc.ID]
		if !ok {
			continue
		}
		call := pendingCall{wire: wire, id: tc.ID, name: tc.Function.Name, agent: owner}
		if result, has := answered[tc.ID]; has {
			call.result = result
			done = append(done, call)
			continue
		}
		pending = append(pending, call)
	}
	return pending, done, stored
}

// storeAnswers adds tool results to the session and the store.
func (s *server) storeAnswers(ctx context.Context, sess *session.Session, threadID string, a *answers) error {
	for _, p := range a.unanswered {
		// Never the content: tool results may hold anything.
		slog.WarnContext(ctx, "AG-UI frontend tool call left unanswered", "thread_id", threadID, "tool_call_id", p.wire, "tool", p.name)
	}
	for _, m := range a.results {
		if _, err := s.store.AddMessage(context.WithoutCancel(ctx), sess.ID, m); err != nil {
			slog.ErrorContext(ctx, "Failed to store AG-UI tool result", "thread_id", threadID, "error", err)
			return errStoreAnswers
		}
		sess.AddMessage(m)
	}
	return nil
}

// checkToolNames rejects a frontend tool named like a tool of an agent that
// runs in the thread's session: the entry agent and every agent it may hand
// the session to. With shared state, the state tools' names are reserved
// too: a frontend tool taking one is a client error, an agent tool a
// configuration error.
// Catalog tools count whether or not a model of the agent can search them.
func (s *server) checkToolNames(ctx context.Context, tm *team.Team, frontend []tools.Tool) (int, error) {
	if len(frontend) == 0 && !s.sharedState {
		return 0, nil
	}
	taken, listErr := s.sessionToolNames(ctx, tm)
	if taken == nil {
		return http.StatusInternalServerError, listErr
	}
	if s.sharedState {
		for _, name := range stateToolNames {
			if owner, ok := taken[name]; ok {
				slog.ErrorContext(ctx, "An agent tool takes the name of a shared state tool", "agent", owner, "tool", name)
				return http.StatusInternalServerError, fmt.Errorf("agent %q has a tool named %q, which --shared-state reserves: rename or remove it", owner, name)
			}
		}
	}
	if listErr != nil {
		if len(frontend) > 0 {
			return http.StatusInternalServerError, listErr
		}
		// The runtime goes on without a failing catalog's tools: so does the run.
		slog.WarnContext(ctx, "Could not check the shared state tool names against the agents' catalog tools")
	}
	for i, t := range frontend {
		if s.sharedState && slices.Contains(stateToolNames, t.Name) {
			return http.StatusBadRequest, fmt.Errorf("tools[%d]: name %q is reserved for the shared state", i, t.Name)
		}
		if owner, ok := taken[t.Name]; ok {
			return http.StatusBadRequest, fmt.Errorf("tools[%d]: name %q is a tool of agent %q", i, t.Name, owner)
		}
	}
	return 0, nil
}

var errListTools = errors.New("failed to list the tools of the agent")

// sessionToolNames maps the tools of the agents that run in the thread's
// session to the first agent that has each. When an agent's catalogs cannot
// be listed, its regular tools still count and the map comes with
// errListTools: it is nil only if the entry agent is unknown.
func (s *server) sessionToolNames(ctx context.Context, tm *team.Team) (map[string]string, error) {
	entry, err := tm.AgentOrDefault(s.agentName)
	if err != nil {
		return nil, err
	}
	var listErr error
	taken := make(map[string]string)
	seen := map[*agent.Agent]bool{entry: true}
	queue := []*agent.Agent{entry}
	for len(queue) > 0 {
		a := queue[0]
		queue = queue[1:]
		list, err := a.ToolsWithCatalog(ctx)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to list agent catalog tools", "agent", a.Name(), "error", err)
			listErr = errListTools
			// The regular tools, which the runtime still offers.
			if list, err = a.Tools(ctx); err != nil {
				slog.ErrorContext(ctx, "Failed to list agent tools", "agent", a.Name(), "error", err)
			}
		}
		for _, t := range list {
			if _, ok := taken[t.Name]; !ok {
				taken[t.Name] = a.Name()
			}
		}
		for _, h := range routeTargets(tm, a) {
			if !seen[h] {
				seen[h] = true
				queue = append(queue, h)
			}
		}
	}
	return taken, listErr
}

// routeTargets returns the agents a may switch the thread's session to:
// handoffs, its forced handoff and its routing targets.
func routeTargets(tm *team.Team, a *agent.Agent) []*agent.Agent {
	targets := slices.Clone(a.Handoffs())
	if f := a.ForceHandoff(); f != nil {
		targets = append(targets, f)
	}
	routing := a.Routing()
	for _, name := range append(slices.Clone(routing.AllowedAgents), routing.DefaultAgent) {
		if name == "" {
			continue
		}
		if t, err := tm.Agent(name); err == nil {
			targets = append(targets, t)
		}
	}
	return targets
}
