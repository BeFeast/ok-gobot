package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Skill proposal statuses. A proposal starts as pending and leaves that state
// exactly once, through an explicit operator decision.
const (
	SkillProposalPending  = "pending"
	SkillProposalApproved = "approved"
	SkillProposalRejected = "rejected"
)

var (
	// ErrSkillProposalNotFound is returned when no proposal has the given ID.
	ErrSkillProposalNotFound = errors.New("skill proposal not found")
	// ErrSkillProposalNotPending is returned when a proposal was already decided.
	ErrSkillProposalNotPending = errors.New("skill proposal is not pending")
)

// SkillState is the operator's enable/disable decision for one skill. A skill
// without a row has never been decided on.
type SkillState struct {
	Name    string
	Enabled bool
	// Digest identifies the skill content that was enabled. Executable skills
	// run only while their content still matches it.
	Digest    string
	UpdatedAt string
}

// SkillProposal is a suggested skill waiting for, or resolved by, an operator.
type SkillProposal struct {
	ID          int64
	SkillName   string
	Description string
	// Source says where the proposal came from, for example "job:<id>".
	Source string
	// DraftPath is relative to the workspace's skill-drafts directory.
	DraftPath string
	Status    string
	Reason    string
	// Digest is the content that was installed. Empty until approval.
	Digest    string
	CreatedAt string
	DecidedAt string
}

func skillMigrations() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS skill_state (
			name       TEXT PRIMARY KEY,
			enabled    INTEGER NOT NULL,
			digest     TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS skill_proposals (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			skill_name  TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			source      TEXT NOT NULL DEFAULT '',
			draft_path  TEXT NOT NULL,
			status      TEXT NOT NULL DEFAULT 'pending',
			reason      TEXT NOT NULL DEFAULT '',
			digest      TEXT NOT NULL DEFAULT '',
			created_at  TEXT NOT NULL,
			decided_at  TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_skill_proposals_status ON skill_proposals(status, id)`,
	}
}

func skillTimestamp() string { return time.Now().UTC().Format(time.RFC3339) }

const upsertSkillState = `
	INSERT INTO skill_state (name, enabled, digest, updated_at)
	VALUES (?, ?, ?, ?)
	ON CONFLICT(name) DO UPDATE SET
		enabled    = excluded.enabled,
		digest     = excluded.digest,
		updated_at = excluded.updated_at`

// SetSkillState records an operator's enable/disable decision.
func (s *Store) SetSkillState(name string, enabled bool, digest string) error {
	_, err := s.db.Exec(upsertSkillState, name, boolToInt(enabled), digest, skillTimestamp())
	return err
}

// GetSkillState returns the stored decision for a skill, or nil if none exists.
func (s *Store) GetSkillState(name string) (*SkillState, error) {
	var st SkillState
	err := s.db.QueryRow(`SELECT name, enabled, digest, updated_at FROM skill_state WHERE name = ?`, name).
		Scan(&st.Name, &st.Enabled, &st.Digest, &st.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// ListSkillStates returns every stored decision keyed by skill name.
func (s *Store) ListSkillStates() (map[string]SkillState, error) {
	rows, err := s.db.Query(`SELECT name, enabled, digest, updated_at FROM skill_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck

	states := make(map[string]SkillState)
	for rows.Next() {
		var st SkillState
		if err := rows.Scan(&st.Name, &st.Enabled, &st.Digest, &st.UpdatedAt); err != nil {
			return nil, err
		}
		states[st.Name] = st
	}
	return states, rows.Err()
}

// CreateSkillProposal stores a new proposal. It is always pending: the status,
// reason and digest of p are ignored.
func (s *Store) CreateSkillProposal(p SkillProposal) (int64, error) {
	if p.SkillName == "" || p.DraftPath == "" {
		return 0, fmt.Errorf("skill proposal needs a skill name and a draft path")
	}
	res, err := s.db.Exec(`
		INSERT INTO skill_proposals (skill_name, description, source, draft_path, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		p.SkillName, p.Description, p.Source, p.DraftPath, SkillProposalPending, skillTimestamp())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

const selectSkillProposal = `
	SELECT id, skill_name, description, source, draft_path, status, reason, digest, created_at, decided_at
	FROM skill_proposals`

func scanSkillProposal(scan func(...any) error) (SkillProposal, error) {
	var p SkillProposal
	err := scan(&p.ID, &p.SkillName, &p.Description, &p.Source, &p.DraftPath,
		&p.Status, &p.Reason, &p.Digest, &p.CreatedAt, &p.DecidedAt)
	return p, err
}

// GetSkillProposal returns one proposal or ErrSkillProposalNotFound.
func (s *Store) GetSkillProposal(id int64) (*SkillProposal, error) {
	p, err := scanSkillProposal(s.db.QueryRow(selectSkillProposal+` WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSkillProposalNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ListSkillProposals returns proposals newest first. An empty status lists all.
func (s *Store) ListSkillProposals(status string, limit int) ([]SkillProposal, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(selectSkillProposal+`
		WHERE (? = '' OR status = ?)
		ORDER BY id DESC LIMIT ?`, status, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck

	var out []SkillProposal
	for rows.Next() {
		p, err := scanSkillProposal(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ApproveSkillProposal marks a pending proposal approved and enables the skill
// with the installed digest, in one transaction.
func (s *Store) ApproveSkillProposal(id int64, digest string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck

	if err := decideSkillProposal(tx, id, SkillProposalApproved, "", digest); err != nil {
		return err
	}
	var name string
	if err := tx.QueryRow(`SELECT skill_name FROM skill_proposals WHERE id = ?`, id).Scan(&name); err != nil {
		return err
	}
	if _, err := tx.Exec(upsertSkillState, name, 1, digest, skillTimestamp()); err != nil {
		return err
	}
	return tx.Commit()
}

// RejectSkillProposal marks a pending proposal rejected.
func (s *Store) RejectSkillProposal(id int64, reason string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck

	if err := decideSkillProposal(tx, id, SkillProposalRejected, reason, ""); err != nil {
		return err
	}
	return tx.Commit()
}

// decideSkillProposal moves a proposal out of pending. The status condition in
// the UPDATE makes a second decision fail even across processes.
func decideSkillProposal(tx *sql.Tx, id int64, status, reason, digest string) error {
	res, err := tx.Exec(`
		UPDATE skill_proposals SET status = ?, reason = ?, digest = ?, decided_at = ?
		WHERE id = ? AND status = ?`,
		status, reason, digest, skillTimestamp(), id, SkillProposalPending)
	if err != nil {
		return err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 1 {
		return nil
	}
	var exists int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM skill_proposals WHERE id = ?`, id).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return ErrSkillProposalNotFound
	}
	return ErrSkillProposalNotPending
}
