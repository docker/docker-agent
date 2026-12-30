package runtime

import (
	"reflect"
	"slices"

	ragtypes "github.com/docker/docker-agent/pkg/rag/types"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/plan"
)

// subscribeToolsetEvents subscribes this stream's event sink to the
// background events of every toolset reachable from the team (all agents
// plus the session's skill-provided extra toolsets) and returns a release
// function that unsubscribes them all. Today that is RAG lifecycle events
// (indexing progress, usage, errors); tools-changed notifications are
// runtime-scoped and handled by OnToolsChanged. Like subscribePlanChanges it
// is called once per stream — before the toolsets start, so indexing kicked
// off by this stream's getTools is not lost — and released before the events
// channel closes.
//
// Events are attributed to the agent owning the toolset, resolved here rather
// than at event time, so attribution stays stable while the runtime's current
// agent changes mid-stream. Extra toolsets belong to the session's agent.
// A toolset instance reachable from several agents is subscribed once.
//
// Non-blocking sink: the RAG watcher outlives the per-message events channel,
// and a blocking send after the channel closes would panic.
func (c *toolsetCoordinator) subscribeToolsetEvents(sess *session.Session, events EventSink) (release func()) {
	sink := nonBlocking(events)

	type ownedToolSet struct {
		ts    tools.ToolSet
		agent string
	}
	var toolsets []ownedToolSet
	sessionAgent := ""
	if c.deps.resolveSessionAgent != nil {
		if a := c.deps.resolveSessionAgent(sess); a != nil {
			sessionAgent = a.Name()
		}
	}
	for _, ts := range sess.ExtraToolSets {
		toolsets = append(toolsets, ownedToolSet{ts: ts, agent: sessionAgent})
	}
	if c.deps.team != nil {
		for _, name := range c.deps.team.AgentNames() {
			a, err := c.deps.team.Agent(name)
			if err != nil {
				continue
			}
			for _, ts := range a.ToolSets() {
				toolsets = append(toolsets, ownedToolSet{ts: ts, agent: a.Name()})
			}
		}
	}

	seen := make(map[notifierIdentity]struct{})
	var unsubs []func()
	for _, owned := range toolsets {
		for _, ragTool := range tools.FindAll[ragtypes.EventSubscriber](owned.ts) {
			if key, identifiable := pointerIdentity(ragTool); identifiable {
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
			}
			owner := owned.agent
			forward := forwardRAGEvents(ragTool.Name(), func() string { return owner }, sink.Emit)
			unsubs = append(unsubs, ragTool.SubscribeEvents(forward))
		}
	}
	return func() {
		for _, unsub := range unsubs {
			unsub()
		}
	}
}

// subscribePlanChanges subscribes this stream's event sink to every plan
// ChangeNotifier reachable from the team's toolsets (plus the session's
// skill-provided extra toolsets) so an open /plans browser refreshes live,
// and returns a release function that unsubscribes them all. Called once per
// stream from runStreamLoop — not per iteration — and released before the
// events channel closes, so subscriptions never leak past the stream.
// Notifier instances are deduplicated: the registry-created plan toolset is
// a process-wide singleton shared by all agents, and one mutation must emit
// one event per stream, not one per agent.
//
// The emitted event carries no agent attribution: the shared toolset
// executes mutations for whichever session's agent is calling, so this
// subscriber cannot know the mutator (see plan.Change). An empty agent name
// follows the AgentContext convention for events without a meaningful agent;
// consumers read the plan's Author field for collaborative attribution.
//
// The fan-out is deliberately process-global: the registry plan toolset is
// one process-wide notifier, so every active local runtime stream subscribed
// to it — API/SSE streams of other sessions included — receives a
// PlanChangedEvent for any session's mutation. The payload identifies the
// plan by name (plus scope, action, and version), never the mutating
// session; inventing a session attribution here would be false, and the
// global reach is what keeps every open /plans view live.
//
// Non-blocking sink like the RAG forwarder: the callback fires from
// another session's tool call, and a blocking send into this stream's
// events channel could hang that session's tool call.
func (c *toolsetCoordinator) subscribePlanChanges(sess *session.Session, events EventSink) (release func()) {
	sink := nonBlocking(events)
	forward := func(ch plan.Change) {
		sink.Emit(PlanChanged("shared", ch.Name, ch.Action, ch.Revision, ""))
	}

	toolsets := slices.Clone(sess.ExtraToolSets)
	if c.deps.team != nil {
		for _, name := range c.deps.team.AgentNames() {
			if a, err := c.deps.team.Agent(name); err == nil {
				toolsets = append(toolsets, a.ToolSets()...)
			}
		}
	}

	seen := make(map[notifierIdentity]struct{})
	var unsubs []func()
	for _, ts := range toolsets {
		for _, notifier := range tools.FindAll[plan.ChangeNotifier](ts) {
			if key, identifiable := pointerIdentity(notifier); identifiable {
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
			}
			unsubs = append(unsubs, notifier.SubscribeChanges(forward))
		}
	}
	return func() {
		for _, unsub := range unsubs {
			unsub()
		}
	}
}

// notifierIdentity keys subscribePlanChanges' and subscribeToolsetEvents' dedup
// maps: dynamic type plus pointer, so two pointers of different types sharing
// an address (an outer struct and its first field) stay distinct.
type notifierIdentity struct {
	typ reflect.Type
	ptr uintptr
}

// pointerIdentity derives a dedup key for v, reporting ok=false for
// non-pointer implementations, which are then subscribed without dedup.
// Hashing interface values can panic for non-comparable implementations.
func pointerIdentity(v any) (notifierIdentity, bool) {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer {
		return notifierIdentity{}, false
	}
	return notifierIdentity{typ: rv.Type(), ptr: rv.Pointer()}, true
}

// subscribeToolsChanged gives each runtime its own subscriptions to tool-list
// changes throughout the team's toolsets and returns their release functions.
func (c *toolsetCoordinator) subscribeToolsChanged() []func() {
	if c.deps.team == nil {
		return nil
	}
	var unsubs []func()
	for _, name := range c.deps.team.AgentNames() {
		a, err := c.deps.team.Agent(name)
		if err != nil {
			continue
		}
		for _, ts := range a.ToolSets() {
			for _, subscriber := range tools.FindAll[tools.ChangeSubscriber](ts) {
				unsubs = append(unsubs, subscriber.SubscribeToolsChanged(c.emitToolsChanged))
			}
		}
	}
	return unsubs
}
