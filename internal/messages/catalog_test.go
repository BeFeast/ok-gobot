package messages

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadFallback(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		wantError  bool
	}{
		{name: "missing"},
		{name: "empty"},
		{name: "comments", yaml: "# No overrides\n"},
		{name: "empty map", yaml: "{}"},
		{name: "malformed", yaml: "video_summary.started: [", wantError: true},
		{name: "sequence", yaml: "[one, two]", wantError: true},
		{name: "multiple documents", yaml: "{}\n---\n{}\n", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.name != "missing" {
				if err := os.WriteFile(filepath.Join(dir, "messages.yaml"), []byte(tc.yaml), 0600); err != nil {
					t.Fatal(err)
				}
			}
			catalog, err := Load(dir)
			if (err != nil) != tc.wantError {
				t.Fatalf("Load error = %v, want error %v", err, tc.wantError)
			}
			for _, c := range []*Catalog{catalog, nil, {}} {
				if got := c.Render(VideoStarted, nil); got != "🎬 Video summary started. I’ll send the Scribe link when it’s ready." {
					t.Errorf("default = %q", got)
				}
			}
		})
	}
}

func TestLoadOverridesAndPerKeyFallback(t *testing.T) {
	dir := t.TempDir()
	yaml := `
video_summary.started: " "
video_summary.queued: |-
  📬 {queue_link}
  Again: {queue_link}
video_summary.ready_title: "[Ready]"
image_gen.generated: [invalid]
image_gen.revised_prompt: "Wrong {unknown}"
image_gen.delivery_failed: "Missing the required error"
image_gen.delivered: "First"
image_gen.delivered: "Second"
video_summary.config_error: "Broken {error"
typo: "ignored"
`
	if err := os.WriteFile(filepath.Join(dir, "messages.yaml"), []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	catalog, err := Load(dir)
	if err == nil {
		t.Fatal("Load accepted invalid entries without diagnostics")
	}
	link := "https://example.com/a_[b]?q=<x>&x={queue_link}"
	got := catalog.Render(VideoQueued, map[string]string{"queue_link": link})
	if want := "📬 " + link + "\nAgain: " + link; got != want {
		t.Errorf("queued = %q, want %q", got, want)
	}
	if got := catalog.Render(VideoReadyTitle, nil); got != "[Ready]" {
		t.Errorf("ready title = %q", got)
	}
	for _, key := range []Key{VideoStarted, VideoConfigError, VideoUnavailable, ImageGenerated, ImageRevised, ImageFailed, ImageDelivered} {
		if got, want := catalog.Render(key, nil), defaults[key]; got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}
