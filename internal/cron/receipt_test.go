package cron

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"ok-gobot/internal/delegation"
	"ok-gobot/internal/role"
	"ok-gobot/internal/runtime"
	"ok-gobot/internal/storage"
)

const receiptChat = int64(42)

var errChatBlocked = errors.New("chat blocked")

func onlyReceipt(t *testing.T, store *storage.Store, jobID int64) storage.CronRun {
	t.Helper()
	runs, err := store.GetCronRuns(jobID, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("receipts = %+v, %v; want exactly one", runs, err)
	}
	run := runs[0]
	if run.JobID != jobID || run.ChatID != receiptChat || run.StartedAt.IsZero() || run.FinishedAt.Before(run.StartedAt) {
		t.Fatalf("malformed receipt: %+v", run)
	}
	return run
}

func assertReceipt(t *testing.T, run storage.CronRun, status string, delivered bool, errPart string) {
	t.Helper()
	if run.Status != status || run.Delivered != delivered {
		t.Fatalf("receipt = %+v; want status %s, delivered %v", run, status, delivered)
	}
	if errPart == "" && run.Error != "" || !strings.Contains(run.Error, errPart) {
		t.Fatalf("receipt error = %q, want it to contain %q", run.Error, errPart)
	}
}

// Each fire is triggered by hand and each report is awaited through a channel
// that opens after the receipt write, so no case depends on the clock.
func TestDurableReceipts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		exec      string // shell task; empty means an LLM job
		llmErr    error
		reportErr error
		status    string
		delivered bool
		errPart   string
	}{
		{name: "exec success", exec: "echo hello", status: "ok", delivered: true},
		{name: "exec report lost", exec: "echo hello", reportErr: errChatBlocked, status: "ok", errPart: "not delivered: chat blocked"},
		{name: "exec failure reported", exec: "exit 3", status: "error", delivered: true, errPart: "exit status 3"},
		{name: "exec failure and report lost", exec: "exit 3", reportErr: errChatBlocked, status: "error", errPart: "exit status 3; not delivered: chat blocked"},
		{name: "llm success", status: "ok", delivered: true},
		{name: "llm status report lost but answer sent", reportErr: errChatBlocked, status: "ok", delivered: true},
		{name: "llm answer lost but status report sent", llmErr: &OutputDeliveryError{Err: errChatBlocked}, status: "ok", errPart: "chat blocked"},
		{name: "llm without output", llmErr: ErrNoOutput, status: "ok", errPart: "no output"},
		{name: "llm failure reported", llmErr: errors.New("model down"), status: "error", delivered: true, errPart: "model down"},
		{name: "llm timeout", llmErr: context.DeadlineExceeded, status: "timeout", delivered: true, errPart: "deadline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			defer store.Close() //nolint:errcheck
			sched := NewScheduler(store, func(context.Context, storage.CronJob, *delegation.Job) error { return tc.llmErr })
			sched.SetExecAllowedForChat(func(int64) bool { return true })
			sched.SetJobService(runtime.NewJobService(store))
			reports := captureJobReportWithResult(sched, tc.reportErr)

			var id int64
			var err error
			if tc.exec != "" {
				id, err = sched.AddExecJob(cronTestSchedule, tc.exec, receiptChat, int(cronTestWait.Seconds()))
			} else {
				id, err = sched.AddJob(cronTestSchedule, "daily question", receiptChat)
			}
			if err != nil {
				t.Fatal(err)
			}
			fireScheduledJob(t, sched, id)
			receiveCronEvent(t, reports, "job report")
			assertReceipt(t, onlyReceipt(t, store, id), tc.status, tc.delivered, tc.errPart)
		})
	}
}

func TestRoleJobReceipt(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck
	sched := NewScheduler(store, nil)
	sched.SetJobService(runtime.NewJobService(store))
	sched.SetRoleAgentSubmitter(&fakeAgentHub{content: "role findings"})
	reports := captureJobReport(sched)
	fireRegisteredRole(t, sched, &role.Manifest{Name: "reviewer", Schedule: cronTestSchedule, Prompt: "Review."}, receiptChat)
	report := receiveCronEvent(t, reports, "role report")

	run := onlyReceipt(t, store, report.CronJobID)
	assertReceipt(t, run, storage.CronRunOK, true, "")
	if !strings.Contains(run.Summary, "role findings") {
		t.Fatalf("summary = %q, want the role output", run.Summary)
	}
}

