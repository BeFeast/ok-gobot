package storage

import (
	"database/sql"
	"fmt"
	"time"

	"ok-gobot/internal/evidence"
)

type Proposal struct {
	ID        int64
	Candidate string
	Score     float64
	CreatedAt int64
}

func (s *Store) CreateProposal(candidate string, score float64, oversized bool) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRow(`INSERT INTO proposal_decision(candidate,score,created_at) VALUES(?,?,?)
		ON CONFLICT DO NOTHING RETURNING id`, candidate, score, time.Now().UnixMilli()).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if oversized {
		if err := decideProposal(tx, id, "auto-reject", time.Now()); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

func (s *Store) PendingProposal() (*Proposal, error) {
	var proposal Proposal
	err := s.db.QueryRow(`SELECT id,candidate,score,created_at FROM proposal_decision WHERE status='pending'`).Scan(
		&proposal.ID, &proposal.Candidate, &proposal.Score, &proposal.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &proposal, err
}

func (s *Store) DecideProposal(id int64, decision string, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := decideProposal(tx, id, decision, now); err != nil {
		return err
	}
	return tx.Commit()
}

func decideProposal(tx *sql.Tx, id int64, decision string, now time.Time) error {
	status, source := "rejected", "telegram"
	switch decision {
	case "approve":
		status = "approved"
	case "reject":
	case "timeout":
		source = "timer"
	case "auto-reject":
		source = "max_diff_percent"
	case "gate-required":
		source = "non_regression_gate"
	default:
		return fmt.Errorf("invalid proposal decision %q", decision)
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	result, err := tx.Exec(`UPDATE proposal_decision SET status=?, decision=?, source=?, decided_at=? WHERE id=? AND status='pending'`, status, decision, source, stamp, id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return sql.ErrNoRows
	}
	_, err = insertEvidenceEvent(tx, evidence.Event{SessionKey: "evolution", Type: evidence.EventProposalDecision, CreatedAt: stamp,
		Payload: map[string]any{"proposal_id": id, "decision": decision, "source": source, "timestamp": stamp}})
	return err
}
