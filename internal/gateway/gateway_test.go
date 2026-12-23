package gateway

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ok-gobot/internal/evidence"
	"ok-gobot/internal/storage"
)

var testNow = time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)

func newTestGateway(t *testing.T, cfg Config) *Gateway {
	t.Helper()
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return testNow }
	}
	g, err := New(cfg)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	return g
}

func wantLimit(t *testing.T, err error, limit Limit) {
	t.Helper()
	var exceeded *BudgetExceededError
	if !errors.As(err, &exceeded) || !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("error = %v, want BudgetExceededError", err)
	}
	if exceeded.Limit != limit {
		t.Fatalf("limit = %s, want %s", exceeded.Limit, limit)
	}
}

func TestZeroCapsStayUnlimitedForInteractiveRuns(t *testing.T) {
	t.Parallel()

	for name, g := range map[string]*Gateway{"zero config": newTestGateway(t, Config{}), "nil": nil} {
		scope := Scope{ChatID: 1}
		if err := g.RecordUsage(scope, 1e12, 1e12, "unknown"); err != nil {
			t.Fatalf("%s: RecordUsage() = %v", name, err)
		}
		if err := g.CheckBudget(context.Background(), scope); err != nil {
			t.Fatalf("%s: CheckBudget() = %v", name, err)
		}
		d := g.CheckTool(context.Background(), ToolRequest{Scope: scope, Tool: "exec"})
		if !d.Allowed || d.RemainingTokens != Unlimited || d.RemainingCostUSD != Unlimited {
			t.Fatalf("%s: decision = %+v", name, d)
		}
	}
}

func TestAutonomyFailsClosedWithoutDailyCap(t *testing.T) {
	t.Parallel()

	scope := Scope{ChatID: 1, RunID: "r", Autonomous: true}
	for name, g := range map[string]*Gateway{
		"nil":          nil,
		"no caps":      newTestGateway(t, Config{}),
		"per-run only": newTestGateway(t, Config{Limits: Limits{MaxTokensPerRun: 10}}),
	} {
		if err := g.CheckAutonomyAllowed(scope); !errors.Is(err, ErrAutonomyBudgetRequired) {
			t.Errorf("%s: CheckAutonomyAllowed() = %v", name, err)
		}
		if err := g.CheckBudget(context.Background(), scope); !errors.Is(err, ErrAutonomyBudgetRequired) {
			t.Errorf("%s: CheckBudget() = %v", name, err)
		}
		if d := g.CheckTool(context.Background(), ToolRequest{Scope: scope, Tool: "grep"}); d.Allowed {
			t.Errorf("%s: autonomous tool call was allowed", name)
		}
	}
	for name, limits := range map[string]Limits{
		"daily tokens":  {DailyTokens: 1},
		"daily cost":    {DailyCostUSD: 1},
		"global tokens": {GlobalDailyTokens: 1},
		"global cost":   {GlobalDailyCostUSD: 1},
	} {
		g := newTestGateway(t, Config{Limits: limits})
		if err := g.CheckAutonomyAllowed(scope); err != nil {
			t.Errorf("%s: CheckAutonomyAllowed() = %v", name, err)
		}
	}
}

func TestPerRunTokenCap(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	g := newTestGateway(t, Config{Limits: Limits{MaxTokensPerRun: 10}})
	if err := g.CheckBudget(ctx, Scope{}); !errors.Is(err, ErrRunIDRequired) {
		t.Fatalf("CheckBudget() without run ID = %v", err)
	}
	first := Scope{RunID: "first"}
	if err := g.RecordUsage(first, 4, 5, ""); err != nil {
		t.Fatalf("RecordUsage() below cap = %v", err)
	}
	wantLimit(t, g.RecordUsage(first, 1, 0, ""), LimitRunTokens)
	wantLimit(t, g.CheckBudget(ctx, first), LimitRunTokens)
	if err := g.CheckBudget(ctx, Scope{RunID: "second"}); err != nil {
		t.Fatalf("another run is blocked: %v", err)
	}
	g.EndRun("first")
	if err := g.CheckBudget(ctx, first); err != nil {
		t.Fatalf("CheckBudget() after EndRun = %v", err)
	}
}

