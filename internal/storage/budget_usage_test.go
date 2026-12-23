package storage

import (
	"math"
	"path/filepath"
	"sync"
	"testing"
)

func mustBudgetUsage(t *testing.T, store *Store, day, scope string) BudgetUsage {
	t.Helper()
	usage, err := store.GetBudgetUsage(day, scope)
	if err != nil {
		t.Fatalf("GetBudgetUsage(%s, %s) failed: %v", day, scope, err)
	}
	return usage
}

func TestBudgetUsageMigratesExistingDatabaseAndSurvivesReopen(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	seedLegacyDB(t, dbPath)

	store, err := New(dbPath)
	if err != nil {
		t.Fatalf("New() on legacy database failed: %v", err)
	}
	if !tableExists(t, store.DB(), "budget_usage") {
		t.Fatal("budget_usage was not created on an existing database")
	}
	if err := store.AddBudgetUsage("2026-01-02", 10, 5, 0.25, "chat"); err != nil {
		t.Fatalf("AddBudgetUsage() failed: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() failed: %v", err)
	}

	reopened, err := New(dbPath)
	if err != nil {
		t.Fatalf("New() reopen failed: %v", err)
	}
	defer reopened.Close() //nolint:errcheck
	want := BudgetUsage{Day: "2026-01-02", Scope: "chat", PromptTokens: 10, CompletionTokens: 5, CostUSD: 0.25, Calls: 1}
	if got := mustBudgetUsage(t, reopened, "2026-01-02", "chat"); got != want {
		t.Fatalf("usage after reopen = %+v, want %+v", got, want)
	}
}

func TestBudgetUsageIsolatesDaysAndAggregatesScopes(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	add := func(day string, prompt, completion int64, cost float64, scopes ...string) {
		t.Helper()
		if err := store.AddBudgetUsage(day, prompt, completion, cost, scopes...); err != nil {
			t.Fatalf("AddBudgetUsage() failed: %v", err)
		}
	}
	add("2026-01-01", 100, 10, 1, "a", "global")
	add("2026-01-02", 1, 2, 0.25, "a", "global")
	add("2026-01-02", 3, 4, 0.5, "b", "global", "global") // a repeated scope counts once

	if got := mustBudgetUsage(t, store, "2026-01-02", "a"); got.TotalTokens() != 3 || got.Calls != 1 {
		t.Fatalf("scope a on day 2 = %+v", got)
	}
	want := BudgetUsage{Day: "2026-01-02", Scope: "global", PromptTokens: 4, CompletionTokens: 6, CostUSD: 0.75, Calls: 2}
	if got := mustBudgetUsage(t, store, "2026-01-02", "global"); got != want {
		t.Fatalf("aggregate on day 2 = %+v, want %+v", got, want)
	}
	if got := mustBudgetUsage(t, store, "2026-01-01", "global"); got.TotalTokens() != 110 {
		t.Fatalf("aggregate on day 1 = %+v", got)
	}
	if got := mustBudgetUsage(t, store, "2026-01-03", "a"); got.TotalTokens() != 0 || got.Calls != 0 {
		t.Fatalf("unused day = %+v, want zero counters", got)
	}
}

func TestBudgetUsageConcurrentIncrementsAreAtomic(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	const workers, perWorker = 4, 10
	var wg sync.WaitGroup
	errs := make(chan error, workers*perWorker)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWorker {
				errs <- store.AddBudgetUsage("2026-01-02", 2, 1, 0.5, "chat", "global")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("AddBudgetUsage() failed: %v", err)
		}
	}
	for _, scope := range []string{"chat", "global"} {
		got := mustBudgetUsage(t, store, "2026-01-02", scope)
		if got.PromptTokens != 80 || got.CompletionTokens != 40 || got.CostUSD != 20 || got.Calls != 40 {
			t.Fatalf("%s usage = %+v", scope, got)
		}
	}
}

func TestAddBudgetUsageRejectsInvalidInput(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	const day = "2026-01-02"
	for name, err := range map[string]error{
		"day":               store.AddBudgetUsage("02.01.2026", 1, 1, 0, "a"),
		"negative tokens":   store.AddBudgetUsage(day, -1, 1, 0, "a"),
		"negative cost":     store.AddBudgetUsage(day, 1, 1, -1, "a"),
		"not-a-number cost": store.AddBudgetUsage(day, 1, 1, math.NaN(), "a"),
		"no scope":          store.AddBudgetUsage(day, 1, 1, 0),
		"blank scope":       store.AddBudgetUsage(day, 1, 1, 0, "a", " "),
	} {
		if err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if got := mustBudgetUsage(t, store, day, "a"); got.Calls != 0 {
		t.Fatalf("rejected input was recorded: %+v", got)
	}
}
