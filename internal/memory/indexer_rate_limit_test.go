package memory

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type indexEmbedderFunc func(context.Context, []string) ([][]float32, error)

func (f indexEmbedderFunc) GetEmbeddings(ctx context.Context, texts []string) ([][]float32, error) {
	return f(ctx, texts)
}

func TestIndexerRateLimitPausesAndResumesPendingFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		first := filepath.Join(root, "MEMORY.md")
		if err := os.WriteFile(first, []byte("Original text"), 0o600); err != nil {
			t.Fatal(err)
		}
		db := openIndexerTestDB(t)
		defer db.Close() //nolint:errcheck
		store, err := NewMemoryStore(db)
		if err != nil {
			t.Fatal(err)
		}
		var requestsMu sync.Mutex
		var calls []time.Time
		var inputs []string
		requestCount := func() int {
			requestsMu.Lock()
			defer requestsMu.Unlock()
			return len(calls)
		}
		embedder := indexEmbedderFunc(func(_ context.Context, texts []string) ([][]float32, error) {
			requestsMu.Lock()
			defer requestsMu.Unlock()
			calls = append(calls, time.Now())
			inputs = append(inputs, texts...)
			switch len(calls) {
			case 1:
				return nil, &EmbeddingAPIError{StatusCode: http.StatusTooManyRequests}
			case 2:
				return nil, &EmbeddingAPIError{StatusCode: http.StatusTooManyRequests}
			case 3:
				return nil, &EmbeddingAPIError{StatusCode: http.StatusTooManyRequests, HasRetryAfter: true, RetryAfter: 5 * time.Minute}
			case 4:
				return nil, &EmbeddingAPIError{StatusCode: http.StatusTooManyRequests, HasRetryAfter: true, RetryAfter: 24 * time.Hour}
			}
			return [][]float32{{1, 0}}, nil
		})
		logs := 0
		indexer := NewIndexer(root, store, embedder, WithIndexerRateLimitRetry(), WithIndexerLogger(func(string, ...any) { logs++ }))

		errs := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Go(func() {
			_, err := IndexManagedSources(t.Context(), root, indexer)
			errs <- err
		})
		synctest.Wait()
		if got := requestCount(); got != 1 {
			t.Fatalf("requests before cooldown = %d; want 1", got)
		}
		if count := countSourceChunks(t, db, "MEMORY.md"); count != 0 {
			t.Fatalf("persisted %d chunks while embeddings were rate limited", count)
		}

		if err := os.WriteFile(first, []byte("Updated text"), 0o600); err != nil {
			t.Fatal(err)
		}
		second := filepath.Join(root, "note.md")
		if err := os.WriteFile(second, []byte("Pending watcher file"), 0o600); err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			errs <- indexer.HandleEvent(t.Context(), FileChangedEvent{Path: second, RelativePath: "note.md"})
		})
		time.Sleep(59 * time.Second)
		synctest.Wait()
		if got := requestCount(); got != 1 {
			t.Fatalf("requests during cooldown = %d; want 1", got)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		requestsMu.Lock()
		defer requestsMu.Unlock()
		if len(calls) != 6 || logs != 4 {
			t.Fatalf("got %d requests and %d logs; want 6 requests and 4 cooldown logs", len(calls), logs)
		}
		for idx, want := range []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, time.Hour, 0} {
			if got := calls[idx+1].Sub(calls[idx]); got != want {
				t.Errorf("delay after request %d = %s; want %s", idx+1, got, want)
			}
		}
		if inputs[4] != "Updated text" || inputs[5] != "Pending watcher file" {
			t.Errorf("retry and pending inputs = %q; want current file contents", inputs[4:])
		}
		for _, source := range []string{"MEMORY.md", "note.md"} {
			if count := countSourceChunks(t, db, source); count != 1 {
				t.Errorf("%s has %d chunks after cooldown; want 1", source, count)
			}
		}
	})
}

func TestIndexerBatchReturnsFirstHTTPRateLimit(t *testing.T) {
	server := &embeddingTestServer{
		statuses: []int{http.StatusTooManyRequests, http.StatusOK},
		headers:  []http.Header{{"Retry-After": []string{"120"}}},
	}
	indexer := NewIndexer("", nil, newEmbeddingTestClient(t, server), WithIndexerRateLimitRetry())
	_, err := indexer.embedBatch(t.Context(), []string{"test input"})
	apiErr := embeddingRateLimit(err)
	if apiErr == nil || !apiErr.HasRetryAfter || apiErr.RetryAfter != 2*time.Minute || server.calls() != 1 {
		t.Fatalf("got %v, %d HTTP calls; want one 429 with Retry-After: 120", err, server.calls())
	}
}
