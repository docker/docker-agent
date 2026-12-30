package deferred

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/fuzzy"
	"github.com/docker/docker-agent/pkg/tools"
)

const (
	ToolNameSearchTool = "search_tool"
	ToolNameAddTool    = "add_tool"

	defaultDiscoveryTimeout = 10 * time.Second
	// restoreBackoff is how long listings leave alone a source a
	// pending restore waits on, once it outlasted a listing's bound.
	restoreBackoff = 30 * time.Second
)

// ToolSet exposes search_tool/add_tool over the deferred tools of its
// sources. Each source is snapshotted lazily, on the first search/add after
// it can be listed, rather than at start: the sources are the agent's other
// toolsets and may still be starting when the first turn runs, so a
// start-time snapshot would race them and fail the whole toolset.
//
// Activation state is keyed by [tools.StateScope] so a team's shared deferred
// toolset isolates concurrent sessions running on the same agent.
type ToolSet struct {
	mu               sync.RWMutex
	states           map[string]*activationState
	sources          []*deferredSource
	discoveryTimeout time.Duration
}

// Verify interface compliance
var (
	_ tools.ToolSet            = (*ToolSet)(nil)
	_ tools.Instructable       = (*ToolSet)(nil)
	_ tools.Named              = (*ToolSet)(nil)
	_ tools.Catalog            = (*ToolSet)(nil)
	_ tools.Stateful           = (*ToolSet)(nil)
	_ tools.StateRebaser       = (*ToolSet)(nil)
	_ tools.StateReleaser      = (*ToolSet)(nil)
	_ tools.CallStateCommitter = (*ToolSet)(nil)
)

type sourceProbe struct {
	done chan struct{}
	err  error
	// interactive says the probe could prompt the user, as for OAuth.
	interactive bool
	// joiners counts callers that joined this probe instead of starting
	// their own; guarded by ToolSet.mu.
	joiners int
}

type deferredSource struct {
	id       string
	base     string
	toolset  tools.ToolSet
	deferAll bool
	tools    []string

	// snapshot holds the source's deferred tools once listed successfully;
	// listed stays false while the source is unavailable so it is retried.
	snapshot []tools.Tool
	listed   bool
	probing  *sourceProbe
	// retryAfter is when listings may wait on the source again for a
	// pending restore. search_tool and add_tool do not wait for it.
	retryAfter time.Time
}

func (s *deferredSource) defers(name string) bool {
	return s.deferAll || slices.Contains(s.tools, name)
}

type activationState struct {
	activatedTools   map[string]tools.Tool
	activatedBy      map[string]string
	pendingRestore   map[string]string
	sourceGroups     map[string]int
	uncommittedCalls map[string]map[string]struct{}
	// direct holds the names add_tool activated or confirmed under
	// tools.WithDirectActivation, as a slash command does. RebaseState keeps
	// them over a run checkpoint that predates them.
	direct map[string]struct{}
	// rev records the causal revision of each tool's binding (bumped when a
	// direct command activates/claims it or a journaled call commits it) so
	// RebaseState can tell whether a stored pending direct entry predates or
	// follows the checkpoint's activation.
	rev map[string]uint64
}

func newActivationState() *activationState {
	return &activationState{
		activatedTools:   make(map[string]tools.Tool),
		activatedBy:      make(map[string]string),
		pendingRestore:   make(map[string]string),
		sourceGroups:     make(map[string]int),
		uncommittedCalls: make(map[string]map[string]struct{}),
		direct:           make(map[string]struct{}),
		rev:              make(map[string]uint64),
	}
}

func (s *activationState) isEmpty() bool {
	return len(s.activatedTools) == 0 && len(s.pendingRestore) == 0 && len(s.uncommittedCalls) == 0
}

func (s *activationState) addUncommittedCall(name, callID string) {
	if callID == "" {
		return
	}
	if s.uncommittedCalls == nil {
		s.uncommittedCalls = make(map[string]map[string]struct{})
	}
	callers := s.uncommittedCalls[name]
	if callers == nil {
		callers = make(map[string]struct{})
		s.uncommittedCalls[name] = callers
	}
	callers[callID] = struct{}{}
}

