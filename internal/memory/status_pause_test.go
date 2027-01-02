package memory

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestStatusShowsEmbeddingsPauseUntilIndexingResumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "note.md")
		if err := os.WriteFile(path, []byte("walrus"), 0o600); err != nil {
			t.Fatal(err)
		}
		db := openIndexerTestDB(t)
		defer db.Close() //nolint:errcheck
		store, err := NewMemoryStore(db)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		embedder := indexEmbedderFunc(func(context.Context, []string) ([][]float32, error) {
			calls++
			if calls == 1 {
				return nil, &EmbeddingAPIError{StatusCode: http.StatusTooManyRequests, Body: "account 42 quota"}
			}
			return [][]float32{{1, 0}}, nil
		})
		reporter := NewStatusReporter(store, StatusOptions{Enabled: true, WatcherState: WatcherStateActive})
		indexer := NewIndexer(root, store, embedder, WithIndexerRateLimitRetry(),
			WithIndexerPauseObserver(reporter.SetEmbeddingsPause), WithIndexerLogger(func(string, ...any) {}))
		if err := indexer.StoreText(t.Context(), path, "note.md"); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- indexer.IndexFile(t.Context(), path, "note.md") }()
		synctest.Wait()

		format := func() (IndexStatus, string) {
			t.Helper()
			status, err := reporter.Status(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			return status, FormatStatusTelegram(status)
		}
		status, out := format()
		for _, want := range []string{"Memory status: degraded", "Embeddings: paused, rate limited (HTTP 429), next try in 1 min", "found by text search"} {
			if !strings.Contains(out, want) {
				t.Errorf("status during the pause lacks %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "account 42") || status.LastError != "" || status.WatcherState != WatcherStateActive {
			t.Errorf("pause leaked into other fields: %+v\n%s", status, out)
		}

		// An independent error keeps its own state and line.
		reporter.SetLastError("memory watcher error", nil)
		if status, out := format(); status.State != MemoryStateError || !strings.Contains(out, "Last error: memory watcher error") || !strings.Contains(out, "Embeddings: paused") {
			t.Errorf("error and pause are not both shown:\n%s", out)
		}
		reporter.ClearLastError()
		reporter.SetWatcherState(WatcherStateError)
		if _, out := format(); !strings.Contains(out, "Embeddings: paused") || strings.Contains(out, "found by text search") {
			t.Errorf("text search is promised without a working watcher:\n%s", out)
		}
		reporter.SetWatcherState(WatcherStateActive)

		time.Sleep(time.Minute)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if status, out := format(); status.State != MemoryStateOK || strings.Contains(out, "Embeddings:") {
			t.Errorf("pause is still shown after indexing resumed:\n%s", out)
		}
	})
}
