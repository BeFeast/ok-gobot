package bot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ok-gobot/internal/config"
	"ok-gobot/internal/runtime"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/videosummary"
)

func TestWritesVaultNotesDefaultsToTrue(t *testing.T) {
	if !(config.VideoSummaryConfig{}).WritesVaultNotes() {
		t.Fatal("unset vault_notes must keep writing notes")
	}
	off := false
	if (config.VideoSummaryConfig{VaultNotes: &off}).WritesVaultNotes() {
		t.Fatal("vault_notes: false must stop writing notes")
	}
}

func TestVideoSummaryRuntimeConfigWithoutVaultNotesNeedsNoVault(t *testing.T) {
	off := false
	bot := &Bot{videoSummaryConfig: config.VideoSummaryConfig{ScribeURL: "https://scribe.example", VaultNotes: &off}}
	if _, err := bot.videoSummaryRuntimeConfig(); err != nil {
		t.Fatalf("vault-less mode must not require obsidian.vault_dir: %v", err)
	}
}

func TestVideoHandoffChatID(t *testing.T) {
	bot := &Bot{contacts: map[string]int64{"brain_inbox": -100123}}
	for target, want := range map[string]int64{"": 0, "brain_inbox": -100123, "-100999": -100999} {
		bot.videoSummaryConfig.HandoffChat = target
		got, err := bot.videoHandoffChatID()
		if err != nil || got != want {
			t.Fatalf("handoff_chat %q = %d, %v; want %d", target, got, err, want)
		}
	}
	bot.videoSummaryConfig.HandoffChat = "unknown"
	if _, err := bot.videoHandoffChatID(); err == nil {
		t.Fatal("unknown alias must be an error")
	}
}

func TestVideoHandoffTextStartsWithTagAndID(t *testing.T) {
	text := videoHandoffText(videosummary.Transcript{ID: 726, Title: "Talk", ScribeLink: "https://scribe.example/#/transcript/726"}, "https://youtu.be/abc")
	lines := strings.Split(text, "\n")
	if lines[0] != "#scribe transcript 726" {
		t.Fatalf("first line = %q", lines[0])
	}
	for _, want := range []string{"Talk", "Source: https://youtu.be/abc", "Scribe: https://scribe.example/#/transcript/726"} {
		if !strings.Contains(text, want) {
			t.Fatalf("handoff text missing %q: %q", want, text)
		}
	}
}

func TestVideoSummaryRunnerWithoutVaultNotesWritesNothing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/jobs":
			_ = json.NewEncoder(w).Encode(map[string]any{"job_id": 900, "title": "Talk", "status": "queued"})
		case r.URL.Path == "/jobs/900":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "done", "transcript": map[string]any{"id": 726, "title": "Talk"}})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	vault := t.TempDir()
	store, err := storage.New(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateJob(storage.Job{JobID: "job-video", Kind: videoSummaryKind, Status: "running"}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	job, err := store.GetJob("job-video")
	if err != nil || job == nil {
		t.Fatalf("GetJob: %v", err)
	}

	bot := &Bot{}
	cfg := videosummary.Config{ScribeURL: server.URL, VaultDir: vault, PollInterval: time.Millisecond, Timeout: time.Second}
	transcripts := make(chan videosummary.Transcript, 1)
	result, err := bot.videoSummaryRunner("https://youtu.be/abc", cfg, false, transcripts, nil)(context.Background(), job, runtime.NewJobService(store))
	if err != nil {
		t.Fatalf("runner: %v", err)
	}
	if got := <-transcripts; got.ID != 726 {
		t.Fatalf("transcript = %+v", got)
	}
	if !strings.Contains(result.Summary, "/#/transcript/726") {
		t.Fatalf("summary lacks Scribe link: %q", result.Summary)
	}
	entries, err := os.ReadDir(vault)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("vault-less runner wrote into the vault: %v", entries)
	}
}
