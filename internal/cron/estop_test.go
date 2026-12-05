package cron

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"ok-gobot/internal/delegation"
	"ok-gobot/internal/runtime"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/tools"
)

const estopTestSpec = "0 0 9 * * *"

func TestEstopSkipsExecFire(t *testing.T) {
	for _, mode := range []string{"durable", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			store := newTestStore(t)
			defer store.Close() //nolint:errcheck
			sched := NewScheduler(store, nil)
			sched.SetExecAllowedForChat(func(chatID int64) bool { return chatID == 42 })
			reports := make(chan JobReport, 1)
			sched.SetReportDeliverer(func(_ int64, report JobReport) { reports <- report })
			if mode == "durable" {
				sched.SetJobService(runtime.NewJobService(store))
			}
			if err := store.SetEmergencyStopEnabled(true); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(t.TempDir(), "marker")
			id, err := sched.AddExecJob(estopTestSpec, fmt.Sprintf("touch %q", marker), 42, 10)
			if err != nil {
				t.Fatal(err)
			}
			entry := sched.cron.Entry(sched.jobs[id])
			assertSkipped := func() {
				t.Helper()
				entry.Job.Run()
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("marker stat = %v, want not exist", err)
				}
				if jobs, err := store.ListJobs(10); err != nil || len(jobs) != 0 {
					t.Fatalf("durable jobs = %v, %v; want none", jobs, err)
				}
				select {
				case report := <-reports:
					t.Fatalf("skipped fire delivered a report: %+v", report)
				default:
				}
			}
			assertSkipped()
			if _, err := store.DB().Exec(`UPDATE app_state SET value = 'maybe' WHERE key = 'estop_enabled'`); err != nil {
				t.Fatal(err)
			}
			assertSkipped()

			if err := store.SetEmergencyStopEnabled(false); err != nil {
				t.Fatal(err)
			}
			entry.Job.Run()
			if mode == "durable" {
				select {
				case report := <-reports:
					if report.Status != "succeeded" || report.JobID == "" {
						t.Fatalf("expected a successful durable job, got %+v", report)
					}
				case <-time.After(cronTestWait):
					t.Fatal("timed out waiting for the durable job report")
				}
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("exec job did not create the marker after estop off: %v", err)
			}
		})
	}
}

func TestDurableFireRechecksEstopAfterScheduleGuard(t *testing.T) {
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	sched := NewScheduler(store, func(context.Context, storage.CronJob, *delegation.Job) error {
		return fmt.Errorf("executor ran while estop was enabled")
	})
	sched.SetJobService(runtime.NewJobService(store))
	reports := make(chan JobReport, 1)
	sched.SetReportDeliverer(func(_ int64, report JobReport) { reports <- report })
	if err := store.SetEmergencyStopEnabled(true); err != nil {
		t.Fatal(err)
	}
	// Pass the schedule guard by hand to model a fire already dispatched as
	// estop was engaged. No wall-clock cron tick is needed.
	sched.fireDurable(storage.CronJob{ID: 1, Type: "llm", ChatID: 42}, time.Minute)
	select {
	case report := <-reports:
		if report.Status != string(runtime.JobStatusCancelled) {
			t.Fatalf("report = %+v, want cancellation", report)
		}
	case <-time.After(cronTestWait):
		t.Fatal("timed out waiting for the durable job report")
	}
}

