package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/ai"
	"ok-gobot/internal/evidence"
	"ok-gobot/internal/hygiene"
	"ok-gobot/internal/memory"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/tools"
)

type missionEvidenceProvider struct {
	store *storage.Store
}

func (m missionEvidenceProvider) GetStore() *storage.Store { return m.store }

func (m missionEvidenceProvider) GetAgentRegistry() *agent.AgentRegistry { return nil }

func (m missionEvidenceProvider) GetScheduler() tools.CronScheduler { return nil }

func (m missionEvidenceProvider) GetMemoryStatus(context.Context) (memory.IndexStatus, error) {
	return memory.IndexStatus{}, nil
}

type missionStateStub struct {
	status map[string]interface{}
}

func (s missionStateStub) GetStatus() map[string]interface{} { return s.status }

func (s missionStateStub) RespondToApproval(string, bool) error { return nil }

type missionHygieneProvider struct {
	missionEvidenceProvider
	report hygiene.Report
}

func (m missionHygieneProvider) GetHygieneReport(context.Context) (hygiene.Report, error) {
	return m.report, nil
}

func TestMissionEvidenceRendersSessionTimeline(t *testing.T) {
	t.Parallel()

	store, err := storage.New(filepath.Join(t.TempDir(), "mission-evidence.db"))
	if err != nil {
		t.Fatalf("storage.New failed: %v", err)
	}
	defer store.Close() //nolint:errcheck

	const sessionKey = "agent:maestro:main"
	if err := store.AddEvidenceEvent(evidence.Event{
		SessionKey: sessionKey,
		Type:       evidence.EventPreflight,
		Status:     "passed",
		Summary:    "preflight passed",
	}); err != nil {
		t.Fatalf("AddEvidenceEvent failed: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/mission/evidence?session_key="+sessionKey, nil)
	w := httptest.NewRecorder()
	missionEvidence(missionEvidenceProvider{store: store})(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{"\"session_key\"", "Preflight", "preflight passed", "markdown"} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected %q in body: %s", want, body)
		}
	}
}

