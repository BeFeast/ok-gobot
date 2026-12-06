//go:build unix

package bot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestInboxDocumentIsOwnerOnly(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)

	dir := filepath.Join(t.TempDir(), "soul", documentInboxDirName)
	path, err := storeInboxDocument(dir, 42, "notes.txt", []byte("hello"))
	if err != nil {
		t.Fatalf("storeInboxDocument: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("inbox document mode = %#o, want 0600", perm)
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("inbox dir mode = %#o, want 0700", perm)
	}
}

func TestExecEventPayloadCarriesSnapshot(t *testing.T) {
	payload := execEventPayload(0, 1500*time.Millisecond, "ok", "none", "FAILED")
	var got map[string]any
	if err := json.Unmarshal([]byte(payload), &got); err != nil {
		t.Fatalf("payload is not JSON: %v (%s)", err, payload)
	}
	if got["snapshot"] != "FAILED" {
		t.Errorf("payload snapshot = %v, want FAILED (%s)", got["snapshot"], payload)
	}
	if got["backup"] != "none" || got["status"] != "ok" || got["dur_ms"] != float64(1500) {
		t.Errorf("payload lost fields: %s", payload)
	}
}

func TestFallbackDocumentInboxUsesUIDDirectory(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	// The shared name may already be occupied by an unrelated file.
	shared := filepath.Join(temp, "okgobot-media")
	const existing = "existing file"
	if err := os.WriteFile(shared, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := documentInboxDir("")
	parent := filepath.Join(temp, "okgobot-media-"+strconv.Itoa(os.Geteuid()))
	if dir != filepath.Join(parent, documentInboxDirName) {
		t.Fatalf("fallback inbox = %q, want child of %q", dir, parent)
	}
	if _, err := storeInboxDocument(dir, 42, "notes.txt", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(shared); err != nil || string(got) != existing {
		t.Fatalf("shared path = %q, %v; want existing file intact", got, err)
	}
	for _, path := range []string{parent, dir} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Errorf("%s mode = %#o, want 0700", filepath.Base(path), perm)
		}
	}
}
