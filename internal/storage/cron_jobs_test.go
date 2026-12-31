package storage

import (
	"path/filepath"
	"testing"
)

func TestCronJobNextRunPersistenceAndClearOnDisable(t *testing.T) {
	t.Parallel()

	store, err := New(filepath.Join(t.TempDir(), "cron-jobs.db") + storageTestDSNOptions)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer store.Close() //nolint:errcheck

	id, err := store.SaveCronJob("0 0 9 * * *", "morning check", 42)
	if err != nil {
		t.Fatalf("SaveCronJob: %v", err)
	}

	const ts = "2026-12-13T09:00:00Z"
	if err := store.UpdateCronJobNextRun(id, ts); err != nil {
		t.Fatalf("UpdateCronJobNextRun: %v", err)
	}

	enabledJobs, err := store.GetCronJobs()
	if err != nil {
		t.Fatalf("GetCronJobs: %v", err)
	}
	if len(enabledJobs) != 1 || enabledJobs[0].NextRun != ts || !enabledJobs[0].Enabled {
		t.Fatalf("GetCronJobs = %+v, want 1 enabled job with NextRun=%q", enabledJobs, ts)
	}

	// Disabling clears next_run atomically.
	if err := store.ToggleCronJob(id, false); err != nil {
		t.Fatalf("ToggleCronJob(false): %v", err)
	}

	enabledJobs, err = store.GetCronJobs()
	if err != nil {
		t.Fatalf("GetCronJobs after disable: %v", err)
	}
	if len(enabledJobs) != 0 {
		t.Fatalf("GetCronJobs after disable = %+v, want empty", enabledJobs)
	}

	allJobs, err := store.GetAllCronJobs()
	if err != nil {
		t.Fatalf("GetAllCronJobs: %v", err)
	}
	if len(allJobs) != 1 || allJobs[0].Enabled || allJobs[0].NextRun != "" {
		t.Fatalf("GetAllCronJobs after disable = %+v, want disabled with empty NextRun", allJobs)
	}

	// Re-enabling and clearing next_run explicitly via empty string.
	if err := store.ToggleCronJob(id, true); err != nil {
		t.Fatalf("ToggleCronJob(true): %v", err)
	}
	if err := store.UpdateCronJobNextRun(id, ts); err != nil {
		t.Fatalf("UpdateCronJobNextRun(ts): %v", err)
	}
	if err := store.UpdateCronJobNextRun(id, ""); err != nil {
		t.Fatalf("UpdateCronJobNextRun(empty): %v", err)
	}
	allJobs, err = store.GetAllCronJobs()
	if err != nil {
		t.Fatalf("GetAllCronJobs after clear: %v", err)
	}
	if len(allJobs) != 1 || !allJobs[0].Enabled || allJobs[0].NextRun != "" {
		t.Fatalf("GetAllCronJobs after clear = %+v, want enabled with empty NextRun", allJobs)
	}
}
