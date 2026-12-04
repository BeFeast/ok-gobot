package cron

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"ok-gobot/internal/tools"
)

// toggleTestSpec never fires during a test run, so the tests add no SQLite
// contention from job executions.
const toggleTestSpec = "0 0 9 * * *"

const toggleTestDeadline = 2 * time.Second

// within runs fn in a goroutine and fails the test if it does not return in
// time. A scheduler deadlock shows up here as a timeout, not a hung test run.
func within(t *testing.T, name string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(toggleTestDeadline):
		t.Fatalf("%s did not return within %v (scheduler mutex deadlock?)", name, toggleTestDeadline)
	}
}

func startedScheduler(t *testing.T) *Scheduler {
	t.Helper()
	store := newTestStore(t)
	t.Cleanup(func() { store.Close() }) //nolint:errcheck

	sched := NewScheduler(store, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(sched.Stop)
	return sched
}

func storedJobEnabled(t *testing.T, sched *Scheduler, id int64) (enabled, found bool) {
	t.Helper()
	jobs, err := sched.store.GetAllCronJobs()
	if err != nil {
		t.Fatalf("GetAllCronJobs: %v", err)
	}
	for _, job := range jobs {
		if job.ID == id {
			return job.Enabled, true
		}
	}
	return false, false
}

func TestToggleJobDoesNotDeadlock(t *testing.T) {
	sched := startedScheduler(t)

	id, err := sched.AddJob(toggleTestSpec, "morning reminder", 42)
	if err != nil {
		t.Fatalf("AddJob: %v", err)
	}

	for _, enabled := range []bool{true, false, true} {
		var toggleErr error
		within(t, "ToggleJob("+strconv.FormatBool(enabled)+")", func() {
			toggleErr = sched.ToggleJob(id, enabled)
		})
		if toggleErr != nil {
			t.Fatalf("ToggleJob(%v): %v", enabled, toggleErr)
		}
		if got, _ := storedJobEnabled(t, sched, id); got != enabled {
			t.Fatalf("stored enabled = %v after ToggleJob(%v)", got, enabled)
		}
	}

	var next time.Time
	within(t, "GetNextRun", func() {
		next, err = sched.GetNextRun(id)
	})
	if err != nil || next.IsZero() {
		t.Fatalf("GetNextRun = %v, %v; want a scheduled time", next, err)
	}
	if n := len(sched.cron.Entries()); n != 1 {
		t.Fatalf("cron entries = %d, want 1", n)
	}

	// Other scheduler calls still get the mutex.
	within(t, "AddJob", func() {
		_, err = sched.AddJob(toggleTestSpec, "second", 42)
	})
	if err != nil {
		t.Fatalf("AddJob after toggles: %v", err)
	}
	within(t, "Stop", sched.Stop)
}

func TestToggleJobUnknownID(t *testing.T) {
	sched := startedScheduler(t)
	var err error
	within(t, "ToggleJob(missing)", func() { err = sched.ToggleJob(999, true) })
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("ToggleJob(missing) err = %v, want not found", err)
	}
	if n := len(sched.cron.Entries()); n != 0 {
		t.Fatalf("cron entries = %d, want 0", n)
	}
}

func TestCronToolToggleWithRealScheduler(t *testing.T) {
	sched := startedScheduler(t)
	const chat = int64(42)
	tool := tools.NewCronTool(sched, chat)

	run := func(params map[string]string) (string, error) {
		t.Helper()
		var out string
		var err error
		within(t, "cron "+params["command"], func() {
			out, err = tool.ExecuteJSON(context.Background(), params)
		})
		return out, err
	}
	mustRun := func(params map[string]string) string {
		t.Helper()
		out, err := run(params)
		if err != nil {
			t.Fatalf("cron %v: %v", params, err)
		}
		return out
	}
	wantEnabled := func(id int64, want bool) {
		t.Helper()
		got, found := storedJobEnabled(t, sched, id)
		if !found {
			t.Fatalf("job %d missing from the store", id)
		}
		if got != want {
			t.Fatalf("job %d enabled = %v, want %v", id, got, want)
		}
		_, nextErr := sched.GetNextRun(id)
		if scheduled := nextErr == nil; scheduled != want {
			t.Fatalf("job %d scheduled = %v, want %v", id, scheduled, want)
		}
	}

	id, err := sched.AddJob(toggleTestSpec, "morning reminder", chat)
	if err != nil {
		t.Fatalf("AddJob: %v", err)
	}
	ids := strconv.FormatInt(id, 10)

	mustRun(map[string]string{"command": "toggle", "id": ids, "state": "off"})
	wantEnabled(id, false)

	list := mustRun(map[string]string{"command": "list"})
	if !strings.Contains(list, "⏸️ #"+ids) || !strings.Contains(list, "paused") {
		t.Fatalf("list does not show the paused job:\n%s", list)
	}

	mustRun(map[string]string{"command": "toggle", "id": ids, "state": "on"})
	wantEnabled(id, true)

	// No state: flip the current value, both ways.
	mustRun(map[string]string{"command": "toggle", "id": ids})
	wantEnabled(id, false)
	mustRun(map[string]string{"command": "toggle", "id": ids})
	wantEnabled(id, true)

	if _, err := run(map[string]string{"command": "toggle", "id": ids, "state": "maybe"}); err == nil || !strings.Contains(err.Error(), "invalid toggle state") {
		t.Fatalf("state=maybe err = %v, want invalid toggle state", err)
	}
	wantEnabled(id, true)

	// A paused job of another chat stays out of reach.
	other, err := sched.AddJob(toggleTestSpec, "someone else's job", 7)
	if err != nil {
		t.Fatalf("AddJob(other): %v", err)
	}
	if err := sched.ToggleJob(other, false); err != nil {
		t.Fatalf("ToggleJob(other, false): %v", err)
	}
	otherIDs := strconv.FormatInt(other, 10)
	for _, cmd := range []string{"toggle", "remove"} {
		if _, err := run(map[string]string{"command": cmd, "id": otherIDs}); err == nil || !strings.Contains(err.Error(), "does not belong to this chat") {
			t.Fatalf("%s of another chat's job err = %v, want ownership error", cmd, err)
		}
	}
	wantEnabled(other, false)

	// A paused job can be removed.
	mustRun(map[string]string{"command": "toggle", "id": ids, "state": "off"})
	mustRun(map[string]string{"command": "remove", "id": ids})
	if _, found := storedJobEnabled(t, sched, id); found {
		t.Fatalf("job %d still stored after remove", id)
	}
	if n := len(sched.cron.Entries()); n != 0 {
		t.Fatalf("cron entries = %d after removing the only enabled job, want 0", n)
	}
}

// Every Stop call, including a concurrent second one, returns only after the
// running jobs have finished, so a caller can close the store safely.
func TestStopWaitsForRunningJobsInEveryCaller(t *testing.T) {
	sched := NewScheduler(newTestStore(t), nil)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	// A native entry touches no SQLite; it fires on the next second.
	if err := sched.ReplaceNativeJobs("test", []string{"* * * * * *"}, func() {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	}); err != nil {
		t.Fatalf("ReplaceNativeJobs: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("native job did not fire")
	}

	returned := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func(i int) {
			sched.Stop()
			returned <- i
		}(i)
	}
	select {
	case i := <-returned:
		t.Fatalf("Stop call %d returned while a job was still running", i)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	for i := 0; i < 2; i++ {
		select {
		case <-returned:
		case <-time.After(toggleTestDeadline):
			t.Fatal("Stop did not return after the running job finished")
		}
	}
}
