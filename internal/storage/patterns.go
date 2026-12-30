package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"ok-gobot/internal/evidence"
	"ok-gobot/internal/reliability"
)

// ChatActivityRow holds aggregated activity stats for a single chat.
type ChatActivityRow struct {
	ChatID       int64
	AgentID      string
	MessageCount int
	LastActive   string
}

// GetChatActivityStats returns per-chat message counts and last-active times
// across both legacy and v2 session tables.
func (s *Store) GetChatActivityStats(limit int) ([]ChatActivityRow, error) {
	if limit <= 0 {
		limit = 50
	}

	rows, err := s.db.Query(`
		SELECT
			COALESCE(sr.chat_id, 0) AS chat_id,
			sv.agent_id,
			sv.message_count,
			sv.updated_at
		FROM sessions_v2 sv
		LEFT JOIN session_routes sr ON sr.session_key = sv.session_key
		WHERE sv.message_count > 0
		ORDER BY sv.updated_at DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ChatActivityRow
	for rows.Next() {
		var r ChatActivityRow
		if err := rows.Scan(&r.ChatID, &r.AgentID, &r.MessageCount, &r.LastActive); err != nil {
			continue
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UserMessageRow holds a single user message with its timestamp.
type UserMessageRow struct {
	SessionKey string
	Content    string
	CreatedAt  string
}

// GetRecentUserMessages returns the most recent user-role messages across all
// sessions. This feeds the keyword/topic analysis in the role recommender.
func (s *Store) GetRecentUserMessages(limit int) ([]UserMessageRow, error) {
	if limit <= 0 {
		limit = 200
	}

	rows, err := s.db.Query(`
		SELECT session_key, content, created_at
		FROM session_messages_v2
		WHERE role = 'user'
		ORDER BY created_at DESC
		LIMIT ?
	`, limit)
	if err != nil {
		// Fall back to legacy table if v2 table is empty or broken.
		return s.getRecentUserMessagesLegacy(limit)
	}
	defer rows.Close()

	var out []UserMessageRow
	for rows.Next() {
		var r UserMessageRow
		if err := rows.Scan(&r.SessionKey, &r.Content, &r.CreatedAt); err != nil {
			continue
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// If v2 is empty, try legacy.
	if len(out) == 0 {
		return s.getRecentUserMessagesLegacy(limit)
	}
	return out, nil
}

func (s *Store) getRecentUserMessagesLegacy(limit int) ([]UserMessageRow, error) {
	rows, err := s.db.Query(`
		SELECT CAST(chat_id AS TEXT), content, created_at
		FROM session_messages
		WHERE role = 'user'
		ORDER BY created_at DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []UserMessageRow
	for rows.Next() {
		var r UserMessageRow
		if err := rows.Scan(&r.SessionKey, &r.Content, &r.CreatedAt); err != nil {
			continue
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CronJobSummary returns all cron jobs (enabled or not). It wraps GetCronJobs
// so callers in the recommend package need only one import.
func (s *Store) CronJobSummary() ([]CronJob, error) {
	return s.GetCronJobs()
}

// JobKindCounts returns how many durable jobs exist per kind.
func (s *Store) JobKindCounts(limit int) (map[string]int, error) {
	if limit <= 0 {
		limit = 50
	}

	rows, err := s.db.Query(`
		SELECT kind, COUNT(*) AS cnt
		FROM jobs
		GROUP BY kind
		ORDER BY cnt DESC
		LIMIT ?
	`, limit)
	if err != nil {
		if err == sql.ErrNoRows {
			return map[string]int{}, nil
		}
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]int)
	for rows.Next() {
		var kind string
		var cnt int
		if err := rows.Scan(&kind, &cnt); err != nil {
			continue
		}
		out[kind] = cnt
	}
	return out, rows.Err()
}

func patternMigrations() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS weakness_patterns (
			cluster_id TEXT PRIMARY KEY,
			cause TEXT NOT NULL,
			mechanism TEXT NOT NULL,
			model TEXT NOT NULL,
			backend TEXT NOT NULL,
			subject TEXT NOT NULL,
			support INTEGER NOT NULL CHECK (support > 0),
			representatives TEXT NOT NULL,
			symptoms TEXT NOT NULL,
			evidence_refs TEXT NOT NULL,
			last_seen DATETIME NOT NULL,
			mined_at DATETIME NOT NULL
		)`,
	}
}

// WeaknessSignature contains the dimensions used for exact clustering.
type WeaknessSignature struct {
	Cause     reliability.FailureCategory `json:"cause"`
	Mechanism string                      `json:"mechanism"`
	Model     string                      `json:"model"`
	Backend   string                      `json:"backend"`
	Subject   string                      `json:"subject,omitempty"` // e.g. the repeatedly failing tool
}

// RunKey identifies a representative job or chat turn.
type RunKey struct {
	JobID      string `json:"job_id,omitempty"`
	SessionKey string `json:"session_key,omitempty"`
	TaskID     string `json:"task_id,omitempty"`
}

type WeaknessPattern struct {
	ClusterID         string
	Signature         WeaknessSignature
	Support           int
	Representatives   []RunKey
	Symptoms          string
	EvidenceRefs      []int64
	LastSeen, MinedAt time.Time
}

// WeaknessObservation links a cluster to an observed failed run. For legacy
// runs without ledger records, Source is appended to the ledger on commit.
type WeaknessObservation struct {
	Run    FailedRun
	Source evidence.Event
}

// CommitWeaknessMining stores the report, patterns and any missing source
// evidence in the same transaction. Each signature keeps its latest result.
func (s *Store) CommitWeaknessMining(ctx context.Context, report evidence.Event, patterns []WeaknessPattern, missing map[string][]WeaknessObservation) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// The report is the first write, so concurrent runs serialize before
	// looking up or creating source events for older runs.
	if _, err := insertEvidenceEvent(tx, report); err != nil {
		return err
	}
	for i := range patterns {
		p := &patterns[i]
		if !reliability.ValidFailureCategory(p.Signature.Cause) {
			return fmt.Errorf("invalid weakness cause")
		}
		for _, observation := range missing[p.ClusterID] {
			id, err := weaknessSourceID(tx, observation)
			if err != nil {
				return err
			}
			p.EvidenceRefs = append(p.EvidenceRefs, id)
		}
		if len(p.EvidenceRefs) == 0 {
			return fmt.Errorf("weakness pattern requires evidence")
		}
		representatives, err := json.Marshal(p.Representatives)
		if err != nil {
			return err
		}
		refs, err := json.Marshal(p.EvidenceRefs)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO weakness_patterns
				(cluster_id,cause,mechanism,model,backend,subject,support,representatives,symptoms,evidence_refs,last_seen,mined_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(cluster_id) DO UPDATE SET support=excluded.support,
				representatives=excluded.representatives, symptoms=excluded.symptoms,
				evidence_refs=excluded.evidence_refs, last_seen=excluded.last_seen, mined_at=excluded.mined_at
			WHERE excluded.mined_at >= weakness_patterns.mined_at
		`, p.ClusterID, p.Signature.Cause, p.Signature.Mechanism, p.Signature.Model, p.Signature.Backend,
			p.Signature.Subject, p.Support, string(representatives), p.Symptoms, string(refs),
			p.LastSeen.UTC().Format(time.DateTime), p.MinedAt.UTC().Format("2006-01-02 15:04:05.000000000"))
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func weaknessSourceID(tx *sql.Tx, observation WeaknessObservation) (int64, error) {
	var id int64
	run := observation.Run
	var row *sql.Row
	if run.MetricID == 0 {
		row = tx.QueryRow(`SELECT id FROM evidence_events WHERE event_type=? AND job_id=? LIMIT 1`,
			evidence.EventFailureSource, run.TaskID)
	} else {
		row = tx.QueryRow(`SELECT id FROM evidence_events WHERE event_type=? AND session_key=? AND job_id=''
			AND json_extract(payload,'$.metric_id')=? LIMIT 1`, evidence.EventFailureSource, observation.Source.SessionKey, run.MetricID)
	}
	if err := row.Scan(&id); err != sql.ErrNoRows {
		return id, err
	}
	return insertEvidenceEvent(tx, observation.Source)
}

// ListWeaknessPatterns returns persisted clusters ranked by support and recency.
func (s *Store) ListWeaknessPatterns(ctx context.Context) ([]WeaknessPattern, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT cluster_id,cause,mechanism,model,backend,subject,support,representatives,symptoms,evidence_refs,last_seen,mined_at
		FROM weakness_patterns ORDER BY support DESC, last_seen DESC, cluster_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var patterns []WeaknessPattern
	for rows.Next() {
		var p WeaknessPattern
		var keys, refs string
		if err := rows.Scan(&p.ClusterID, &p.Signature.Cause, &p.Signature.Mechanism, &p.Signature.Model,
			&p.Signature.Backend, &p.Signature.Subject, &p.Support, &keys, &p.Symptoms, &refs, &p.LastSeen, &p.MinedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(keys), &p.Representatives); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(refs), &p.EvidenceRefs); err != nil {
			return nil, err
		}
		patterns = append(patterns, p)
	}
	return patterns, rows.Err()
}
