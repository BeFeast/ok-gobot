package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ok-gobot/internal/bot"
	"ok-gobot/internal/config"
	"ok-gobot/internal/hygiene"
	"ok-gobot/internal/runtime"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/supervisor"
	"ok-gobot/internal/tools"
)

// mockDataProvider implements DataProvider for testing.
type mockDataProvider struct {
	jobs      []storage.Job
	job       *storage.Job
	events    []storage.JobEvent
	artifacts []storage.JobArtifact
	workers   []runtime.WorkerSnapshot
	cancelErr error
}

func (m *mockDataProvider) ListJobs(status string, limit int) ([]storage.Job, error) {
	if status == "" {
		return m.jobs, nil
	}
	var filtered []storage.Job
	for _, j := range m.jobs {
		if j.Status == status {
			filtered = append(filtered, j)
		}
	}
	return filtered, nil
}

func (m *mockDataProvider) GetJob(jobID string) (*storage.Job, error) {
	return m.job, nil
}

func (m *mockDataProvider) GetJobEvents(jobID string, limit int) ([]storage.JobEvent, error) {
	return m.events, nil
}

func (m *mockDataProvider) GetJobArtifacts(jobID string, limit int) ([]storage.JobArtifact, error) {
	return m.artifacts, nil
}

func (m *mockDataProvider) GetJobArtifact(artifactID int64) (*storage.JobArtifact, error) {
	for _, artifact := range m.artifacts {
		if artifact.ID == artifactID {
			copy := artifact
			return &copy, nil
		}
	}
	return nil, nil
}

func (m *mockDataProvider) CancelJob(jobID string) error {
	return m.cancelErr
}

func (m *mockDataProvider) WorkerSnapshots() []runtime.WorkerSnapshot {
	return m.workers
}

type mockHygieneProvider struct {
	report hygiene.Report
}

func (m mockHygieneProvider) GetHygieneReport(context.Context) (hygiene.Report, error) {
	return m.report, nil
}

func newTestServer(dp DataProvider) *APIServer {
	srv := NewAPIServer(config.APIConfig{
		Enabled: true,
		Port:    8080,
		APIKey:  "test-key",
	}, nil)
	srv.SetDataProvider(dp)
	return srv
}

func TestHandleJobsList(t *testing.T) {
	dp := &mockDataProvider{
		jobs: []storage.Job{
			{JobID: "job-1", Kind: "task", Status: "running", Description: "test job"},
			{JobID: "job-2", Kind: "task", Status: "succeeded", Description: "done job"},
		},
	}
	srv := newTestServer(dp)

	req := httptest.NewRequest(http.MethodGet, "/api/jobs", nil)
	w := httptest.NewRecorder()
	srv.handleJobs(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	var result []storage.Job
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatalf("Failed to decode: %v", err)
	}
	if len(result) != 2 {
		t.Errorf("Expected 2 jobs, got %d", len(result))
	}
}

func TestHandleJobsListWithStatusFilter(t *testing.T) {
	dp := &mockDataProvider{
		jobs: []storage.Job{
			{JobID: "job-1", Kind: "task", Status: "running", Description: "test job"},
			{JobID: "job-2", Kind: "task", Status: "succeeded", Description: "done job"},
		},
	}
	srv := newTestServer(dp)

	req := httptest.NewRequest(http.MethodGet, "/api/jobs?status=running", nil)
	w := httptest.NewRecorder()
	srv.handleJobs(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	var result []storage.Job
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatalf("Failed to decode: %v", err)
	}
	if len(result) != 1 {
		t.Errorf("Expected 1 running job, got %d", len(result))
	}
}