type persistedActivation struct {
	Name   string `json:"name"`
	Source string `json:"source,omitempty"`
	// SourceGroup records the number of declarations sharing Source's base
	// identity when greater than 1, preventing a removed declaration from
	// silently renumbering a survivor into its saved "#N" slot.
	SourceGroup int `json:"source_group,omitempty"`
	// Direct marks an activation made outside a run's tool calls.
	Direct bool `json:"direct,omitempty"`
	// Rev tracks the binding revision across checkpoints and saved rows.
	Rev uint64 `json:"rev,omitempty"`
}

func New() *ToolSet {
	return &ToolSet{
		states: make(map[string]*activationState),
	}
}

// SetDiscoveryTimeout bounds every listing of deferred sources, search_tool's
// and add_tool's included. Non-positive values restore the default: only
// listings for a pending restore, or under [tools.WithDiscoveryTimeout], are
// bounded.
func (d *ToolSet) SetDiscoveryTimeout(timeout time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.discoveryTimeout = max(timeout, 0)
}

// Name implements tools.Named; loader-created, so no registry WithName wrapper.
func (d *ToolSet) Name() string {
	return "deferred"
}

// StateKey implements tools.Stateful.
func (d *ToolSet) StateKey() string {
	return d.Name()
}

// ensureStateLocked returns the activation state for ctx's scope, creating it
// if needed. d.mu must be held for writing.
func (d *ToolSet) ensureStateLocked(ctx context.Context) *activationState {
	if d.states == nil {
		d.states = make(map[string]*activationState)
	}
	scope := tools.StateScope(ctx)
	state, ok := d.states[scope]
	if !ok {
		state = newActivationState()
		d.states[scope] = state
	}
	return state
}

// stateLocked returns the activation state for ctx's scope, or nil.
// d.mu must be held for reading or writing.
func (d *ToolSet) stateLocked(ctx context.Context) *activationState {
	return d.states[tools.StateScope(ctx)]
}

// SnapshotState implements tools.Stateful by returning the sorted JSON list of
// activated tools (with source identities) and pending restore entries for
// ctx's session scope.
func (d *ToolSet) SnapshotState(ctx context.Context) (string, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	state := d.stateLocked(ctx)
	if state == nil || (len(state.activatedTools) == 0 && len(state.pendingRestore) == 0) {
		return "", nil
	}

	byName := make(map[string]string, len(state.activatedTools)+len(state.pendingRestore))
	maps.Copy(byName, state.pendingRestore)
	for name := range state.activatedTools {
		if len(state.uncommittedCalls[name]) > 0 {
			continue
		}
		byName[name] = state.activatedBy[name]
	}
	if len(byName) == 0 {
		return "", nil
	}

	names := slices.Sorted(maps.Keys(byName))
	entries := make([]persistedActivation, 0, len(names))
	for _, name := range names {
		_, direct := state.direct[name]
		sourceID := byName[name]
		var sourceGroup int
		if _, active := state.activatedTools[name]; active && len(state.uncommittedCalls[name]) == 0 {
			sourceGroup = d.sourceGroupSizeLocked(sourceID)
		} else {
			sourceGroup = state.sourceGroups[name]
		}
		entries = append(entries, persistedActivation{
			Name:        name,
			Source:      sourceID,
			SourceGroup: sourceGroup,
			Direct:      direct,
			Rev:         state.rev[name],
		})
	}

	data, err := json.Marshal(entries)
	if err != nil {
		return "", fmt.Errorf("marshaling deferred tool state: %w", err)
	}
	return string(data), nil
}

