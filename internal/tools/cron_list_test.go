package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"ok-gobot/internal/storage"
)

type stubCronListScheduler struct {
	jobs    []storage.CronJob
	nextRun map[int64]time.Time
	nextErr map[int64]error
}

func (s *stubCronListScheduler) AddJob(string, string, int64) (int64, error)          { return 99, nil }
func (s *stubCronListScheduler) AddExecJob(string, string, int64, int) (int64, error) { return 99, nil }
func (s *stubCronListScheduler) RemoveJob(int64) error                                { return nil }
func (s *stubCronListScheduler) ToggleJob(int64, bool) error                          { return nil }
func (s *stubCronListScheduler) ListJobs() ([]storage.CronJob, error)                 { return s.jobs, nil }
func (s *stubCronListScheduler) ListAllJobs() ([]storage.CronJob, error)              { return s.jobs, nil }
func (s *stubCronListScheduler) GetCronRuns(int64, int) ([]storage.CronRun, error) {
	return nil, nil
}

func (s *stubCronListScheduler) GetLatestCronRunsByJob() (map[int64]storage.CronRun, error) {
	return nil, nil
}

func (s *stubCronListScheduler) GetNextRun(jobID int64) (time.Time, error) {
	if err, ok := s.nextErr[jobID]; ok {
		return time.Time{}, err
	}
	return s.nextRun[jobID], nil
}

func TestCronToolListReflectsUnscheduledJobs(t *testing.T) {
	t.Parallel()

	future := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	sched := &stubCronListScheduler{
		jobs: []storage.CronJob{
			{ID: 1, ChatID: 42, Expression: "0 0 9 * * *", Task: "active daily", Enabled: true},
			{ID: 2, ChatID: 42, Expression: "0 0 10 * * *", Task: "paused job", Enabled: false},
			{ID: 3, ChatID: 42, Expression: "0 0 0 30 2 *", Task: "zero next_run", Enabled: true},
			{ID: 4, ChatID: 42, Expression: "0 12 18 11 8 *", Task: "missing next_run", Enabled: true},
		},
		nextRun: map[int64]time.Time{
			1: future,
			3: {}, // zero time
		},
		nextErr: map[int64]error{
			4: errors.New("job not found"),
		},
	}

	tool := NewCronTool(sched, 42)
	out, err := tool.Execute(context.Background(), "list")
	if err != nil {
		t.Fatalf("Execute(list): %v", err)
	}

	if !strings.Contains(out, "✅ #1: active daily") || !strings.Contains(out, "Next: 2026-12-13 09:00") {
		t.Fatalf("active job not rendered as scheduled:\n%s", out)
	}
	if !strings.Contains(out, "⏸️ #2: paused job") || !strings.Contains(out, "Next: paused") {
		t.Fatalf("paused job not rendered as paused:\n%s", out)
	}
	if !strings.Contains(out, "⏸️ #3: zero next_run") || strings.Contains(out, "✅ #3") {
		t.Fatalf("zero next_run job must not render as active:\n%s", out)
	}
	if !strings.Contains(out, "⏸️ #4: missing next_run") || strings.Contains(out, "✅ #4") {
		t.Fatalf("missing next_run job must not render as active:\n%s", out)
	}
	if strings.Contains(out, "0001-01-01") {
		t.Fatalf("zero time formatted into output:\n%s", out)
	}
	if strings.Count(out, "Next: not scheduled") != 2 {
		t.Fatalf("expected 2 'Next: not scheduled' lines, got:\n%s", out)
	}
}

func TestCronToolAddFormatsZeroNextRunSafely(t *testing.T) {
	t.Parallel()

	sched := &stubCronListScheduler{
		nextRun: map[int64]time.Time{},
	}
	tool := NewCronTool(sched, 42)
	out, err := tool.Execute(context.Background(), "add", "0 9 * * *", "check")
	if err != nil {
		t.Fatalf("Execute(add): %v", err)
	}
	if strings.Contains(out, "0001-01-01") || !strings.Contains(out, "Next run: not scheduled") {
		t.Fatalf("unexpected add output:\n%s", out)
	}
}
