package storage

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"ok-gobot/internal/evidence"
)

// EvolutionMetric records per-task execution metrics for the evolution loop.
type EvolutionMetric struct {
	ID         int64
	TaskID     string
	SessionKey string
	Success    bool
	Tokens     int
	DurationMS int64
	Retries    int
	ToolCalls  []string // tool names used during the task
	CreatedAt  string
}

// EvolutionVersion records a versioned agent config snapshot.
type EvolutionVersion struct {
	ID             int64
	Version        int
	ConfigHash     string
	BenchmarkScore float64
	PromotedAt     string
	RolledBackAt   string // empty if not rolled back
	Notes          string
}

// evolutionMigrations returns DDL statements for the evolution tables.
// These are appended to the main migration list via AddEvolutionMigrations.
func evolutionMigrations() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS evolution_baselines (
 cache_key TEXT PRIMARY KEY,
 report BLOB NOT NULL
 )`,
		proposalTable,
		`CREATE INDEX IF NOT EXISTS idx_evolution_proposals_rejected ON evolution_proposals(diff_hash) WHERE outcome = 'rejected'`,
		`CREATE TABLE IF NOT EXISTS proposal_decision (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			candidate TEXT NOT NULL, score REAL NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending', created_at INTEGER NOT NULL,
			decision TEXT, source TEXT, decided_at TEXT
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS one_pending_evolution ON proposal_decision(status) WHERE status='pending'`,
		`CREATE TABLE IF NOT EXISTS evolution_metrics (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			task_id     TEXT NOT NULL,
			session_key TEXT NOT NULL DEFAULT '',
			success     INTEGER NOT NULL DEFAULT 0,
			tokens      INTEGER NOT NULL DEFAULT 0,
			duration_ms INTEGER NOT NULL DEFAULT 0,
			retries     INTEGER NOT NULL DEFAULT 0,
			tool_calls  TEXT NOT NULL DEFAULT '[]',
			created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_evolution_metrics_task_id ON evolution_metrics(task_id)`,
		`CREATE INDEX IF NOT EXISTS idx_evolution_metrics_created ON evolution_metrics(created_at)`,
		`CREATE TABLE IF NOT EXISTS evolution_versions (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			version         INTEGER NOT NULL UNIQUE,
			config_hash     TEXT NOT NULL DEFAULT '',
			benchmark_score REAL NOT NULL DEFAULT 0,
			promoted_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			rolled_back_at  DATETIME NOT NULL DEFAULT '',
			notes           TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS evolution_snapshots (
			version INTEGER PRIMARY KEY REFERENCES evolution_versions(version),
			proposal_id INTEGER NOT NULL UNIQUE REFERENCES proposal_decision(id),
			manifest_hash TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_evolution_versions_version ON evolution_versions(version)`,
	}
}

// RecordTaskMetric persists a single task execution metric.
func (s *Store) RecordTaskMetric(m EvolutionMetric) error {
	toolCallsJSON, err := json.Marshal(m.ToolCalls)
	if err != nil {
		toolCallsJSON = []byte("[]")
	}

	success := 0
	if m.Success {
		success = 1
	}

	_, err = s.db.Exec(`
		INSERT INTO evolution_metrics
			(task_id, session_key, success, tokens, duration_ms, retries, tool_calls, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`,
		m.TaskID,
		m.SessionKey,
		success,
		m.Tokens,
		m.DurationMS,
		m.Retries,
		string(toolCallsJSON),
		time.Now().UTC().Format("2006-01-02 15:04:05"),
	)
	return err
}

// CountTaskMetricsSince returns the number of metrics recorded since a given time.
func (s *Store) CountTaskMetricsSince(since time.Time) (int, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM evolution_metrics WHERE created_at >= ?`,
		since.UTC().Format("2006-01-02 15:04:05"),
	).Scan(&count)
	return count, err
}

// GetTaskMetricsSince returns all metrics recorded since a given time.
func (s *Store) GetTaskMetricsSince(since time.Time, limit int) ([]EvolutionMetric, error) {
	if limit <= 0 {
		limit = 1000
	}
	rows, err := s.db.Query(`
		SELECT id, task_id, session_key, success, tokens, duration_ms, retries, tool_calls, created_at
		FROM evolution_metrics
		WHERE created_at >= ?
		ORDER BY created_at DESC
		LIMIT ?
	`, since.UTC().Format("2006-01-02 15:04:05"), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMetrics(rows)
}

// GetRecentTaskMetrics returns the most recent N task metrics.
func (s *Store) GetRecentTaskMetrics(limit int) ([]EvolutionMetric, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.Query(`
		SELECT id, task_id, session_key, success, tokens, duration_ms, retries, tool_calls, created_at
		FROM evolution_metrics
		ORDER BY created_at DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMetrics(rows)
}

func scanMetrics(rows *sql.Rows) ([]EvolutionMetric, error) {
	var out []EvolutionMetric
	for rows.Next() {
		var m EvolutionMetric
		var success int
		var toolCallsJSON string
		if err := rows.Scan(
			&m.ID, &m.TaskID, &m.SessionKey, &success,
			&m.Tokens, &m.DurationMS, &m.Retries, &toolCallsJSON, &m.CreatedAt,
		); err != nil {
			return nil, err
		}
		m.Success = success != 0
		if err := json.Unmarshal([]byte(toolCallsJSON), &m.ToolCalls); err != nil {
			m.ToolCalls = nil
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) EvolutionManifestHash(version int) (string, error) {
	var hash string
	err := s.db.QueryRow("SELECT manifest_hash FROM evolution_snapshots WHERE version=?", version).Scan(&hash)
	return hash, err
}

// EvolutionFlags reads the existing safety flags under the version write lock.
type EvolutionFlags struct{ tx *sql.Tx }

func (f EvolutionFlags) IsEmergencyStopEnabled() (bool, error) {
	stopped, _, err := flagState(f.tx, emergencyStopStateKey)
	return stopped, err
}

func (f EvolutionFlags) IsEvolutionPaused() (bool, error) {
	paused, _, err := flagState(f.tx, evolutionPausedKey)
	return paused, err
}

type EvolutionChange struct {
	Active       int
	Version      EvolutionVersion
	ProposalID   int64 // zero restores the pre-apply snapshot
	Parent       int
	ManifestHash string
}

// CommitEvolution serializes CLI and runtime writers. Stage the ledger before
// publishing, then compensate the rename if SQLite cannot commit.
func (s *Store) CommitEvolution(change EvolutionChange, publish func(EvolutionFlags) error, undo func() error) error {
	active, v, proposalID := change.Active, change.Version, change.ProposalID
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Acquire the SQLite write lock before checking the active version.
	if _, err = tx.Exec("UPDATE evolution_versions SET notes=notes WHERE 0"); err != nil {
		return err
	}
	var current int
	if err = tx.QueryRow(`SELECT COALESCE(MAX(version),0) FROM evolution_versions WHERE rolled_back_at=''`).Scan(&current); err != nil {
		return err
	}
	if current != active {
		return errors.New("active evolution version changed")
	}
	now := time.Now()
	event := evidence.Event{SessionKey: "evolution", CreatedAt: now.UTC().Format(time.RFC3339Nano), Payload: map[string]any{"version": v.Version, "previous": active}}
	if proposalID != 0 {
		if err = decideProposal(tx, proposalID, "approve", now); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("proposal not pending: %w", err)
			}
			return fmt.Errorf("record approval: %w", err)
		}
		event.Type = evidence.EventEvolutionApply
		event.Payload["proposal_id"] = proposalID
		_, err = tx.Exec(`INSERT INTO evolution_versions(version,config_hash,benchmark_score,notes) VALUES(?,?,?,?)`, v.Version, v.ConfigHash, v.BenchmarkScore, v.Notes)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO evolution_snapshots(version,proposal_id,manifest_hash) VALUES(?,?,?)`, v.Version, proposalID, change.ManifestHash)
		if err != nil {
			return fmt.Errorf("record approved snapshot: %w", err)
		}
	} else {
		event.Type = evidence.EventEvolutionRollback
		event.Payload["active"] = change.Parent
		_, err = tx.Exec(`UPDATE evolution_versions SET rolled_back_at=CURRENT_TIMESTAMP
			WHERE version>=? AND rolled_back_at=''`, v.Version)
		if err != nil {
			return err
		}
	}
	if _, err = insertEvidenceEvent(tx, event); err != nil {
		return err
	}
	if err = publish(EvolutionFlags{tx}); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return errors.Join(err, undo())
	}
	return nil
}

// GetLatestEvolutionVersion returns the most recently promoted (and not rolled back) version.
func (s *Store) GetLatestEvolutionVersion() (*EvolutionVersion, error) {
	row := s.db.QueryRow(`
		SELECT id, version, config_hash, benchmark_score, promoted_at,
		       COALESCE(rolled_back_at, '') AS rolled_back_at, notes
		FROM evolution_versions
		WHERE rolled_back_at = '' OR rolled_back_at IS NULL
		ORDER BY version DESC
		LIMIT 1
	`)
	return scanVersion(row)
}

// GetEvolutionVersion returns a specific version by number.
func (s *Store) GetEvolutionVersion(version int) (*EvolutionVersion, error) {
	row := s.db.QueryRow(`
		SELECT id, version, config_hash, benchmark_score, promoted_at,
		       COALESCE(rolled_back_at, '') AS rolled_back_at, notes
		FROM evolution_versions
		WHERE version = ?
	`, version)
	return scanVersion(row)
}

// ListEvolutionVersions returns all versions in descending order.
func (s *Store) ListEvolutionVersions(limit int) ([]EvolutionVersion, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`
		SELECT id, version, config_hash, benchmark_score, promoted_at,
		       COALESCE(rolled_back_at, '') AS rolled_back_at, notes
		FROM evolution_versions
		ORDER BY version DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []EvolutionVersion
	for rows.Next() {
		var v EvolutionVersion
		if err := rows.Scan(&v.ID, &v.Version, &v.ConfigHash, &v.BenchmarkScore,
			&v.PromotedAt, &v.RolledBackAt, &v.Notes); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetEvolutionMetricsSummary returns aggregate stats for metrics analysis.
type EvolutionMetricsSummary struct {
	Total         int
	Successes     int
	Failures      int
	SuccessRate   float64
	AvgTokens     float64
	AvgDurationMS float64
	TopToolCalls  map[string]int
}

// SummarizeRecentMetrics computes aggregate statistics over the last N metrics.
func (s *Store) SummarizeRecentMetrics(limit int) (*EvolutionMetricsSummary, error) {
	metrics, err := s.GetRecentTaskMetrics(limit)
	if err != nil {
		return nil, err
	}

	summary := &EvolutionMetricsSummary{
		TopToolCalls: make(map[string]int),
	}
	var totalTokens, totalDuration int64
	for _, m := range metrics {
		summary.Total++
		if m.Success {
			summary.Successes++
		} else {
			summary.Failures++
		}
		totalTokens += int64(m.Tokens)
		totalDuration += m.DurationMS
		for _, tool := range m.ToolCalls {
			summary.TopToolCalls[tool]++
		}
	}
	if summary.Total > 0 {
		summary.SuccessRate = float64(summary.Successes) / float64(summary.Total)
		summary.AvgTokens = float64(totalTokens) / float64(summary.Total)
		summary.AvgDurationMS = float64(totalDuration) / float64(summary.Total)
	}
	return summary, nil
}

// GetLastEvolutionTime returns the time of the most recent promoted version.
// Returns zero time if no versions exist.
func (s *Store) GetLastEvolutionTime() (time.Time, error) {
	var ts string
	err := s.db.QueryRow(
		`SELECT COALESCE(MAX(promoted_at), '') FROM evolution_versions`,
	).Scan(&ts)
	if err != nil || ts == "" {
		return time.Time{}, err
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05Z", "2006-01-02T15:04:05-07:00"} {
		if t, err := time.Parse(layout, ts); err == nil {
			return t, nil
		}
	}
	return time.Time{}, nil
}

func scanVersion(row *sql.Row) (*EvolutionVersion, error) {
	var v EvolutionVersion
	err := row.Scan(&v.ID, &v.Version, &v.ConfigHash, &v.BenchmarkScore,
		&v.PromotedAt, &v.RolledBackAt, &v.Notes)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// TaskObserver receives one metric per chat turn or terminal job.
type TaskObserver interface {
	ObserveTask(taskID, sessionKey string, success bool, tokens int, durationMS int64, retries int, toolCalls []string)
}

// EvolutionBaseline returns nil for a version that has not been scored yet.
func (s *Store) EvolutionBaseline(key string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRow("SELECT report FROM evolution_baselines WHERE cache_key = ?", key).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return data, err
}

func (s *Store) SaveEvolutionBaseline(key string, data []byte) error {
	_, err := s.db.Exec("INSERT INTO evolution_baselines(cache_key,report) VALUES(?,?) ON CONFLICT(cache_key) DO NOTHING", key, data)
	return err
}
