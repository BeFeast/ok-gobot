// Package gateway is the single place that decides whether an agent run may
// spend more model budget or invoke a tool.
//
// Budgets are checked before a model call and charged after it, so each run
// that is already in flight can overshoot a cap by at most one model turn.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"ok-gobot/internal/evidence"
	"ok-gobot/internal/logger"
	"ok-gobot/internal/storage"
)

var (
	// ErrAutonomyBudgetRequired reports autonomous execution without a daily
	// token or cost cap.
	ErrAutonomyBudgetRequired = errors.New("autonomous execution requires a daily token or cost cap")
	// ErrBudgetExceeded matches every *BudgetExceededError through errors.Is.
	ErrBudgetExceeded = errors.New("budget exceeded")
	// ErrRunIDRequired reports a per-run cap that cannot be attributed to a run.
	ErrRunIDRequired = errors.New("per-run token cap requires a run ID")
)

// Limit names the cap that stopped a run.
type Limit string

const (
	LimitRunTokens         Limit = "run_tokens"
	LimitDailyTokens       Limit = "daily_tokens"
	LimitDailyCost         Limit = "daily_cost_usd"
	LimitGlobalDailyTokens Limit = "global_daily_tokens"
	LimitGlobalDailyCost   Limit = "global_daily_cost_usd"
)

// IsCost reports whether the limit is measured in USD rather than tokens.
func (l Limit) IsCost() bool {
	return l == LimitDailyCost || l == LimitGlobalDailyCost
}

// BudgetExceededError describes the exhausted cap. Used and Cap are tokens or
// USD, depending on Limit.
type BudgetExceededError struct {
	Limit Limit
	Used  float64
	Cap   float64
}

func (e *BudgetExceededError) Error() string {
	if e.Limit.IsCost() {
		return fmt.Sprintf("%s: %s used $%.4f of $%.4f", ErrBudgetExceeded, e.Limit, e.Used, e.Cap)
	}
	return fmt.Sprintf("%s: %s used %.0f of %.0f", ErrBudgetExceeded, e.Limit, e.Used, e.Cap)
}

func (e *BudgetExceededError) Unwrap() error { return ErrBudgetExceeded }

// Limits are the configured caps. Zero means unlimited. Days are UTC.
type Limits struct {
	MaxTokensPerRun    int64
	DailyTokens        int64   // per profile and chat
	DailyCostUSD       float64 // per profile and chat
	GlobalDailyTokens  int64
	GlobalDailyCostUSD float64
}

func (l Limits) validate() error {
	if l.MaxTokensPerRun < 0 || l.DailyTokens < 0 || l.GlobalDailyTokens < 0 {
		return errors.New("token caps must not be negative")
	}
	for _, v := range []float64{l.DailyCostUSD, l.GlobalDailyCostUSD} {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return errors.New("cost caps must be finite, non-negative numbers")
		}
	}
	return nil
}

func (l Limits) hasScopeDaily() bool  { return l.DailyTokens > 0 || l.DailyCostUSD > 0 }
func (l Limits) hasGlobalDaily() bool { return l.GlobalDailyTokens > 0 || l.GlobalDailyCostUSD > 0 }
func (l Limits) hasDaily() bool       { return l.hasScopeDaily() || l.hasGlobalDaily() }

// Scope identifies who spends budget or invokes a tool.
type Scope struct {
	Profile string
	ChatID  int64
	// RunID groups the model turns of one run for the per-run cap.
	RunID string
	// SessionKey and JobID only address audit events.
	SessionKey string
	JobID      string
	// Autonomous marks work started without a waiting user.
	Autonomous bool
}

// Key is the daily usage bucket of the scope: one per profile and chat.
func (s Scope) Key() string {
	return fmt.Sprintf("profile=%q chat=%d", s.profile(), s.ChatID)
}

func (s Scope) profile() string {
	if p := strings.ToLower(strings.TrimSpace(s.Profile)); p != "" {
		return p
	}
	return "default"
}

// GlobalScopeKey is the daily usage bucket shared by all scopes.
const GlobalScopeKey = "global"

// UsageStore keeps daily usage. storage.Store implements it durably.
type UsageStore interface {
	AddBudgetUsage(day string, promptTokens, completionTokens int64, costUSD float64, scopes ...string) error
	GetBudgetUsage(day, scope string) (storage.BudgetUsage, error)
}

// EventPolicyDecision is the evidence ledger type of gateway audit events.
const EventPolicyDecision = "policy_decision"

