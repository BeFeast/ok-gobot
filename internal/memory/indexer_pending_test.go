package memory

import (
	"context"
	"database/sql"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func storedVectors(t *testing.T, db *sql.DB) (total, withVector int) {
	t.Helper()
	if err := db.QueryRow(`SELECT count(*), coalesce(sum(length(embedding) > 0), 0) FROM memory_chunks`).Scan(&total, &withVector); err != nil {
		t.Fatal(err)
	}
	return total, withVector
}

func TestStoreTextKeepsNotesSearchableUntilProviderRecovers(t *testing.T) {
	db, store := newBatchingTestStore(t)
	root := t.TempDir()
	write := func(name, text string) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	finds := func(query string) bool {
		t.Helper()
		results, err := store.SearchText(t.Context(), query, 5)
		if err != nil {
			t.Fatal(err)
		}
		return len(results) > 0
	}

	var inputs []string
	embedder := indexEmbedderFunc(func(_ context.Context, texts []string) ([][]float32, error) {
		inputs = append(inputs, texts...)
		out := make([][]float32, len(texts))
		for i := range out {
			out[i] = []float32{1, 0}
		}
		return out, nil
	})
	indexer := NewIndexer(root, store, embedder)
	old := write("old.md", "# One\nwalrus\n\n# Two\ngiraffe\n")
	if err := indexer.IndexFile(t.Context(), old, "old.md"); err != nil {
		t.Fatal(err)
	}
	inputs = nil

	// Provider unavailable: one new note, one changed section.
	write("old.md", "# One\nwalrus\n\n# Two\npelican\n")
	sources := []ManagedSource{
		{Path: old, RelativePath: "old.md"},
		{Path: write("new.md", "hedgehog"), RelativePath: "new.md"},
	}
	for range 2 { // the second pass has nothing left to do
		if err := indexer.StoreSourcesText(t.Context(), sources); err != nil {
			t.Fatal(err)
		}
	}
	if len(inputs) != 0 {
		t.Fatalf("StoreText sent %q to the provider", inputs)
	}
	if !finds("hedgehog") || !finds("pelican") || !finds("walrus") || finds("giraffe") {
		t.Fatal("text search does not match the files on disk")
	}
	if total, vectors := storedVectors(t, db); total != 3 || vectors != 1 {
		t.Fatalf("got %d chunks, %d with vectors; want 3 and 1", total, vectors)
	}

	// A new indexer stands for a restarted process.
	indexer = NewIndexer(root, store, embedder)
	for _, source := range sources {
		if err := indexer.IndexFile(t.Context(), source.Path, source.RelativePath); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(inputs, "|"); len(inputs) != 2 || !strings.Contains(got, "pelican") || !strings.Contains(got, "hedgehog") {
		t.Fatalf("embedded %q; want only the two pending chunks", inputs)
	}
	if total, vectors := storedVectors(t, db); total != 3 || vectors != 3 {
		t.Fatalf("got %d chunks, %d with vectors; want 3 and 3", total, vectors)
	}

	// Recovered chunks must not become pending again.
	if err := indexer.StoreSourcesText(t.Context(), sources); err != nil {
		t.Fatal(err)
	}
	if _, vectors := storedVectors(t, db); vectors != 3 {
		t.Fatalf("StoreText dropped vectors: %d left", vectors)
	}
	if err := os.Remove(filepath.Join(root, "new.md")); err != nil {
		t.Fatal(err)
	}
	if err := indexer.StoreSourcesText(t.Context(), sources); err != nil {
		t.Fatal(err)
	}
	if !finds("hedgehog") {
		t.Fatal("a listing pass must not delete: the file may be on an unmounted disk")
	}
	if err := indexer.StoreText(t.Context(), sources[1].Path, sources[1].RelativePath); err != nil {
		t.Fatal(err)
	}
	if finds("hedgehog") {
		t.Fatal("deleted note is still searchable")
	}
}

func TestIndexerResumesAfterProviderIsUnreachable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "note.md")
		if err := os.WriteFile(path, []byte("text"), 0o600); err != nil {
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
			switch calls {
			case 1:
				return nil, &EmbeddingAPIError{StatusCode: http.StatusTooManyRequests, Body: "daily\n quota"}
			case 2:
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host"}}
			}
			return [][]float32{{1, 0}}, nil
		})
		logger := &capturingLogger{}
		indexer := NewIndexer(root, store, embedder, WithIndexerRateLimitRetry(), WithIndexerLogger(logger.logf))
		start := time.Now()
		if err := indexer.IndexFile(t.Context(), path, "note.md"); err != nil {
			t.Fatal(err)
		}
		if calls != 3 || time.Since(start) != 3*time.Minute {
			t.Fatalf("got %d calls in %s; want 3 in 3m", calls, time.Since(start))
		}
		for _, want := range []string{"HTTP 429): daily quota", "provider unreachable"} {
			if !strings.Contains(logger.joined(), want) {
				t.Errorf("log %q lacks %q", logger.joined(), want)
			}
		}
	})
}

func TestQueryEmbeddingDoesNotWaitOutRateLimit(t *testing.T) {
	server := &embeddingTestServer{
		statuses: []int{http.StatusTooManyRequests, http.StatusOK},
		headers:  []http.Header{{"Retry-After": []string{"120"}}},
	}
	_, err := newEmbeddingTestClient(t, server).GetEmbedding(t.Context(), "query")
	if embeddingRateLimit(err) == nil || server.calls() != 1 {
		t.Fatalf("got %v after %d calls; want the first 429", err, server.calls())
	}
}
