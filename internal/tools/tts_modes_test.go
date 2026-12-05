//go:build unix

package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The TTS temp dir is random-named and owner-only, never a fixed shared name.
func TestTTSTempDirIsPrivateAndNotFixed(t *testing.T) {
	dir := ttsTempDir()
	if dir == "" {
		t.Fatal("ttsTempDir returned empty")
	}
	if dir == filepath.Join(os.TempDir(), "okgobot-tts") {
		t.Fatalf("TTS still uses the fixed shared name %s", dir)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("TTS dir mode = %#o, want 0700", perm)
	}
	if NewEdgeTTSProvider().GetTempDir() != dir {
		t.Error("edge provider does not use the private TTS dir")
	}
}

// Under umask 022 synthesized audio has no group or other bits.
func TestOpenAITTSOutputIsOwnerOnly(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not-really-mp3"))
	}))
	defer srv.Close()

	p := NewOpenAITTSProvider("test-key", srv.URL)
	p.tempDir = t.TempDir()
	out, err := p.Synthesize(context.Background(), "hello", "alloy")
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if !strings.HasPrefix(out, p.tempDir) {
		t.Fatalf("audio written outside the provider dir: %s", out)
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("audio mode = %#o, has group/other bits", perm)
	}
}
