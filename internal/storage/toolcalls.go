package storage

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"time"

	"ok-gobot/internal/evidence"
	"ok-gobot/internal/redact"
)

func toolInvocationMigrations() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS tool_invocations (
			id INTEGER PRIMARY KEY, session_key TEXT NOT NULL, job_id TEXT,
			run_id TEXT NOT NULL, tool_name TEXT NOT NULL, args_digest TEXT NOT NULL,
			status TEXT NOT NULL CHECK(status IN ('ok','error')), error_text TEXT NOT NULL,
			duration_ms INTEGER NOT NULL, model TEXT NOT NULL, backend TEXT NOT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE INDEX IF NOT EXISTS idx_tool_session ON tool_invocations(session_key,id)`,
		`CREATE INDEX IF NOT EXISTS idx_tool_job ON tool_invocations(job_id,id)`,
		`CREATE INDEX IF NOT EXISTS idx_tool_created ON tool_invocations(created_at)`,
	}
}

// ToolInvocation records one completed tool call without arguments or output.
type ToolInvocation struct {
	ID         int64
	SessionKey string
	JobID      string
	RunID      string
	ToolName   string
	ArgsDigest string
	Status     string
	ErrorText  string
	DurationMS int64
	Model      string
	Backend    string
	CreatedAt  time.Time
}

func traceText(s string) string {
	clean := evidence.SanitizeEvent(evidence.Event{Summary: redact.Assignments(s)}).Summary
	if r := []rune(clean); len(r) > evidence.MaxSummaryRunes {
		return string(r[:evidence.MaxSummaryRunes])
	}
	return clean
}

// AppendToolInvocation commits the trace and durable counter together. Only
// the digest of redacted arguments crosses the SQL boundary.
func (s *Store) AppendToolInvocation(call ToolInvocation, args string) error {
	digest := sha256.Sum256([]byte(redact.Redact(redact.Assignments(args))))
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO tool_invocations
		(session_key,job_id,run_id,tool_name,args_digest,status,error_text,duration_ms,model,backend)
		VALUES (?,NULLIF(?,''),?,?,?,?,?,?,?,?)`,
		call.SessionKey, call.JobID, call.RunID, traceText(call.ToolName), fmt.Sprintf("%x", digest),
		call.Status, traceText(call.ErrorText), call.DurationMS, traceText(call.Model), traceText(call.Backend))
	if err != nil {
		return err
	}
	if call.JobID != "" {
		r, err := tx.Exec(`UPDATE jobs SET tool_call_count=tool_call_count+1, updated_at=CURRENT_TIMESTAMP WHERE job_id=?`, call.JobID)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("missing job for tool invocation")
		}
	}
	return tx.Commit()
}

func (s *Store) ListToolInvocationsForSession(key string) ([]ToolInvocation, error) {
	return s.toolInvocations("session_key=?", key)
}

func (s *Store) ListToolInvocationsForJob(id string) ([]ToolInvocation, error) {
	return s.toolInvocations("job_id=?", id)
}

func (s *Store) ListToolFailuresSince(since time.Time) ([]ToolInvocation, error) {
	return s.toolInvocations("status='error' AND created_at>=?", since.UTC().Format(time.DateTime))
}

func (s *Store) toolInvocations(filter string, arg any) ([]ToolInvocation, error) {
	rows, err := s.db.Query(`SELECT id,session_key,COALESCE(job_id,''),run_id,tool_name,args_digest,status,error_text,duration_ms,model,backend,created_at
		FROM tool_invocations WHERE `+filter+" ORDER BY id", arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanToolInvocations(rows)
}

func scanToolInvocations(rows *sql.Rows) ([]ToolInvocation, error) {
	var calls []ToolInvocation
	for rows.Next() {
		var c ToolInvocation
		if err := rows.Scan(&c.ID, &c.SessionKey, &c.JobID, &c.RunID, &c.ToolName, &c.ArgsDigest, &c.Status, &c.ErrorText, &c.DurationMS, &c.Model, &c.Backend, &c.CreatedAt); err != nil {
			return nil, err
		}
		calls = append(calls, c)
	}
	return calls, rows.Err()
}

func (s *Store) PruneToolInvocations(before time.Time) error {
	_, err := s.db.Exec(`DELETE FROM tool_invocations WHERE created_at < ?`, before.UTC().Format(time.DateTime))
	return err
}