// RestoreState implements tools.Stateful, replacing active deferred tools for
// ctx's session scope without eagerly calling Tools() on unlisted sources.
// Already-listed sources are reconciled immediately; unlisted sources stay
// pending and are probed lazily under a bounded deadline when Tools() runs.
func (d *ToolSet) RestoreState(ctx context.Context, data string) error {
	scope := tools.StateScope(ctx)
	if strings.TrimSpace(data) == "" {
		d.mu.Lock()
		delete(d.states, scope)
		d.mu.Unlock()
		return nil
	}

	entries, err := unmarshalActivations(data)
	if err != nil {
		return err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	state := stateFromActivations(entries)
	if d.states == nil {
		d.states = make(map[string]*activationState)
	}
	d.states[scope] = state
	d.reconcilePendingLocked(state)
	return nil
}

// stateFromActivations returns a state holding entries as pending restores.
func stateFromActivations(entries []persistedActivation) *activationState {
	state := newActivationState()
	for _, entry := range entries {
		if entry.Name == "" {
			continue
		}
		state.pendingRestore[entry.Name] = entry.Source
		if entry.SourceGroup > 1 {
			state.sourceGroups[entry.Name] = entry.SourceGroup
		}
		if entry.Direct {
			state.direct[entry.Name] = struct{}{}
		}
		if entry.Rev > 0 {
			state.rev[entry.Name] = entry.Rev
		}
	}
	return state
}

// RebaseState implements tools.StateRebaser: ctx's session scope takes the
// state in data, as RestoreState would, and keeps on top of it every
// activation it holds that add_tool made outside a run's tool call. A run's
// own activations come only from data, so one whose call result the run never
// recorded is not carried over.
func (d *ToolSet) RebaseState(ctx context.Context, data string) error {
	var entries []persistedActivation
	if strings.TrimSpace(data) != "" {
		var err error
		if entries, err = unmarshalActivations(data); err != nil {
			return err
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	next := stateFromActivations(entries)
	if prev := d.stateLocked(ctx); prev != nil {
		for name := range prev.direct {
			if next.rev[name] > prev.rev[name] {
				continue
			}
			if tool, ok := prev.activatedTools[name]; ok && len(prev.uncommittedCalls[name]) == 0 {
				delete(next.pendingRestore, name)
				delete(next.sourceGroups, name)
				next.activatedTools[name] = tool
				next.activatedBy[name] = prev.activatedBy[name]
				next.direct[name] = struct{}{}
				next.rev[name] = max(next.rev[name], prev.rev[name])
				continue
			}
			if source, ok := prev.pendingRestore[name]; ok {
				if _, nextDirect := next.direct[name]; source != "" || !nextDirect {
					next.pendingRestore[name] = source
					if sg := prev.sourceGroups[name]; sg > 1 {
						next.sourceGroups[name] = sg
					} else {
						delete(next.sourceGroups, name)
					}
				}
				next.direct[name] = struct{}{}
				next.rev[name] = max(next.rev[name], prev.rev[name])
				continue
			}
			if _, pending := next.pendingRestore[name]; pending && len(prev.uncommittedCalls[name]) == 0 {
				next.direct[name] = struct{}{}
				next.rev[name] = max(next.rev[name], prev.rev[name])
			}
		}
	}
	if next.isEmpty() {
		delete(d.states, tools.StateScope(ctx))
		return nil
	}
	if d.states == nil {
		d.states = make(map[string]*activationState)
	}
	d.states[tools.StateScope(ctx)] = next
	d.reconcilePendingLocked(next)
	return nil
}

func unmarshalActivations(data string) ([]persistedActivation, error) {
	var entries []persistedActivation
	if err := json.Unmarshal([]byte(data), &entries); err == nil {
		return entries, nil
	}

	// Accept legacy []string state produced before source identity tracking.
	var names []string
	if err := json.Unmarshal([]byte(data), &names); err == nil {
		entries = make([]persistedActivation, 0, len(names))
		for _, name := range names {
			entries = append(entries, persistedActivation{Name: name})
		}
		return entries, nil
	}

	return nil, errors.New("unmarshaling deferred tool state: invalid payload")
}

// reconcilePendingLocked activates any pending restored names found in their
// matching already-listed sources. d.mu must be held for writing.
func (d *ToolSet) reconcilePendingLocked(state *activationState) {
	for name, sourceID := range state.pendingRestore {
		if len(state.uncommittedCalls[name]) > 0 {
			// A run's call took it up: see handleAddTool.
			continue
		}
		sourceID, ok := d.restoreSourceLocked(name, sourceID, state.sourceGroups[name])
		if !ok {
			continue
		}
		if outcome, _ := d.activateFromLocked(state, name, sourceID); outcome != outcomeNotFound {
			delete(state.pendingRestore, name)
			delete(state.sourceGroups, name)
		}
	}
}

func (d *ToolSet) sourceGroupSizeLocked(sourceID string) int {
	i := strings.LastIndex(sourceID, "#")
	if i < 0 {
		return 0
	}
	base := sourceID[:i]
	count := 0
	for _, source := range d.sources {
		if source.base == base {
			count++
		}
	}
	if count <= 1 {
		return 0
	}
	return count
}

// restoreSourceLocked returns the source a pending restore of name binds to.
// The "#N" of sourceID says only where its source was declared among those of
// the same identity, which a changed configuration may not keep: the name
// binds to the one source of that identity, or to the one of them offering
// it once all are listed. While that is unknown, a previously ambiguous group
// shrank (shifting "#N" indices), or more than one offers it, ok is false.
func (d *ToolSet) restoreSourceLocked(name, sourceID string, savedGroup int) (string, bool) {
	i := strings.LastIndex(sourceID, "#")
	if i < 0 {
		return sourceID, true
	}
	var group []*deferredSource
	for _, source := range d.sources {
		if source.base == sourceID[:i] {
			group = append(group, source)
		}
	}
	switch {
	case len(group) == 0:
		return sourceID, true
	case savedGroup > 1 && len(group) < savedGroup:
		return "", false
	case len(group) == 1:
		// Only one declaration remains: verify it matches the saved occurrence
		// (same#1 removed leaving same#0 must stay pending).
		if group[0].id != sourceID {
			return "", false
		}
		return group[0].id, true
	}
	found := ""
	for _, source := range group {
		if !source.defers(name) {
			continue
		}
		if !source.listed {
			return "", false
		}
		if slices.ContainsFunc(source.snapshot, func(tool tools.Tool) bool { return tool.Name == name }) {
			if found != "" {
				return "", false
			}
			found = source.id
		}
	}
	return found, found != ""
}

// reconcilePendingAllLocked reconciles pending restores across every session
// scope after a deferred source finishes listing. d.mu must be held for writing.
func (d *ToolSet) reconcilePendingAllLocked() {
	for _, state := range d.states {
		if len(state.pendingRestore) > 0 {
			d.reconcilePendingLocked(state)
		}
	}
}

func (d *ToolSet) pendingRestoreCopy(ctx context.Context) map[string]string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	state := d.stateLocked(ctx)
	if state == nil || len(state.pendingRestore) == 0 {
		return nil
	}
	var filtered map[string]string
	for name, sourceID := range state.pendingRestore {
		if !d.pendingCanBindLocked(name, sourceID, state.sourceGroups[name]) {
			continue
		}
		if filtered == nil {
			filtered = make(map[string]string, len(state.pendingRestore))
		}
		filtered[name] = sourceID
	}
	return filtered
}

func (d *ToolSet) pendingCanBindLocked(name, sourceID string, savedGroup int) bool {
	if sourceID == "" {
		return true
	}
	i := strings.LastIndex(sourceID, "#")
	if i < 0 {
		for _, source := range d.sources {
			if source.id == sourceID && source.defers(name) {
				return true
			}
		}
		return false
	}
	var group []*deferredSource
	for _, source := range d.sources {
		if source.base == sourceID[:i] {
			group = append(group, source)
		}
	}
	switch {
	case len(group) == 0:
		return false
	case savedGroup > 1 && len(group) < savedGroup:
		return false
	case len(group) == 1:
		return group[0].id == sourceID && group[0].defers(name)
	}
	listedOffers := 0
	anyDefers := false
	for _, source := range group {
		if !source.defers(name) {
			continue
		}
		anyDefers = true
		if source.listed && slices.ContainsFunc(source.snapshot, func(tool tools.Tool) bool { return tool.Name == name }) {
			listedOffers++
			if listedOffers > 1 {
				return false
			}
		}
	}
	return anyDefers
}

func (d *ToolSet) AddSource(toolset tools.ToolSet, deferAll bool, toolNames []string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	base := tools.ToolSetSourceIdentity(toolset)
	occurrence := 0
	for _, existing := range d.sources {
		if existing.base == base {
			occurrence++
		}
	}

	d.sources = append(d.sources, &deferredSource{
		id:       fmt.Sprintf("%s#%d", base, occurrence),
		base:     base,
		toolset:  toolset,
		deferAll: deferAll,
		tools:    toolNames,
	})
}

func (d *ToolSet) HasSources() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.sources) > 0
}

