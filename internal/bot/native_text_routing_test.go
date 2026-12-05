package bot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"ok-gobot/internal/config"
	"ok-gobot/internal/runtime"
	"ok-gobot/internal/storage"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/telebot.v4"
)

func TestBareURL(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
		ok    bool
	}{
		{name: "watch URL", input: "https://www.youtube.com/watch?v=abc123", want: "https://www.youtube.com/watch?v=abc123", ok: true},
		{name: "short URL with whitespace", input: "  https://youtu.be/abc123\n", want: "https://youtu.be/abc123", ok: true},
		{name: "URL with request text", input: "summarize https://youtu.be/abc123", ok: false},
		{name: "any web page", input: "https://apps.apple.com/il/app/one-zero/id1554109300", want: "https://apps.apple.com/il/app/one-zero/id1554109300", ok: true},
		{name: "prose X request", input: "what is https://x.com/example/status/123/video/1", ok: false},
		{name: "two URLs", input: "https://x.com/example/status/123/video/1 https://youtu.be/abc123", ok: false},
		{name: "missing host", input: "https:///video", ok: false},
		{name: "missing scheme", input: "example.com/video", ok: false},
		{name: "local file", input: "file:///tmp/video.mp4", ok: false},
		{name: "empty", input: "", ok: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := bareURL(tc.input)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("bareURL(%q) = %q, %v; want %q, %v", tc.input, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// preflightServer answers Scribe's /preflight like the live service: a
// dedicated extractor for the listed hosts, generic_only for anything else.
func preflightServer(t *testing.T, supportedHosts ...string) (*httptest.Server, *[]string) {
	t.Helper()
	var asked []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/preflight" {
			t.Errorf("unexpected endpoint: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		target := r.URL.Query().Get("url")
		asked = append(asked, target)
		w.Header().Set("Content-Type", "application/json")
		for _, host := range supportedHosts {
			if strings.Contains(target, host) {
				_, _ = w.Write([]byte(`{"supported":true,"extractor":"x","generic_only":false}`))
				return
			}
		}
		_, _ = w.Write([]byte(`{"supported":false,"extractor":null,"generic_only":true}`))
	}))
	t.Cleanup(server.Close)
	return server, &asked
}

func TestBareURLIsMedia(t *testing.T) {
	server, _ := preflightServer(t, "x.com/", "vimeo.com/")
	b := &Bot{videoSummaryConfig: config.VideoSummaryConfig{ScribeURL: server.URL}}
	for _, tc := range []struct {
		url  string
		want bool
	}{
		{"https://www.youtube.com/watch?v=abc123", true},
		{"https://youtu.be/abc123", true},
		{"https://m.youtube.com/shorts/abc123", true},
		{"https://example.com/video.mp4", true},
		{"https://cdn.example.com/podcast/ep1.MP3?token=1", true},
		{"https://x.com/example/status/2104238565043405021/video/1", true},
		{"https://vimeo.com/123456", true},
		{"https://apps.apple.com/il/app/one-zero/id1554109300", false},
		{"https://github.com/example/repo", false},
		{"https://example.com/article", false},
	} {
		if got := b.bareURLIsMedia(tc.url); got != tc.want {
			t.Errorf("bareURLIsMedia(%q) = %v; want %v", tc.url, got, tc.want)
		}
	}
}

func TestBareURLIsMediaWithoutScribe(t *testing.T) {
	// No Scribe configured, or Scribe unreachable: only locally recognised
	// media is routed; everything else goes to the agent.
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer down.Close()
	for _, b := range []*Bot{{}, {videoSummaryConfig: config.VideoSummaryConfig{ScribeURL: down.URL}}} {
		if !b.bareURLIsMedia("https://youtu.be/abc123") {
			t.Error("YouTube must route without preflight")
		}
		if b.bareURLIsMedia("https://x.com/example/status/1/video/1") {
			t.Error("non-local URL must not route when preflight is unavailable")
		}
	}
}

func TestHandleNativeTextCommandRoutesBareYouTubeURL(t *testing.T) {
	b := &Bot{}
	c := &fakeContext{msg: &telebot.Message{
		Text:    "https://youtu.be/abc123",
		Payload: "preserve-me",
		Chat:    &telebot.Chat{ID: 10},
		Sender:  &telebot.User{ID: 20},
	}}

	handled, err := b.handleNativeTextCommand(c)
	if err != nil {
		t.Fatalf("handleNativeTextCommand: %v", err)
	}
	if !handled {
		t.Fatal("expected bare YouTube URL to be handled")
	}
	if len(c.sent) != 1 || c.sent[0] != "Video summary runtime is not available." {
		t.Fatalf("unexpected response: %#v", c.sent)
	}
	if c.msg.Payload != "preserve-me" {
		t.Fatalf("message payload was not restored: %q", c.msg.Payload)
	}
}

func TestHandleNativeTextCommandLeavesConversationalMessageForAgent(t *testing.T) {
	b := &Bot{}
	c := &fakeContext{msg: &telebot.Message{
		Text:   "what do you think about https://youtu.be/abc123?",
		Chat:   &telebot.Chat{ID: 10},
		Sender: &telebot.User{ID: 20},
	}}

	handled, err := b.handleNativeTextCommand(c)
	if err != nil || handled {
		t.Fatalf("handleNativeTextCommand = %v, %v; want false, nil", handled, err)
	}
	if len(c.sent) != 0 {
		t.Fatalf("unexpected response: %#v", c.sent)
	}
}

func TestHandleNativeTextCommandLeavesNonMediaLinkForAgent(t *testing.T) {
	server, asked := preflightServer(t, "x.com/")
	b := &Bot{videoSummaryConfig: config.VideoSummaryConfig{ScribeURL: server.URL}}
	link := "https://apps.apple.com/il/app/one-zero/id1554109300"
	c := &fakeContext{msg: &telebot.Message{Text: link, Chat: &telebot.Chat{ID: 10}, Sender: &telebot.User{ID: 20}}}

	handled, err := b.handleNativeTextCommand(c)
	if err != nil || handled {
		t.Fatalf("handleNativeTextCommand = %v, %v; want false, nil", handled, err)
	}
	if len(c.sent) != 0 {
		t.Fatalf("unexpected response: %#v", c.sent)
	}
	if len(*asked) != 1 || (*asked)[0] != link {
		t.Fatalf("preflight asked %#v; want exactly %q", *asked, link)
	}
}

func TestHandleNativeTextCommandRoutesBareVideoURLs(t *testing.T) {
	server, _ := preflightServer(t, "x.com/", "vimeo.com/")
	for _, rawURL := range []string{
		"https://x.com/example/status/2104238565043405021/video/1",
		"https://x.com/example/status/2104074408046604439/video/1",
		"https://vimeo.com/123456",
		"https://example.com/video.mp4",
	} {
		t.Run(rawURL, func(t *testing.T) {
			b := &Bot{videoSummaryConfig: config.VideoSummaryConfig{ScribeURL: server.URL}}
			c := &fakeContext{msg: &telebot.Message{Text: rawURL, Payload: "preserve-me", Chat: &telebot.Chat{ID: 10}, Sender: &telebot.User{ID: 20}}}
			handled, err := b.handleNativeTextCommand(c)
			if err != nil || !handled {
				t.Fatalf("route = %v, %v; want true, nil", handled, err)
			}
			if len(c.sent) != 1 || c.sent[0] != "Video summary runtime is not available." {
				t.Fatalf("expected native workflow response, got %#v", c.sent)
			}
			if c.msg.Payload != "preserve-me" {
				t.Fatalf("payload not restored: %q", c.msg.Payload)
			}
		})
	}
}

// Exercise both entrypoints through native submission, polling, and Telegram
// delivery. No LLM or real external service is involved.
func TestVideoURLNativeSubmissionAndDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, source                     string
		explicit, rejected, fallsThrough bool
	}{
		{"first X bare", "https://x.com/example/status/2104238565043405021/video/1", false, false, false},
		{"second X bare", "https://x.com/example/status/2104074408046604439/video/1", false, false, false},
		{"Vimeo bare", "https://vimeo.com/123456", false, false, false},
		{"generic bare", "https://example.com/video.mp4", false, false, false},
		{"generic command", "https://example.com/video.mp4", true, false, false},
		{"non-media bare goes to agent", "https://example.com/article", false, false, true},
		{"unsupported command", "https://example.com/article", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posted := make(chan string, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/preflight":
					target := r.URL.Query().Get("url")
					supported := strings.Contains(target, "x.com/") || strings.Contains(target, "vimeo.com/")
					_ = json.NewEncoder(w).Encode(map[string]any{"supported": supported, "generic_only": !supported})
				case "/jobs":
					var body struct {
						URL string `json:"url"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					posted <- body.URL
					if tc.rejected {
						http.Error(w, "unsupported media URL", http.StatusUnprocessableEntity)
						return
					}
					_, _ = w.Write([]byte(`{"job_id":321,"status":"queued"}`))
				case "/jobs/321":
					_, _ = w.Write([]byte(`{"status":"completed","transcript":{"id":77,"title":"Test video"}}`))
				case "/transcripts/77/summary.md", "/transcripts/77/transcript.md":
					_, _ = w.Write([]byte("# Test artifact"))
				default:
					t.Errorf("unexpected endpoint: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			tg := newFakeTelegramAPI(t)
			api, err := telebot.NewBot(telebot.Settings{Token: "TEST", URL: tg.server.URL, Client: tg.server.Client(), Offline: true})
			if err != nil {
				t.Fatal(err)
			}
			api.Me = &telebot.User{ID: 1, Username: "testbot", IsBot: true}
			store, err := storage.New(filepath.Join(t.TempDir(), "bot.db") + botTestDSNOptions)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			vault := t.TempDir()
			b := &Bot{api: api, store: store, jobService: runtime.NewJobService(store), ctx: ctx, artifactRoots: []string{vault}, videoSummaryConfig: config.VideoSummaryConfig{ScribeURL: server.URL, VaultDir: vault, PollInterval: "1ms", Timeout: botIntegrationWait.String()}}
			c := &fakeContext{msg: &telebot.Message{ID: 42, Text: tc.source, Payload: tc.source, Chat: &telebot.Chat{ID: 10, Type: telebot.ChatPrivate}, Sender: &telebot.User{ID: 20}}}
			if tc.explicit {
				err = b.handleVideoSummaryCommand(c)
			} else {
				var handled bool
				handled, err = b.handleNativeTextCommand(c)
				if tc.fallsThrough {
					if err != nil || handled {
						t.Fatalf("non-media URL = %v, %v; want agent fall-through", handled, err)
					}
					if jobs, err := store.ListJobs(1); err != nil || len(jobs) != 0 {
						t.Fatalf("non-media URL created a job: %+v (%v)", jobs, err)
					}
					select {
					case got := <-posted:
						t.Fatalf("non-media URL submitted to Scribe: %q", got)
					default:
					}
					return
				}
				if !handled {
					t.Fatal("bare URL fell through to model")
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-posted:
				if got != tc.source {
					t.Fatalf("submitted %q; want %q", got, tc.source)
				}
			case <-time.After(botIntegrationWait):
				t.Fatal("no Scribe POST")
			}
			final := tg.waitForRequest(t, "video summary result", botIntegrationWait, func(req telegramRequest) bool {
				return strings.Contains(req.Text, "/#/transcript/77") || strings.Contains(req.Text, "Video summary failed")
			})
			if tc.rejected {
				if !strings.Contains(final.Text, "Video summary failed") || !strings.Contains(final.Text, "unsupported media URL") {
					t.Fatalf("unexpected rejection delivery: %q", final.Text)
				}
				if tg.hasText("/#/jobs/321") || tg.hasText("/#/transcript/77") {
					t.Fatal("rejected submission produced a success receipt")
				}
				return
			}
			if !strings.Contains(final.Text, "/#/transcript/77") || !tg.hasText("/#/jobs/321") {
				t.Fatalf("expected queued and completed video deliveries; final: %q", final.Text)
			}
		})
	}
}
