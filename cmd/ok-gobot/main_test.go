package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDoctorDoesNotCreateMissingStorage(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OKGOBOT_AI_PROVIDER", "openrouter")
	t.Setenv("OKGOBOT_AI_API_KEY", "")

	for _, args := range [][]string{{"doctor"}, {"--help=false", "doctor"}} {
		path := filepath.Join(t.TempDir(), "missing", "doctor.db")
		t.Setenv("OKGOBOT_STORAGE_PATH", path)
		if err := run(args); err == nil || err.Error() != "diagnostics failed" {
			t.Fatalf("run(%v) = %v, want a failed diagnostic", args, err)
		}
		if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("run(%v) created the storage directory: stat error = %v", args, err)
		}
	}
}