func TestDailyCapsAreIsolatedByScopeUnlessGlobal(t *testing.T) {
	t.Parallel()

	rates := map[string]Rate{"m": {InputPerMTok: 1e6, OutputPerMTok: 2e6}} // $1 and $2 per token
	for _, tt := range []struct {
		limit  Limit
		limits Limits
		global bool
	}{
		{LimitDailyTokens, Limits{DailyTokens: 4}, false},
		{LimitDailyCost, Limits{DailyCostUSD: 6}, false},
		{LimitGlobalDailyTokens, Limits{GlobalDailyTokens: 4}, true},
		{LimitGlobalDailyCost, Limits{GlobalDailyCostUSD: 6}, true},
	} {
		t.Run(string(tt.limit), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			g := newTestGateway(t, Config{Limits: tt.limits, Rates: rates})
			scope := Scope{Profile: "main", ChatID: 1}
			if err := g.RecordUsage(scope, 1, 1, "m"); err != nil {
				t.Fatalf("RecordUsage() below cap = %v", err)
			}
			wantLimit(t, g.RecordUsage(scope, 1, 1, "m"), tt.limit)
			wantLimit(t, g.CheckBudget(ctx, scope), tt.limit)
			for _, other := range []Scope{{Profile: "main", ChatID: 2}, {Profile: "other", ChatID: 1}} {
				err := g.CheckBudget(ctx, other)
				if tt.global {
					wantLimit(t, err, tt.limit)
				} else if err != nil {
					t.Fatalf("CheckBudget(%s) = %v", other.Key(), err)
				}
			}
		})
	}
}

func TestDailyCapsRollOverAtUTCMidnight(t *testing.T) {
	t.Parallel()

	// 23:59 UTC, already the next calendar day in the clock's own zone.
	now := time.Date(2026, 1, 3, 1, 59, 0, 0, time.FixedZone("east", 2*60*60))
	g := newTestGateway(t, Config{Limits: Limits{DailyTokens: 5}, Now: func() time.Time { return now }})
	scope := Scope{ChatID: 1}
	wantLimit(t, g.RecordUsage(scope, 5, 0, ""), LimitDailyTokens)

	now = now.Add(30 * time.Second)
	wantLimit(t, g.CheckBudget(context.Background(), scope), LimitDailyTokens)

	now = now.Add(30 * time.Second) // 00:00 UTC
	if err := g.CheckBudget(context.Background(), scope); err != nil {
		t.Fatalf("CheckBudget() after rollover = %v", err)
	}
}

func TestDailyCapSurvivesRestartWithDurableStore(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "usage.db")
	limits := Limits{DailyTokens: 5}
	scope := Scope{ChatID: 1}

	store, err := storage.New(path)
	if err != nil {
		t.Fatal(err)
	}
	wantLimit(t, newTestGateway(t, Config{Limits: limits, Store: store}).RecordUsage(scope, 5, 0, ""), LimitDailyTokens)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = storage.New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close() //nolint:errcheck
	wantLimit(t, newTestGateway(t, Config{Limits: limits, Store: store}).CheckBudget(context.Background(), scope), LimitDailyTokens)
}

func TestConcurrentRecordAndCheck(t *testing.T) {
	t.Parallel()

	const workers, perWorker = 16, 50
	g := newTestGateway(t, Config{Limits: Limits{
		MaxTokensPerRun: workers*perWorker*2 + 1,
		DailyTokens:     workers * perWorker * 2,
	}})
	scope := Scope{ChatID: 1, RunID: "shared"}
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWorker {
				_ = g.CheckBudget(context.Background(), scope)
				_ = g.CheckTool(context.Background(), ToolRequest{Scope: scope, Tool: "grep"})
				_ = g.RecordUsage(scope, 1, 1, "")
			}
		}()
	}
	wg.Wait()

	d := g.CheckTool(context.Background(), ToolRequest{Scope: scope, Tool: "grep"})
	if d.Allowed || d.RemainingTokens != 0 {
		t.Fatalf("decision after concurrent usage = %+v", d)
	}
	wantLimit(t, g.CheckBudget(context.Background(), scope), LimitDailyTokens)
	if got := g.runTokens["shared"]; got != workers*perWorker*2 {
		t.Fatalf("run tokens = %d, increments were lost", got)
	}
}