func (d *ToolSet) Instructions() string {
	return `## Deferred Tools

Use search_tool to discover additional tools by keyword (e.g., "remote", "read", "write"). Use add_tool to activate a discovered tool.`
}

type SearchToolArgs struct {
	Query string `json:"query" jsonschema:"Search query to find tools by name or description (case-insensitive)"`
}

type SearchToolResult struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type AddToolArgs struct {
	Name string `json:"name" jsonschema:"The name of the tool to activate"`
}

// discoveryBound returns how long a listing may wait on sources, and whether
// it is bounded at all. search_tool and add_tool, asked for by the model, wait
// as long as their context lets them, as an OAuth prompt may need; listings
// the runtime makes on its own are bounded.
func (d *ToolSet) discoveryBound(ctx context.Context, restoring bool) (time.Duration, bool) {
	d.mu.RLock()
	timeout := d.discoveryTimeout
	d.mu.RUnlock()
	if timeout <= 0 && tools.DiscoveryTimeout(ctx) <= 0 && !restoring {
		return 0, false
	}
	return boundedDiscoveryTimeout(ctx, timeout), true
}

func boundedDiscoveryTimeout(ctx context.Context, timeout time.Duration) time.Duration {
	if timeout <= 0 {
		timeout = defaultDiscoveryTimeout
	}
	if ctxTimeout := tools.DiscoveryTimeout(ctx); ctxTimeout > 0 && ctxTimeout < timeout {
		timeout = ctxTimeout
	}
	if deadline, ok := ctx.Deadline(); ok {
		rem := time.Until(deadline)
		if rem <= 0 {
			return 0
		}
		// Keep a thin margin under an outer deadline (e.g. listToolsWithTimeout)
		// so responsive sources finish before the outer list is aborted.
		if rem < timeout {
			if margin := rem * 4 / 5; margin > 0 {
				return margin
			}
			return rem
		}
	}
	return timeout
}

