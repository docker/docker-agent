package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider/providerutil"
	"github.com/docker/docker-agent/pkg/session"
)

type budgetLimit string

const (
	budgetLimitCost   budgetLimit = "max_cost"
	budgetLimitTokens budgetLimit = "max_tokens"
	budgetLimitTime   budgetLimit = "max_time"
)

type budgetTracker struct {
	maxCost   float64
	maxTokens int64
	maxTime   time.Duration
	mu        sync.Mutex
	cost      float64
	tokens    int64
	active    time.Duration
	unpriced  bool
	perAgent  map[string]*agentSpend
	warned    uint8 // three configured limits, indexed below
}

type agentSpend struct {
	cost   float64
	tokens int64
	active time.Duration
}

func newBudgetTracker(cfg *latest.BudgetConfig) *budgetTracker {
	if cfg.IsZero() {
		return nil
	}
	return &budgetTracker{
		maxCost:   cfg.MaxCost,
		maxTokens: cfg.MaxTokens,
		maxTime:   cfg.MaxTime.Duration,
		perAgent:  make(map[string]*agentSpend),
	}
}

func (b *budgetTracker) record(agentName string, usage *chat.Usage, cost *float64, active time.Duration) {
	b.recordSpend(agentName, usage, cost, active, false)
}

func (b *budgetTracker) recordSpend(agentName string, usage *chat.Usage, cost *float64, active time.Duration, unknown bool) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	var addTokens int64
	if usage != nil {
		for _, tokens := range []int64{usage.InputTokens, usage.CachedInputTokens, usage.CacheWriteTokens, usage.OutputTokens} {
			addTokens = addBudgetTokens(addTokens, tokens)
		}
		b.tokens = addBudgetTokens(b.tokens, addTokens)
	}
	var addCost float64
	switch {
	case cost != nil:
		addCost = *cost
		if math.IsInf(b.cost+addCost, 1) {
			b.unpriced = true
		}
		b.cost = min(math.MaxFloat64, b.cost+addCost)
	case usage != nil || unknown:
		b.unpriced = true
	}

	if active > 0 {
		b.active += active
	}

	spend := b.perAgent[agentName]
	if spend == nil {
		spend = &agentSpend{}
		b.perAgent[agentName] = spend
	}
	spend.cost = min(math.MaxFloat64, spend.cost+addCost)
	spend.tokens = addBudgetTokens(spend.tokens, addTokens)
	if active > 0 {
		spend.active += active
	}
}

// Saturate consumption counters so overflow cannot turn spend into credit.
func addBudgetTokens(total, tokens int64) int64 {
	if tokens <= 0 {
		return total
	}
	if total > math.MaxInt64-tokens {
		return math.MaxInt64
	}
	return total + tokens
}

type budgetSnapshot struct {
	Cost      float64
	MaxCost   float64
	Tokens    int64
	MaxTokens int64
	Elapsed   time.Duration
	MaxTime   time.Duration
	Unpriced  bool
	PerAgent  []agentBudgetSpend
}

type agentBudgetSpend struct {
	AgentName string
	Cost      float64
	Tokens    int64
	Active    time.Duration
}