func TestMissionEvidenceRequiresSessionKey(t *testing.T) {
	t.Parallel()

	store, err := storage.New(filepath.Join(t.TempDir(), "mission-evidence-missing.db"))
	if err != nil {
		t.Fatalf("storage.New failed: %v", err)
	}
	defer store.Close() //nolint:errcheck

	req := httptest.NewRequest(http.MethodGet, "/api/mission/evidence", nil)
	w := httptest.NewRecorder()
	missionEvidence(missionEvidenceProvider{store: store})(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

func TestMissionRunsReturnsNormalizedPreflightError(t *testing.T) {
	t.Parallel()

	store, err := storage.New(filepath.Join(t.TempDir(), "mission-runs-preflight.db"))
	if err != nil {
		t.Fatalf("storage.New failed: %v", err)
	}
	defer store.Close() //nolint:errcheck

	const summary = "preflight failed: [network.allowlist] required network target is not allowed by the network allowlist. Hint: Add the required GitHub/backend hosts to the network allowlist."
	if err := store.CreateJob(storage.Job{
		JobID:       "job-preflight-mission",
		Kind:        "worker_task",
		Worker:      "codex",
		Description: "blocked before worker run",
		Status:      "preflight_failed",
		Error:       summary,
		Attempt:     1,
		MaxAttempts: 1,
	}); err != nil {
		t.Fatalf("CreateJob failed: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/mission/runs?status=preflight_failed", nil)
	w := httptest.NewRecorder()
	missionRuns(missionEvidenceProvider{store: store})(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, summary) {
		t.Fatalf("normalized preflight summary missing from Mission Control response: %s", body)
	}
	if strings.Count(body, "preflight failed") != 1 {
		t.Fatalf("Mission Control response repeated preflight headline: %s", body)
	}
}

func TestMissionEvidenceListFailureUsesGenericError(t *testing.T) {
	t.Parallel()

	store, err := storage.New(filepath.Join(t.TempDir(), "mission-evidence-closed.db"))
	if err != nil {
		t.Fatalf("storage.New failed: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/mission/evidence?session_key=agent:maestro:main", nil)
	w := httptest.NewRecorder()
	missionEvidence(missionEvidenceProvider{store: store})(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, "failed to list evidence") {
		t.Fatalf("expected generic evidence error in body: %s", body)
	}
	if strings.Contains(body, "database") || strings.Contains(body, "evidence_events") {
		t.Fatalf("raw storage detail leaked in body: %s", body)
	}
}

func TestMissionProvidersIncludesBackendHealth(t *testing.T) {
	srv := &Server{state: missionStateStub{status: map[string]interface{}{
		"ai": map[string]interface{}{
			"provider":   "droid",
			"backend":    "opencode",
			"model":      "anthropic/claude-sonnet",
			"model_tier": "premium",
			"effort":     "high",
			"health": ai.BackendHealth{
				Identity: ai.BackendIdentity{Provider: "droid", Backend: "opencode", Model: "anthropic/claude-sonnet"},
				Status:   ai.BackendHealthHealthy,
				Fallback: ai.FallbackDecision{Action: ai.FallbackActionPrimary},
			},
		},
	}}}

	req := httptest.NewRequest(http.MethodGet, "/api/mission/providers", nil)
	rec := httptest.NewRecorder()
	missionProviders(srv)(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	for key, want := range map[string]string{
		"provider":   "droid",
		"backend":    "opencode",
		"model":      "anthropic/claude-sonnet",
		"model_tier": "premium",
		"effort":     "high",
	} {
		if got[key] != want {
			t.Fatalf("%s=%v, want %s", key, got[key], want)
		}
	}
	if got["health"] == nil {
		t.Fatal("expected health payload")
	}
}

func TestMissionHygieneReturnsReadOnlySummary(t *testing.T) {
	t.Parallel()

	store, err := storage.New(filepath.Join(t.TempDir(), "mission-hygiene.db"))
	if err != nil {
		t.Fatalf("storage.New failed: %v", err)
	}
	defer store.Close() //nolint:errcheck

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	provider := missionHygieneProvider{
		missionEvidenceProvider: missionEvidenceProvider{store: store},
		report: hygiene.Report{
			GeneratedAt: now,
			Summary: hygiene.Summary{
				Status:          "attention_needed",
				TotalFindings:   1,
				SafeActionCount: 1,
				GeneratedAt:     now,
			},
			SafeActions: []hygiene.Finding{{
				ID:          hygiene.FindingCheckoutBehind,
				Severity:    hygiene.SeverityWarning,
				Title:       "Local main is behind origin/main",
				ActionGroup: hygiene.ActionSafe,
			}},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/api/mission/hygiene", nil)
	rec := httptest.NewRecorder()
	missionHygiene(provider)(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"attention_needed", "checkout_behind_origin", "safe_actions"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q: %s", want, body)
		}
	}
}

type missionSchedulesProvider struct {
	missionEvidenceProvider
	scheduler tools.CronScheduler
}

func (m missionSchedulesProvider) GetScheduler() tools.CronScheduler { return m.scheduler }

type stubMissionScheduler struct {
	jobs    []storage.CronJob
	nextRun map[int64]time.Time
	nextErr map[int64]error
}

func (s *stubMissionScheduler) AddJob(string, string, int64) (int64, error)          { return 0, nil }
func (s *stubMissionScheduler) AddExecJob(string, string, int64, int) (int64, error) { return 0, nil }
func (s *stubMissionScheduler) RemoveJob(int64) error                                { return nil }
func (s *stubMissionScheduler) ToggleJob(int64, bool) error                          { return nil }
func (s *stubMissionScheduler) ListJobs() ([]storage.CronJob, error)                 { return s.jobs, nil }
func (s *stubMissionScheduler) ListAllJobs() ([]storage.CronJob, error)              { return s.jobs, nil }
func (s *stubMissionScheduler) GetCronRuns(int64, int) ([]storage.CronRun, error) {
	return nil, nil
}

func (s *stubMissionScheduler) GetLatestCronRunsByJob() (map[int64]storage.CronRun, error) {
	return nil, nil
}

func (s *stubMissionScheduler) GetNextRun(jobID int64) (time.Time, error) {
	if err, ok := s.nextErr[jobID]; ok {
		return time.Time{}, err
	}
	return s.nextRun[jobID], nil
}

func TestMissionSchedulesOmitsJobsWithoutNextRun(t *testing.T) {
	t.Parallel()

	next := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	sched := &stubMissionScheduler{
		jobs: []storage.CronJob{
			{ID: 1, Expression: "0 0 9 * * *", Task: "daily report", Type: "llm", ChatID: 42, Enabled: true},
			{ID: 2, Expression: "0 0 0 30 2 *", Task: "zero next", Type: "llm", ChatID: 42, Enabled: true},
			{ID: 3, Expression: "0 12 18 11 8 *", Task: "unscheduled", Type: "llm", ChatID: 42, Enabled: true},
		},
		nextRun: map[int64]time.Time{
			1: next,
			2: {},
		},
		nextErr: map[int64]error{
			3: errors.New("job not found"),
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/api/mission/schedules", nil)
	rec := httptest.NewRecorder()
	missionSchedules(missionSchedulesProvider{scheduler: sched})(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	var got []struct {
		ID      int64  `json:"id"`
		NextRun string `json:"next_run"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got) != 1 || got[0].ID != 1 || got[0].NextRun != next.Format(time.RFC3339) {
		t.Fatalf("schedules = %+v, want only active job #1 with next_run=%s", got, next.Format(time.RFC3339))
	}
}
