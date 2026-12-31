package cron

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"ok-gobot/internal/delegation"
	"ok-gobot/internal/role"
	"ok-gobot/internal/runtime"
	"ok-gobot/internal/storage"
)

const cronTestWait = 45 * time.Second
const cronTestSchedule = "0 0 0 1 1 *"

func TestWaitAndDeliverStopsWhenDurableJobIsMissing(t *testing.T) {
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	sched := &Scheduler{store: store}
	reports := captureJobReport(sched)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sched.waitAndDeliver(storage.CronJob{ID: 1}, "deleted-job", time.Now(), nil)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery polling did not stop for a missing durable job")
	}
	select {
	case report := <-reports:
		t.Fatalf("unexpected report for a missing durable job: %+v", report)
	default:
	}
}

func newTestStore(t *testing.T) *storage.Store {
	t.Helper()
	// These isolated files exercise persistence across connections. Flushing
	// every migration and job update to disk can stall report delivery in CI.
	store, err := storage.New(filepath.Join(t.TempDir(), "cron-test.db") + "?_busy_timeout=30000&_synchronous=OFF")
	if err != nil {
		t.Fatalf("storage.New failed: %v", err)
	}
	return store
}

func fireScheduledJob(t *testing.T, sched *Scheduler, cronID int64) {
	t.Helper()
	entry := sched.cron.Entry(sched.jobs[cronID])
	if !entry.Valid() {
		t.Fatalf("cron job %d has no scheduler entry", cronID)
	}
	entry.WrappedJob.Run()
}

func fireRegisteredRole(t *testing.T, sched *Scheduler, manifest *role.Manifest, chatID int64) {
	t.Helper()
	if err := sched.RegisterRoleJobs([]*role.Manifest{manifest}, chatID); err != nil {
		t.Fatalf("RegisterRoleJobs failed: %v", err)
	}
	jobs, err := sched.ListJobs()
	if err != nil || len(jobs) != 1 {
		t.Fatalf("ListJobs = %+v, %v; want one registered role", jobs, err)
	}
	fireScheduledJob(t, sched, jobs[0].ID)
}

func captureJobReport(sched *Scheduler) <-chan JobReport {
	reports := make(chan JobReport, 1)
	sched.SetReportDeliverer(func(_ int64, report JobReport) { reports <- report })
	return reports
}

func receiveCronEvent[T any](t *testing.T, events <-chan T, name string) T {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(cronTestWait):
		t.Fatalf("timed out waiting for %s", name)
		var zero T
		return zero
	}
}

func TestSchedulerDurableExecJob(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	jobService := runtime.NewJobService(store)

	sched := NewScheduler(store, nil)
	sched.SetExecAllowedForChat(func(int64) bool { return true })
	sched.SetJobService(jobService)
	reports := captureJobReport(sched)

	cronID, err := sched.AddExecJob(cronTestSchedule, "echo hello-durable", 42, int(cronTestWait.Seconds()))
	if err != nil {
		t.Fatalf("AddExecJob failed: %v", err)
	}

	fireScheduledJob(t, sched, cronID)
	r := receiveCronEvent(t, reports, "durable exec report")
	if r.CronJobID != cronID {
		t.Errorf("CronJobID = %d, want %d", r.CronJobID, cronID)
	}
	if r.Status != "succeeded" {
		t.Errorf("Status = %q, want succeeded", r.Status)
	}
	if r.JobID == "" {
		t.Error("expected durable JobID to be set")
	}
	if r.JobType != "exec" {
		t.Errorf("JobType = %q, want exec", r.JobType)
	}

	// Verify a durable job was persisted
	j, err := store.GetJob(r.JobID)
	if err != nil {
		t.Fatalf("GetJob failed: %v", err)
	}
	if j == nil {
		t.Fatal("expected durable job to exist in storage")
	}
	if j.Kind != "cron_exec" {
		t.Errorf("job kind = %q, want cron_exec", j.Kind)
	}
	if j.Status != "succeeded" {
		t.Errorf("job status = %q, want succeeded", j.Status)
	}
}

