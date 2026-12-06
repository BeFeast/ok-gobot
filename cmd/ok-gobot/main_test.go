package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDoctorDoesNotCreateMissingStorage(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "missing", "doctor.db")
	t.Setenv("OKGOBOT_STORAGE_PATH", path)
	t.Setenv("OKGOBOT_AI_PROVIDER", "openrouter")
	t.Setenv("OKGOBOT_AI_API_KEY", "")

	if err := run([]string{"doctor"}); err == nil || err.Error() != "diagnostics failed" {
		t.Fatalf("run(doctor) = %v, want a failed diagnostic", err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("doctor created the storage directory: stat error = %v", err)
	}
}
