package cron

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Exec rows stored before the operator-only rule (or by any other path) must
// not fire outside the operator's chat. The legacy path runs synchronously,
// so firing the entry directly needs no wall-clock wait.
func TestStoredExecJobFiresOnlyForOperatorChat(t *testing.T) {
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	sched := NewScheduler(store, nil)
	sched.SetNotifier(func(int64, string) error { return nil })
	sched.SetExecAllowedForChat(func(chatID int64) bool { return chatID == 42 })

	dir := t.TempDir()
	stored := func(chatID int64, name string) (int64, string) {
		t.Helper()
		marker := filepath.Join(dir, name)
		id, err := store.SaveCronJobFull("0 0 9 * * *", fmt.Sprintf("touch %q", marker), chatID, "exec", 10)
		if err != nil {
			t.Fatalf("SaveCronJobFull: %v", err)
		}
		return id, marker
	}
	otherID, otherMarker := stored(7, "other-chat")
	opID, opMarker := stored(42, "operator-chat")
	if err := sched.loadJobs(); err != nil {
		t.Fatalf("loadJobs: %v", err)
	}
	fire := func(id int64) {
		t.Helper()
		entryID, ok := sched.jobs[id]
		if !ok {
			t.Fatalf("job %d not scheduled", id)
		}
		sched.cron.Entry(entryID).Job.Run()
	}
	exists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}

	fire(otherID)
	if exists(otherMarker) {
		t.Fatal("exec row of another chat ran")
	}
	fire(opID)
	if !exists(opMarker) {
		t.Fatal("exec row of the operator's chat did not run")
	}

	// Without a rule nothing runs.
	if err := os.Remove(opMarker); err != nil {
		t.Fatal(err)
	}
	sched.SetExecAllowedForChat(nil)
	fire(opID)
	if exists(opMarker) {
		t.Fatal("exec row ran with no exec rule configured")
	}
}

// A job firing while Stop holds s.mu (Stop waits for running jobs) must not
// block on the exec rule, or shutdown would hang.
func TestExecRuleIsReadWithoutSchedulerLock(t *testing.T) {
	sched := NewScheduler(nil, nil)
	sched.SetExecAllowedForChat(func(chatID int64) bool { return chatID == 42 })

	sched.mu.Lock()
	defer sched.mu.Unlock()
	done := make(chan bool, 1)
	go func() { done <- sched.execAllowed(42) }()
	select {
	case got := <-done:
		if !got {
			t.Fatal("execAllowed(42) = false, want true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("execAllowed blocked on the scheduler lock")
	}
}
