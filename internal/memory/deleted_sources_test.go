package memory

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRemoveDeletedSources(t *testing.T) {
	db := openIndexerTestDB(t)
	defer db.Close() //nolint:errcheck
	store, err := NewMemoryStore(db)
	if err != nil {
		t.Fatal(err)
	}
	soul, vault := t.TempDir(), t.TempDir()
	extra := ExtraPath{Name: "my_vault", Path: vault, Patterns: []string{DefaultExtraPathPattern}}
	indexer := NewIndexer(soul, store, &stubBatchEmbedder{})
	index := func(root, label, name string) {
		t.Helper()
		path := filepath.Join(root, name)
		mustWrite(t, path, "text of "+name)
		if err := indexer.IndexFile(t.Context(), path, label+name); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want map[string]int) {
		t.Helper()
		for source, count := range want {
			if got := countSourceChunks(t, db, source); got != count {
				t.Errorf("%s has %d chunks, want %d", source, got, count)
			}
		}
	}
	for _, name := range []string{"MEMORY.md", "memory/a.md", "memory/b.md"} {
		index(soul, "", name)
	}
	for _, name := range []string{"a.md", "dir/b.md", "dir2/c.md"} {
		index(vault, "extra:my_vault/", name)
	}
	index(t.TempDir(), "extra:myxvault/", "gone.md") // another collection
	for _, path := range []string{filepath.Join(soul, "memory/a.md"), filepath.Join(vault, "dir/b.md")} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}

	remove := func(root SourceRoot, want int) {
		t.Helper()
		if removed, err := indexer.RemoveDeletedSources(t.Context(), root); removed != want || err != nil {
			t.Fatalf("%s: removed %d, %v; want %d", root.Path, removed, err, want)
		}
	}
	rename := func(from, to string) {
		t.Helper()
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}

	// Out of reach is not deleted: an empty mount point, a memory directory that
	// is missing while MEMORY.md is there, and a symlink without its target.
	away := filepath.Join(t.TempDir(), "away")
	rename(vault, away)
	remove(extra.Root(), 0)
	mustWrite(t, filepath.Join(vault, ".hidden"), "")
	remove(extra.Root(), 0)
	note := ManagedSource{Path: filepath.Join(vault, "a.md"), RelativePath: "extra:my_vault/a.md"}
	if !extra.Root().Unreachable(note) {
		t.Fatal("a note of an empty root counts as deleted")
	}
	mustWrite(t, filepath.Join(vault, "NOT_MOUNTED"), "")
	remove(extra.Root(), 0) // no file of the collection is left
	if extra.Root().Unreachable(note) {
		t.Fatal("a missing note of an available root counts as unreachable")
	}
	if err := os.RemoveAll(vault); err != nil {
		t.Fatal(err)
	}
	rename(away, vault)
	rename(filepath.Join(soul, "memory"), away)
	remove(ManagedRoot(soul), 0)
	rename(away, filepath.Join(soul, "memory"))
	rename(filepath.Join(vault, "dir2"), away)
	if err := os.Symlink(filepath.Join(soul, "no-such-dir"), filepath.Join(vault, "dir2")); err != nil {
		t.Fatal(err)
	}
	remove(extra.Root(), 1) // dir/b.md only
	if err := os.Remove(filepath.Join(vault, "dir2")); err != nil {
		t.Fatal(err)
	}
	rename(away, filepath.Join(vault, "dir2"))
	check(map[string]int{"memory/a.md": 1, "extra:my_vault/dir2/c.md": 1, "extra:my_vault/dir/b.md": 0, "extra:my_vault/a.md": 1, "extra:myxvault/gone.md": 1})

	remove(ManagedRoot(soul), 1)
	check(map[string]int{"memory/a.md": 0, "memory/b.md": 1, "MEMORY.md": 1})

	// The directory is replaced by a file.
	if err := os.RemoveAll(filepath.Join(vault, "dir2")); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(vault, "dir2"), "")
	if removed, err := indexer.RemoveDeletedDirectory(t.Context(), extra.Root(), filepath.Join(vault, "dir2")); removed != 1 || err != nil {
		t.Fatalf("directory: removed %d, %v", removed, err)
	}
	check(map[string]int{"extra:my_vault/dir2/c.md": 0, "extra:my_vault/a.md": 1})
}

func TestWatcherFollowsRenamedDirectory(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "a", "b", "note.md"), "one")
	watcher, err := NewWatcher(root)
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Stop()
	// next collects events until all wanted ones, keyed by path, have arrived.
	next := func(want map[string]bool) {
		t.Helper()
		timeout := time.After(10 * time.Second)
		for len(want) > 0 {
			select {
			case event := <-watcher.Events():
				if dir, ok := want[event.RelativePath]; ok && dir == event.Dir {
					delete(want, event.RelativePath)
				}
			case <-timeout:
				t.Fatalf("no events for %v", want)
			}
		}
	}
	if err := os.Rename(filepath.Join(root, "a"), filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	next(map[string]bool{"a": true, "moved/b/note.md": false})
	mustWrite(t, filepath.Join(root, "moved", "b", "note.md"), "two")
	next(map[string]bool{"moved/b/note.md": false})
	mustWrite(t, filepath.Join(root, "a", "b", "new.md"), "three")
	next(map[string]bool{"a/b/new.md": false})
	mustWrite(t, filepath.Join(root, "a", "b", "new.md"), "four")
	next(map[string]bool{"a/b/new.md": false})

	// Renamed again at once, into a directory that is new itself.
	if err := os.Mkdir(filepath.Join(root, "new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "moved"), filepath.Join(root, "new", "moved")); err != nil {
		t.Fatal(err)
	}
	next(map[string]bool{"moved": true, "new/moved/b/note.md": false})
	time.Sleep(3 * defaultWatcherDebounceDelay) // the watches have been repaired
	for len(watcher.Events()) > 0 {
		<-watcher.Events()
	}
	mustWrite(t, filepath.Join(root, "new", "moved", "b", "note.md"), "five")
	next(map[string]bool{"new/moved/b/note.md": false})
}