func TestCheckToolPolicy(t *testing.T) {
	t.Parallel()

	g := newTestGateway(t, Config{
		DefaultPolicy: ToolPolicy{Deny: []string{"SSH", "tessera_*"}},
		ProfilePolicies: map[string]ToolPolicy{
			"Reader":  {MaxRisk: RiskReadOnly},
			"writer":  {MaxRisk: RiskMutating},
			"narrow":  {Allow: []string{"grep", "file", "ssh"}, Deny: []string{"file"}},
			"blocked": {Deny: []string{"*"}},
		},
	})
	for _, tt := range []struct {
		profile, tool, args string
		allowed             bool
		reason              string
	}{
		{"main", "exec", `{}`, true, ""},
		{"main", "ssh", `{}`, false, "deny list"},
		{"main", "tessera_inbox_get", `{}`, false, "deny list"},
		{"main", "", `{}`, false, "name is required"},
		{"reader", "file", `{"command":"read","path":"a"}`, true, ""},
		{"reader", "file", `{"command":"write","path":"a"}`, false, "risk tier mutating"},
		{"reader", "web_fetch", `{"input":"https://example.com"}`, false, "risk tier shell_network"},
		{"writer", "file", `{"command":"write","path":"a"}`, true, ""},
		{"writer", "exec", `{"command":"true"}`, false, "risk tier shell_network"},
		{"writer", "brand_new_tool", `{}`, false, "risk tier shell_network"},
		{"narrow", "grep", `{}`, true, ""},
		{"narrow", "patch", `{}`, false, "allow list"},
		{"narrow", "file", `{"command":"read"}`, false, "deny list"},
		{"narrow", "ssh", `{}`, false, "deny list"}, // a profile cannot undo the default deny
		{"blocked", "grep", `{}`, false, "deny list"},
	} {
		d := g.CheckTool(context.Background(), ToolRequest{Scope: Scope{Profile: tt.profile}, Tool: tt.tool, Arguments: tt.args})
		if d.Allowed != tt.allowed || !strings.Contains(d.Reason, tt.reason) {
			t.Errorf("%s/%s %s: decision = %+v", tt.profile, tt.tool, tt.args, d)
		}
	}
}

func TestClassifyToolAssumesWorstCaseWhenOperationIsAmbiguous(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		tool, args string
		want       Risk
	}{
		{"file", `{"command":"read","path":"a"}`, RiskReadOnly},
		{"file", ``, RiskMutating},
		{"file", `not json`, RiskMutating},
		{"file", `{"command":"read","input":"write"}`, RiskMutating},
		{"file", `{"command":"read","to":"write"}`, RiskMutating},
		{"file", `{"command":["read"]}`, RiskMutating},
		{"obsidian", `{"operation":"search","term":"x"}`, RiskReadOnly},
		{"obsidian", `{"operation":"","command":"write"}`, RiskMutating},
		{"cron", `{"command":"list"}`, RiskReadOnly},
		{"cron", `{"command":"add","type":"exec"}`, RiskPrivileged},
		{"local", `{"command":"read"}`, RiskPrivileged},
	} {
		if got := ClassifyTool(tt.tool, tt.args); got != tt.want {
			t.Errorf("ClassifyTool(%s, %s) = %s, want %s", tt.tool, tt.args, got, tt.want)
		}
	}
}

func TestCheckToolReportsSmallestRemainingBudget(t *testing.T) {
	t.Parallel()

	g := newTestGateway(t, Config{
		Limits: Limits{MaxTokensPerRun: 100, DailyTokens: 50, GlobalDailyTokens: 40, DailyCostUSD: 10, GlobalDailyCostUSD: 20},
		Rates:  map[string]Rate{"m": {InputPerMTok: 1e5}},
	})
	scope := Scope{ChatID: 1, RunID: "r"}
	if err := g.RecordUsage(scope, 30, 0, "m"); err != nil {
		t.Fatalf("RecordUsage() = %v", err)
	}
	d := g.CheckTool(context.Background(), ToolRequest{Scope: scope, Tool: "grep"})
	if !d.Allowed || d.RemainingTokens != 10 || math.Abs(d.RemainingCostUSD-7) > 1e-9 {
		t.Fatalf("decision = %+v", d)
	}
}