// AuditFunc receives gateway decisions. storage.Store.AddEvidenceEvent fits.
type AuditFunc func(evidence.Event) error

// Config configures a Gateway. The zero value has no caps, allows every tool
// to interactive runs and refuses autonomous ones.
type Config struct {
	Limits Limits
	// DefaultPolicy applies to every profile. A matching entry in
	// ProfilePolicies can only narrow it further.
	DefaultPolicy   ToolPolicy
	ProfilePolicies map[string]ToolPolicy
	// Rates override or extend DefaultRates.
	Rates map[string]Rate
	// FallbackRate prices unknown models; nil means DefaultFallbackRate.
	FallbackRate *Rate
	// Store defaults to process memory, which does not survive a restart.
	Store UsageStore
	Audit AuditFunc
	Now   func() time.Time
}

// Gateway enforces budgets and tool policy. It is safe for concurrent use.
// A nil Gateway allows interactive work and refuses autonomous work.
type Gateway struct {
	limits        Limits
	defaultPolicy ToolPolicy
	policies      map[string]ToolPolicy
	rates         map[string]Rate
	fallbackRate  Rate
	store         UsageStore
	audit         AuditFunc
	now           func() time.Time

	mu        sync.Mutex
	runTokens map[string]int64
}

// New validates cfg and builds a Gateway.
func New(cfg Config) (*Gateway, error) {
	if err := cfg.Limits.validate(); err != nil {
		return nil, fmt.Errorf("gateway limits: %w", err)
	}
	if err := cfg.DefaultPolicy.validate(); err != nil {
		return nil, fmt.Errorf("gateway default policy: %w", err)
	}
	g := &Gateway{
		limits:        cfg.Limits,
		defaultPolicy: cfg.DefaultPolicy.clone(),
		policies:      make(map[string]ToolPolicy, len(cfg.ProfilePolicies)),
		rates:         DefaultRates(),
		fallbackRate:  DefaultFallbackRate,
		store:         cfg.Store,
		audit:         cfg.Audit,
		now:           cfg.Now,
		runTokens:     make(map[string]int64),
	}
	for name, policy := range cfg.ProfilePolicies {
		if err := policy.validate(); err != nil {
			return nil, fmt.Errorf("gateway policy for profile %q: %w", name, err)
		}
		key := Scope{Profile: name}.profile()
		if _, ok := g.policies[key]; ok {
			return nil, fmt.Errorf("gateway policy for profile %q is configured twice", key)
		}
		g.policies[key] = policy.clone()
	}
	for model, rate := range cfg.Rates {
		if err := rate.validate(); err != nil {
			return nil, fmt.Errorf("gateway rate for model %q: %w", model, err)
		}
		g.rates[normalizeModel(model)] = rate
	}
	if cfg.FallbackRate != nil {
		if err := cfg.FallbackRate.validate(); err != nil {
			return nil, fmt.Errorf("gateway fallback rate: %w", err)
		}
		g.fallbackRate = *cfg.FallbackRate
	}
	if g.store == nil {
		g.store = newMemoryStore()
	}
	if g.now == nil {
		g.now = time.Now
	}
	return g, nil
}

// CheckAutonomyAllowed fails closed with ErrAutonomyBudgetRequired unless a
// daily token or cost cap covers the scope. A per-run cap is not enough: the
// number of autonomous runs per day is unbounded.
func (g *Gateway) CheckAutonomyAllowed(scope Scope) error {
	if g != nil && g.limits.hasDaily() {
		return nil
	}
	return fmt.Errorf("%w (%s)", ErrAutonomyBudgetRequired, scope.Key())
}

// CheckBudget decides whether the scope may start another model call. It
// returns ErrAutonomyBudgetRequired, a *BudgetExceededError, or the error that
// prevented reading usage; all of them mean "do not call the model".
func (g *Gateway) CheckBudget(ctx context.Context, scope Scope) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := g.evaluate(scope)
	if err != nil && g != nil {
		g.record(scope, "denied", "model call denied: "+err.Error(), nil)
	}
	return err
}

// HasRate reports whether the rate table prices the model explicitly.
func (g *Gateway) HasRate(model string) bool {
	if g == nil {
		return false
	}
	_, ok := g.rates[normalizeModel(model)]
	return ok
}

// EstimateCostUSD returns the notional cost of one model call.
func (g *Gateway) EstimateCostUSD(model string, promptTokens, completionTokens int64) float64 {
	if g == nil {
		return 0
	}
	rate, ok := g.rates[normalizeModel(model)]
	if !ok {
		rate = g.fallbackRate
	}
	return rate.cost(max(promptTokens, 0), max(completionTokens, 0))
}

