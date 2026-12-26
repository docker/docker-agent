package protocol

import (
	"encoding/json"
	"errors"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// replayCapacity and replayBytes bound the actions kept for reconnect;
// older gaps get snapshots.
const (
	replayCapacity = 4096
	replayBytes    = 64 << 20
)

var (
	ErrChannelExists   = errors.New("channel already exists")
	ErrChannelNotFound = errors.New("channel not found")
)

// Channel is the state behind a channel URI. The hub calls it under its
// lock only, which therefore guards the state.
type Channel interface {
	// Snapshot aliases the live state; it is encoded before the lock is released.
	Snapshot() ahptypes.SnapshotState
	Reduce(action ahptypes.StateAction) ahp.ReduceOutcome
}

// Follower is a channel whose applied actions have consequences on other
// channels. Applied runs right after the action is sent, in the same
// transaction, so what it dispatches follows the action in every peer's order.
type Follower interface {
	Applied(tx *Tx, action ahptypes.StateAction)
}

// Releaser is a channel that lives while it has subscribers: it is removed,
// and released, once its last subscriber leaves, or at shutdown.
type Releaser interface {
	Release()
}

// peer receives encoded JSON-RPC frames. send must not block.
type peer interface {
	send(frame []byte)
}

type loggedAction struct {
	channel ahptypes.URI
	seq     int64
	params  json.RawMessage
}

// Hub owns the authoritative state of every channel. Each change goes
// through the channel's reducer, gets the next serverSeq, and is sent to
// subscribers while the lock is held, so every peer sees one order.
type Hub struct {
	mu       sync.Mutex
	seq      int64
	root     *ahptypes.RootState
	channels map[ahptypes.URI]Channel
	// reborn is the seq when each channel whose URI named an earlier one
	// was added: a client that saw no later seq may know only the earlier
	// one, and gets snapshots. retired are the URIs of removed channels.
	reborn   map[ahptypes.URI]int64
	retired  map[ahptypes.URI]struct{}
	log      []loggedAction
	logBytes int
	subs     map[ahptypes.URI]map[peer]struct{}
	// effects queues the effects of each channel's accepted actions.
	effects map[ahptypes.URI]*effectQueue
}

func newHub() *Hub {
	root := &ahptypes.RootState{Agents: []ahptypes.AgentInfo{}}
	return &Hub{
		root:     root,
		channels: map[ahptypes.URI]Channel{ahptypes.RootResourceURI: rootChannel{root}},
		reborn:   make(map[ahptypes.URI]int64),
		retired:  make(map[ahptypes.URI]struct{}),
		subs:     make(map[ahptypes.URI]map[peer]struct{}),
		effects:  make(map[ahptypes.URI]*effectQueue),
	}
}

type rootChannel struct{ state *ahptypes.RootState }

func (r rootChannel) Snapshot() ahptypes.SnapshotState { return ahptypes.SnapshotState{Root: r.state} }

func (r rootChannel) Reduce(action ahptypes.StateAction) ahp.ReduceOutcome {
	return ahp.ApplyActionToRoot(r.state, action)
}

// Tx is the hub's state while its lock is held. It is valid only during
// the call that hands it out.
type Tx struct{ h *Hub }

// Do runs fn atomically with every other change.
func (h *Hub) Do(fn func(tx *Tx)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fn(&Tx{h})
}

// Dispatch applies a server-originated action.
func (h *Hub) Dispatch(channel ahptypes.URI, action ahptypes.StateAction) {
	h.Do(func(tx *Tx) { tx.Dispatch(channel, action) })
}

// Notify sends a protocol notification to a channel's subscribers.
func (h *Hub) Notify(channel ahptypes.URI, method string, params any) {
	h.Do(func(tx *Tx) { tx.Notify(channel, method, params) })
}

// Subscribed reports whether a channel has subscribers.
func (h *Hub) Subscribed(channel ahptypes.URI) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs[channel]) > 0
}

// Root is the root state. Features change it through actions, except
// while the host is assembled, before it serves.
func (tx *Tx) Root() *ahptypes.RootState { return tx.h.root }

// Channel returns the state behind uri, or nil.
func (tx *Tx) Channel(uri ahptypes.URI) Channel { return tx.h.channels[uri] }

// Channels lists every channel, in no order.
func (tx *Tx) Channels() iter.Seq2[ahptypes.URI, Channel] { return maps.All(tx.h.channels) }

func (tx *Tx) Add(uri ahptypes.URI, ch Channel) error {
	if tx.h.channels[uri] != nil {
		return ErrChannelExists
	}
	tx.h.channels[uri] = ch
	if _, ok := tx.h.retired[uri]; ok {
		delete(tx.h.retired, uri)
		tx.h.reborn[uri] = tx.h.seq
	}
	return nil
}

