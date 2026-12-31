package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"ok-gobot/internal/evidence"
)

const ProposalEvidenceSession = "evolution:proposals"

type ProposalAudit struct {
	TargetedPatternID string   `json:"targeted_pattern_id"`
	EditedSection     string   `json:"edited_section"`
	ExpectedEffect    string   `json:"expected_effect"`
	RegressionRisks   []string `json:"regression_risks"`
	DiffHash          string   `json:"diff_hash"`
}

type ProposalSummary struct {
	ProposalAudit
	Outcome string `json:"outcome"`
}

type ProposalOutcome string

const (
	ProposalAccepted ProposalOutcome = "accepted"
	ProposalRejected ProposalOutcome = "rejected"
)

const proposalTable = `CREATE TABLE IF NOT EXISTS evolution_proposals (
	cycle_id TEXT NOT NULL,
	ordinal INTEGER NOT NULL,
	targeted_pattern_id TEXT NOT NULL,
	edited_section TEXT NOT NULL,
	expected_effect TEXT NOT NULL,
	regression_risks TEXT NOT NULL,
	diff_hash TEXT NOT NULL,
	outcome TEXT NOT NULL DEFAULT 'pending' CHECK (outcome IN ('pending', 'accepted', 'rejected')),
	PRIMARY KEY (cycle_id, ordinal)
)`

func (s *Store) HasRejectedProposalDiff(ctx context.Context, hash string) (bool, error) {
	var rejected bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM evolution_proposals WHERE outcome = 'rejected' AND diff_hash = ?)`,
		hash).Scan(&rejected)
	return rejected, err
}

// RecordProposal commits the audit and its evidence event together. ok is false
// if this diff was rejected while the cycle was in progress.
func (s *Store) RecordProposal(ctx context.Context, cycle string, ordinal int, audit ProposalAudit) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	risks, err := json.Marshal(audit.RegressionRisks)
	if err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO evolution_proposals
			(cycle_id, ordinal, targeted_pattern_id, edited_section, expected_effect, regression_risks, diff_hash)
		SELECT ?, ?, ?, ?, ?, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM evolution_proposals WHERE outcome = 'rejected' AND diff_hash = ?)`,
		cycle, ordinal, audit.TargetedPatternID, audit.EditedSection, audit.ExpectedEffect, string(risks), audit.DiffHash, audit.DiffHash)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if _, err := insertEvidenceEvent(tx, evidence.Event{
		SessionKey: ProposalEvidenceSession,
		Type:       evidence.EventProposalCreated,
		Status:     "created",
		Summary:    "Created candidate for " + audit.EditedSection,
		Payload: map[string]any{
			"cycle_id":                cycle,
			"ordinal":                 ordinal,
			"targeted_pattern_prefix": audit.TargetedPatternID[:min(len(audit.TargetedPatternID), 12)],
			"edited_section":          audit.EditedSection,
			"expected_effect":         audit.ExpectedEffect,
			"regression_risks":        audit.RegressionRisks,
			"diff_hash_prefix":        audit.DiffHash[:min(len(audit.DiffHash), 12)],
		},
	}); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// SetProposalOutcome records a downstream disposition for future proposal cycles.
func (s *Store) SetProposalOutcome(ctx context.Context, cycle string, ordinal int, outcome ProposalOutcome) error {
	if outcome != ProposalAccepted && outcome != ProposalRejected {
		return fmt.Errorf("invalid proposal outcome")
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE evolution_proposals SET outcome = ? WHERE cycle_id = ? AND ordinal = ? AND outcome IN ('pending', ?)`,
		outcome, cycle, ordinal, outcome)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("proposal does not exist or already has a different outcome")
	}
	return nil
}

func (s *Store) RecentProposalOutcomes(ctx context.Context, limitPerOutcome int) ([]ProposalSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT targeted_pattern_id, edited_section, expected_effect, regression_risks, diff_hash, outcome
		FROM (
			SELECT *, rowid AS proposal_order, ROW_NUMBER() OVER (PARTITION BY outcome ORDER BY rowid DESC) AS rank
			FROM evolution_proposals WHERE outcome <> 'pending'
		)
		WHERE rank <= ? ORDER BY proposal_order DESC`, limitPerOutcome)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var summaries []ProposalSummary
	for rows.Next() {
		var summary ProposalSummary
		var risks string
		if err := rows.Scan(&summary.TargetedPatternID, &summary.EditedSection, &summary.ExpectedEffect, &risks,
			&summary.DiffHash, &summary.Outcome); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(risks), &summary.RegressionRisks); err != nil {
			return nil, err
		}
		summaries = append(summaries, summary)
	}
	return summaries, rows.Err()
}

const automaticProposalState = "evolution.last_automatic_proposal"

// ClaimAutomaticProposalCycle atomically reserves one attempt when enough tasks
// have finished and the previous cycle is outside the cooldown.
func (s *Store) ClaimAutomaticProposalCycle(now time.Time, interval time.Duration, taskThreshold int) (bool, error) {
	result, err := s.db.Exec(`
		INSERT INTO app_state (key, value)
		SELECT ?, ?
		WHERE (SELECT COUNT(*) FROM evolution_metrics WHERE created_at >=
			COALESCE((SELECT value FROM app_state WHERE key = ?), '')) >= ?
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
		WHERE app_state.value <= ?`,
		automaticProposalState, now.UTC().Format(time.DateTime), automaticProposalState, taskThreshold,
		now.Add(-interval).UTC().Format(time.DateTime))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