func sourceMatchesPending(source *deferredSource, pending map[string]string) bool {
	if pending == nil {
		return true
	}
	for name, sourceID := range pending {
		// A restore may bind to any source of its source's identity: see
		// restoreSourceLocked.
		if sourceID != "" && source.id != sourceID {
			if i := strings.LastIndex(sourceID, "#"); i < 0 || source.base != sourceID[:i] {
				continue
			}
		}
		if source.defers(name) {
			return true
		}
	}
	return false
}

// snapshotSources probes unlisted sources concurrently under a bounded
// deadline. When pendingFilter is non-nil, only sources matching a pending
// restore entry are queried, and not one backing off; otherwise every
// unlisted source is queried.
func (d *ToolSet) snapshotSources(ctx context.Context, pendingFilter map[string]string) {
	if ctx.Err() != nil {
		return
	}

	now := time.Now()
	d.mu.RLock()
	var targets []*deferredSource
	for _, source := range d.sources {
		if pendingFilter != nil && now.Before(source.retryAfter) {
			continue
		}
		if !source.listed && sourceMatchesPending(source, pendingFilter) {
			targets = append(targets, source)
		}
	}
	d.mu.RUnlock()

	if len(targets) == 0 {
		return
	}

	filteredTargets := targets[:0]
	for _, source := range targets {
		// Listing would wait until a start in progress ends.
		if startable, ok := tools.As[*tools.StartableToolSet](source.toolset); ok {
			if _, inFlight := startable.TryState(); inFlight {
				continue
			}
		}
		filteredTargets = append(filteredTargets, source)
	}
	targets = filteredTargets
	if len(targets) == 0 {
		return
	}

	probeCtx, cancel := ctx, context.CancelFunc(func() {})
	if timeout, bounded := d.discoveryBound(ctx, pendingFilter != nil); bounded {
		if timeout <= 0 {
			return
		}
		probeCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()

	var wg sync.WaitGroup
	for _, source := range targets {
		wg.Go(func() {
			defer d.backOffStalled(ctx, probeCtx, source)
			for retriedPromptless := false; ; {
				probe, listed, joined := d.startOrJoinProbe(probeCtx, source)
				if listed {
					return
				}
				select {
				case <-probe.done:
					if !joined || probeCtx.Err() != nil {
						return
					}
					cut := errors.Is(probe.err, context.Canceled) || errors.Is(probe.err, context.DeadlineExceeded)
					// A probe that could not prompt fails where this
					// caller's own, which can, may not.
					promptless := probe.err != nil && !probe.interactive && tools.InteractivePromptsAllowed(probeCtx)
					if cut {
						continue
					}
					if promptless && !retriedPromptless {
						retriedPromptless = true
						continue
					}
					return
				case <-probeCtx.Done():
					return
				}
			}
		})
	}
	wg.Wait()
}

// backOffStalled stops listings from waiting again on a source still unlisted
// when probeCtx ran out, so a stalled source costs one wait per backoff, not
// one per turn. A source that fails at once, as one starting does, is free to
// retry.
func (d *ToolSet) backOffStalled(ctx, probeCtx context.Context, source *deferredSource) {
	if ctx.Err() != nil || probeCtx.Err() == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !source.listed {
		source.retryAfter = time.Now().Add(restoreBackoff)
	}
}

func (d *ToolSet) startOrJoinProbe(probeCtx context.Context, source *deferredSource) (probe *sourceProbe, listed, joined bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if source.listed {
		return nil, true, false
	}
	if source.probing != nil {
		source.probing.joiners++
		return source.probing, false, true
	}

	probe = &sourceProbe{done: make(chan struct{}), interactive: tools.InteractivePromptsAllowed(probeCtx)}
	source.probing = probe
	go d.runSourceProbe(probeCtx, source, probe)
	return probe, false, false
}

func (d *ToolSet) runSourceProbe(probeCtx context.Context, source *deferredSource, probe *sourceProbe) {
	defer close(probe.done)

	var (
		snapshot []tools.Tool
		probeErr error
	)
	defer func() {
		d.finishSourceProbe(source, probe, snapshot, probeErr)
	}()

	allTools, err := source.toolset.Tools(probeCtx)
	if err != nil {
		probeErr = err
		slog.DebugContext(probeCtx, "Deferred source unavailable; skipping", "source", source.id, "error", err)
		return
	}

	for _, tool := range allTools {
		if source.defers(tool.Name) {
			snapshot = append(snapshot, tool)
		}
	}
}

func (d *ToolSet) finishSourceProbe(source *deferredSource, probe *sourceProbe, snapshot []tools.Tool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	probe.err = err
	if err == nil && !source.listed {
		source.snapshot = snapshot
		source.listed = true
		d.reconcilePendingAllLocked()
	}
	if source.probing == probe {
		source.probing = nil
	}
}

// deferredTools returns the deferred tools across all listed sources, first
// source winning on duplicate names. Activated tools are skipped unless
// includeActivated: search_tool offers only what add_tool can still activate,
// while the catalog covers every deferred tool regardless of activation.
func (d *ToolSet) deferredTools(ctx context.Context, includeActivated bool) map[string]tools.Tool {
	d.snapshotSources(ctx, nil)

	d.mu.RLock()
	defer d.mu.RUnlock()

	state := d.stateLocked(ctx)
	result := make(map[string]tools.Tool)
	for _, source := range d.sources {
		for _, tool := range source.snapshot {
			if !includeActivated && state != nil {
				if _, active := state.activatedTools[tool.Name]; active {
					continue
				}
			}
			if _, exists := result[tool.Name]; !exists {
				result[tool.Name] = tool
			}
		}
	}
	return result
}

// CatalogTools implements tools.Catalog: every deferred tool, handlers
// included and activated or not, sorted by name so requests stay byte-stable.
func (d *ToolSet) CatalogTools(ctx context.Context) ([]tools.Tool, error) {
	catalog := slices.Collect(maps.Values(d.deferredTools(ctx, true)))
	slices.SortFunc(catalog, func(a, b tools.Tool) int { return cmp.Compare(a.Name, b.Name) })
	return catalog, nil
}

func (d *ToolSet) handleSearchTool(ctx context.Context, args SearchToolArgs) (*tools.ToolCallResult, error) {
	queryRunes := []rune(strings.ToLower(strings.TrimSpace(args.Query)))

	deferredTools := d.deferredTools(ctx, false)

	type scoredDeferredTool struct {
		result SearchToolResult
		score  int
	}

	var matches []scoredDeferredTool
	for name, tool := range deferredTools {
		if len(queryRunes) == 0 {
			matches = append(matches, scoredDeferredTool{
				result: SearchToolResult{
					Name:        name,
					Description: tool.Description,
				},
				score: 0,
			})
			continue
		}

		score, matched := fuzzy.Score(name+" "+tool.Description, queryRunes)
		if matched {
			matches = append(matches, scoredDeferredTool{
				result: SearchToolResult{
					Name:        name,
					Description: tool.Description,
				},
				score: score,
			})
		}
	}

	slices.SortStableFunc(matches, func(a, b scoredDeferredTool) int {
		return cmp.Compare(b.score, a.score)
	})

	var results []SearchToolResult
	for _, match := range matches {
		results = append(results, match.result)
	}

	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		span.SetAttributes(
			attribute.String("cagent.tool.deferred.op", "search_tool"),
			attribute.String("cagent.tool.deferred.query", args.Query),
			attribute.Int("cagent.tool.deferred.match_count", len(results)),
			attribute.Int("cagent.tool.deferred.pool_size", len(deferredTools)),
		)
	}

	if len(results) == 0 {
		return tools.ResultError(fmt.Sprintf("No deferred tools found matching '%s'", args.Query)), nil
	}

	output, err := json.Marshal(results)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal results: %w", err)
	}

	return tools.ResultSuccess(fmt.Sprintf("Found %d deferred tool(s):\n%s", len(results), string(output))), nil
}

