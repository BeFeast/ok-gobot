package storage

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustMeta(t *testing.T, store *Store, key string) SessionMeta {
	t.Helper()
	meta, err := store.GetSessionMeta(key)
	if err != nil {
		t.Fatalf("GetSessionMeta(%q): %v", key, err)
	}
	return meta
}

func TestSessionMetaMigratesExistingDatabase(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	seedLegacyDB(t, dbPath)
	store, err := New(dbPath)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !tableExists(t, store.DB(), "session_meta") {
		t.Fatal("session_meta was not created")
	}
	sessions, err := store.ListSessionMetas()
	if err != nil {
		t.Fatal(err)
	}
	// The chat is listed once, although it is also in sessions_v2.
	if len(sessions) != 1 {
		t.Fatalf("sessions = %+v, want one", sessions)
	}
	s := sessions[0]
	if s.SessionKey != "dm:42" || s.ChatID != 42 || s.AgentID != "chef" || s.ModelOverride != "openai/gpt-4o-mini" ||
		s.ContextUsed != 55 || s.LastActivity.IsZero() || s.Name != "" || s.Pinned || s.ContextBudget != 0 {
		t.Fatalf("legacy session = %+v", s)
	}

	name, pinned, budget := "Kitchen", true, 5000
	if err := store.UpdateSessionMeta("dm:42", SessionMetaPatch{Name: &name, Pinned: &pinned, ContextBudget: &budget}); err != nil {
		t.Fatal(err)
	}
	// Neither an agent switch nor the backfill of the next start loses it.
	if err := store.SetActiveAgent(42, "default"); err != nil {
		t.Fatal(err)
	}
	if err := store.ResetSession(42); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = New(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer store.Close() //nolint:errcheck
	for _, key := range []string{"dm:42", "agent:default:telegram:group:42", "agent:chef:telegram:group:42"} {
		if meta := mustMeta(t, store, key); meta.SessionKey != "dm:42" || meta.Name != name || !meta.Pinned || meta.ContextBudget != budget {
			t.Errorf("%s after reopen = %+v", key, meta)
		}
	}
}

func TestSessionMetaSetters(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	defer store.Close() //nolint:errcheck
	const key = "group:-100"

	if meta := mustMeta(t, store, key); meta != (SessionMeta{SessionKey: key}) {
		t.Fatalf("unset metadata = %+v, want defaults", meta)
	}
	if err := store.SetSessionPinned(key, true); err != nil {
		t.Fatal(err)
	}
	if err := store.SetSessionName(key, "  Release\n\twork\u202e\u200b \x00now "); err != nil {
		t.Fatal(err)
	}
	if err := store.SetSessionContextBudget(key, 50000); err != nil {
		t.Fatal(err)
	}
	meta := mustMeta(t, store, key)
	if meta.Name != "Release work now" || !meta.Pinned || meta.ContextBudget != 50000 || meta.UpdatedAt == "" {
		t.Fatalf("metadata = %+v", meta)
	}

	// Each setter changes only its own field, also back to the zero value.
	if err := store.SetSessionPinned(key, false); err != nil {
		t.Fatal(err)
	}
	if meta = mustMeta(t, store, key); meta.Pinned || meta.Name != "Release work now" || meta.ContextBudget != 50000 {
		t.Fatalf("after unpin = %+v", meta)
	}
	if err := store.SetSessionContextBudget(key, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.SetSessionName(key, "Renamed"); err != nil {
		t.Fatal(err)
	}
	if meta = mustMeta(t, store, key); meta.ContextBudget != 0 || meta.Name != "Renamed" {
		t.Fatalf("after clearing the budget = %+v", meta)
	}
	if err := store.SetSessionName(key, ""); err != nil {
		t.Fatal(err)
	}
	if meta = mustMeta(t, store, key); meta.Name != "" {
		t.Fatalf("name was not cleared: %+v", meta)
	}
}

func TestSessionMetaRejectsInvalidValues(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	defer store.Close() //nolint:errcheck
	const key = "dm:1"

	if err := store.SetSessionName(key, strings.Repeat("я", MaxSessionNameLen)); err != nil {
		t.Fatalf("a name of the maximum length: %v", err)
	}
	pinned, budget := true, -1
	for name, err := range map[string]error{
		"empty key":       store.SetSessionPinned("  ", true),
		"long name":       store.SetSessionName(key, strings.Repeat("я", MaxSessionNameLen+1)),
		"negative budget": store.SetSessionContextBudget(key, -1),
		"huge budget":     store.SetSessionContextBudget(key, MaxSessionContextBudget+1),
		"mixed patch":     store.UpdateSessionMeta(key, SessionMetaPatch{Pinned: &pinned, ContextBudget: &budget}),
	} {
		if !errors.Is(err, ErrInvalidSessionMeta) {
			t.Errorf("%s: err = %v, want ErrInvalidSessionMeta", name, err)
		}
	}
	if meta := mustMeta(t, store, key); meta.Pinned || meta.ContextBudget != 0 {
		t.Fatalf("a rejected update was stored: %+v", meta)
	}
}

func TestListSessionMetasOrder(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	for chatID, at := range map[int64]string{
		1:    "2026-01-01 10:00:00",
		2:    "2026-01-03 10:00:00",
		-300: "2026-01-02 10:00:00",
		4:    "2026-01-04 10:00:00",
	} {
		if err := store.SaveSession(chatID, "state"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB().Exec(`UPDATE sessions SET updated_at = ? WHERE chat_id = ?`, at, chatID); err != nil {
			t.Fatal(err)
		}
	}
	// A child session is hidden. Its parent is the chat itself.
	if err := store.RecordSubagentSpawn("run", "agent:default:subagent:run", "dm:4", "default", "task", "", "", "", "", false); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"dm:1", "group:-300"} {
		if err := store.SetSessionPinned(key, true); err != nil {
			t.Fatal(err)
		}
	}

	sessions, err := store.ListSessionMetas()
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, s := range sessions {
		keys = append(keys, s.SessionKey)
	}
	if got, want := strings.Join(keys, " "), "group:-300 dm:1 dm:4 dm:2"; got != want {
		t.Fatalf("order = %s, want %s", got, want)
	}
	if want := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC); !sessions[0].LastActivity.Equal(want) {
		t.Errorf("last activity = %v, want %v", sessions[0].LastActivity, want)
	}
}

func TestCanonicalSessionKey(t *testing.T) {
	t.Parallel()

	for key, want := range map[string]string{
		" dm:5 ":                                 "dm:5",
		"group:-5":                               "group:-5",
		"agent:default:telegram:group:5":         "dm:5",
		"agent:coder:telegram:group:-5":          "group:-5",
		"agent:default:telegram:group:5:fork:77": "agent:default:telegram:group:5:fork:77",
		"agent:default:subagent:x":               "agent:default:subagent:x",
	} {
		if got := CanonicalSessionKey(key); got != want {
			t.Errorf("CanonicalSessionKey(%q) = %q, want %q", key, got, want)
		}
	}
}
