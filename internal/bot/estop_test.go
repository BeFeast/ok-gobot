package bot

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/config"
	"ok-gobot/internal/runtime"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/tools"
)

func TestHandleEstopCommand_AdminCanToggleAndReadStatus(t *testing.T) {
	t.Parallel()

	store, err := storage.New(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatalf("storage.New() error = %v", err)
	}
	defer store.Close() //nolint:errcheck

	bot := &Bot{
		store: store,
		authManager: NewAuthManager(store, config.AuthConfig{
			Mode:    "allowlist",
			AdminID: 42,
		}),
	}

	ctx := &fakeContext{
		msg: &telebot.Message{
			Payload: "on",
			Chat:    &telebot.Chat{ID: 100, Type: telebot.ChatPrivate},
			Sender:  &telebot.User{ID: 42},
		},
	}
	if err := bot.guardUnauthorizedDM(false, bot.handleEstopCommand)(ctx); err != nil {
		t.Fatalf("handleEstopCommand(on) error = %v", err)
	}

	enabled, err := store.IsEmergencyStopEnabled()
	if err != nil {
		t.Fatalf("IsEmergencyStopEnabled() error = %v", err)
	}
	if !enabled {
		t.Fatal("expected estop to be enabled")
	}
	if got := ctx.sent[len(ctx.sent)-1]; !strings.Contains(got, "estop is ON") {
		t.Fatalf("unexpected on response: %q", got)
	}

	ctx.msg.Payload = "status"
	if err := bot.handleEstopCommand(ctx); err != nil {
		t.Fatalf("handleEstopCommand(status) error = %v", err)
	}
	if got := ctx.sent[len(ctx.sent)-1]; !strings.Contains(got, "Disabled tool families") {
		t.Fatalf("unexpected status response: %q", got)
	}

	ctx.msg.Payload = "off"
	if err := bot.handleEstopCommand(ctx); err != nil {
		t.Fatalf("handleEstopCommand(off) error = %v", err)
	}

	enabled, err = store.IsEmergencyStopEnabled()
	if err != nil {
		t.Fatalf("IsEmergencyStopEnabled() after off error = %v", err)
	}
	if enabled {
		t.Fatal("expected estop to be disabled")
	}
	if got := ctx.sent[len(ctx.sent)-1]; !strings.Contains(got, "estop is OFF") {
		t.Fatalf("unexpected off response: %q", got)
	}
}

func TestHandleEstopCommand_RejectsUnauthorizedToggle(t *testing.T) {
	t.Parallel()

	store, err := storage.New(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatalf("storage.New() error = %v", err)
	}
	defer store.Close() //nolint:errcheck

	bot := &Bot{
		store: store,
		authManager: NewAuthManager(store, config.AuthConfig{
			Mode:         "allowlist",
			AdminID:      42,
			AllowedUsers: []int64{7},
		}),
	}

	ctx := &fakeContext{
		msg: &telebot.Message{
			Payload: "on",
			Chat:    &telebot.Chat{ID: 101, Type: telebot.ChatPrivate},
			Sender:  &telebot.User{ID: 7},
		},
	}
	if err := bot.guardUnauthorizedDM(false, bot.handleEstopCommand)(ctx); err != nil {
		t.Fatalf("handleEstopCommand(on) error = %v", err)
	}

	enabled, err := store.IsEmergencyStopEnabled()
	if err != nil {
		t.Fatalf("IsEmergencyStopEnabled() error = %v", err)
	}
	if enabled {
		t.Fatal("expected unauthorized toggle to leave estop disabled")
	}
	if got := ctx.sent[len(ctx.sent)-1]; !strings.Contains(got, "only available to administrators") {
		t.Fatalf("unexpected unauthorized response: %q", got)
	}
}