type addOutcome string

const (
	outcomeActivated     addOutcome = "activated"
	outcomeAlreadyActive addOutcome = "already_active"
	outcomeNotFound      addOutcome = "not_found"
)

func (d *ToolSet) ReleaseState(ctx context.Context) {
	scope := tools.StateScope(ctx)
	if scope == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.states, scope)
}

// CommitCallState marks activations performed during callID as committed so
// SnapshotState persists them alongside the call's recorded result.
func (d *ToolSet) CommitCallState(ctx context.Context, callID string) {
	if callID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	state := d.stateLocked(ctx)
	if state == nil || len(state.uncommittedCalls) == 0 {
		return
	}
	for name, callers := range state.uncommittedCalls {
		if _, ok := callers[callID]; !ok {
			continue
		}
		delete(state.uncommittedCalls, name)
		delete(state.pendingRestore, name)
		delete(state.sourceGroups, name)
		delete(state.direct, name)
		state.rev[name]++
	}
}

// DiscardCallState rolls back any uncommitted activations recorded for callID
// (for example when the call is cancelled before recording its result).
func (d *ToolSet) DiscardCallState(ctx context.Context, callID string) {
	if callID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	scope := tools.StateScope(ctx)
	state := d.states[scope]
	if state == nil || len(state.uncommittedCalls) == 0 {
		return
	}
	for name, callers := range state.uncommittedCalls {
		if _, ok := callers[callID]; !ok {
			continue
		}
		delete(callers, callID)
		if len(callers) == 0 {
			delete(state.uncommittedCalls, name)
			delete(state.activatedTools, name)
			delete(state.activatedBy, name)
			// The activation is gone, so is its provenance, unless a restore
			// the call took up still holds the name.
			if _, pending := state.pendingRestore[name]; !pending {
				delete(state.direct, name)
			}
		}
	}
	d.reconcilePendingLocked(state)
	if scope != "" && state.isEmpty() {
		delete(d.states, scope)
	}
}

