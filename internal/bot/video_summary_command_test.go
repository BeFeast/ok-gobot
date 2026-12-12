package bot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/config"
	"ok-gobot/internal/messages"
	"ok-gobot/internal/videosummary"
)

func TestVideoSummaryRuntimeConfigUsesScribeAndObsidianSettings(t *testing.T) {
	bot := &Bot{videoSummaryConfig: config.VideoSummaryConfig{
		ScribeURL: "https://scribe.example", APIToken: "test-token", SummaryPrompt: "Detailed",
		VaultDir: "/vault", PollInterval: "3s", Timeout: "45m",
	}}
	cfg, err := bot.videoSummaryRuntimeConfig()
	if err != nil {
		t.Fatalf("videoSummaryRuntimeConfig: %v", err)
	}
	if cfg.ScribeURL != "https://scribe.example" || cfg.APIToken != "test-token" || cfg.SummaryPrompt != "Detailed" || cfg.VaultDir != "/vault" {
		t.Fatalf("runtime config = %+v", cfg)
	}
	if cfg.PollInterval != 3*time.Second || cfg.Timeout != 45*time.Minute {
		t.Fatalf("runtime durations = %s / %s", cfg.PollInterval, cfg.Timeout)
	}
}

func TestFormatVideoSummaryResultUsesOnlyFinishedScribeLink(t *testing.T) {
	result := videosummary.Result{
		JobID:                     "515",
		StatusURL:                 "https://scribe.example/jobs/515",
		ScribeLink:                "https://scribe.example/#/transcript/416",
		Title:                     "I made the PC I couldn't buy",
		SummaryLink:               "obsidian://summary",
		TranscriptLink:            "obsidian://transcript",
		ProcessingDurationDisplay: "3m 25s",
	}

	got := (&Bot{}).formatVideoSummaryResult(result)
	for _, want := range []string{
		"✅ **Video summary ready**",
		"I made the PC I couldn't buy",
		"[Open finished Scribe job](https://scribe.example/#/transcript/416) · 3m 25s",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("result missing %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"/jobs/515", "obsidian://", "Summary:", "Transcript:", "Job: 515"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("result contains %q:\n%s", unwanted, got)
		}
	}
}

func TestVideoSummaryRuntimeConfigRequiresServiceAndVault(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  config.VideoSummaryConfig
		want string
	}{
		"service": {cfg: config.VideoSummaryConfig{VaultDir: "/vault"}, want: "scribe_url"},
		"vault":   {cfg: config.VideoSummaryConfig{ScribeURL: "https://scribe.example"}, want: "obsidian.vault_dir"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := (&Bot{videoSummaryConfig: tc.cfg}).videoSummaryRuntimeConfig()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestVideoSummaryQueueNoticeUsesPlainCatalogText(t *testing.T) {
	telegram := newFakeTelegramAPI(t)
	b := newTelegramRichTestBot(t, telegram.server)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "messages.yaml"), []byte(`video_summary.queued: "📬 [in queue] {queue_link}"`), 0600); err != nil {
		t.Fatal(err)
	}
	var err error
	b.messages, err = messages.Load(dir)
	if err != nil {
		t.Fatal(err)
	}

	link := "https://scribe.example/#/jobs/533?a_b=1&flag=<value>"
	b.updateVideoSummaryStartNotice(&telebot.Chat{ID: 42}, nil, link, &telebot.Topic{ThreadID: 7})
	requests := telegram.snapshotRequests()
	if len(requests) != 1 {
		t.Fatalf("requests = %+v", requests)
	}
	req := requests[0]
	if req.Method != "sendMessage" || req.ParseMode != "" || req.Text != "📬 [in queue] "+link {
		t.Fatalf("unexpected queue notice: %+v", req)
	}

	b.messages = nil
	b.updateVideoSummaryStartNotice(&telebot.Chat{ID: 42}, nil, link)
	if req := telegram.snapshotRequests()[1]; !strings.Contains(req.Text, "in queue: "+link) || req.ParseMode != "" {
		t.Fatalf("unexpected default queue notice: %+v", req)
	}
}
