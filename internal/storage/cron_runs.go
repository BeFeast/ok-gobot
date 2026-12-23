package storage

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"ok-gobot/internal/redact"
)

// Receipt statuses stored in cron_runs.
const (
	CronRunOK      = "ok"
	CronRunError   = "error"
	CronRunTimeout = "timeout"
	CronRunSkipped = "skipped"
)

const (
	// MaxCronRunsPerJob is how many receipts are kept per job. Older ones are
	// pruned on insert, so a frequent schedule cannot grow the table forever.
	MaxCronRunsPerJob = 200
	// MaxCronRunTextRunes bounds the stored summary and error text.
	MaxCronRunTextRunes = 500

	defaultCronRunsLimit = 20
	// cronRunTimeLayout has a fixed width, so text order equals time order.
	cronRunTimeLayout = "2006-01-02T15:04:05.000000000Z"
)

// CronRun is the delivery receipt of one scheduled cron execution.
type CronRun struct {
	ID         int64     `json:"id"`
	JobID      int64     `json:"job_id"`
	ChatID     int64     `json:"chat_id"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	Status     string    `json:"status"`
	// Delivered is true only when the messaging API accepted the run's output
	// (or, for a failed run, its failure report) for ChatID.
	Delivered bool   `json:"delivered"`
	Summary   string `json:"summary,omitempty"`
	Error     string `json:"error,omitempty"`
}

const cronRunColumns = `id, job_id, chat_id, started_at, finished_at, status, delivered, summary, error`

// RecordCronRun stores one receipt and returns its ID. Summary and Error are
// redacted and truncated here, so no caller can persist raw job output.
func (s *Store) RecordCronRun(run CronRun) (int64, error) {
	if run.JobID <= 0 {
		return 0, fmt.Errorf("cron run: job ID is required")
	}
	switch run.Status {
	case CronRunOK, CronRunError, CronRunTimeout, CronRunSkipped:
	default:
		return 0, fmt.Errorf("cron run: invalid status %q", run.Status)
	}
	if run.StartedAt.IsZero() {
		return 0, fmt.Errorf("cron run: start time is required")
	}
	if run.FinishedAt.IsZero() {
		run.FinishedAt = run.StartedAt
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck

	result, err := tx.Exec(`
		INSERT INTO cron_runs (job_id, chat_id, started_at, finished_at, status, delivered, summary, error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, run.JobID, run.ChatID,
		run.StartedAt.UTC().Format(cronRunTimeLayout), run.FinishedAt.UTC().Format(cronRunTimeLayout),
		run.Status, run.Delivered, cronRunText(run.Summary), cronRunText(run.Error))
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`
		DELETE FROM cron_runs
		WHERE job_id = ? AND id NOT IN (
			SELECT id FROM cron_runs WHERE job_id = ? ORDER BY started_at DESC, id DESC LIMIT ?
		)
	`, run.JobID, run.JobID, MaxCronRunsPerJob); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// GetCronRuns returns a job's receipts, newest first. A non-positive limit
// means the default; larger limits are capped at MaxCronRunsPerJob.
func (s *Store) GetCronRuns(jobID int64, limit int) ([]CronRun, error) {
	if jobID <= 0 {
		return nil, fmt.Errorf("cron runs: job ID is required")
	}
	if limit <= 0 {
		limit = defaultCronRunsLimit
	}
	limit = min(limit, MaxCronRunsPerJob)
	rows, err := s.db.Query(`
		SELECT `+cronRunColumns+`
		FROM cron_runs
		WHERE job_id = ?
		ORDER BY started_at DESC, id DESC
		LIMIT ?
	`, jobID, limit)
	if err != nil {
		return nil, err
	}
	return scanCronRuns(rows)
}

// GetLatestCronRunsByJob returns the newest receipt of every job that has one.
func (s *Store) GetLatestCronRunsByJob() (map[int64]CronRun, error) {
	rows, err := s.db.Query(`
		SELECT ` + cronRunColumns + `
		FROM cron_runs AS r
		WHERE r.id = (
			SELECT latest.id FROM cron_runs AS latest
			WHERE latest.job_id = r.job_id
			ORDER BY latest.started_at DESC, latest.id DESC
			LIMIT 1
		)
	`)
	if err != nil {
		return nil, err
	}
	runs, err := scanCronRuns(rows)
	if err != nil {
		return nil, err
	}
	latest := make(map[int64]CronRun, len(runs))
	for _, run := range runs {
		latest[run.JobID] = run
	}
	return latest, nil
}

func scanCronRuns(rows *sql.Rows) ([]CronRun, error) {
	defer rows.Close() //nolint:errcheck
	var runs []CronRun
	for rows.Next() {
		var run CronRun
		if err := rows.Scan(&run.ID, &run.JobID, &run.ChatID, &run.StartedAt, &run.FinishedAt,
			&run.Status, &run.Delivered, &run.Summary, &run.Error); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

// cronRunText redacts before truncating: a cut secret could stop matching.
func cronRunText(text string) string {
	text = strings.TrimSpace(redact.Redact(redact.Assignments(strings.ToValidUTF8(text, ""))))
	if runes := []rune(text); len(runes) > MaxCronRunTextRunes {
		return string(runes[:MaxCronRunTextRunes-1]) + "…"
	}
	return text
}