// RecordUsage charges one finished model call to the run, the scope and the
// global bucket of the current UTC day. It returns a *BudgetExceededError once
// a cap is reached; the usage is recorded in that case too. A store failure is
// returned only while a daily cap depends on the store.
func (g *Gateway) RecordUsage(scope Scope, promptTokens, completionTokens int64, model string) error {
	if g == nil {
		return nil
	}
	promptTokens, completionTokens = max(promptTokens, 0), max(completionTokens, 0)

	if g.limits.MaxTokensPerRun > 0 && scope.RunID != "" {
		g.mu.Lock()
		g.runTokens[scope.RunID] += promptTokens + completionTokens
		g.mu.Unlock()
	}

	cost := g.EstimateCostUSD(model, promptTokens, completionTokens)
	if err := g.store.AddBudgetUsage(g.day(), promptTokens, completionTokens, cost, scope.Key(), GlobalScopeKey); err != nil {
		if g.limits.hasDaily() {
			return fmt.Errorf("record budget usage: %w", err)
		}
		logger.Warnf("Gateway: usage not recorded: %v", err)
	}

	_, exceeded, err := g.remaining(scope)
	if err != nil {
		return err
	}
	if exceeded != nil {
		g.record(scope, "exceeded", exceeded.Error(), nil)
		return exceeded
	}
	return nil
}

// EndRun forgets the per-run usage of a finished run.
func (g *Gateway) EndRun(runID string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	delete(g.runTokens, runID)
	g.mu.Unlock()
}

// ToolRequest describes a tool call before it runs.
type ToolRequest struct {
	Scope Scope
	Tool  string
	// Arguments is the raw JSON from the model. It only refines the risk tier
	// and is never audited. Leave it empty to assume the tool's worst case.
	Arguments string
}

// Unlimited is the remaining budget reported when no cap applies.
const Unlimited = -1

// Decision is the outcome of a tool check. Remaining values are the smallest
// headroom over all applicable caps, or Unlimited.
type Decision struct {
	Allowed          bool
	Reason           string
	Risk             Risk
	RemainingTokens  int64
	RemainingCostUSD float64
}

// CheckTool evaluates the autonomy guard, budgets, allow and deny rules and
// the risk ceiling, and audits the decision.
func (g *Gateway) CheckTool(ctx context.Context, req ToolRequest) Decision {
	tool := normalizeTool(req.Tool)
	risk := ClassifyTool(tool, req.Arguments)
	left := headroom{tokens: Unlimited, cost: Unlimited}

	reason := ""
	if err := ctx.Err(); err != nil {
		reason = err.Error()
	} else {
		if left, err = g.evaluate(req.Scope); err != nil {
			reason = err.Error()
		}
		if policyReason := g.denyByPolicy(req.Scope, tool, risk); policyReason != "" {
			reason = policyReason
		}
	}

	decision := Decision{
		Allowed:          reason == "",
		Reason:           reason,
		Risk:             risk,
		RemainingTokens:  left.tokens,
		RemainingCostUSD: left.cost,
	}
	if decision.Allowed {
		decision.Reason = "allowed by policy"
	}
	if g != nil {
		status := "allowed"
		if !decision.Allowed {
			status = "denied"
		}
		// The ledger masks payload keys containing "token".
		g.record(req.Scope, status, fmt.Sprintf("tool %s: %s", tool, decision.Reason), map[string]any{
			"tool":               tool,
			"risk":               risk.String(),
			"budget_left":        decision.RemainingTokens,
			"budget_left_usd":    decision.RemainingCostUSD,
			"autonomous_request": req.Scope.Autonomous,
		})
	}
	return decision
}

func (g *Gateway) denyByPolicy(scope Scope, tool string, risk Risk) string {
	if tool == "" {
		return "tool name is required"
	}
	if g == nil {
		return ""
	}
	if reason := g.defaultPolicy.deny(tool, risk); reason != "" {
		return reason
	}
	return g.policies[scope.profile()].deny(tool, risk)
}

// headroom is the smallest remaining budget, or Unlimited.
type headroom struct {
	tokens int64
	cost   float64
}

