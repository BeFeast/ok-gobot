package videosummary

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSubmitUploadProcessingDuration(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /jobs/upload", func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte(`{"job_id":42}`))
	})
	mux.HandleFunc("GET /jobs/42", func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte(`{"status":"done","title":"Talk","transcript":{"id":7}}`))
	})
	mux.HandleFunc("GET /transcripts/7/{file}", func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte(request.PathValue("file")))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	video := filepath.Join(t.TempDir(), "talk.mp4")
	if err := os.WriteFile(video, []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)
	cfg := Config{ScribeURL: server.URL, VaultDir: t.TempDir(), Now: func() time.Time { return now }}
	submission, err := SubmitUpload(t.Context(), video, "forwarded video", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !submission.SubmittedAt.Equal(now) {
		t.Errorf("SubmittedAt = %v, want %v", submission.SubmittedAt, now)
	}

	now = now.Add(20 * time.Second)
	result, err := WaitAndWrite(t.Context(), submission, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := result.ProcessingDurationDisplay; got != "20s" {
		t.Errorf("ProcessingDurationDisplay = %q, want 20s", got)
	}
}