func TestEstopCancelsRunningWorkAcrossSessions(t *testing.T) {
	b, cmd := newJobCancellationTestBot(t)
	started := installWaitingTurnHub(b, time.Minute)
	var runs []<-chan agent.RunEvent
	for _, req := range []agent.RunRequest{
		{SessionKey: agent.NewDMSessionKey(200), ChatID: 200},
		{SessionKey: "btw:300:1", ChatID: 300, Detached: true},
	} {
		req.Context = t.Context()
		req.Content = "wait"
		runs = append(runs, b.hub.Submit(req))
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("hub run did not start")
		}
	}
	// A runner might report its own timeout while unwinding after cancellation.
	jobID := startCancellableJob(t, b.jobService, context.DeadlineExceeded)
	cmd.msg.Payload = "on"
	if err := b.handleEstopCommand(cmd); err != nil {
		t.Fatal(err)
	}
	if len(cmd.sent) != 1 || !strings.Contains(cmd.sent[0], "2 hub run(s), 0 background tool call(s), and 1 durable job(s)") {
		t.Fatalf("estop response = %v", cmd.sent)
	}
	cmd.msg.Payload = "off"
	if err := b.handleEstopCommand(cmd); err != nil {
		t.Fatal(err)
	}
	for _, events := range runs {
		select {
		case event := <-events:
			if event.Type != agent.RunEventError || !errors.Is(event.Err, context.Canceled) {
				t.Fatalf("run event = %+v, want cancellation", event)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("hub run did not stop")
		}
	}
	requireCancelledJob(t, b.store, jobID, 5*time.Second)
}

func TestJobCancelStopsRunningDurableJob(t *testing.T) {
	b, cmd := newJobCancellationTestBot(t)
	// A runner can return nil after noticing cancellation and cleaning up.
	jobID := startCancellableJob(t, b.jobService, nil)
	cmd.msg.Payload = jobID
	started := time.Now()
	if err := b.handleTGJobCancelCommand(cmd); err != nil {
		t.Fatal(err)
	}
	if len(cmd.sent) != 1 || !strings.Contains(cmd.sent[0], "Cancellation requested") {
		t.Fatalf("job_cancel response = %v", cmd.sent)
	}
	requireCancelledJob(t, b.store, jobID, time.Second-time.Since(started))
}

func newJobCancellationTestBot(t *testing.T) (*Bot, *fakeContext) {
	t.Helper()
	store, err := storage.New(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	b := &Bot{
		store:        store,
		jobService:   runtime.NewJobService(store),
		authManager:  NewAuthManager(store, config.AuthConfig{Mode: "allowlist", AdminID: 42}),
		personality:  &agent.Personality{Files: map[string]string{"IDENTITY.md": "Test Bot"}},
		toolRegistry: tools.NewRegistry(),
	}
	cmd := &fakeContext{msg: &telebot.Message{
		Chat: &telebot.Chat{ID: 100, Type: telebot.ChatPrivate}, Sender: &telebot.User{ID: 42},
	}}
	return b, cmd
}

func startCancellableJob(t *testing.T, svc *runtime.JobService, resultErr error) string {
	t.Helper()
	started := make(chan struct{})
	job, err := svc.StartDetached(t.Context(), runtime.JobSpec{Kind: "cron_exec", Timeout: time.Minute},
		func(ctx context.Context, _ *storage.Job, _ *runtime.JobService) (runtime.JobRunResult, error) {
			close(started)
			<-ctx.Done()
			return runtime.JobRunResult{}, resultErr
		})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("durable job did not start")
	}
	return job.JobID
}

func requireCancelledJob(t *testing.T, store *storage.Store, jobID string, wait time.Duration) {
	t.Helper()
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline.C:
			t.Fatal("durable job did not stop in time")
		case <-ticker.C:
		}
		job, err := store.GetJob(jobID)
		if err != nil || job == nil {
			t.Fatalf("GetJob(%s) = %v, %v", jobID, job, err)
		}
		switch job.Status {
		case string(runtime.JobStatusRunning):
			continue
		case string(runtime.JobStatusCancelled):
			if !job.CancelRequested {
				t.Fatal("cancel request was not persisted")
			}
			return
		default:
			t.Fatalf("job status = %q, want cancelled", job.Status)
		}
	}
}
