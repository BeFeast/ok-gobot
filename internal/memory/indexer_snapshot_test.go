package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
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

// openSharedStores opens one database file twice, as two processes do.
func openSharedStores(t *testing.T) (db *sql.DB, first, second *MemoryStore) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	open := func() (*sql.DB, *MemoryStore) {
		db, err := sql.Open("sqlite3", path+"?_journal_mode=WAL&_busy_timeout=5000&_synchronous=OFF")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() }) //nolint:errcheck
		store, err := NewMemoryStore(db)
		if err != nil {
			t.Fatal(err)
		}
		return db, store
	}
	db, first = open()
	_, second = open()
	return db, first, second
}

// A file changes or disappears while its embedding request is running. The
// answer must not bring the older text back.
func TestIndexFileKeepsTextWrittenDuringEmbeddingRequest(t *testing.T) {
	const before = "# One\nwalrus\n\n# Two\ngiraffe\n"
	tests := []struct {
		name        string
		after       string // "" deletes the file
		found, gone []string
		total       int
	}{
		{name: "section edited", after: "# One\nwalrus\n\n# Two\npelican\n", found: []string{"walrus", "pelican"}, gone: []string{"giraffe"}, total: 2},
		{name: "section removed", after: "# One\nwalrus\n", found: []string{"walrus"}, gone: []string{"giraffe"}, total: 1},
		{name: "section added", after: before + "\n# Three\npelican\n", found: []string{"walrus", "giraffe", "pelican"}, total: 3},
		{name: "file deleted", gone: []string{"walrus", "giraffe"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db, store, otherStore := openSharedStores(t)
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
			other := NewIndexer(root, otherStore, embedder)
			go func() { stored <- other.StoreText(t.Context(), path, "note.md") }()
			if err := receive(t, stored, "StoreText"); err != nil {
				t.Fatal(err)
			}
			release()
			if err := receive(t, result, "IndexFile"); err != nil {
				t.Fatal(err)
			}

			for _, word := range append(append([]string{}, tc.found...), tc.gone...) {
				hits, err := store.SearchText(t.Context(), word, 5)
				if err != nil {
					t.Fatal(err)
				}
				if got, want := len(hits) > 0, slices.Contains(tc.found, word); got != want {
					t.Errorf("text search finds %q = %v; want %v", word, got, want)
				}
			}
			if total, vectors := storedVectors(t, db); total != tc.total || vectors != tc.total {
				t.Errorf("got %d chunks, %d with vectors; want %d and %d", total, vectors, tc.total, tc.total)
			}
		})
	}
}

// A plan made before another process wrote to the same row must leave that row
// alone, whatever the plan wanted to do with it.
func TestLatePlanLeavesRowsOfOtherProcess(t *testing.T) {
	tests := []struct {
		name                 string
		stored, seen, newest string // file content; "" is no file
		ready                bool   // the newest text already has its vector
	}{
		{name: "update over newer text", stored: "walrus", seen: "giraffe", newest: "pelican"},
		{name: "update over a ready vector", stored: "walrus", seen: "giraffe", newest: "giraffe", ready: true},
		{name: "update of a deleted row", stored: "walrus", seen: "giraffe"},
		{name: "insert over newer text", seen: "giraffe", newest: "pelican"},
		{name: "insert over a ready vector", seen: "giraffe", newest: "giraffe", ready: true},
		{name: "delete of newer text", stored: "walrus", newest: "pelican"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, firstStore, secondStore := openSharedStores(t)
			embedder := indexEmbedderFunc(func(context.Context, []string) ([][]float32, error) {
				return [][]float32{{1, 0}}, nil
			})
			root := t.TempDir()
			path := filepath.Join(root, "note.md")
			first, second := NewIndexer(root, firstStore, embedder), NewIndexer(root, secondStore, embedder)
			write := func(text string) {
				t.Helper()
				err := os.Remove(path)
				if text != "" {
					err = os.WriteFile(path, []byte(text), 0o600)
				}
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}
			rows := func() map[chunkKey]string {
				t.Helper()
				hashes, err := second.loadChunkHashes(t.Context(), "note.md")
				if err != nil {
					t.Fatal(err)
				}
				return hashes
			}

			write(tc.stored)
			if err := second.IndexFile(t.Context(), path, "note.md"); err != nil {
				t.Fatal(err)
			}
			write(tc.seen)
			late, err := first.planFile(t.Context(), path, "note.md")
			if err != nil {
				t.Fatal(err)
			}
			if len(late.changed)+len(late.stale) == 0 {
				t.Fatal("the late plan has nothing to write")
			}
			write(tc.newest)
			if tc.ready {
				err = second.IndexFile(t.Context(), path, "note.md")
			} else {
				err = second.StoreText(t.Context(), path, "note.md")
			}
			if err != nil {
				t.Fatal(err)
			}
			want := rows()

			for idx := range late.chunks {
				late.chunks[idx].ContentHash = pendingHashPrefix + late.chunks[idx].ContentHash
			}
			if err := first.persistChunks(t.Context(), late, late.changed); err != nil {
				t.Fatal(err)
			}
			if got := rows(); !maps.Equal(got, want) {
				t.Fatalf("late plan changed rows: got %v, want %v", got, want)
			}
		})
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