func TestEstopSkipsLLMAndNativeFires(t *testing.T) {
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck
	llmCalls, nativeCalls := 0, 0
	sched := NewScheduler(store, func(context.Context, storage.CronJob, *delegation.Job) error {
		llmCalls++
		return nil
	})
	for _, task := range []string{"morning reminder", "[role:reviewer] review updates"} {
		if _, err := store.SaveCronJobFull(estopTestSpec, task, 42, "llm", 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetEmergencyStopEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := sched.loadJobs(); err != nil {
		t.Fatal(err)
	}
	if err := sched.ReplaceNativeJobs("test", []string{estopTestSpec}, func() { nativeCalls++ }); err != nil {
		t.Fatal(err)
	}
	entries := sched.cron.Entries()
	if len(entries) != 3 {
		t.Fatalf("got %d entries; want 2 stored and 1 native", len(entries))
	}
	for _, enabled := range []bool{true, false} {
		if err := store.SetEmergencyStopEnabled(enabled); err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			sched.cron.Entry(entry.ID).Job.Run()
		}
		wantLLM, wantNative := 2, 1
		if enabled {
			wantLLM, wantNative = 0, 0
		}
		if llmCalls != wantLLM || nativeCalls != wantNative {
			t.Fatalf("estop=%v: calls = %d LLM and %d native; want %d and %d", enabled, llmCalls, nativeCalls, wantLLM, wantNative)
		}
	}
}

func TestEstopCronToolAllowsCleanup(t *testing.T) {
	for _, mode := range []string{"positional", "json"} {
		t.Run(mode, func(t *testing.T) {
			store := newTestStore(t)
			defer store.Close() //nolint:errcheck
			sched := NewScheduler(store, nil)
			id, err := sched.AddJob(estopTestSpec, "morning reminder", 42)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SetEmergencyStopEnabled(true); err != nil {
				t.Fatal(err)
			}
			reg := tools.NewRegistryWithEmergencyStop(store)
			reg.Register(tools.NewCronTool(sched, 42))
			tool, ok := reg.Get("cron")
			if !ok {
				t.Fatal("cron tool not registered")
			}
			jsonTool, ok := tool.(interface {
				ExecuteJSON(context.Context, map[string]string) (string, error)
			})
			if !ok {
				t.Fatal("wrapped cron tool does not support ExecuteJSON")
			}
			ctx := context.Background()
			jobID := strconv.FormatInt(id, 10)
			invoke := func(command, state string) (string, error) {
				if mode == "json" {
					params := map[string]string{
						"command": command, "id": jobID,
						"expression": "0 9 * * *", "task": "new reminder",
					}
					if state != "" {
						params["state"] = state
						params["enabled"] = "off"
					}
					return jsonTool.ExecuteJSON(ctx, params)
				}
				switch command {
				case "add":
					return tool.Execute(ctx, command, "0 9 * * *", "new reminder")
				case "list":
					return tool.Execute(ctx, command)
				case "toggle":
					if state != "" {
						return tool.Execute(ctx, command, jobID, state)
					}
				}
				return tool.Execute(ctx, command, jobID)
			}
			if out, err := invoke("list", ""); err != nil || !strings.Contains(out, "#"+jobID) {
				t.Fatalf("list = %q, %v; want job #%s", out, err, jobID)
			}
			if _, err := invoke("toggle", "off"); err != nil {
				t.Fatalf("toggle off: %v", err)
			}
			if enabled, found := storedJobEnabled(t, sched, id); enabled || !found {
				t.Fatalf("paused job: enabled=%v, found=%v", enabled, found)
			}
			for _, denied := range []struct{ command, state string }{
				{"add", ""}, {"toggle", "on"}, {"toggle", "maybe"}, {"toggle", ""},
			} {
				_, err := invoke(denied.command, denied.state)
				if denial, ok := tools.IsToolDenial(err); !ok || denial.Reason != "estop active" {
					t.Fatalf("%s state=%q: got %v, want estop denial", denied.command, denied.state, err)
				}
			}
			remove := "remove"
			if mode == "json" {
				remove = "delete"
			}
			if _, err := invoke(remove, ""); err != nil {
				t.Fatalf("%s: %v", remove, err)
			}
			if jobs, err := store.GetAllCronJobs(); err != nil || len(jobs) != 0 {
				t.Fatalf("stored cron jobs = %v, %v; want none", jobs, err)
			}
		})
	}
}
