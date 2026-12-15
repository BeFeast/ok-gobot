//go:build unix

package cron

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"ok-gobot/internal/runtime"
	"ok-gobot/internal/storage"
)

func TestRunExecStopsShellAtDeadline(t *testing.T) {
	for name, command := range map[string]string{
		"compound": "sleep 30; true",
		"pipeline": "sleep 30 | cat",
		"child":    "sleep 30 & echo $!; wait",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			start := time.Now()
			result, err := (&Scheduler{}).runExec(ctx, storage.CronJob{Task: command})
			if err == nil || ctx.Err() == nil || time.Since(start) >= 4*time.Second {
				t.Fatalf("exec cron did not stop promptly: %v, %v after %s", err, ctx.Err(), time.Since(start))
			}
			if name == "child" {
				assertCronChildStopped(t, result.Summary)
			}
		})
	}
}

func TestRunExecCleansUpAfterNormalShellExit(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	start := time.Now()
	result, err := (&Scheduler{}).runExec(ctx, storage.CronJob{Task: "echo start; sleep 30 & echo $!"})
	if err != nil || time.Since(start) >= 5*time.Second || !strings.HasPrefix(result.Summary, "start\n") {
		t.Fatalf("unexpected cron result after normal shell exit: %q, %v (%s)", result.Summary, err, time.Since(start))
	}
	assertCronChildStopped(t, strings.Split(result.Summary, "\n")[1])
}

func assertCronChildStopped(t *testing.T, pidText string) {
	t.Helper()
	pid, err := strconv.Atoi(pidText)
	if err != nil || pid <= 0 {
		t.Fatalf("shell did not record child PID: %q", pidText)
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		output, err := exec.Command("ps", "-o", "stat=", "-p", pidText).Output()
		state := strings.TrimSpace(string(output))
		if failure, ok := err.(*exec.ExitError); ok && failure.ExitCode() == 1 || err == nil && strings.HasPrefix(state, "Z") {
			return
		}
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("cron left a live child %d", pid)
}

func TestDurableCronExecTimeoutDeliversTerminalReport(t *testing.T) {
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	scheduler := NewScheduler(store, nil)
	scheduler.SetJobService(runtime.NewJobService(store))
	reports := captureJobReport(scheduler)
	scheduler.fireDurable(storage.CronJob{ID: 1, ChatID: 42, Type: "exec", Task: "sleep 30 | cat"}, time.Second)

	var report JobReport
	select {
	case report = <-reports:
	case <-time.After(5 * time.Second):
		t.Error("waitAndDeliver did not deliver a terminal report within 5s")
		// The test has failed. Give the detached writer a bounded chance to
		// finish before cleanup closes the store and removes its directory.
		report = receiveCronEvent(t, reports, "late terminal report during cleanup")
	}
	if report.CronJobID != 1 || report.JobID == "" || report.Status != string(runtime.JobStatusTimedOut) {
		t.Fatalf("expected durable timeout report, got %+v", report)
	}
	job, err := store.GetJob(report.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if job == nil || job.Kind != "cron_exec" || job.TimeoutSeconds != 1 || job.Status != report.Status {
		t.Fatalf("expected persisted one-second exec timeout, got %+v", job)
	}
	select {
	case extra := <-reports:
		t.Fatalf("unexpected second terminal report: %+v", extra)
	default:
	}
}