func (d *ToolSet) handleAddTool(ctx context.Context, args AddToolArgs) (*tools.ToolCallResult, error) {
	d.snapshotSources(ctx, nil)

	// Decide and apply under one lock so concurrent add_tool calls for the
	// same name report consistently without allocating scope state on a lookup
	// miss, and the first recorded success commits the activation.
	callID := tools.StateCallID(ctx)
	d.mu.Lock()
	state := d.stateLocked(ctx)
	var (
		outcome addOutcome
		tool    tools.Tool
	)
	if state != nil {
		_, wasDirect := state.direct[args.Name]
		outcome, tool = d.activateFromLocked(state, args.Name, "")
		switch {
		case callID == "":
			if outcome != outcomeNotFound {
				delete(state.pendingRestore, args.Name)
				delete(state.sourceGroups, args.Name)
			}
			if outcome == outcomeAlreadyActive {
				delete(state.uncommittedCalls, args.Name)
			}
			if outcome == outcomeActivated || (outcome == outcomeAlreadyActive && (!wasDirect || tools.IsDirectActivation(ctx))) {
				state.rev[args.Name]++
			}
		case outcome == outcomeActivated || (outcome == outcomeAlreadyActive && len(state.uncommittedCalls[args.Name]) > 0):
			// A run's call keeps any pending restore until a call for this
			// name commits or a direct command takes ownership.
			state.addUncommittedCall(args.Name, callID)
		case outcome == outcomeAlreadyActive:
			delete(state.pendingRestore, args.Name)
			delete(state.sourceGroups, args.Name)
		}
	} else if sourceID, found, ok := d.findDeferredToolLocked(args.Name, ""); ok {
		state = d.ensureStateLocked(ctx)
		state.activatedTools[args.Name] = found
		state.activatedBy[args.Name] = sourceID
		state.addUncommittedCall(args.Name, callID)
		if callID == "" {
			state.rev[args.Name]++
		}
		outcome = outcomeActivated
		tool = found
	} else {
		outcome = outcomeNotFound
	}
	// A slash command owns what it activates, and what it finds already
	// active: confirming a run's in-flight activation commits it above.
	if state != nil && outcome != outcomeNotFound && tools.IsDirectActivation(ctx) {
		state.direct[args.Name] = struct{}{}
	}
	var activatedCount int
	if state != nil {
		activatedCount = len(state.activatedTools)
	}
	d.mu.Unlock()

	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		span.SetAttributes(
			attribute.String("cagent.tool.deferred.op", "add_tool"),
			attribute.String("cagent.tool.deferred.tool_name", args.Name),
			attribute.String("cagent.tool.deferred.outcome", string(outcome)),
			attribute.Int("cagent.tool.deferred.activated_count", activatedCount),
		)
	}

	switch outcome {
	case outcomeAlreadyActive:
		return tools.ResultSuccess(fmt.Sprintf("Tool '%s' is already active", args.Name)), nil
	case outcomeActivated:
		return tools.ResultSuccess(fmt.Sprintf("Tool '%s' has been activated and is now available for use.\n\nDescription: %s", args.Name, tool.Description)), nil
	default:
		return tools.ResultError(fmt.Sprintf("Tool '%s' not found.", args.Name)), nil
	}
}

