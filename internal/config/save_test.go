package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func TestSaveFileModesAndSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "settings.yml")
	cfg := &Config{ConfigPath: target}
	if err := cfg.Save(Edit{Key: "log_level", Value: "info"}); err != nil {
		t.Fatal(err)
	}
	assertConfigMode(t, target, 0o600)
	if err := os.Chmod(target, 0o640); err != nil {
		t.Fatal(err)
	}
	cfg.ConfigPath = filepath.Join(dir, "config.yaml")
	if err := os.Symlink(filepath.Base(target), cfg.ConfigPath); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Save(Edit{Key: "log_level", Value: "debug"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Readlink(cfg.ConfigPath); err != nil {
		t.Fatalf("config link was replaced: %v", err)
	}
	assertConfigMode(t, target, 0o640)
	if got, err := os.ReadFile(target); err != nil || string(got) != "log_level: debug\n" {
		t.Fatalf("symlink target = %q, %v", got, err)
	}
}

func assertConfigMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("config mode = %o, want %o", got, want)
	}
}

func TestSaveWriteFailureLeavesOriginal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	const original = "log_level: info\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	writeErr := errors.New("injected write failure")
	if err := replaceConfigFile(path, 0o600, iotest.ErrReader(writeErr)); !errors.Is(err, writeErr) {
		t.Fatalf("replaceConfigFile = %v, want %v", err, writeErr)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != original {
		t.Fatalf("original changed: %q, %v", got, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("temporary config not cleaned up: %v, %v", entries, err)
	}
}

func TestSaveRefusesUnsupportedConfigs(t *testing.T) {
	for _, test := range []struct{ name, contents, want string }{
		{"config.json", `{"log_level":"info"}`, "require a YAML file"},
		{"config.yaml", "log_level: info\n---\nextra: true\n", "exactly one YAML document"},
		{"config.yml", "log_level: [\n", "read YAML config"},
		{"config.yml", "log_level: &level info\nunknown: *level\n", "YAML collection or reference"},
	} {
		t.Run(test.want, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), test.name)
			if err := os.WriteFile(path, []byte(test.contents), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := &Config{ConfigPath: path}
			if err := cfg.Save(Edit{Key: "log_level", Value: "debug"}); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Save = %v, want %q", err, test.want)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != test.contents {
				t.Fatalf("original changed: %q, %v", got, err)
			}
		})
	}
}
