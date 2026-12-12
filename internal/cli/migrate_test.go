package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ok-gobot/internal/config"
)

func TestMigrateCommandJSONLDryRun(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"sessions.json": `{"agent:main:telegram:direct:31":{"sessionId":"session-id"}}`,
		"session-id.jsonl": `{"type":"session","id":"session-id","timestamp":"2026-01-01T00:00:00Z"}
{"type":"message","message":{"role":"user","content":"hello"}}`,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(t.TempDir(), "target.db")
	cmd := newMigrateCommand(&config.Config{})
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetArgs([]string{"--from", dir, "--to", target, "--dry-run"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	text := output.String()
	for _, want := range []string{"Sessions planned : 1", "Messages planned : 1", "agent:default:telegram:dm:31"} {
		if !strings.Contains(text, want) {
			t.Errorf("CLI output missing %q: %s", want, text)
		}
	}
	if strings.Contains(text, "Report saved to:") || strings.Contains(text, "could not write report") {
		t.Errorf("dry run attempted report write: %s", text)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target should not exist after dry run, stat error = %v", err)
	}
}
