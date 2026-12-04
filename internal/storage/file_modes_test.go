//go:build unix

package storage

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Under umask 022 a new database is 0600 in a 0700 directory.
func TestNewDatabaseIsOwnerOnly(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)

	dir := filepath.Join(t.TempDir(), "state")
	dbPath := filepath.Join(dir, "bot.db")
	store, err := New(dbPath)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer store.Close()

	assertMode(t, dbPath, 0o600)
	assertMode(t, dir, 0o700)
	for _, suffix := range dbSidecarSuffixes {
		if _, err := os.Stat(dbPath + suffix); err == nil {
			assertMode(t, dbPath+suffix, 0o600)
		}
	}
}

// An existing install created with 0644 files is tightened at startup.
func TestExistingDatabaseFilesAreTightened(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "bot.db")
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := ensurePrivateDBFiles(dbPath); err != nil {
		t.Fatalf("ensurePrivateDBFiles: %v", err)
	}
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		assertMode(t, p, 0o600)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %#o, want %#o", filepath.Base(path), got, want)
	}
}