// Remove closes a channel; its subscribers stop hearing from it.
func (tx *Tx) Remove(uri ahptypes.URI) {
	if uri == ahptypes.RootResourceURI {
		return
	}
	delete(tx.h.channels, uri)
	delete(tx.h.reborn, uri)
	tx.h.retired[uri] = struct{}{}
	delete(tx.h.subs, uri)
	delete(tx.h.effects, uri)
}

// Dispatch applies a server-originated action. Actions the reducer ignores
// are not sent: they would change nothing for clients either.
func (tx *Tx) Dispatch(channel ahptypes.URI, action ahptypes.StateAction) {
	tx.h.dispatchLocked(channel, action, nil, nil)
}

func (tx *Tx) Notify(channel ahptypes.URI, method string, params any) {
	encoded, err := json.Marshal(params)
	if err != nil {
		return
	}
	frame := notificationFrame(method, encoded)
	for p := range tx.h.subs[channel] {
		p.send(frame)
	}
}

// dispatchClient validates and applies a client action, echoing it with its
// origin, or with a rejection reason, and queues its effect in the order
// the channel accepted it. Actions on unknown channels are ignored.
func (h *Hub) dispatchClient(from peer, channel ahptypes.URI, action ahptypes.StateAction, origin ahptypes.ActionOrigin, rule Rule) (*effectQueue, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := h.channels[channel]
	if ch == nil {
		return nil, ErrChannelNotFound
	}
	if rule.Validate != nil {
		if err := rule.Validate(ch); err != nil {
			h.rejectLocked(from, channel, action, origin, err.Error())
			return nil, err
		}
	}
	h.dispatchLocked(channel, action, &origin, from)
	q := h.effects[channel]
	if q == nil {
		q = &effectQueue{}
		h.effects[channel] = q
	}
	if rule.Effect != nil {
		q.push(rule.Effect)
	}
	return q, nil
}

// effectQueue runs the effects of a channel's actions in the order the
// channel accepted them, outside the hub lock: an effect may block.
type effectQueue struct {
	// running is held while effects run.
	running sync.Mutex
	mu      sync.Mutex
	pending []func()
}

func (q *effectQueue) push(effect func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pending = append(q.pending, effect)
}

// drain runs the queued effects. It returns once every effect queued
// before it was called has run, whichever caller ran it.
func (q *effectQueue) drain() {
	q.running.Lock()
	defer q.running.Unlock()
	for effect := q.next(); effect != nil; effect = q.next() {
		effect()
	}
}

func (q *effectQueue) next() func() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) == 0 {
		return nil
	}
	effect := q.pending[0]
	q.pending = q.pending[1:]
	return effect
}

// dispatchLocked applies an action, and sends it to the channel's
// subscribers and to from, the client that sent it, which may answer a
// channel it does not subscribe to.
func (h *Hub) dispatchLocked(channel ahptypes.URI, action ahptypes.StateAction, origin *ahptypes.ActionOrigin, from peer) {
	ch := h.channels[channel]
	if ch == nil {
		return
	}
	// Encoded before reducing: reducers keep pointers into the action and
	// mutate them later (deltas append to a part's content).
	encoded, err := json.Marshal(action)
	if err != nil {
		slog.Error("Dropping unencodable AHP action", "channel", channel, "error", err)
		return
	}
	applied := ch.Reduce(action) == ahp.ReduceOutcomeApplied
	if !applied && origin == nil {
		return
	}
	h.broadcastActionLocked(channel, ahptypes.ActionEnvelope{Origin: origin}, encoded, from)
	if f, ok := ch.(Follower); ok && applied {
		f.Applied(&Tx{h}, action)
	}
}

func (h *Hub) rejectLocked(from peer, channel ahptypes.URI, action ahptypes.StateAction, origin ahptypes.ActionOrigin, reason string) {
	encoded, err := json.Marshal(action)
	if err != nil {
		return
	}
	h.broadcastActionLocked(channel, ahptypes.ActionEnvelope{Origin: &origin, RejectionReason: &reason}, encoded, from)
}

// broadcastActionLocked sequences an envelope and sends it to the channel's
// subscribers, and to also when it is not one of them.
func (h *Hub) broadcastActionLocked(channel ahptypes.URI, envelope ahptypes.ActionEnvelope, action json.RawMessage, also peer) {
	h.seq++
	params, err := json.Marshal(struct {
		Channel         ahptypes.URI           `json:"channel"`
		Action          json.RawMessage        `json:"action"`
		ServerSeq       int64                  `json:"serverSeq"`
		Origin          *ahptypes.ActionOrigin `json:"origin,omitempty"`
		RejectionReason *string                `json:"rejectionReason,omitempty"`
	}{channel, action, h.seq, envelope.Origin, envelope.RejectionReason})
	if err != nil {
		return
	}
	h.log = append(h.log, loggedAction{channel: channel, seq: h.seq, params: params})
	h.logBytes += len(params)
	drop := 0
	for ; len(h.log)-drop > replayCapacity || h.logBytes > replayBytes; drop++ {
		h.logBytes -= len(h.log[drop].params)
	}
	h.log = slices.Delete(h.log, 0, drop)
	frame := notificationFrame("action", params)
	for p := range h.subs[channel] {
		p.send(frame)
	}
	if _, subscribed := h.subs[channel][also]; also != nil && !subscribed {
		also.send(frame)
	}
}

