package storage

import (
	"testing"
	"time"
)

func TestToolTraceMigrationAndRetention(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	for _, name := range []string{"old", "new"} {
		if err := s.AppendToolInvocation(ToolInvocation{SessionKey: "session", ToolName: name, Status: "error", RunID: "run"}, "{}"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`UPDATE tool_invocations SET created_at=datetime('now','-31 days') WHERE tool_name='old'`); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -30)
	recent, err := s.ListToolFailuresSince(cutoff)
	if err != nil || len(recent) != 1 || recent[0].ToolName != "new" {
		t.Fatalf("recent=%v err=%v", recent, err)
	}
	if err := s.PruneToolInvocations(cutoff); err != nil {
		t.Fatal(err)
	}
	remaining, err := s.ListToolInvocationsForSession("session")
	if err != nil || len(remaining) != 1 || remaining[0].ToolName != "new" {
		t.Fatalf("remaining=%v err=%v", remaining, err)
	}
}
