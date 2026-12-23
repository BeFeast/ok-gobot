package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// BudgetUsage is the model usage accumulated by one budget scope on one UTC day.
type BudgetUsage struct {
	Day              string // UTC day, YYYY-MM-DD
	Scope            string
	PromptTokens     int64
	CompletionTokens int64
	CostUSD          float64
	Calls            int64
}

// TotalTokens returns prompt plus completion tokens.
func (u BudgetUsage) TotalTokens() int64 {
	return u.PromptTokens + u.CompletionTokens
}

func (s *Store) migrateBudgetUsage() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS budget_usage (
		day               TEXT NOT NULL,
		scope             TEXT NOT NULL,
		prompt_tokens     INTEGER NOT NULL DEFAULT 0,
		completion_tokens INTEGER NOT NULL DEFAULT 0,
		cost_usd          REAL NOT NULL DEFAULT 0,
		calls             INTEGER NOT NULL DEFAULT 0,
		updated_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (day, scope)
	);`); err != nil {
		return fmt.Errorf("budget usage migration failed: %w", err)
	}
	return nil
}

// AddBudgetUsage adds one model call to every given scope for a UTC day
// (YYYY-MM-DD). A single statement updates all scopes, so a chat bucket and an
// aggregate bucket can never disagree and concurrent increments are not lost.
// Repeated scopes are counted once.
func (s *Store) AddBudgetUsage(day string, promptTokens, completionTokens int64, costUSD float64, scopes ...string) error {
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return fmt.Errorf("invalid budget usage day %q: %w", day, err)
	}
	if promptTokens < 0 || completionTokens < 0 {
		return errors.New("budget usage tokens must not be negative")
	}
	if costUSD < 0 || math.IsNaN(costUSD) || math.IsInf(costUSD, 0) {
		return errors.New("budget usage cost must be a finite, non-negative number")
	}

	var values []string
	var args []any
	seen := make(map[string]struct{}, len(scopes))
	for _, scope := range scopes {
		if strings.TrimSpace(scope) == "" {
			return errors.New("budget usage scope is required")
		}
		if _, ok := seen[scope]; ok {
			continue
		}
		seen[scope] = struct{}{}
		values = append(values, "(?, ?, ?, ?, ?, 1)")
		args = append(args, day, scope, promptTokens, completionTokens, costUSD)
	}
	if len(values) == 0 {
		return errors.New("budget usage scope is required")
	}

	_, err := s.db.Exec(`
		INSERT INTO budget_usage (day, scope, prompt_tokens, completion_tokens, cost_usd, calls)
		VALUES `+strings.Join(values, ", ")+`
		ON CONFLICT(day, scope) DO UPDATE SET
			prompt_tokens     = prompt_tokens + excluded.prompt_tokens,
			completion_tokens = completion_tokens + excluded.completion_tokens,
			cost_usd          = cost_usd + excluded.cost_usd,
			calls             = calls + excluded.calls,
			updated_at        = CURRENT_TIMESTAMP
	`, args...)
	if err != nil {
		return fmt.Errorf("add budget usage: %w", err)
	}
	return nil
}

// GetBudgetUsage returns the usage of one scope on one UTC day. A scope without
// recorded usage yields zero counters and no error.
func (s *Store) GetBudgetUsage(day, scope string) (BudgetUsage, error) {
	usage := BudgetUsage{Day: day, Scope: scope}
	err := s.db.QueryRow(`
		SELECT prompt_tokens, completion_tokens, cost_usd, calls
		FROM budget_usage
		WHERE day = ? AND scope = ?
	`, day, scope).Scan(&usage.PromptTokens, &usage.CompletionTokens, &usage.CostUSD, &usage.Calls)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return BudgetUsage{}, fmt.Errorf("get budget usage: %w", err)
	}
	return usage, nil
}