// subscribe subscribes p to the channels that exist and hands their
// snapshots to respond. respond runs under the lock: whatever it sends
// precedes every later action on those channels. Snapshots alias live
// state and must be encoded before respond returns.
func (h *Hub) subscribe(p peer, uris []ahptypes.URI, respond func(seq int64, snapshots []ahptypes.Snapshot)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	live, _ := h.subscribeLocked(p, uris)
	respond(h.seq, h.snapshotsLocked(live))
}

// subscribeLocked subscribes p to the channels that exist, and returns
// which those are and which are missing.
func (h *Hub) subscribeLocked(p peer, uris []ahptypes.URI) (live, missing []ahptypes.URI) {
	missing = []ahptypes.URI{} // encoded as [], not null
	for _, uri := range uris {
		if h.channels[uri] == nil {
			missing = append(missing, uri)
			continue
		}
		if h.subs[uri] == nil {
			h.subs[uri] = make(map[peer]struct{})
		}
		h.subs[uri][p] = struct{}{}
		live = append(live, uri)
	}
	return live, missing
}

// snapshotsLocked snapshots channels, all of which must exist.
func (h *Hub) snapshotsLocked(uris []ahptypes.URI) []ahptypes.Snapshot {
	snapshots := make([]ahptypes.Snapshot, 0, len(uris))
	for _, uri := range uris {
		snapshots = append(snapshots, ahptypes.Snapshot{Resource: uri, State: h.channels[uri].Snapshot(), FromSeq: h.seq})
	}
	return snapshots
}

// resume resubscribes a reconnecting peer. It replays the actions after
// lastSeen when the log still holds them all, else it hands out snapshots.
func (h *Hub) resume(p peer, lastSeen int64, uris []ahptypes.URI, respond func(replay []json.RawMessage, snapshots []ahptypes.Snapshot, missing []ahptypes.URI)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	live, missing := h.subscribeLocked(p, uris)

	oldest := h.seq + 1
	if len(h.log) > 0 {
		oldest = h.log[0].seq
	}
	recreated := slices.ContainsFunc(live, func(uri ahptypes.URI) bool {
		seq, ok := h.reborn[uri]
		return ok && seq >= lastSeen
	})
	if lastSeen > h.seq || lastSeen+1 < oldest || recreated {
		respond(nil, h.snapshotsLocked(live), missing)
		return
	}
	wanted := make(map[ahptypes.URI]bool, len(live))
	for _, uri := range live {
		wanted[uri] = true
	}
	replay := []json.RawMessage{}
	for _, entry := range h.log {
		if entry.seq > lastSeen && wanted[entry.channel] {
			replay = append(replay, entry.params)
		}
	}
	respond(replay, nil, missing)
}

func (h *Hub) unsubscribe(p peer, uri ahptypes.URI) {
	h.mu.Lock()
	release := h.leaveLocked(p, uri)
	h.mu.Unlock()
	runAll(release)
}

func (h *Hub) drop(p peer) {
	h.mu.Lock()
	var release []func()
	for uri := range h.subs {
		release = append(release, h.leaveLocked(p, uri)...)
	}
	h.mu.Unlock()
	runAll(release)
}

// leaveLocked unsubscribes p, and removes a releasable channel its last
// subscriber left, returning what releases it.
func (h *Hub) leaveLocked(p peer, uri ahptypes.URI) []func() {
	if _, subscribed := h.subs[uri][p]; !subscribed {
		return nil
	}
	delete(h.subs[uri], p)
	r, ok := h.channels[uri].(Releaser)
	if !ok || len(h.subs[uri]) > 0 {
		return nil
	}
	delete(h.channels, uri)
	delete(h.subs, uri)
	return []func(){r.Release}
}

// ReleaseUnwatched releases a releasable channel nobody subscribes to.
func (h *Hub) ReleaseUnwatched(uri ahptypes.URI) {
	h.mu.Lock()
	r, ok := h.channels[uri].(Releaser)
	if !ok || len(h.subs[uri]) > 0 {
		h.mu.Unlock()
		return
	}
	delete(h.channels, uri)
	h.mu.Unlock()
	r.Release()
}

func (h *Hub) releaseAll() {
	h.mu.Lock()
	var release []func()
	for uri, ch := range h.channels {
		if r, ok := ch.(Releaser); ok {
			release = append(release, r.Release)
			delete(h.channels, uri)
		}
	}
	h.mu.Unlock()
	runAll(release)
}

func runAll(fns []func()) {
	for _, fn := range fns {
		fn()
	}
}
