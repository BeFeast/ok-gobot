//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Under umask 022 memory notes are created 0600 in a 0700 directory.
func TestMemoryNotesAreOwnerOnly(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)

	m := &Memory{BasePath: t.TempDir()}
	if err := m.AppendToToday("private"); err != nil {
		t.Fatalf("AppendToToday: %v", err)
	}
	if err := m.UpdateLongTermMemory("long term"); err != nil {
		t.Fatalf("UpdateLongTermMemory: %v", err)
	}
	note, err := m.GetTodayNote()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{note.Path, filepath.Join(m.BasePath, "MEMORY.md")} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s mode = %#o, want 0600", filepath.Base(p), perm)
		}
	}
	dirInfo, err := os.Stat(filepath.Dir(note.Path))
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("memory dir mode = %#o, want 0700", perm)
	}
}
