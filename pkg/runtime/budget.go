package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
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

type budgetSpendState struct {
	Cost     float64                    `json:"cost,omitempty"`
	Tokens   int64                      `json:"tokens,omitempty"`
	Active   time.Duration              `json:"active,omitempty"`
	Unpriced bool                       `json:"unpriced,omitempty"`
	PerAgent map[string]agentSpendState `json:"per_agent,omitempty"`
}

type agentSpendState struct {
	Cost   float64       `json:"cost,omitempty"`
	Tokens int64         `json:"tokens,omitempty"`
	Active time.Duration `json:"active,omitempty"`
}

func (b *budgetTracker) spendState() (budgetSpendState, bool) {
	if !durableModelRecoveryEnabled || b == nil {
		return budgetSpendState{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cost == 0 && b.tokens == 0 && b.active == 0 && !b.unpriced && len(b.perAgent) == 0 {
		return budgetSpendState{}, false
	}
	state := budgetSpendState{
		Cost:     b.cost,
		Tokens:   b.tokens,
		Active:   b.active,
		Unpriced: b.unpriced,
	}
	if len(b.perAgent) > 0 {
		state.PerAgent = make(map[string]agentSpendState, len(b.perAgent))
		for name, s := range b.perAgent {
			state.PerAgent[name] = agentSpendState{
				Cost:   s.cost,
				Tokens: s.tokens,
				Active: s.active,
			}
		}
	}
	return state, true
}

func (b *budgetTracker) restoreSpend(state budgetSpendState) {
	if !durableModelRecoveryEnabled || b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if state.Cost > 0 && !math.IsNaN(state.Cost) && !math.IsInf(state.Cost, 0) {
		b.cost = min(math.MaxFloat64, state.Cost)
	}
	if state.Tokens > 0 {
		b.tokens = state.Tokens
	}
	if state.Active > 0 {
		b.active = state.Active
	}
	b.unpriced = state.Unpriced
	for name, s := range state.PerAgent {
		var cost float64
		if s.Cost > 0 && !math.IsNaN(s.Cost) && !math.IsInf(s.Cost, 0) {
			cost = min(math.MaxFloat64, s.Cost)
		}
		var tokens int64
		if s.Tokens > 0 {
			tokens = s.Tokens
		}
		var active time.Duration
		if s.Active > 0 {
			active = s.Active
		}
		b.perAgent[name] = &agentSpend{
			cost:   cost,
			tokens: tokens,
			active: active,
		}
	}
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
	if br.Budget == "" || br.Budget == runBudgetName {
		return "budget." + string(br.Limit)
	}
	return "budgets." + br.Budget + "." + string(br.Limit)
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

type budgetSet struct {
	trackers     map[string]*budgetTracker
	agentBudgets map[string][]string
	order        []string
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
		trackers:     make(map[string]*budgetTracker),
		agentBudgets: make(map[string][]string, len(agentBudgets)),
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

func (s *budgetSet) spendState() map[string]budgetSpendState {
	if !durableModelRecoveryEnabled || s == nil {
		return nil
	}
	var out map[string]budgetSpendState
	for _, nt := range s.all() {
		st, ok := nt.Tracker.spendState()
		if !ok {
			continue
		}
		if out == nil {
			out = make(map[string]budgetSpendState)
		}
		out[nt.Name] = st
	}
	return out
}

func (s *budgetSet) restoreSpend(spend map[string]budgetSpendState) {
	if !durableModelRecoveryEnabled || s == nil || len(spend) == 0 {
		return
	}
	for name, st := range spend {
		if t := s.trackers[name]; t != nil {
			t.restoreSpend(st)
		}
	}
}

type liveRunBudget struct {
	sessionID  string
	budget     *budgetSet
	rootActive bool
	suspended  bool
	bgCount    int
	bgUsed     bool
}

type runBudgetContext struct {
	owner  *LocalRuntime
	budget *budgetSet
	live   *liveRunBudget
}

type runBudgetContextKey struct{}

func withRunBudget(ctx context.Context, owner *LocalRuntime, budget *budgetSet, live *liveRunBudget) context.Context {
	if !durableModelRecoveryEnabled {
		return ctx
	}
	return context.WithValue(ctx, runBudgetContextKey{}, runBudgetContext{
		owner:  owner,
		budget: budget,
		live:   live,
	})
}

func (r *LocalRuntime) runBudgetFrom(ctx context.Context) (*budgetSet, bool) {
	if !durableModelRecoveryEnabled {
		return nil, false
	}
	rc, ok := ctx.Value(runBudgetContextKey{}).(runBudgetContext)
	if !ok || rc.owner != r.root() {
		return nil, false
	}
	return rc.budget, true
}

func (r *LocalRuntime) liveRunBudgetFor(ctx context.Context) *liveRunBudget {
	if !durableModelRecoveryEnabled {
		return nil
	}
	if rc, ok := ctx.Value(runBudgetContextKey{}).(runBudgetContext); ok && rc.owner == r.root() && rc.live != nil {
		return rc.live
	}
	return r.bgBudget
}

// acquireRunBudget returns the live budget entry for a durable run of sessionID.
// When continuing on the same runtime while a background child survived (or
// finished during) suspension, it reuses the existing tracker so the resumed
// root and its background children keep charging one wallet.
func (r *LocalRuntime) acquireRunBudget(sessionID string, resume *checkpoint) *liveRunBudget {
	if !durableModelRecoveryEnabled {
		return nil
	}
	r.budgetMu.Lock()
	defer r.budgetMu.Unlock()

	if resume != nil {
		if entry := r.runBudgets[sessionID]; entry != nil {
			entry.rootActive = true
			entry.suspended = false
			return entry
		}
	}

	budget := newBudgetSet(r.budgetCfg, r.budgetsCfg, r.agentBudgets)
	if resume != nil {
		budget.restoreSpend(resume.Budget)
	}
	if prev := r.runBudgets[sessionID]; prev != nil {
		prev.suspended = false
		delete(r.runBudgets, sessionID)
	}
	if budget == nil {
		return nil
	}
	entry := &liveRunBudget{
		sessionID:  sessionID,
		budget:     budget,
		rootActive: true,
	}
	if r.runBudgets == nil {
		r.runBudgets = make(map[string]*liveRunBudget)
	}
	r.runBudgets[sessionID] = entry
	return entry
}

// releaseRunBudget detaches the root run from entry. When keepForContinue is
// true (suspension, crash, or unrecorded failure) and background work used this
// wallet, entry stays indexed so same-runtime continuation reclaims it;
// otherwise it is removed once no background child holds a reference.
func (r *LocalRuntime) releaseRunBudget(entry *liveRunBudget, keepForContinue bool) {
	if !durableModelRecoveryEnabled || entry == nil {
		return
	}
	r.budgetMu.Lock()
	defer r.budgetMu.Unlock()

	entry.rootActive = false
	entry.suspended = keepForContinue && (entry.bgCount > 0 || entry.bgUsed)
	if !entry.suspended && entry.bgCount == 0 && r.runBudgets[entry.sessionID] == entry {
		delete(r.runBudgets, entry.sessionID)
	}
}

func (r *LocalRuntime) clearRunBudget(sessionID string) {
	if !durableModelRecoveryEnabled {
		return
	}
	r.budgetMu.Lock()
	defer r.budgetMu.Unlock()

	if entry := r.runBudgets[sessionID]; entry != nil {
		entry.suspended = false
		delete(r.runBudgets, sessionID)
	}
}

func (r *LocalRuntime) attachBackgroundBudget(entry *liveRunBudget) {
	if !durableModelRecoveryEnabled || entry == nil {
		return
	}
	r.budgetMu.Lock()
	defer r.budgetMu.Unlock()

	entry.bgCount++
	entry.bgUsed = true
}

func (r *LocalRuntime) detachBackgroundBudget(entry *liveRunBudget) {
	if !durableModelRecoveryEnabled || entry == nil {
		return
	}
	r.budgetMu.Lock()
	defer r.budgetMu.Unlock()

	entry.bgCount--
	if !entry.rootActive && !entry.suspended && entry.bgCount == 0 && r.runBudgets[entry.sessionID] == entry {
		delete(r.runBudgets, entry.sessionID)
	}
}

func (r *LocalRuntime) budgetFor(ctx context.Context) *budgetSet {
	if durableModelRecoveryEnabled {
		if budget, ok := r.runBudgetFrom(ctx); ok {
			return budget
		}
	}
	return r.currentBudget()
}

func (r *LocalRuntime) ensureBudgetFor(ctx context.Context) *budgetSet {
	if durableModelRecoveryEnabled {
		if budget, ok := r.runBudgetFrom(ctx); ok {
			return budget
		}
	}
	r.ensureBudget()
	return r.currentBudget()
}

func withSharedBudget(budget *budgetSet) Opt {
	return func(r *LocalRuntime) {
		r.budget = budget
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
	r.budget = newBudgetSet(r.budgetCfg, r.budgetsCfg, r.agentBudgets)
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
	breach := r.budgetFor(ctx).exceededFor(a.Name())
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

const unpricedSpendWarning = "This run has a max_cost limit, but some model or evaluator spend is unknown and the runtime cannot price it, " +
	"so that spend does not count against the limit. Set a model- or evaluator-level `cost:` block when rates are missing; requests without usage cannot be priced."

func (r *LocalRuntime) recordBudget(ctx context.Context, sess *session.Session, a *agent.Agent, usage *chat.Usage, cost *float64, active time.Duration, events EventSink) {
	r.recordBudgetSpend(ctx, sess, a, usage, cost, active, events, false)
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

func (r *LocalRuntime) recordBudgetSpend(ctx context.Context, sess *session.Session, a *agent.Agent, usage *chat.Usage, cost *float64, active time.Duration, events EventSink, unknown bool) {
	s := r.budgetFor(ctx)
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
