package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"ok-gobot/internal/config"
	"ok-gobot/internal/memory"
	"ok-gobot/internal/storage"
)

type quotaProvider struct {
	*httptest.Server
	exhausted atomic.Bool
	refused   atomic.Int32
}

func newQuotaProvider(t *testing.T) *quotaProvider {
	t.Helper()
	p := &quotaProvider{}
	p.exhausted.Store(true)
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.exhausted.Load() {
			p.refused.Add(1)
			http.Error(w, `{"errors":[{"message":"daily quota used"}]}`, http.StatusTooManyRequests)
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data := make([]map[string]any, len(req.Input))
		for i := range data {
			data[i] = map[string]any{"index": i, "embedding": []float32{1, 0}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(p.Close)
	return p
}

func waitFor(t *testing.T, limit time.Duration, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// startQuotaIndexer runs the daemon's own startup pass and watcher against a
// provider that answers HTTP 429, and returns a text search over the index.
func startQuotaIndexer(t *testing.T, provider *quotaProvider) (root string, store *memory.MemoryStore, finds func(string) bool) {
	t.Helper()
	root = t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "memory"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"2027-01-01.md": "walrus", "2027-01-02.md": "hedgehog"} {
		if err := os.WriteFile(filepath.Join(root, "memory", name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db, err := storage.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() }) //nolint:errcheck
	store, err = memory.NewMemoryStore(db.DB())
	if err != nil {
		t.Fatal(err)
	}
	client := memory.NewEmbeddingClient(provider.URL, "test-key", "test-model")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	a := &App{config: &config.Config{}}
	a.startMemoryIndexer(ctx, root, store, client, memory.NewStatusReporter(store, memory.StatusOptions{Enabled: true}))

	backend := memory.NewBuiltinBackend(client, store)
	return root, store, func(query string) bool {
		results, err := backend.Search(ctx, query, 5, false)
		return err == nil && len(results) > 0 && results[0].Content == query
	}
}

func TestNotesStaySearchableWhileEmbeddingQuotaIsExhausted(t *testing.T) {
	provider := newQuotaProvider(t)
	root, _, finds := startQuotaIndexer(t, provider)

	waitFor(t, 10*time.Second, "startup notes", func() bool { return finds("walrus") && finds("hedgehog") })
	waitFor(t, 10*time.Second, "the first refused request", func() bool { return provider.refused.Load() > 0 })
	if err := os.WriteFile(filepath.Join(root, "memory", "2027-01-03.md"), []byte("pelican"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "a note written during the cooldown", func() bool { return finds("pelican") })
}
