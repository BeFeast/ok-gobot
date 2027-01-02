package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func receive[T any](t *testing.T, from <-chan T, what string) (value T) {
	t.Helper()
	select {
	case value = <-from:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	return value
}

// A file changes or disappears while its embedding request is running. The
// answer must not bring the older text back.
func TestIndexFileKeepsTextWrittenDuringEmbeddingRequest(t *testing.T) {
	const before = "# One\nwalrus\n\n# Two\ngiraffe\n"
	tests := []struct {
		name         string
		after        string // "" deletes the file
		found, gone  []string
		total, ready int
	}{
		{name: "section edited", after: "# One\nwalrus\n\n# Two\npelican\n", found: []string{"walrus", "pelican"}, gone: []string{"giraffe"}, total: 2, ready: 1},
		{name: "section removed", after: "# One\nwalrus\n", found: []string{"walrus"}, gone: []string{"giraffe"}, total: 1, ready: 1},
		{name: "section added", after: before + "\n# Three\npelican\n", found: []string{"walrus", "giraffe", "pelican"}, total: 3, ready: 2},
		{name: "file deleted", gone: []string{"walrus", "giraffe"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db, store := newBatchingTestStore(t)
			root := t.TempDir()
			path := filepath.Join(root, "note.md")
			if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}

			started, released := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(released) })
			t.Cleanup(release)
			calls := 0
			embedder := indexEmbedderFunc(func(ctx context.Context, texts []string) ([][]float32, error) {
				calls++
				if calls == 1 {
					close(started)
					select {
					case <-released:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				out := make([][]float32, len(texts))
				for i := range out {
					out[i] = []float32{1, 0}
				}
				return out, nil
			})
			indexer := NewIndexer(root, store, embedder, WithIndexerRateLimitRetry())
			result := make(chan error, 1)
			go func() { result <- indexer.IndexFile(t.Context(), path, "note.md") }()
			receive(t, started, "the embedding request")

			var err error
			if tc.after == "" {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, []byte(tc.after), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			// Must return while the request is still blocked.
			stored := make(chan error, 1)
			go func() { stored <- indexer.StoreText(t.Context(), path, "note.md") }()
			if err := receive(t, stored, "StoreText"); err != nil {
				t.Fatal(err)
			}
			release()
			if err := receive(t, result, "IndexFile"); err != nil {
				t.Fatal(err)
			}

			check := func(wantVectors int) {
				t.Helper()
				for _, word := range append(append([]string{}, tc.found...), tc.gone...) {
					hits, err := store.SearchText(t.Context(), word, 5)
					if err != nil {
						t.Fatal(err)
					}
					want := false
					for _, found := range tc.found {
						want = want || found == word
					}
					if got := len(hits) > 0; got != want {
						t.Errorf("text search finds %q = %v; want %v", word, got, want)
					}
				}
				if total, vectors := storedVectors(t, db); total != tc.total || vectors != wantVectors {
					t.Errorf("got %d chunks, %d with vectors; want %d and %d", total, vectors, tc.total, wantVectors)
				}
			}
			check(tc.ready)

			// The queued file event adds what is still missing.
			if err := indexer.IndexFile(t.Context(), path, "note.md"); err != nil {
				t.Fatal(err)
			}
			check(tc.total)
		})
	}
}

// The opposite order: a text-only write planned before the vector arrived is
// applied after it, as when the CLI and the daemon index at the same time.
func TestLatePendingTextKeepsVectorOfSameText(t *testing.T) {
	db, store := newBatchingTestStore(t)
	root := t.TempDir()
	path := filepath.Join(root, "note.md")
	if err := os.WriteFile(path, []byte("walrus"), 0o600); err != nil {
		t.Fatal(err)
	}
	embedder := indexEmbedderFunc(func(context.Context, []string) ([][]float32, error) {
		return [][]float32{{1, 0}}, nil
	})
	indexer := NewIndexer(root, store, embedder)
	late, err := indexer.planFile(t.Context(), path, "note.md")
	if err != nil {
		t.Fatal(err)
	}
	if err := indexer.IndexFile(t.Context(), path, "note.md"); err != nil {
		t.Fatal(err)
	}
	hash := late.chunks[0].ContentHash
	late.chunks[0].ContentHash = pendingHashPrefix + hash
	if err := indexer.persistChunks(t.Context(), late.sourceFile, late.chunks, late.changed, late.stale); err != nil {
		t.Fatal(err)
	}
	hashes, err := indexer.loadChunkHashes(t.Context(), "note.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, vectors := storedVectors(t, db); vectors != 1 || hashes[chunkKey{headerPath: late.chunks[0].HeaderPath}] != hash {
		t.Fatalf("late text write replaced the vector: %d vectors, hashes %v", vectors, hashes)
	}
}

// `memory index` has no watcher: it must catch up with a file that changes
// during the pass, or say that vectors are still missing.
func TestOneShotIndexFollowsChangingFile(t *testing.T) {
	tests := []struct {
		name             string
		changes          int
		calls            int
		chunks, vectors  int
		text             string
		wantPendingError bool
	}{
		{name: "changes once", changes: 1, calls: 3, chunks: 2, vectors: 2, text: "version1"},
		{name: "keeps changing", changes: 100, calls: 4, chunks: 2, vectors: 1, text: "version3", wantPendingError: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db, store := newBatchingTestStore(t)
			root := t.TempDir()
			write := func(name, text string) {
				path := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Error(err)
				}
				if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
					t.Error(err)
				}
			}
			write("MEMORY.md", "version0")
			write("memory/2027-01-02.md", "walrus")

			calls, changes := 0, 0
			embedder := indexEmbedderFunc(func(_ context.Context, texts []string) ([][]float32, error) {
				calls++
				if changes < tc.changes && texts[0] != "walrus" {
					changes++
					write("MEMORY.md", fmt.Sprintf("version%d", changes))
				}
				return [][]float32{{1, 0}}, nil
			})
			stats, err := IndexManagedSources(t.Context(), root, NewIndexer(root, store, embedder))
			if errors.Is(err, ErrEmbeddingsPending) != tc.wantPendingError || (err != nil && !tc.wantPendingError) {
				t.Fatalf("got error %v; want pending error: %v", err, tc.wantPendingError)
			}
			if calls != tc.calls || stats.FilesIndexed != tc.vectors {
				t.Errorf("got %d requests, %d files indexed; want %d and %d", calls, stats.FilesIndexed, tc.calls, tc.vectors)
			}
			if total, vectors := storedVectors(t, db); total != tc.chunks || vectors != tc.vectors {
				t.Errorf("got %d chunks, %d with vectors; want %d and %d", total, vectors, tc.chunks, tc.vectors)
			}
			for _, word := range []string{tc.text, "walrus"} {
				if hits, err := store.SearchText(t.Context(), word, 5); err != nil || len(hits) == 0 {
					t.Errorf("%q is not searchable: %v", word, err)
				}
			}
		})
	}
}
