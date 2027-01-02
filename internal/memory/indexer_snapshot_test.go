package memory

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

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

			started, release := make(chan struct{}), make(chan struct{})
			calls := 0
			embedder := indexEmbedderFunc(func(_ context.Context, texts []string) ([][]float32, error) {
				calls++
				if calls == 1 {
					close(started)
					<-release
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
			<-started

			var err error
			if tc.after == "" {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, []byte(tc.after), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			// Returns while the request is still blocked.
			if err := indexer.StoreText(t.Context(), path, "note.md"); err != nil {
				t.Fatal(err)
			}
			close(release)
			if err := <-result; err != nil {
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