func TestDecisionsAreAuditedInEvidenceLedger(t *testing.T) {
	t.Parallel()

	store, err := storage.New(filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close() //nolint:errcheck
	g := newTestGateway(t, Config{DefaultPolicy: ToolPolicy{Deny: []string{"exec"}}, Audit: store.AddEvidenceEvent})

	scope := Scope{ChatID: 7, SessionKey: "session"}
	g.CheckTool(context.Background(), ToolRequest{Scope: scope, Tool: "grep"})
	g.CheckTool(context.Background(), ToolRequest{Scope: scope, Tool: "exec", Arguments: `{"command":"private-argument"}`})
	g.CheckTool(context.Background(), ToolRequest{Scope: Scope{ChatID: 8}, Tool: "grep"})

	events, err := store.ListEvidenceEvents("session", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Status != "allowed" || events[1].Status != "denied" {
		t.Fatalf("events = %+v", events)
	}
	line, err := evidence.JSONLine(events[1])
	if err != nil {
		t.Fatal(err)
	}
	if events[1].Type != EventPolicyDecision || !strings.Contains(string(line), "deny list") || strings.Contains(string(line), "private-argument") {
		t.Fatalf("audit event = %s", line)
	}
	if events, err = store.ListEvidenceEvents(Scope{ChatID: 8}.Key(), 10); err != nil || len(events) != 1 {
		t.Fatalf("sessionless decision was not audited: %v, %v", events, err)
	}
}

func TestAuditFailureDoesNotChangeDecision(t *testing.T) {
	t.Parallel()

	g := newTestGateway(t, Config{Audit: func(evidence.Event) error { return errors.New("ledger down") }})
	if d := g.CheckTool(context.Background(), ToolRequest{Tool: "grep"}); !d.Allowed {
		t.Fatalf("decision = %+v", d)
	}
}

type brokenStore struct{ err error }

func (s brokenStore) AddBudgetUsage(string, int64, int64, float64, ...string) error { return s.err }
func (s brokenStore) GetBudgetUsage(string, string) (storage.BudgetUsage, error) {
	return storage.BudgetUsage{}, s.err
}

func TestStoreFailureFailsClosedOnlyWithDailyCap(t *testing.T) {
	t.Parallel()

	ctx, broken := context.Background(), errors.New("disk full")
	capped := newTestGateway(t, Config{Limits: Limits{DailyTokens: 5}, Store: brokenStore{broken}})
	if err := capped.CheckBudget(ctx, Scope{}); !errors.Is(err, broken) {
		t.Errorf("CheckBudget() = %v", err)
	}
	if err := capped.RecordUsage(Scope{}, 1, 1, ""); !errors.Is(err, broken) {
		t.Errorf("RecordUsage() = %v", err)
	}
	if capped.CheckTool(ctx, ToolRequest{Tool: "grep"}).Allowed {
		t.Error("tool allowed although usage is unreadable")
	}

	open := newTestGateway(t, Config{Store: brokenStore{broken}})
	if err := open.RecordUsage(Scope{}, 1, 1, ""); err != nil {
		t.Errorf("uncapped RecordUsage() = %v", err)
	}
	if err := open.CheckBudget(ctx, Scope{}); err != nil {
		t.Errorf("uncapped CheckBudget() = %v", err)
	}
}

func TestCancelledContextIsDenied(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g := newTestGateway(t, Config{})
	if err := g.CheckBudget(ctx, Scope{}); !errors.Is(err, context.Canceled) {
		t.Errorf("CheckBudget() = %v", err)
	}
	if g.CheckTool(ctx, ToolRequest{Tool: "grep"}).Allowed {
		t.Error("tool allowed after cancellation")
	}
}

func TestEstimateCostUSD(t *testing.T) {
	t.Parallel()

	g := newTestGateway(t, Config{Rates: map[string]Rate{"vendor/My.Model": {InputPerMTok: 1, OutputPerMTok: 2}, "local": {}}})
	fallback := DefaultFallbackRate.InputPerMTok + DefaultFallbackRate.OutputPerMTok
	for model, want := range map[string]float64{
		"my-model":                    3,
		"other/my.model@20260101":     3,
		"local":                       0,
		"anthropic/claude-opus-5.6":   24,
		"claude-opus-5-6-20260101":    24,
		"claude-opus-5-6-experiment":  fallback,
		"completely-unknown":          fallback,
		"":                            fallback,
		"claude-sonnet-5-6-2026-01-1": fallback,
	} {
		if got := g.EstimateCostUSD(model, 1e6, 1e6); math.Abs(got-want) > 1e-9 {
			t.Errorf("EstimateCostUSD(%q) = %v, want %v", model, got, want)
		}
	}
	for model, rate := range DefaultRates() {
		if rate.InputPerMTok >= DefaultFallbackRate.InputPerMTok || rate.OutputPerMTok >= DefaultFallbackRate.OutputPerMTok {
			t.Errorf("%s costs more than the fallback rate", model)
		}
		if normalizeModel(model) != model {
			t.Errorf("rate key %q is not normalized", model)
		}
	}
	free := newTestGateway(t, Config{FallbackRate: &Rate{}})
	if got := free.EstimateCostUSD("unknown", 1, 1); got != 0 {
		t.Errorf("overridden fallback cost = %v", got)
	}
}

func TestNewRejectsInvalidConfig(t *testing.T) {
	t.Parallel()

	for name, cfg := range map[string]Config{
		"negative tokens":   {Limits: Limits{DailyTokens: -1}},
		"negative cost":     {Limits: Limits{GlobalDailyCostUSD: -1}},
		"not-a-number cost": {Limits: Limits{DailyCostUSD: math.NaN()}},
		"bad pattern":       {DefaultPolicy: ToolPolicy{Deny: []string{"[a"}}},
		"empty pattern":     {ProfilePolicies: map[string]ToolPolicy{"a": {Allow: []string{" "}}}},
		"bad risk":          {DefaultPolicy: ToolPolicy{MaxRisk: 9}},
		"duplicate profile": {ProfilePolicies: map[string]ToolPolicy{"a": {}, "A": {}}},
		"negative rate":     {Rates: map[string]Rate{"m": {InputPerMTok: -1}}},
		"negative fallback": {FallbackRate: &Rate{OutputPerMTok: -1}},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: New() accepted the config", name)
		}
	}
}