func TestSchedulerDurableLLMJob(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	jobService := runtime.NewJobService(store)

	executedTasks := make(chan string, 1)
	executor := func(_ context.Context, job storage.CronJob, _ *delegation.Job) error {
		executedTasks <- job.Task
		return nil
	}

	sched := NewScheduler(store, executor)
	sched.SetJobService(jobService)
	reports := captureJobReport(sched)

	const task = "summarize today"
	cronID, err := sched.AddJob(cronTestSchedule, task, 100)
	if err != nil {
		t.Fatalf("AddJob failed: %v", err)
	}

	fireScheduledJob(t, sched, cronID)
	r := receiveCronEvent(t, reports, "durable LLM report")
	if r.CronJobID != cronID {
		t.Errorf("CronJobID = %d, want %d", r.CronJobID, cronID)
	}
	if r.Status != "succeeded" {
		t.Errorf("Status = %q, want succeeded", r.Status)
	}
	if r.JobID == "" {
		t.Error("expected durable JobID to be set")
	}

	if got := receiveCronEvent(t, executedTasks, "LLM executor call"); got != task {
		t.Errorf("executed task = %q, want %q", got, task)
	}

	// Verify durable job was persisted with correct kind
	j, err := store.GetJob(r.JobID)
	if err != nil {
		t.Fatalf("GetJob failed: %v", err)
	}
	if j == nil {
		t.Fatal("expected durable job to exist")
	}
	if j.Kind != "cron_llm" {
		t.Errorf("job kind = %q, want cron_llm", j.Kind)
	}
}

func TestSchedulerRoleBudgetPassthrough(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	jobService := runtime.NewJobService(store)

	budgets := make(chan *delegation.Job, 1)
	executor := func(_ context.Context, _ storage.CronJob, budget *delegation.Job) error {
		budgets <- budget
		return nil
	}

	sched := NewScheduler(store, executor)
	sched.SetJobService(jobService)
	reports := captureJobReport(sched)

	fireRegisteredRole(t, sched, &role.Manifest{
		Name:         "budget-test",
		Schedule:     cronTestSchedule,
		Prompt:       "test prompt",
		Approval:     role.ApprovalAuto,
		MaxToolCalls: 10,
		MaxDuration:  2 * time.Minute,
		MaxTokens:    5000,
		MaxCostUSD:   0.50,
		MemoryPolicy: "read_only",
		Model:        "gpt-4",
	}, 42)
	receiveCronEvent(t, reports, "role budget report")
	budget := receiveCronEvent(t, budgets, "executor budget")

	if budget == nil {
		t.Fatal("expected executor to receive a non-nil budget for role job")
	}
	if budget.MaxToolCalls != 10 {
		t.Errorf("MaxToolCalls = %d, want 10", budget.MaxToolCalls)
	}
	if budget.MaxDuration != 2*time.Minute {
		t.Errorf("MaxDuration = %v, want 2m", budget.MaxDuration)
	}
	if budget.MaxTokens != 5000 {
		t.Errorf("MaxTokens = %d, want 5000", budget.MaxTokens)
	}
	if budget.MaxCostUSD != 0.50 {
		t.Errorf("MaxCostUSD = %f, want 0.50", budget.MaxCostUSD)
	}
	if budget.MemoryPolicy != "read_only" {
		t.Errorf("MemoryPolicy = %q, want read_only", budget.MemoryPolicy)
	}
	if budget.Model != "gpt-4" {
		t.Errorf("Model = %q, want gpt-4", budget.Model)
	}
}

func TestSchedulerLegacyFallback(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	notified := make(chan string, 1)

	sched := NewScheduler(store, nil)
	sched.SetExecAllowedForChat(func(int64) bool { return true })
	// No JobService set — should use legacy path
	sched.SetNotifier(func(_ int64, message string) {
		notified <- message
	})

	cronID, err := sched.AddExecJob(cronTestSchedule, "echo legacy-path", 42, int(cronTestWait.Seconds()))
	if err != nil {
		t.Fatalf("AddExecJob failed: %v", err)
	}

	fireScheduledJob(t, sched, cronID)
	receiveCronEvent(t, notified, "legacy exec notification")
}