// The legacy path is synchronous: the receipt exists when the fire returns.
func TestLegacyReceipts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		exec      string
		llmErr    error
		notifyErr error
		status    string
		delivered bool
		errPart   string
	}{
		{name: "exec success", exec: "echo hello", status: "ok", delivered: true},
		{name: "exec notification lost", exec: "echo hello", notifyErr: errChatBlocked, status: "ok", errPart: "chat blocked"},
		{name: "exec without output", exec: "true", status: "ok", errPart: "no output"},
		{name: "exec failure reported", exec: "exit 3", status: "error", delivered: true, errPart: "exit status 3"},
		{name: "llm success", status: "ok", delivered: true},
		{name: "llm failure is not reported", llmErr: errors.New("model down"), status: "error", errPart: "model down; not delivered"},
		{name: "llm timeout", llmErr: context.DeadlineExceeded, status: "timeout", errPart: "deadline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			defer store.Close() //nolint:errcheck
			sched := NewScheduler(store, func(context.Context, storage.CronJob, *delegation.Job) error { return tc.llmErr })
			sched.SetNotifier(func(int64, string) error { return tc.notifyErr })
			job := storage.CronJob{ID: 5, ChatID: receiptChat, Type: "llm", Task: "daily question"}
			if tc.exec != "" {
				job.Type, job.Task = "exec", tc.exec
			}
			sched.fireLegacy(job, cronTestWait)
			assertReceipt(t, onlyReceipt(t, store, job.ID), tc.status, tc.delivered, tc.errPart)
		})
	}
}

func TestSkippedFiresAreRecorded(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck
	sched := NewScheduler(store, nil)
	denied, err := sched.AddExecJob(cronTestSchedule, "echo no", receiptChat, 10)
	if err != nil {
		t.Fatal(err)
	}
	fireScheduledJob(t, sched, denied)
	assertReceipt(t, onlyReceipt(t, store, denied), storage.CronRunSkipped, false, "operator's chat")

	stopped, err := sched.AddJob(cronTestSchedule, "daily question", receiptChat)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetEmergencyStopEnabled(true); err != nil {
		t.Fatal(err)
	}
	fireScheduledJob(t, sched, stopped)
	assertReceipt(t, onlyReceipt(t, store, stopped), storage.CronRunSkipped, false, "emergency stop")
}

func TestReceiptRedactsJobOutput(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck
	sched := NewScheduler(store, nil)
	sched.SetNotifier(func(int64, string) error { return errors.New("password=" + cronSecret) })
	sched.fireLegacy(storage.CronJob{ID: 5, ChatID: receiptChat, Type: "exec", Task: "echo API_TOKEN=" + cronSecret}, cronTestWait)
	run := onlyReceipt(t, store, 5)
	if run.Summary == "" || strings.Contains(run.Summary+run.Error, cronSecret) {
		t.Fatalf("receipt lost its content or leaks the secret: %+v", run)
	}
}

func TestDurableReceiptMapsStatusAndLimit(t *testing.T) {
	t.Parallel()
	run := durableReceipt(JobReport{Status: "budget_exceeded", LimitReason: "tool_calls"}, &outputOutcome{}, nil)
	assertReceipt(t, run, storage.CronRunError, true, "budget_exceeded: tool_calls")
	run = durableReceipt(JobReport{Status: "cancelled", Error: "context canceled"}, &outputOutcome{}, errNoTargetChat)
	assertReceipt(t, run, storage.CronRunError, false, "context canceled; not delivered")
}

// Writing a receipt must not need the scheduler lock, which ToggleJob holds.
func TestReceiptIsRecordedWithoutSchedulerLock(t *testing.T) {
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck
	sched := NewScheduler(store, nil)
	done := make(chan struct{})
	sched.mu.Lock()
	go func() {
		defer close(done)
		sched.recordSkip(storage.CronJob{ID: 5, ChatID: receiptChat}, skipEstop)
	}()
	select {
	case <-done:
	case <-time.After(cronTestWait):
		t.Error("recordRun blocked on the scheduler lock")
	}
	sched.mu.Unlock()
	<-done
	onlyReceipt(t, store, 5)
}
