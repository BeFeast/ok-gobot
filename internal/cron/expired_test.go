package cron

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robfig/cron/v3"

	"ok-gobot/internal/delegation"
	"ok-gobot/internal/storage"
)

// oneShotSchedule fires once at target and yields zero for every call at or
// after target, mirroring a one-shot / non-recurring cron entry.
type oneShotSchedule struct {
	target time.Time
}

func (s oneShotSchedule) Next(t time.Time) time.Time {
	if t.Before(s.target) {
		return s.target
	}
	return time.Time{}
}

func storedJob(t *testing.T, store *storage.Store, id int64) (storage.CronJob, bool) {
	t.Helper()
	jobs, err := store.GetAllCronJobs()
	if err != nil {
		t.Fatalf("GetAllCronJobs: %v", err)
	}
	for _, job := range jobs {
		if job.ID == id {
			return job, true
		}
	}
	return storage.CronJob{}, false
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func TestOneShotJobAutoDisablesAfterFiring(t *testing.T) {
	store := newTestStore(t)
	t.Cleanup(func() { store.Close() }) //nolint:errcheck

	var fired atomic.Int32
	sched := NewScheduler(store, func(_ context.Context, _ storage.CronJob, _ *delegation.Job) error {
		fired.Add(1)
		return nil
	})

	fireAt := time.Now().Add(150 * time.Millisecond)
	sched.scheduleParser = func(expr string) (cron.Schedule, error) {
		if expr == "@once" {
			return oneShotSchedule{target: fireAt}, nil
		}
		return nativeParser.Parse(expr)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(sched.Stop)

	id, err := sched.AddJob("@once", "one-shot task", 42)
	if err != nil {
		t.Fatalf("AddJob: %v", err)
	}

	before, found := storedJob(t, store, id)
	if !found || !before.Enabled || before.NextRun == "" {
		t.Fatalf("before fire: found=%v job=%+v, want enabled with persisted next_run", found, before)
	}

	waitForCondition(t, 3*time.Second, "one-shot job to fire and auto-disable", func() bool {
		if fired.Load() == 0 {
			return false
		}
		job, ok := storedJob(t, store, id)
		return ok && !job.Enabled && job.NextRun == ""
	})

	if got := fired.Load(); got != 1 {
		t.Fatalf("fire count = %d, want 1", got)
	}
	if _, err := sched.GetNextRun(id); err == nil {
		t.Fatalf("GetNextRun(%d) succeeded after auto-disable, want error", id)
	}
	active, err := sched.ListJobs()
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("ListJobs after auto-disable = %+v, want empty", active)
	}
	if n := len(sched.cron.Entries()); n != 0 {
		t.Fatalf("cron entries = %d, want 0", n)
	}
}

func TestExpiredJobAutoDisabledOnStartLoad(t *testing.T) {
	store := newTestStore(t)
	t.Cleanup(func() { store.Close() }) //nolint:errcheck

	// Feb 30 parses cleanly in robfig/cron/v3 but yields a zero Next() time.
	expiredID, err := store.SaveCronJob("0 0 0 30 2 *", "stale one-shot", 42)
	if err != nil {
		t.Fatalf("SaveCronJob(expired): %v", err)
	}
	if err := store.UpdateCronJobNextRun(expiredID, "2026-08-11T18:12:00Z"); err != nil {
		t.Fatalf("UpdateCronJobNextRun(expired): %v", err)
	}

	recurringID, err := store.SaveCronJob("0 0 9 * * *", "daily morning check", 42)
	if err != nil {
		t.Fatalf("SaveCronJob(recurring): %v", err)
	}

	sched := NewScheduler(store, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(sched.Stop)

	expiredJob, found := storedJob(t, store, expiredID)
	if !found {
		t.Fatalf("expired job %d missing from store", expiredID)
	}
	if expiredJob.Enabled || expiredJob.NextRun != "" {
		t.Fatalf("expired job after load = %+v, want enabled=false and empty next_run", expiredJob)
	}
	if _, err := sched.GetNextRun(expiredID); err == nil {
		t.Fatalf("GetNextRun(%d) succeeded for expired job, want error", expiredID)
	}

	recurringJob, found := storedJob(t, store, recurringID)
	if !found {
		t.Fatalf("recurring job %d missing from store", recurringID)
	}
	if !recurringJob.Enabled || recurringJob.NextRun == "" {
		t.Fatalf("recurring job after load = %+v, want enabled=true with non-empty next_run", recurringJob)
	}
	next, err := sched.GetNextRun(recurringID)
	if err != nil || next.IsZero() {
		t.Fatalf("GetNextRun(recurring) = %v, %v; want future time", next, err)
	}
	if n := len(sched.cron.Entries()); n != 1 {
		t.Fatalf("cron entries = %d, want 1", n)
	}
}

func TestToggleOnExpiredJobRefusesAndStaysDisabled(t *testing.T) {
	store := newTestStore(t)
	t.Cleanup(func() { store.Close() }) //nolint:errcheck

	id, err := store.SaveCronJob("0 0 0 30 2 *", "stale one-shot", 42)
	if err != nil {
		t.Fatalf("SaveCronJob: %v", err)
	}
	if err := store.ToggleCronJob(id, false); err != nil {
		t.Fatalf("ToggleCronJob(false): %v", err)
	}

	sched := NewScheduler(store, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(sched.Stop)

	err = sched.ToggleJob(id, true)
	if !errors.Is(err, ErrNoFutureRun) {
		t.Fatalf("ToggleJob(expired, true) err = %v, want ErrNoFutureRun", err)
	}

	job, found := storedJob(t, store, id)
	if !found || job.Enabled || job.NextRun != "" {
		t.Fatalf("job after failed toggle = %+v, want enabled=false and empty next_run", job)
	}
	if n := len(sched.cron.Entries()); n != 0 {
		t.Fatalf("cron entries = %d, want 0", n)
	}
}

func TestAddJobRejectsNoFutureRunExpression(t *testing.T) {
	sched := startedScheduler(t)

	if _, err := sched.AddJob("0 0 0 30 2 *", "impossible date", 42); !errors.Is(err, ErrNoFutureRun) {
		t.Fatalf("AddJob err = %v, want ErrNoFutureRun", err)
	}
	if _, err := sched.AddExecJob("0 0 0 30 2 *", "echo never", 42, 10); !errors.Is(err, ErrNoFutureRun) {
		t.Fatalf("AddExecJob err = %v, want ErrNoFutureRun", err)
	}

	all, err := sched.ListAllJobs()
	if err != nil {
		t.Fatalf("ListAllJobs: %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("ListAllJobs = %+v, want empty", all)
	}
}

func TestRecurringJobRemainsEnabledAfterFiring(t *testing.T) {
	store := newTestStore(t)
	t.Cleanup(func() { store.Close() }) //nolint:errcheck

	var fired atomic.Int32
	sched := NewScheduler(store, func(_ context.Context, _ storage.CronJob, _ *delegation.Job) error {
		fired.Add(1)
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(sched.Stop)

	id, err := sched.AddJob("* * * * * *", "recurring heartbeat", 42)
	if err != nil {
		t.Fatalf("AddJob: %v", err)
	}

	waitForCondition(t, 3*time.Second, "recurring job to fire", func() bool {
		return fired.Load() >= 1
	})

	job, found := storedJob(t, store, id)
	if !found || !job.Enabled || job.NextRun == "" {
		t.Fatalf("recurring job after firing = %+v, want enabled=true with non-empty next_run", job)
	}
	next, err := sched.GetNextRun(id)
	if err != nil || next.IsZero() {
		t.Fatalf("GetNextRun after firing = %v, %v; want future time", next, err)
	}
}