// evaluate combines the autonomy guard with the budget caps.
func (g *Gateway) evaluate(scope Scope) (headroom, error) {
	left := headroom{tokens: Unlimited, cost: Unlimited}
	if scope.Autonomous {
		if err := g.CheckAutonomyAllowed(scope); err != nil {
			return left, err
		}
	}
	if g == nil {
		return left, nil
	}
	if g.limits.MaxTokensPerRun > 0 && scope.RunID == "" {
		return left, ErrRunIDRequired
	}
	left, exceeded, err := g.remaining(scope)
	if err != nil {
		return left, err
	}
	if exceeded != nil {
		return left, exceeded
	}
	return left, nil
}

// remaining compares recorded usage with every cap. The first exhausted cap,
// from the narrowest scope to the widest, is returned as exceeded.
func (g *Gateway) remaining(scope Scope) (headroom, *BudgetExceededError, error) {
	left := headroom{tokens: Unlimited, cost: Unlimited}
	var exceeded *BudgetExceededError

	tokens := func(limit Limit, used, limitCap int64) {
		if limitCap <= 0 {
			return
		}
		rest := max(limitCap-used, 0)
		if left.tokens == Unlimited || rest < left.tokens {
			left.tokens = rest
		}
		if rest == 0 && exceeded == nil {
			exceeded = &BudgetExceededError{Limit: limit, Used: float64(used), Cap: float64(limitCap)}
		}
	}
	cost := func(limit Limit, used, limitCap float64) {
		if limitCap <= 0 {
			return
		}
		rest := max(limitCap-used, 0)
		if left.cost == Unlimited || rest < left.cost {
			left.cost = rest
		}
		if rest == 0 && exceeded == nil {
			exceeded = &BudgetExceededError{Limit: limit, Used: used, Cap: limitCap}
		}
	}

	if scope.RunID != "" {
		g.mu.Lock()
		used := g.runTokens[scope.RunID]
		g.mu.Unlock()
		tokens(LimitRunTokens, used, g.limits.MaxTokensPerRun)
	}

	day := g.day()
	if g.limits.hasScopeDaily() {
		usage, err := g.store.GetBudgetUsage(day, scope.Key())
		if err != nil {
			return left, nil, fmt.Errorf("read budget usage: %w", err)
		}
		tokens(LimitDailyTokens, usage.TotalTokens(), g.limits.DailyTokens)
		cost(LimitDailyCost, usage.CostUSD, g.limits.DailyCostUSD)
	}
	if g.limits.hasGlobalDaily() {
		usage, err := g.store.GetBudgetUsage(day, GlobalScopeKey)
		if err != nil {
			return left, nil, fmt.Errorf("read budget usage: %w", err)
		}
		tokens(LimitGlobalDailyTokens, usage.TotalTokens(), g.limits.GlobalDailyTokens)
		cost(LimitGlobalDailyCost, usage.CostUSD, g.limits.GlobalDailyCostUSD)
	}
	return left, exceeded, nil
}

func (g *Gateway) day() string {
	return g.now().UTC().Format(time.DateOnly)
}

// record writes one audit event. A broken ledger is logged and never changes
// the decision.
func (g *Gateway) record(scope Scope, status, summary string, payload map[string]any) {
	if g.audit == nil {
		return
	}
	event := evidence.Event{
		SessionKey: scope.SessionKey,
		JobID:      scope.JobID,
		Type:       EventPolicyDecision,
		Status:     status,
		Summary:    summary,
		Payload:    payload,
	}
	if event.SessionKey == "" && event.JobID == "" {
		event.SessionKey = scope.Key()
	}
	if err := g.audit(event); err != nil {
		logger.Warnf("Gateway: audit event not recorded: %v", err)
	}
}

// memoryStore is the UsageStore used when none is configured.
type memoryStore struct {
	mu    sync.Mutex
	usage map[[2]string]storage.BudgetUsage // {day, scope}
}

func newMemoryStore() *memoryStore {
	return &memoryStore{usage: make(map[[2]string]storage.BudgetUsage)}
}

func (m *memoryStore) AddBudgetUsage(day string, promptTokens, completionTokens int64, costUSD float64, scopes ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key := range m.usage {
		if key[0] < day {
			delete(m.usage, key)
		}
	}
	for _, scope := range scopes {
		key := [2]string{day, scope}
		u := m.usage[key]
		u.Day, u.Scope = day, scope
		u.PromptTokens += promptTokens
		u.CompletionTokens += completionTokens
		u.CostUSD += costUSD
		u.Calls++
		m.usage[key] = u
	}
	return nil
}

func (m *memoryStore) GetBudgetUsage(day, scope string) (storage.BudgetUsage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.usage[[2]string{day, scope}], nil
}