// activateFromLocked activates name from the specified source (or the first
// listed source that defers it when requiredSourceID is empty).
// d.mu must be held for writing.
func (d *ToolSet) activateFromLocked(state *activationState, name, requiredSourceID string) (addOutcome, tools.Tool) {
	if tool, active := state.activatedTools[name]; active {
		return outcomeAlreadyActive, tool
	}
	if sourceID, tool, ok := d.findDeferredToolLocked(name, requiredSourceID); ok {
		state.activatedTools[name] = tool
		state.activatedBy[name] = sourceID
		return outcomeActivated, tool
	}
	return outcomeNotFound, tools.Tool{}
}

func (d *ToolSet) findDeferredToolLocked(name, requiredSourceID string) (string, tools.Tool, bool) {
	for _, source := range d.sources {
		if !source.listed {
			continue
		}
		if requiredSourceID != "" && source.id != requiredSourceID {
			continue
		}
		for _, tool := range source.snapshot {
			if tool.Name == name {
				return source.id, tool, true
			}
		}
	}
	return "", tools.Tool{}, false
}

func (d *ToolSet) Tools(ctx context.Context) ([]tools.Tool, error) {
	if pending := d.pendingRestoreCopy(ctx); len(pending) > 0 {
		d.snapshotSources(ctx, pending)
	}

	d.mu.RLock()
	defer d.mu.RUnlock()

	result := []tools.Tool{
		{
			Name:         ToolNameSearchTool,
			Category:     "deferred",
			Description:  "Search for available deferred tools by name or description. Use this to discover tools that can be activated.",
			Parameters:   tools.MustSchemaFor[SearchToolArgs](),
			OutputSchema: tools.MustSchemaFor[string](),
			Handler:      tools.NewHandler(d.handleSearchTool),
			Annotations: tools.ToolAnnotations{
				Title:        "Search Tool",
				ReadOnlyHint: true,
			},
		},
		{
			Name:         ToolNameAddTool,
			Category:     "deferred",
			Description:  "Activate a deferred tool by name, making it available for use. Use search_tool first to find available tools.",
			Parameters:   tools.MustSchemaFor[AddToolArgs](),
			OutputSchema: tools.MustSchemaFor[string](),
			Handler:      tools.NewHandler(d.handleAddTool),
			Annotations: tools.ToolAnnotations{
				Title:        "Add Tool",
				ReadOnlyHint: true,
			},
		},
	}

	if state := d.stateLocked(ctx); state != nil && len(state.activatedTools) > 0 {
		names := slices.Sorted(maps.Keys(state.activatedTools))
		for _, name := range names {
			result = append(result, state.activatedTools[name])
		}
	}

	return result, nil
}
