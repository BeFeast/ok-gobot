package storage

import (
	"path/filepath"
	"testing"
	"time"
)

func TestClaimAutomaticProposalCycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evolution.db")
	store, err := New(path + storageTestDSNOptions)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Second).Add(time.Second)
	check := func(s *Store, at time.Time, expected bool) {
		t.Helper()
		claimed, err := s.ClaimAutomaticProposalCycle(at, 24*time.Hour, 1)
		if err != nil || claimed != expected {
			t.Fatalf("at %v: claimed = %t, want %t, error = %v", at, claimed, expected, err)
		}
	}
	check(store, now, false)
	if err := store.RecordTaskMetric(EvolutionMetric{TaskID: "completed-task", Success: true}); err != nil {
		t.Fatal(err)
	}
	check(store, now, true)

	other, err := New(path + storageTestDSNOptions)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	// Use explicit timestamps so this test can exercise both sides of the cooldown.
	if _, err := store.db.Exec(`INSERT INTO evolution_metrics (task_id, created_at) VALUES (?, ?)`,
		"more-work", now.Add(time.Hour).Format(time.DateTime)); err != nil {
		t.Fatal(err)
	}
	check(other, now.Add(23*time.Hour), false)
	check(other, now.Add(24*time.Hour), true)
}
