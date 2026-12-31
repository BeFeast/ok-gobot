package storage

import (
	"context"
	"time"

	"ok-gobot/internal/evidence"
)

// FailedRun identifies a failed durable job or a standalone task metric.
type FailedRun struct {
	TaskID, SessionKey, Status, Model, Backend, FinalError string
	MetricID                                               int64 // zero for a durable job
	FinishedAt                                             time.Time
}

// FailedRuns returns one row per failed run. Job-backed task metrics are
// observations of the same job, so the durable job status is authoritative.
func (s *Store) FailedRuns(ctx context.Context, since, until time.Time) ([]FailedRun, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT job_id AS task_id, COALESCE(NULLIF(session_key,''), delivery_session_key), status,
		       model_tier, worker, COALESCE(NULLIF(error,''), limit_reason), 0 AS metric_id,
		       CAST(COALESCE(completed_at, updated_at) AS TEXT) AS finished
		FROM jobs
		WHERE status IN ('failed', 'preflight_failed', 'timed_out', 'budget_exceeded')
		  AND COALESCE(completed_at, updated_at) BETWEEN ? AND ?
		UNION ALL
		SELECT task_id, session_key, 'failed', '', '', '', id, CAST(created_at AS TEXT)
		FROM evolution_metrics m
		WHERE success=0 AND created_at BETWEEN ? AND ?
		  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.job_id=m.task_id)
		ORDER BY finished DESC, metric_id DESC, task_id
	`, since.UTC().Format(time.DateTime), until.UTC().Format(time.DateTime),
		since.UTC().Format(time.DateTime), until.UTC().Format(time.DateTime))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var runs []FailedRun
	for rows.Next() {
		var run FailedRun
		var finished string
		if err := rows.Scan(&run.TaskID, &run.SessionKey, &run.Status, &run.Model, &run.Backend,
			&run.FinalError, &run.MetricID, &finished); err != nil {
			return nil, err
		}
		run.FinishedAt, err = time.Parse(time.DateTime, finished)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

// FailureEvidence reads only events linked to the specific run. Session keys
// can span many chat turns, so a task requires an explicit run ID.
func (s *Store) FailureEvidence(ctx context.Context, run FailedRun, limit int) ([]evidence.Event, error) {
	filter := "job_id=?"
	args := []any{run.TaskID}
	if run.MetricID != 0 {
		filter = `session_key=? AND job_id='' AND CASE WHEN json_valid(payload)
			THEN COALESCE(json_extract(payload,'$.run_id'),json_extract(payload,'$.task_id'))=? ELSE 0 END`
		args = []any{run.SessionKey, run.TaskID}
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_key, job_id, event_type, status, summary, payload, created_at
		FROM (
			SELECT id, session_key, job_id, event_type, status, summary, payload, created_at
			FROM evidence_events WHERE event_type NOT IN ('weakness_report', 'failure_source') AND `+filter+`
			ORDER BY created_at DESC, id DESC LIMIT ?
		) ORDER BY created_at, id`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEvidenceEvents(rows)
}

// FailureToolInvocations reads the most recent calls in completion order.
func (s *Store) FailureToolInvocations(ctx context.Context, run FailedRun, limit int) ([]ToolInvocation, error) {
	filter := "job_id=?"
	args := []any{run.TaskID}
	if run.MetricID != 0 {
		filter = "session_key=? AND run_id=? AND job_id IS NULL"
		args = []any{run.SessionKey, run.TaskID}
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id,session_key,COALESCE(job_id,''),run_id,tool_name,args_digest,status,error_text,duration_ms,model,backend,created_at
		FROM (SELECT * FROM tool_invocations WHERE `+filter+` ORDER BY id DESC LIMIT ?) ORDER BY id`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanToolInvocations(rows)
}

// GetEvidenceEvent resolves a stored mining reference.
func (s *Store) GetEvidenceEvent(ctx context.Context, id int64) (*evidence.Event, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id,session_key,job_id,event_type,status,summary,payload,created_at
		FROM evidence_events WHERE id=?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events, err := scanEvidenceEvents(rows)
	if err != nil || len(events) == 0 {
		return nil, err
	}
	return &events[0], nil
}