func TestHandleJobsEmptyList(t *testing.T) {
	dp := &mockDataProvider{}
	srv := newTestServer(dp)

	req := httptest.NewRequest(http.MethodGet, "/api/jobs", nil)
	w := httptest.NewRecorder()
	srv.handleJobs(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	body := w.Body.String()
	if body != "[]\n" {
		t.Errorf("Expected empty JSON array, got %q", body)
	}
}

func TestHandleJobDetail(t *testing.T) {
	dp := &mockDataProvider{
		job: &storage.Job{
			JobID:       "job-1",
			Kind:        "task",
			Status:      "running",
			Description: "test job",
		},
		events: []storage.JobEvent{
			{ID: 1, JobID: "job-1", EventType: "created", Message: "test job"},
		},
		artifacts: []storage.JobArtifact{},
	}
	srv := newTestServer(dp)

	req := httptest.NewRequest(http.MethodGet, "/api/jobs/job-1", nil)
	w := httptest.NewRecorder()
	srv.handleJobByID(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	var result map[string]interface{}
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatalf("Failed to decode: %v", err)
	}
	if result["job"] == nil {
		t.Error("Expected job in response")
	}
	if result["events"] == nil {
		t.Error("Expected events in response")
	}
}

func TestHandleJobDetailSerializesSafeArtifacts(t *testing.T) {
	root := t.TempDir()
	screenshotPath := filepath.Join(root, "proof.png")
	if err := os.WriteFile(screenshotPath, []byte("png"), 0o644); err != nil {
		t.Fatalf("write screenshot: %v", err)
	}

	dp := &mockDataProvider{
		job: &storage.Job{JobID: "job-proof", Kind: "task", Status: "succeeded", Description: "proof job"},
		artifacts: []storage.JobArtifact{
			{ID: 1, JobID: "job-proof", Name: "Screenshot", ArtifactType: "screenshot", MimeType: "image/png", URI: screenshotPath, CreatedAt: "2026-04-30T10:00:00Z"},
			{ID: 2, JobID: "job-proof", Name: "PR", ArtifactType: "url", URI: "https://github.com/BeFeast/ok-gobot/pull/331"},
			{ID: 3, JobID: "job-proof", Name: "Report", ArtifactType: "text_report", MimeType: "text/markdown", Content: "tests passed"},
		},
	}
	srv := newTestServer(dp)
	srv.SetArtifactRoots([]string{root})

	req := httptest.NewRequest(http.MethodGet, "/api/jobs/job-proof", nil)
	w := httptest.NewRecorder()
	srv.handleJobByID(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	var result struct {
		Artifacts []struct {
			Type    string `json:"type"`
			Label   string `json:"label"`
			Path    string `json:"path"`
			URL     string `json:"url"`
			Content string `json:"content"`
			Display struct {
				Kind string `json:"kind"`
				Safe bool   `json:"safe"`
				Href string `json:"href"`
			} `json:"display"`
		} `json:"artifacts"`
	}
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatalf("Failed to decode: %v", err)
	}
	if len(result.Artifacts) != 3 {
		t.Fatalf("artifact count = %d, want 3", len(result.Artifacts))
	}
	if got := result.Artifacts[0]; got.Type != "screenshot" || got.Label != "Screenshot" || got.Path != screenshotPath || got.Display.Kind != "image" || !got.Display.Safe || got.Display.Href != "/api/artifacts/1/content" {
		t.Fatalf("unexpected screenshot artifact: %+v", got)
	}
	if got := result.Artifacts[1]; got.URL == "" || got.Display.Kind != "url" || !got.Display.Safe {
		t.Fatalf("unexpected URL artifact: %+v", got)
	}
	if got := result.Artifacts[2]; got.Content != "tests passed" || got.Display.Kind != "text_report" || !got.Display.Safe {
		t.Fatalf("unexpected text report artifact: %+v", got)
	}
}

func TestHandleJobDetailRedactsUnsafeArtifactPath(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.png")
	if err := os.WriteFile(outside, []byte("png"), 0o644); err != nil {
		t.Fatalf("write outside artifact: %v", err)
	}

	dp := &mockDataProvider{
		job:       &storage.Job{JobID: "job-proof", Kind: "task", Status: "succeeded", Description: "proof job"},
		artifacts: []storage.JobArtifact{{ID: 9, JobID: "job-proof", Name: "Outside", ArtifactType: "screenshot", MimeType: "image/png", URI: outside}},
	}
	srv := newTestServer(dp)
	srv.SetArtifactRoots([]string{root})

	req := httptest.NewRequest(http.MethodGet, "/api/jobs/job-proof", nil)
	w := httptest.NewRecorder()
	srv.handleJobByID(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	var result struct {
		Artifacts []struct {
			Path    string `json:"path"`
			URI     string `json:"uri"`
			Display struct {
				Safe   bool   `json:"safe"`
				Reason string `json:"reason"`
				Href   string `json:"href"`
			} `json:"display"`
		} `json:"artifacts"`
	}
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatalf("Failed to decode: %v", err)
	}
	if len(result.Artifacts) != 1 {
		t.Fatalf("artifact count = %d, want 1", len(result.Artifacts))
	}
	artifact := result.Artifacts[0]
	if artifact.Path != "" || artifact.URI != "" || artifact.Display.Href != "" || artifact.Display.Safe || artifact.Display.Reason == "" {
		t.Fatalf("unsafe artifact path was exposed: %+v", artifact)
	}
}

func TestHandleArtifactContentPathSafety(t *testing.T) {
	root := t.TempDir()
	safePath := filepath.Join(root, "proof.txt")
	if err := os.WriteFile(safePath, []byte("safe proof"), 0o644); err != nil {
		t.Fatalf("write safe artifact: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatalf("write outside artifact: %v", err)
	}

	dp := &mockDataProvider{artifacts: []storage.JobArtifact{
		{ID: 1, JobID: "job-proof", Name: "safe", ArtifactType: "text_report", MimeType: "text/plain", URI: safePath},
		{ID: 2, JobID: "job-proof", Name: "unsafe", ArtifactType: "text_report", MimeType: "text/plain", URI: outside},
	}}
	srv := newTestServer(dp)
	srv.SetArtifactRoots([]string{root})

	w := httptest.NewRecorder()
	srv.handleArtifactContent(w, httptest.NewRequest(http.MethodGet, "/api/artifacts/1/content", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "safe proof") {
		t.Fatalf("expected safe artifact content, code=%d body=%q", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	srv.handleArtifactContent(w, httptest.NewRequest(http.MethodGet, "/api/artifacts/2/content", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected forbidden unsafe artifact content, got %d", w.Code)
	}
}

func TestHandleJobDetailNotFound(t *testing.T) {
	dp := &mockDataProvider{job: nil}
	srv := newTestServer(dp)

	req := httptest.NewRequest(http.MethodGet, "/api/jobs/nonexistent", nil)
	w := httptest.NewRecorder()
	srv.handleJobByID(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("Expected 404, got %d", w.Code)
	}
}

func TestHandleJobCancel(t *testing.T) {
	dp := &mockDataProvider{}
	srv := newTestServer(dp)

	req := httptest.NewRequest(http.MethodPost, "/api/jobs/job-1/cancel", nil)
	w := httptest.NewRecorder()
	srv.handleJobByID(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	var result map[string]interface{}
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatalf("Failed to decode: %v", err)
	}
	if result["success"] != true {
		t.Error("Expected success=true")
	}
}

func TestHandleWorkers(t *testing.T) {
	dp := &mockDataProvider{
		workers: []runtime.WorkerSnapshot{
			{SessionKey: "dm:123", Running: true, QueueDepth: 0},
			{SessionKey: "group:456", Running: false, QueueDepth: 2},
		},
	}
	srv := newTestServer(dp)

	req := httptest.NewRequest(http.MethodGet, "/api/workers", nil)
	w := httptest.NewRecorder()
	srv.handleWorkers(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	var result []runtime.WorkerSnapshot
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatalf("Failed to decode: %v", err)
	}
	if len(result) != 2 {
		t.Errorf("Expected 2 workers, got %d", len(result))
	}
}

func TestHandleWorkersEmpty(t *testing.T) {
	dp := &mockDataProvider{}
	srv := newTestServer(dp)

	req := httptest.NewRequest(http.MethodGet, "/api/workers", nil)
	w := httptest.NewRecorder()
	srv.handleWorkers(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	body := w.Body.String()
	if body != "[]\n" {
		t.Errorf("Expected empty JSON array, got %q", body)
	}
}

func TestHandleJobsNoDataProvider(t *testing.T) {
	srv := NewAPIServer(config.APIConfig{
		Enabled: true,
		Port:    8080,
		APIKey:  "test-key",
	}, nil)
	// No SetDataProvider call

	req := httptest.NewRequest(http.MethodGet, "/api/jobs", nil)
	w := httptest.NewRecorder()
	srv.handleJobs(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("Expected 503, got %d", w.Code)
	}
}

func TestHandleJobsWrongMethod(t *testing.T) {
	srv := newTestServer(&mockDataProvider{})

	req := httptest.NewRequest(http.MethodPost, "/api/jobs", nil)
	w := httptest.NewRecorder()
	srv.handleJobs(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("Expected 405, got %d", w.Code)
	}
}

func TestHandleJobDetailIncludesNewFields(t *testing.T) {
	dp := &mockDataProvider{
		job: &storage.Job{
			JobID:         "job-meta",
			Kind:          "task",
			Status:        "running",
			Description:   "test job",
			RoleName:      "researcher",
			ModelTier:     "premium",
			ToolCallCount: 5,
		},
		events:    []storage.JobEvent{},
		artifacts: []storage.JobArtifact{},
	}
	srv := newTestServer(dp)

	req := httptest.NewRequest(http.MethodGet, "/api/jobs/job-meta", nil)
	w := httptest.NewRecorder()
	srv.handleJobByID(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	body := w.Body.String()
	if !strings.Contains(body, "researcher") {
		t.Errorf("Expected 'researcher' in body: %s", body)
	}
	if !strings.Contains(body, "premium") {
		t.Errorf("Expected 'premium' in body: %s", body)
	}
}

func TestHandleMissionEstop(t *testing.T) {
	srv := NewAPIServer(config.APIConfig{
		Enabled: true,
		Port:    8080,
		APIKey:  "test-key",
	}, nil)
	// Without bot, should return error
	req := httptest.NewRequest(http.MethodGet, "/api/mission/estop", nil)
	w := httptest.NewRecorder()
	srv.handleMissionEstop(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("Expected 500 without bot, got %d", w.Code)
	}
}

func TestHandleMissionProviders(t *testing.T) {
	srv := NewAPIServer(config.APIConfig{
		Enabled: true,
		Port:    8080,
		APIKey:  "test-key",
	}, nil)
	// Without bot, should return error
	req := httptest.NewRequest(http.MethodGet, "/api/mission/providers", nil)
	w := httptest.NewRecorder()
	srv.handleMissionProviders(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("Expected 500 without bot, got %d", w.Code)
	}
}

func TestHandleMissionMemory(t *testing.T) {
	srv := NewAPIServer(config.APIConfig{
		Enabled: true,
		Port:    8080,
		APIKey:  "test-key",
	}, nil)
	// Without bot, should return error
	req := httptest.NewRequest(http.MethodGet, "/api/mission/memory", nil)
	w := httptest.NewRecorder()
	srv.handleMissionMemory(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("Expected 500 without bot, got %d", w.Code)
	}
}

func TestHandleMissionEvidence(t *testing.T) {
	srv := NewAPIServer(config.APIConfig{
		Enabled: true,
		Port:    8080,
		APIKey:  "test-key",
	}, nil)
	// Without bot, should return error.
	req := httptest.NewRequest(http.MethodGet, "/api/mission/evidence?session_key=agent:test:main", nil)
	w := httptest.NewRecorder()
	srv.handleMissionEvidence(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("Expected 500 without bot, got %d", w.Code)
	}
}

func TestHandleMissionSupervisor(t *testing.T) {
	b := &bot.Bot{}
	b.SetSupervisorStatus(supervisor.Status{
		CurrentDecision: &supervisor.Decision{
			State:   supervisor.StateReadyForMerge,
			Subject: "issue-356",
		},
		LastSafeAction: &supervisor.ActionRecord{
			Subject: "issue-356",
			State:   supervisor.StateReadyForMerge,
			Action:  supervisor.Action{Kind: supervisor.ActionLabelReady},
		},
	})
	srv := NewAPIServer(config.APIConfig{Enabled: true, Port: 8080, APIKey: "test-key"}, b)

	req := httptest.NewRequest(http.MethodGet, "/api/mission/supervisor", nil)
	w := httptest.NewRecorder()
	srv.handleMissionSupervisor(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}
	var got supervisor.Status
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.CurrentDecision == nil || got.CurrentDecision.State != supervisor.StateReadyForMerge {
		t.Fatalf("unexpected supervisor status: %+v", got)
	}
}

func TestHandleMissionHygiene(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	srv := newTestServer(&mockDataProvider{})
	srv.SetHygieneProvider(mockHygieneProvider{report: hygiene.Report{
		GeneratedAt: now,
		Summary: hygiene.Summary{
			Status:          "attention_needed",
			TotalFindings:   1,
			SafeActionCount: 1,
			GeneratedAt:     now,
		},
		SafeActions: []hygiene.Finding{{
			ID:          hygiene.FindingDeadWorker,
			Severity:    hygiene.SeverityCritical,
			Title:       "dead worker",
			ActionGroup: hygiene.ActionSafe,
		}},
	}})

	req := httptest.NewRequest(http.MethodGet, "/api/mission/hygiene", nil)
	w := httptest.NewRecorder()
	srv.handleMissionHygiene(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{"attention_needed", "dead_worker", "safe_actions"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q: %s", want, body)
		}
	}
}

func TestHandleMissionSupervisor_WrongMethod(t *testing.T) {
	srv := newTestServer(&mockDataProvider{})
	req := httptest.NewRequest(http.MethodPost, "/api/mission/supervisor", nil)
	w := httptest.NewRecorder()
	srv.handleMissionSupervisor(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("Expected 405, got %d", w.Code)
	}
}

func TestHandleMissionEstop_WrongMethod(t *testing.T) {
	srv := newTestServer(&mockDataProvider{})
	req := httptest.NewRequest(http.MethodPost, "/api/mission/estop", nil)
	w := httptest.NewRecorder()
	srv.handleMissionEstop(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("Expected 405, got %d", w.Code)
	}
}

func TestHandleMissionProviders_WrongMethod(t *testing.T) {
	srv := newTestServer(&mockDataProvider{})
	req := httptest.NewRequest(http.MethodPost, "/api/mission/providers", nil)
	w := httptest.NewRecorder()
	srv.handleMissionProviders(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("Expected 405, got %d", w.Code)
	}
}

func TestHandleMissionMemory_WrongMethod(t *testing.T) {
	srv := newTestServer(&mockDataProvider{})
	req := httptest.NewRequest(http.MethodPost, "/api/mission/memory", nil)
	w := httptest.NewRecorder()
	srv.handleMissionMemory(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("Expected 405, got %d", w.Code)
	}
}

func TestHandleMissionEvidence_WrongMethod(t *testing.T) {
	srv := newTestServer(&mockDataProvider{})
	req := httptest.NewRequest(http.MethodPost, "/api/mission/evidence", nil)
	w := httptest.NewRecorder()
	srv.handleMissionEvidence(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("Expected 405, got %d", w.Code)
	}
}

func TestHandleMissionHygiene_WrongMethod(t *testing.T) {
	srv := newTestServer(&mockDataProvider{})
	req := httptest.NewRequest(http.MethodPost, "/api/mission/hygiene", nil)
	w := httptest.NewRecorder()
	srv.handleMissionHygiene(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("Expected 405, got %d", w.Code)
	}
}

type stubAPICronScheduler struct {
	jobs    []storage.CronJob
	nextRun map[int64]time.Time
	nextErr map[int64]error

	runs      map[int64][]storage.CronRun
	runsErr   error
	runsLimit int
	latest    map[int64]storage.CronRun
	latestErr error
}

var _ tools.CronScheduler = (*stubAPICronScheduler)(nil)

func (s *stubAPICronScheduler) AddJob(string, string, int64) (int64, error)          { return 0, nil }
func (s *stubAPICronScheduler) AddExecJob(string, string, int64, int) (int64, error) { return 0, nil }
func (s *stubAPICronScheduler) RemoveJob(int64) error                                { return nil }
func (s *stubAPICronScheduler) ToggleJob(int64, bool) error                          { return nil }
func (s *stubAPICronScheduler) ListJobs() ([]storage.CronJob, error)                 { return s.jobs, nil }
func (s *stubAPICronScheduler) ListAllJobs() ([]storage.CronJob, error)              { return s.jobs, nil }
func (s *stubAPICronScheduler) GetCronRuns(jobID int64, limit int) ([]storage.CronRun, error) {
	s.runsLimit = limit
	return s.runs[jobID], s.runsErr
}

func (s *stubAPICronScheduler) GetLatestCronRunsByJob() (map[int64]storage.CronRun, error) {
	return s.latest, s.latestErr
}

func (s *stubAPICronScheduler) GetNextRun(jobID int64) (time.Time, error) {
	if err, ok := s.nextErr[jobID]; ok {
		return time.Time{}, err
	}
	return s.nextRun[jobID], nil
}

func TestHandleMissionSchedulesOmitsJobsWithoutNextRun(t *testing.T) {
	next := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	b := &bot.Bot{}
	b.SetScheduler(&stubAPICronScheduler{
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
	})
	srv := NewAPIServer(config.APIConfig{Enabled: true, Port: 8080, APIKey: "test-key"}, b)

	req := httptest.NewRequest(http.MethodGet, "/api/mission/schedules", nil)
	w := httptest.NewRecorder()
	srv.handleMissionSchedules(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var got []struct {
		ID      int64  `json:"id"`
		Enabled bool   `json:"enabled"`
		NextRun string `json:"next_run"`
	}
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 1 || got[0].ID != 1 || !got[0].Enabled || got[0].NextRun != next.Format(time.RFC3339) {
		t.Fatalf("schedules = %+v, want only active job #1 with next_run=%s", got, next.Format(time.RFC3339))
	}
}

func newScheduleTestServer(stub *stubAPICronScheduler) *APIServer {
	b := &bot.Bot{}
	b.SetScheduler(stub)
	return NewAPIServer(config.APIConfig{Enabled: true, Port: 8080, APIKey: "test-key"}, b)
}

func TestHandleMissionSchedulesIncludesLastRun(t *testing.T) {
	at := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	stub := &stubAPICronScheduler{
		jobs:    []storage.CronJob{{ID: 1, Enabled: true}, {ID: 2, Enabled: true}},
		nextRun: map[int64]time.Time{1: at, 2: at},
		latest: map[int64]storage.CronRun{
			1: {ID: 9, JobID: 1, Status: storage.CronRunError, StartedAt: at, FinishedAt: at, Error: "model down"},
		},
	}
	srv := newScheduleTestServer(stub)
	get := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.handleMissionSchedules(w, httptest.NewRequest(http.MethodGet, "/api/mission/schedules", nil))
		return w
	}
	w := get()
	var got []map[string]any
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil || len(got) != 2 {
		t.Fatalf("schedules = %+v, %v", got, err)
	}
	run, _ := got[0]["last_run"].(map[string]any)
	if run["status"] != "error" || run["delivered"] != false || run["error"] != "model down" || run["started_at"] != "2026-01-02T09:00:00Z" {
		t.Fatalf("last_run = %+v", run)
	}
	if _, present := got[1]["last_run"]; present {
		t.Fatalf("a job without runs has last_run: %+v", got[1])
	}

	stub.latestErr = errors.New("disk error")
	if w := get(); w.Code != http.StatusInternalServerError {
		t.Fatalf("receipt lookup failure = %d, want 500", w.Code)
	}
}

func TestHandleMissionScheduleRuns(t *testing.T) {
	stub := &stubAPICronScheduler{
		jobs: []storage.CronJob{{ID: 1, Enabled: true}, {ID: 2}},
		runs: map[int64][]storage.CronRun{1: {
			{ID: 12, JobID: 1, Status: storage.CronRunOK, Delivered: true},
			{ID: 11, JobID: 1, Status: storage.CronRunSkipped},
		}},
	}
	srv := newScheduleTestServer(stub)
	do := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.handleMissionScheduleRuns(w, httptest.NewRequest(method, path, nil))
		return w
	}
	const base = "/api/mission/schedules/"
	for _, tc := range []struct {
		query string
		limit int
	}{{"", 20}, {"?limit=5", 5}, {"?limit=200", 200}, {"?limit=201", 20}, {"?limit=x", 20}} {
		w := do(http.MethodGet, base+"1/runs"+tc.query)
		var runs []storage.CronRun
		if err := json.NewDecoder(w.Body).Decode(&runs); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%q: code %d, %v", tc.query, w.Code, err)
		}
		if len(runs) != 2 || runs[0].ID != 12 || !runs[0].Delivered || runs[1].Status != storage.CronRunSkipped || stub.runsLimit != tc.limit {
			t.Fatalf("%q: runs = %+v, limit = %d, want limit %d", tc.query, runs, stub.runsLimit, tc.limit)
		}
	}
	if w := do(http.MethodGet, base+"2/runs"); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("disabled job without runs = %d %s, want an empty array", w.Code, w.Body)
	}
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{http.MethodPost, "1/runs", http.StatusMethodNotAllowed},
		{http.MethodGet, "99/runs", http.StatusNotFound},
		{http.MethodGet, "1", http.StatusNotFound},
		{http.MethodGet, "1/other", http.StatusNotFound},
		{http.MethodGet, "abc/runs", http.StatusBadRequest},
		{http.MethodGet, "0/runs", http.StatusBadRequest},
	} {
		if w := do(tc.method, base+tc.path); w.Code != tc.code {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, w.Code, tc.code)
		}
	}
	stub.runsErr = errors.New("disk error")
	if w := do(http.MethodGet, base+"1/runs"); w.Code != http.StatusInternalServerError {
		t.Fatalf("store failure = %d, want 500", w.Code)
	}
}