func (b *budgetTracker) snapshot() budgetSnapshot {
	if b == nil {
		return budgetSnapshot{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return budgetSnapshot{
		Cost:      b.cost,
		MaxCost:   b.maxCost,
		Tokens:    b.tokens,
		MaxTokens: b.maxTokens,
		Elapsed:   b.active,
		MaxTime:   b.maxTime,
		Unpriced:  b.unpriced,
		PerAgent:  b.perAgentSpendLocked(),
	}
}

func (b *budgetTracker) perAgentSpendLocked() []agentBudgetSpend {
	if len(b.perAgent) == 0 {
		return nil
	}
	out := make([]agentBudgetSpend, 0, len(b.perAgent))
	for name, s := range b.perAgent {
		out = append(out, agentBudgetSpend{
			AgentName: name,
			Cost:      s.cost,
			Tokens:    s.tokens,
			Active:    s.active,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Cost != out[j].Cost {
			return out[i].Cost > out[j].Cost
		}
		if out[i].Tokens != out[j].Tokens {
			return out[i].Tokens > out[j].Tokens
		}
		return out[i].AgentName < out[j].AgentName
	})
	return out
}

type budgetBreach struct {
	Budget string
	Limit  budgetLimit
	Used   string
	Max    string
}

func (br budgetBreach) Message() string {
	return fmt.Sprintf(
		"Execution stopped after reaching the configured %s limit (used %s of %s).",
		br.configPath(), br.Used, br.Max,
	)
}

func (br budgetBreach) configPath() string {
	return budgetConfigPath(br.Budget, br.Limit)
}

func budgetConfigPath(name string, limit budgetLimit) string {
	if name == "" || name == runBudgetName {
		return "budget." + string(limit)
	}
	return "budgets." + name + "." + string(limit)
}

func (b *budgetTracker) exceeded() *budgetBreach {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.maxCost > 0 && b.cost >= b.maxCost {
		return &budgetBreach{
			Limit: budgetLimitCost,
			Used:  formatUSD(b.cost),
			Max:   formatUSD(b.maxCost),
		}
	}
	if b.maxTokens > 0 && b.tokens >= b.maxTokens {
		return &budgetBreach{
			Limit: budgetLimitTokens,
			Used:  fmt.Sprintf("%d tokens", b.tokens),
			Max:   fmt.Sprintf("%d tokens", b.maxTokens),
		}
	}
	if b.maxTime > 0 && b.active >= b.maxTime {
		return &budgetBreach{
			Limit: budgetLimitTime,
			Used:  b.active.Round(time.Second).String(),
			Max:   b.maxTime.String(),
		}
	}
	return nil
}

const (
	budgetWarningRemainingDivisor = 5
	budgetWarningPercent          = 100 - 100/budgetWarningRemainingDivisor
)

func budgetCostWarningThreshold(maxCost float64) float64 {
	threshold := maxCost - maxCost/budgetWarningRemainingDivisor
	// A decimal 80% spend can round one float64 step below the computed
	// threshold. Allow that step for normal values, without expanding
	// the tolerance into the large relative gaps between subnormals.
	if threshold >= math.SmallestNonzeroFloat64*(1<<52) {
		return math.Nextafter(threshold, 0)
	}
	return threshold
}

func (b *budgetTracker) takeWarningLimits() []budgetLimit {
	b.mu.Lock()
	defer b.mu.Unlock()

	// limit - limit/5 rounds 80% up to the next whole token or nanosecond.
	var limits []budgetLimit
	for i, candidate := range []struct {
		limit budgetLimit
		near  bool
	}{
		{budgetLimitCost, b.maxCost > 0 && b.cost >= budgetCostWarningThreshold(b.maxCost) && b.cost < b.maxCost},
		{budgetLimitTokens, b.maxTokens > 0 && b.tokens >= b.maxTokens-b.maxTokens/budgetWarningRemainingDivisor && b.tokens < b.maxTokens},
		{budgetLimitTime, b.maxTime > 0 && b.active >= b.maxTime-b.maxTime/budgetWarningRemainingDivisor && b.active < b.maxTime},
	} {
		bit := uint8(1 << i)
		if !candidate.near || b.warned&bit != 0 {
			continue
		}
		b.warned |= bit
		limits = append(limits, candidate.limit)
	}
	return limits
}

func (b *budgetTracker) unpricedSpend() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.unpriced && b.maxCost > 0
}

func formatUSD(v float64) string {
	if v < 0 {
		return "-" + formatUSD(-v)
	}
	if v < 0.0001 {
		return "$0.00"
	}
	if v < 0.01 {
		return fmt.Sprintf("$%.4f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}

const runBudgetName = "run"

type budgetWarningOps struct {
	newSet     func(*latest.BudgetConfig, map[string]latest.BudgetConfig, map[string][]string) *budgetSet
	enforce    func(*LocalRuntime, context.Context, *session.Session, *agent.Agent, EventSink) iterationDecision
	record     func(*LocalRuntime, *session.Session, *agent.Agent, *chat.Usage, *float64, time.Duration, EventSink, bool)
	emit       func(*LocalRuntime, *budgetSet, context.Context, *session.Session, *agent.Agent, EventSink) bool
	flush      func(*LocalRuntime, *budgetSet, context.Context, string, EventSink, bool)
	context    func(*LocalRuntime, context.Context, *session.Session, warningContextMode) (context.Context, bool)
	hint       func(context.Context) context.Context
	compaction func(*LocalRuntime, *compactionBudget)
}

func configuredBudgetWarnings() *budgetWarningOps {
	return &budgetWarningOps{newSet: newBudgetSet, enforce: enforceConfiguredBudget, record: recordConfiguredBudgetSpend, emit: emitConfiguredBudgetWarnings, flush: flushConfiguredBudgetWarnings, context: configuredWarningContext, hint: providerutil.WithBudgetWarning, compaction: configuredCompactionBudgetWarnings}
}

func configuredCompactionBudgetWarnings(r *LocalRuntime, c *compactionBudget) {
	c.prepareChild = func() (Opt, func(parent *session.Session, a *agent.Agent, events EventSink)) {
		r.ensureBudget()
		budget := r.currentBudget()
		warnUnpriced := !budget.unpricedSpend()
		shareBudget := func(child *LocalRuntime) {
			withSharedBudget(budget)(child)
			if budget != nil {
				// A synchronous summary has its own runtime, but its POST stream belongs to the caller.
				child.delegation.setRetainedPOSTBudgetWarningHandler(r.root().delegation.handoffPOSTBudgetWarning)
			}
		}
		return shareBudget, func(parent *session.Session, a *agent.Agent, events EventSink) {
			if budget == nil {
				return
			}
			if warnUnpriced && budget.unpricedSpend() {
				events.Emit(Warning(unpricedSpendWarning, a.Name()))
			}
			events.Emit(BudgetUsage(parent.ID, a.Name(), budget.snapshot()))
		}
	}
	c.checkExceeded = func(a *agent.Agent, events EventSink) error {
		r.ensureBudget()
		if breach := r.currentBudget().exceededFor(a.Name()); breach != nil {
			events.Emit(Warning(fmt.Sprintf("Compaction skipped: %s limit reached (used %s of %s).", breach.configPath(), breach.Used, breach.Max), a.Name()))
			return errCompactionBudgetExceeded
		}
		return nil
	}
	c.recordNative = r.recordBudget
	c.warningContext = r.warningRunContext
	c.emitWarnings = r.emitBudgetWarnings
	c.flushOwnerWarnings = r.flushOwnerBudgetWarnings
}

type budgetSet struct {
	warnings     *budgetWarningOps
	trackers     map[string]*budgetTracker
	agentBudgets map[string][]string
	order        []string

	warningMu            sync.Mutex
	localWarningDelivery chan struct{}   // Serialize local/App queue handoff.
	postWarningDelivery  chan struct{}   // A POST never waits for the App/GET callback.
	pendingWarnings      []*WarningEvent // per-owner filtering; at most three claims per tracker
}

func (s *budgetSet) budgetsFor(agentName string) []namedTracker {
	if s == nil {
		return nil
	}
	names := s.agentBudgets[agentName]
	if len(names) == 0 {
		if t := s.trackers[runBudgetName]; t != nil {
			return []namedTracker{{Name: runBudgetName, Tracker: t}}
		}
		return nil
	}
	out := make([]namedTracker, 0, len(names))
	for _, n := range names {
		if t := s.trackers[n]; t != nil {
			out = append(out, namedTracker{Name: n, Tracker: t})
		}
	}
	return out
}

func (s *budgetSet) all() []namedTracker {
	if s == nil {
		return nil
	}
	out := make([]namedTracker, 0, len(s.order))
	for _, n := range s.order {
		if t := s.trackers[n]; t != nil {
			out = append(out, namedTracker{Name: n, Tracker: t})
		}
	}
	return out
}

type namedTracker struct {
	Name    string
	Tracker *budgetTracker
}

func newBudgetSet(runBudget *latest.BudgetConfig, named map[string]latest.BudgetConfig, agentBudgets map[string][]string) *budgetSet {
	s := &budgetSet{
		trackers:             make(map[string]*budgetTracker),
		agentBudgets:         make(map[string][]string, len(agentBudgets)),
		localWarningDelivery: make(chan struct{}, 1),
		postWarningDelivery:  make(chan struct{}, 1),
	}
	if t := newBudgetTracker(runBudget); t != nil {
		s.trackers[runBudgetName] = t
		s.order = append(s.order, runBudgetName)
	}

	referenced := make(map[string]bool)
	for _, names := range agentBudgets {
		for _, n := range names {
			referenced[n] = true
		}
	}
	namedOrder := make([]string, 0, len(referenced))
	for n := range referenced {
		cfg, ok := named[n]
		if !ok {
			continue
		}
		if t := newBudgetTracker(&cfg); t != nil {
			s.trackers[n] = t
			namedOrder = append(namedOrder, n)
		}
	}
	sort.Strings(namedOrder)
	s.order = append(s.order, namedOrder...)

	for agentName, names := range agentBudgets {
		list := make([]string, 0, len(names)+1)
		if _, ok := s.trackers[runBudgetName]; ok {
			list = append(list, runBudgetName)
		}
		for _, n := range names {
			if _, ok := s.trackers[n]; ok {
				list = append(list, n)
			}
		}
		s.agentBudgets[agentName] = list
	}

	if len(s.trackers) == 0 {
		return nil
	}
	return s
}

func withSharedBudget(budget *budgetSet) Opt {
	return func(r *LocalRuntime) {
		r.budget = budget
		r.budgetWarnings = nil
		if budget != nil {
			r.budgetWarnings = budget.warnings
		}
		r.budgetStarted = true
	}
}

func (r *LocalRuntime) ensureBudget() {
	r.budgetMu.Lock()
	defer r.budgetMu.Unlock()
	if r.budgetStarted {
		return
	}
	r.budgetStarted = true
	// A runtime that never enabled a budget must not allocate trackers or queues.
	if r.budgetWarnings == nil {
		return
	}
	r.budget = r.budgetWarnings.newSet(r.budgetCfg, r.budgetsCfg, r.agentBudgets)
	if r.budget != nil {
		r.budget.warnings = r.budgetWarnings
	}
}

func (r *LocalRuntime) currentBudget() *budgetSet {
	r.budgetMu.Lock()
	defer r.budgetMu.Unlock()
	return r.budget
}

func (r *LocalRuntime) enforceBudget(
	ctx context.Context,
	sess *session.Session,
	a *agent.Agent,
	events EventSink,
) iterationDecision {
	if r.budgetWarnings == nil {
		return iterationContinue
	}
	return r.budgetWarnings.enforce(r, ctx, sess, a, events)
}

func enforceConfiguredBudget(r *LocalRuntime, ctx context.Context, sess *session.Session, a *agent.Agent, events EventSink) iterationDecision {
	breach := r.currentBudget().exceededFor(a.Name())
	// A detached warning may be published concurrently with the spend that
	// crosses the limit. Flush after observing a breach, before emitting it.
	r.flushPendingBudgetWarnings(ctx, sess, events)
	if breach == nil {
		return iterationContinue
	}

	slog.InfoContext(ctx, "Run budget exceeded",
		"agent", a.Name(),
		"session_id", sess.ID,
		"budget", breach.Budget,
		"limit", string(breach.Limit),
		"used", breach.Used,
		"max", breach.Max,
	)

	// Build the stop message first so the budget_exceeded event and the
	// session share one canonical message: message_added is not serialized,
	// so the event's stop_message is what JSON consumers rebuild it from.
	stopMsg := &chat.Message{
		Role:      chat.MessageRoleAssistant,
		Content:   breach.Message(),
		CreatedAt: r.now().Format(time.RFC3339),
	}

	events.Emit(BudgetExceeded(sess.ID, a.Name(), *breach, stopMsg))
	r.hooks.notifyBudgetExceeded(ctx, a, sess.ID, breach.Message())

	r.addAgentMessage(ctx, sess, a, nil, stopMsg, events)

	return iterationStop
}

func (s *budgetSet) exceededFor(agentName string) *budgetBreach {
	for _, nt := range s.budgetsFor(agentName) {
		if br := nt.Tracker.exceeded(); br != nil {
			br.Budget = nt.Name
			return br
		}
	}
	return nil
}

// backgroundBudgetOwner identifies the foreground session even inside a detached
// child's own compaction runtime or nested delegation.
type backgroundBudgetOwner struct {
	runtime    *LocalRuntime
	sessionID  string
	compaction bool
}

// forwardedBudgetOwner marks a foreground sub-stream whose warning is owned
// by the outer stream. A marker wakes the forwarding loop; the pending copy
// is the only notification that may be delivered to the user.
type forwardedBudgetOwner struct {
	sessionID      string
	eventSessionID string // A compaction summary is reported on its parent.
}

// A single immutable warning context carries ownership and transport selection.
type budgetWarningContext struct {
	background     backgroundBudgetOwner
	forwarded      forwardedBudgetOwner
	route          budgetWarningRoute
	auxiliary, app bool
}

type budgetWarningContextKey struct{}

func warningContext(ctx context.Context) budgetWarningContext {
	state, _ := ctx.Value(budgetWarningContextKey{}).(budgetWarningContext)
	return state
}

func withWarningContext(ctx context.Context, state budgetWarningContext) context.Context {
	return context.WithValue(ctx, budgetWarningContextKey{}, state)
}

type warningContextMode uint8

const (
	warningForward warningContextMode = iota
	warningBackground
	warningCompaction
	warningCompactionBackground
	warningAuxiliary
)

// Only budget-configured streams need the ownership context.
func (r *LocalRuntime) warningRunContext(ctx context.Context, parent *session.Session, mode warningContextMode) (context.Context, bool) {
	if r.budgetWarnings != nil {
		return r.budgetWarnings.context(r, ctx, parent, mode)
	}
	return ctx, false
}

func configuredWarningContext(r *LocalRuntime, ctx context.Context, parent *session.Session, mode warningContextMode) (context.Context, bool) {
	state := warningContext(ctx)
	var forward bool
	switch mode {
	case warningForward:
		forward = state.background.runtime == nil && state.forwarded.sessionID == ""
		if !forward {
			return ctx, false
		}
		state.forwarded = forwardedBudgetOwner{sessionID: parent.Root().ID}
	case warningBackground:
		state.background = backgroundBudgetOwner{runtime: r.root(), sessionID: parent.Root().ID}
	case warningCompaction:
		forward = state.forwarded.sessionID != "" || state.auxiliary
		if state.background.runtime != nil {
			return ctx, forward
		}
		state.forwarded = forwardedBudgetOwner{sessionID: parent.Root().ID, eventSessionID: parent.ID}
	case warningCompactionBackground:
		if state.background.runtime != nil {
			return ctx, false
		}
		state.background = backgroundBudgetOwner{runtime: r.root(), sessionID: parent.Root().ID, compaction: true}
	case warningAuxiliary:
		state.auxiliary = true
	}
	return withWarningContext(ctx, state), forward
}

// emitBudgetWarnings reports newly crossed warning thresholds before a model turn.
func (r *LocalRuntime) emitBudgetWarnings(ctx context.Context, sess *session.Session, a *agent.Agent, events EventSink) bool {
	budget := r.currentBudget()
	if budget == nil || budget.warnings == nil {
		return false
	}
	return budget.warnings.emit(r, budget, ctx, sess, a, events)
}

// The implementation is selected only by a configured budget. No-budget
// callers do not need to link or execute warning delivery machinery.
func emitConfiguredBudgetWarnings(r *LocalRuntime, budget *budgetSet, ctx context.Context, sess *session.Session, a *agent.Agent, events EventSink) bool {
	state := warningContext(ctx)
	owner, deferred := state.background, state.background.runtime != nil
	forwarded, forwarding := state.forwarded, state.forwarded.sessionID != ""
	rootID, eventSessionID := sess.Root().ID, sess.ID
	auxiliary := state.auxiliary && !deferred
	route := state.route
	api := route == budgetWarningRoutePOST
	mirrored := route == budgetWarningRouteRecall
	switch {
	case deferred:
		rootID, eventSessionID = owner.sessionID, owner.sessionID
		if !owner.compaction {
			_, mirror := owner.runtime.delegation.budgetWarningDelivery()
			mirrored = mirrored || mirror
		}
	case forwarding:
		rootID = forwarded.sessionID
		if forwarded.eventSessionID != "" {
			eventSessionID = forwarded.eventSessionID
		}
	}

	// Publish every threshold claim to the owning stream before the caller
	// may spend more, including parallel foreground transfers and summaries.
	budget.warningMu.Lock()
	var warnings []*WarningEvent
	for _, nt := range budget.budgetsFor(a.Name()) {
		for _, limit := range nt.Tracker.takeWarningLimits() {
			message := fmt.Sprintf("Approaching the configured %s limit (at least %d%% used).", budgetConfigPath(nt.Name, limit), budgetWarningPercent)
			warning := WarningForSession(eventSessionID, message, a.Name()).(*WarningEvent)
			warning.budgetWarning = true
			warning.budgetOwnerID = rootID
			warnings = append(warnings, claimRoutedBudgetWarning(r, budget, warning, route, owner, deferred, auxiliary, mirrored))
		}
	}
	budget.warningMu.Unlock()

	switch {
	case deferred:
		if !owner.compaction {
			// Re-read after publishing. A callback installed concurrently
			// either sees the pending local copy on registration or this
			// delivery sees the newly installed handler.
			handler, _ := owner.runtime.delegation.budgetWarningDelivery()
			budget.deliverLocalWarnings(ctx, warnings, handler)
		}
	case auxiliary:
		// Manual live compaction's requester is not the owner stream.
		// Only an independent POST feed needs a second disambiguated copy.
		if api {
			for _, warning := range warnings {
				events.Emit(warning)
			}
		}
	case forwarding:
		for _, warning := range warnings {
			// Wake the owning forwarding loop; only the queued copy is
			// consumed. Dropping this marker does not lose the warning.
			events.Emit(warning)
		}
	default:
		r.flushOwnerBudgetWarnings(ctx, rootID, events)
	}
	return len(warnings) != 0
}

func claimRoutedBudgetWarning(r *LocalRuntime, budget *budgetSet, warning *WarningEvent, route budgetWarningRoute, owner backgroundBudgetOwner, deferred, auxiliary, mirrored bool) *WarningEvent {
	api, direct := route == budgetWarningRoutePOST, route == budgetWarningRouteDirect
	warning.appRoles = new(atomic.Uint32)
	switch {
	case direct:
		warning.feed = budgetWarningDirect
	case deferred && !owner.compaction && !api:
		warning.feed = budgetWarningDetached
	case api:
		warning.feed = budgetWarningPOST
	}
	if mirrored || (auxiliary && api) {
		warning.BudgetWarningID = uuid.NewV4().String()
	}
	if mirrored {
		// Claim both independent deliveries before spending. POST
		// can hand off its copy while the App/GET callback is stalled.
		local := *warning
		local.feed = budgetWarningRecallLocal
		if deferred && !owner.compaction {
			local.feed = budgetWarningDetachedLocal
		}
		warning.feed = budgetWarningPOST
		if direct {
			warning.feed = budgetWarningDirect
		}
		postOwner := r.root()
		if deferred {
			postOwner = owner.runtime
		}
		if !postOwner.delegation.handoffPOSTBudgetWarning(warning) {
			budget.pendingWarnings = append(budget.pendingWarnings, warning)
		}
		budget.pendingWarnings = append(budget.pendingWarnings, &local)
		return &local
	} else {
		// A child of a managed run owes that stream its notification
		// even without a GET/App subscription. Do not create a second
		// local mirror.
		postOwner := r.root()
		if deferred {
			postOwner = owner.runtime
		}
		handedOff := (api || direct) && postOwner.delegation.handoffPOSTBudgetWarning(warning)
		if !handedOff {
			budget.pendingWarnings = append(budget.pendingWarnings, warning)
		}
		return warning
	}
}

// deliverLocalWarnings hands off only the local/App notification. It shares
// the local stream's ordering permit, not the POST delivery permit.
func (s *budgetSet) deliverLocalWarnings(ctx context.Context, warnings []*WarningEvent, handler func(context.Context, *WarningEvent) bool) {
	if handler == nil || len(warnings) == 0 {
		return
	}
	s.localWarningDelivery <- struct{}{}
	defer func() { <-s.localWarningDelivery }()
	for _, warning := range warnings {
		s.warningMu.Lock()
		pending := warning.localCallbackEligible() && slices.Contains(s.pendingWarnings, warning) && warning.localReservation == nil
		// The route marker can be set by an App-owned foreground flush.
		// Snapshot the notification while holding the same lock.
		delivery := *warning
		s.warningMu.Unlock()
		if !pending {
			continue
		}
		// Only the App elects deferred acknowledgement. Existing immediate
		// callback sinks retain the original boolean handoff contract.
		receipt := &localBudgetWarningReceipt{warning: warning}
		receipt.budget.Store(s)
		delivery.localBudgetReceipt = receipt
		if handler(ctx, &delivery) {
			s.warningMu.Lock()
			if !receipt.claimed {
				s.takePendingWarningLocked(warning)
				receipt.budget.Store(nil)
			}
			s.warningMu.Unlock()
		} else {
			receipt.finish(false)
		}
	}
}

// A local receipt never waits for the App consumer. It reserves a pending
// detached warning until the App acknowledges a leaf delivery or releases it.
type localBudgetWarningReceipt struct {
	budget  atomic.Pointer[budgetSet]
	warning *WarningEvent
	claimed bool // protected by budget.warningMu, remains true after release
}

func (r *localBudgetWarningReceipt) reserve() bool {
	s := r.budget.Load()
	if s == nil {
		return false
	}
	s.warningMu.Lock()
	defer s.warningMu.Unlock()
	if r.budget.Load() != s || r.claimed || !slices.Contains(s.pendingWarnings, r.warning) || r.warning.localReservation != nil {
		return false
	}
	r.warning.localReservation = r
	r.claimed = true
	return true
}

func (r *localBudgetWarningReceipt) finish(delivered bool) {
	s := r.budget.Load()
	if s == nil {
		return
	}
	s.warningMu.Lock()
	defer s.warningMu.Unlock()
	r.budget.Store(nil)
	if r.warning.localReservation != r {
		return
	}
	r.warning.localReservation = nil
	if delivered {
		s.takePendingWarningLocked(r.warning)
	}
}

func (s *budgetSet) takePendingWarningLocked(warning *WarningEvent) {
	if index := slices.Index(s.pendingWarnings, warning); index >= 0 {
		s.pendingWarnings = slices.Delete(s.pendingWarnings, index, index+1)
	}
}

// WithAppBudgetWarnings marks a local run whose user-facing stream is the
// App's event bus. It does not select or reset a managed POST/direct route.
func WithAppBudgetWarnings(ctx context.Context) context.Context {
	state := warningContext(ctx)
	state.app = true
	return withWarningContext(ctx, state)
}

type budgetWarningRoute uint8

const (
	budgetWarningRouteLocal budgetWarningRoute = iota
	budgetWarningRoutePOST
	budgetWarningRouteRecall
	budgetWarningRouteDirect
)

// Start a new owning stream, not a continuation of the child which requested
// it. Context cancellation, tracing and other values remain untouched.
func withBudgetWarningRoute(ctx context.Context, route budgetWarningRoute) context.Context {
	state := warningContext(ctx)
	state.background = backgroundBudgetOwner{}
	state.forwarded = forwardedBudgetOwner{}
	state.auxiliary = false
	state.route = route
	return withWarningContext(ctx, state)
}

// WithBudgetWarningMirrors starts an owning HTTP POST stream.
func WithBudgetWarningMirrors(ctx context.Context) context.Context {
	return withBudgetWarningRoute(ctx, budgetWarningRoutePOST)
}

// WithDirectBudgetWarnings starts an in-process managed stream, distinct
// from the App's local feed. It cannot consume a prior owed POST delivery.
func WithDirectBudgetWarnings(ctx context.Context) context.Context {
	return withBudgetWarningRoute(ctx, budgetWarningRouteDirect)
}

// WithRecallBudgetWarnings starts an automatic GET/local run, retaining its
// independent warning for the next POST. The recalled run may have originated
// inside a detached worker from a previous POST.
func WithRecallBudgetWarnings(ctx context.Context) context.Context {
	return withBudgetWarningRoute(ctx, budgetWarningRouteRecall)
}

func (r *LocalRuntime) flushPendingBudgetWarnings(ctx context.Context, sess *session.Session, events EventSink) {
	if sess.IsSubSession() || r.delegation.isBackground() {
		return
	}
	budget := r.currentBudget()
	if budget != nil && budget.warnings != nil {
		budget.warnings.flush(r, budget, ctx, sess.ID, events, true)
	}
}

// TakePOSTBudgetWarnings transfers undelivered managed copies eligible for a
// POST (direct-origin copies remain eligible for native delivery). Call after
// draining the runtime stream, before releasing the run's ownership. The
// independent local/GET copies stay with the runtime.
func (r *LocalRuntime) TakePOSTBudgetWarnings(sessionID string) []*WarningEvent {
	budget := r.currentBudget()
	if budget == nil {
		return nil
	}
	budget.warningMu.Lock()
	defer budget.warningMu.Unlock()
	var warnings []*WarningEvent
	budget.pendingWarnings = slices.DeleteFunc(budget.pendingWarnings, func(warning *WarningEvent) bool {
		if warning.BudgetWarningOwner() != sessionID || (warning.feed != budgetWarningPOST && warning.feed != budgetWarningDirect) {
			return false
		}
		warnings = append(warnings, warning)
		return true
	})
	return warnings
}

// flushAppBudgetWarnings is installed by the App route; a portable stream
// never owns a UI receipt.
func flushAppBudgetWarnings(r *LocalRuntime, ctx context.Context, budget *budgetSet, sessionID string) bool {
	if handler, _ := r.delegation.budgetWarningDelivery(); handler != nil {
		budget.warningMu.Lock()
		var local []*WarningEvent
		for _, warning := range budget.pendingWarnings {
			if warning.BudgetWarningOwner() == sessionID && (warning.feed == budgetWarningAny || warning.feed == budgetWarningDetached || warning.IsBudgetWarningLocalCopy()) {
				warning.appDelivery = true
				local = append(local, warning)
			}
		}
		budget.warningMu.Unlock()
		// The App has an explicit leaf receipt. Consuming the warning
		// on a RunStream channel write would bypass retirement handling.
		budget.deliverLocalWarnings(ctx, local, handler)
		return true
	}
	return false
}

func (r *LocalRuntime) flushOwnerBudgetWarnings(ctx context.Context, sessionID string, events EventSink) {
	budget := r.currentBudget()
	if budget != nil && budget.warnings != nil {
		budget.warnings.flush(r, budget, ctx, sessionID, events, false)
	}
}

func flushConfiguredBudgetWarnings(r *LocalRuntime, budget *budgetSet, ctx context.Context, sessionID string, events EventSink, rootOnly bool) {
	state := warningContext(ctx)
	if state.background.runtime != nil || (rootOnly && state.forwarded.sessionID != "") {
		return
	}
	route := state.route
	api := route == budgetWarningRoutePOST
	direct := route == budgetWarningRouteDirect
	if state.app && !api && !direct && flushAppBudgetWarnings(r, ctx, budget, sessionID) {
		return
	}
	permit := budget.localWarningDelivery
	if api || direct {
		permit = budget.postWarningDelivery
	}
	permit <- struct{}{}
	defer func() { <-permit }()
	budget.warningMu.Lock()
	var pending []*WarningEvent
	budget.pendingWarnings = slices.DeleteFunc(budget.pendingWarnings, func(warning *WarningEvent) bool {
		if warning.BudgetWarningOwner() != sessionID || warning.localReservation != nil {
			return false
		}
		if warning.feed == budgetWarningAny || warning.feed == budgetWarningDetached ||
			(api && warning.feed == budgetWarningPOST) ||
			((api || direct) && warning.feed == budgetWarningDirect) ||
			(!api && !direct && warning.IsBudgetWarningLocalCopy()) {
			pending = append(pending, warning)
			return true
		}
		return false
	})
	budget.warningMu.Unlock()
	for i, warning := range pending {
		if !emitAccepted(events, warning) {
			// The recipient has not taken ownership. Restore this warning
			// and the unsent suffix ahead of concurrent background claims.
			budget.warningMu.Lock()
			budget.pendingWarnings = append(pending[i:], budget.pendingWarnings...)
			budget.warningMu.Unlock()
			return
		}
	}
}

const unpricedSpendWarning = "This run has a max_cost limit, but some model or evaluator spend is unknown and the runtime cannot price it, " +
	"so that spend does not count against the limit. Set a model- or evaluator-level `cost:` block when rates are missing; requests without usage cannot be priced."

func (r *LocalRuntime) recordBudget(sess *session.Session, a *agent.Agent, usage *chat.Usage, cost *float64, active time.Duration, events EventSink) {
	r.recordBudgetSpend(sess, a, usage, cost, active, events, false)
}

func budgetUsage(usage *chat.Usage, attempts []chat.UsageAttempt) *chat.Usage {
	if len(attempts) == 0 {
		return usage
	}
	total := &chat.Usage{}
	for _, attempt := range attempts {
		total.InputTokens = addBudgetTokens(total.InputTokens, attempt.InputTokens)
		total.OutputTokens = addBudgetTokens(total.OutputTokens, attempt.OutputTokens)
		total.CachedInputTokens = addBudgetTokens(total.CachedInputTokens, attempt.CachedInputTokens)
		total.CacheWriteTokens = addBudgetTokens(total.CacheWriteTokens, attempt.CacheWriteTokens)
	}
	return total
}

func (r *LocalRuntime) recordBudgetSpend(sess *session.Session, a *agent.Agent, usage *chat.Usage, cost *float64, active time.Duration, events EventSink, unknown bool) {
	if r.budgetWarnings != nil {
		r.budgetWarnings.record(r, sess, a, usage, cost, active, events, unknown)
	}
}

func recordConfiguredBudgetSpend(r *LocalRuntime, sess *session.Session, a *agent.Agent, usage *chat.Usage, cost *float64, active time.Duration, events EventSink, unknown bool) {
	s := r.currentBudget()
	if s == nil {
		return
	}
	targets := s.budgetsFor(a.Name())
	if len(targets) == 0 {
		return
	}

	warnUnpriced := !s.unpricedSpend()
	for _, nt := range targets {
		nt.Tracker.recordSpend(a.Name(), usage, cost, active, unknown)
	}
	if warnUnpriced && s.unpricedSpend() {
		events.Emit(Warning(unpricedSpendWarning, a.Name()))
	}
	events.Emit(BudgetUsage(sess.ID, a.Name(), s.snapshot()))
}

func (s *budgetSet) unpricedSpend() bool {
	for _, nt := range s.all() {
		if nt.Tracker.unpricedSpend() {
			return true
		}
	}
	return false
}

func (s *budgetSet) snapshot() []namedBudgetSnapshot {
	all := s.all()
	if len(all) == 0 {
		return nil
	}
	out := make([]namedBudgetSnapshot, 0, len(all))
	for _, nt := range all {
		out = append(out, namedBudgetSnapshot{
			Name:     nt.Name,
			Snapshot: nt.Tracker.snapshot(),
		})
	}
	return out
}

type namedBudgetSnapshot struct {
	Name     string
	Snapshot budgetSnapshot
}
