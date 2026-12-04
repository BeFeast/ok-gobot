package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"gopkg.in/yaml.v3"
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
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writeErr := errors.New("injected write failure")
	if err := replaceConfigFile(path, info, iotest.ErrReader(writeErr)); !errors.Is(err, writeErr) {
		t.Fatalf("replaceConfigFile = %v, want %v", err, writeErr)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != original {
		t.Fatalf("original changed: %q, %v", got, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("temporary config not cleaned up: %v, %v", entries, err)
	}
}

func TestSavePreservesOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	const original = "log_level: info\n"
	if err := os.WriteFile(path, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	uid, gid := os.Geteuid(), os.Getegid()
	if uid == 0 {
		uid, gid = 12001, 12002
		if err := os.Chown(path, uid, gid); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &Config{ConfigPath: path}
	if err := cfg.Save(Edit{Key: "log_level", Value: "debug"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	owner := info.Sys().(*syscall.Stat_t)
	if int(owner.Uid) != uid || int(owner.Gid) != gid {
		t.Fatalf("config owner = %d:%d, want %d:%d", owner.Uid, owner.Gid, uid, gid)
	}
	assertConfigMode(t, path, 0o640)
	if uid != os.Geteuid() {
		return
	}
	other := *owner
	other.Uid++
	if err := replaceConfigFile(path, configFileInfoWithOwner{info, other}, strings.NewReader(original)); err == nil || !strings.Contains(err.Error(), "cannot preserve config ownership") {
		t.Fatalf("replacement that would change ownership = %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "log_level: debug\n" {
		t.Fatalf("previous config changed: %q, %v", got, err)
	}
}

type configFileInfoWithOwner struct {
	os.FileInfo
	owner syscall.Stat_t
}

func (info configFileInfoWithOwner) Sys() any { return &info.owner }

func TestSaveSingleLineEditPreservesComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("log_level: info # keep this comment\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{ConfigPath: path}
	value := yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "debug", LineComment: "# unexpected comment"}
	if err := cfg.Save(Edit{Key: "log_level", Value: value}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "log_level: debug # keep this comment\n" {
		t.Fatalf("config after scalar edit = %q, %v", got, err)
	}
}

type configValueMarshaler func() (any, error)

func (marshal configValueMarshaler) MarshalYAML() (any, error) { return marshal() }

func TestSaveSerializesConcurrentEdits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	link := filepath.Join(dir, "linked.yaml")
	if err := os.WriteFile(path, []byte("log_level: info\nai:\n  model: before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(path), link); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	firstDone := make(chan error, 1)
	go func() {
		cfg := &Config{ConfigPath: link}
		firstDone <- cfg.Save(Edit{Key: "log_level", Value: configValueMarshaler(func() (any, error) {
			close(started)
			<-release
			return "debug", nil
		})})
	}()
	select {
	case <-started:
	case err := <-firstDone:
		t.Fatalf("first edit returned before encoding the value: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("first edit did not start")
	}
	lock, err := os.Open(path + ".lock")
	if err != nil {
		t.Fatalf("open target's sidecar lock: %v", err)
	}
	err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	lock.Close()
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("lock was not held throughout the edit: %v", err)
	}
	secondDone := make(chan error, 1)
	go func() {
		cfg := &Config{ConfigPath: path}
		secondDone <- cfg.Save(Edit{Key: "ai.model", Value: "after"})
	}()
	unblock()
	for _, done := range []chan error{firstDone, secondDone} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "log_level: debug\nai:\n  model: after\n" {
		t.Fatalf("concurrent edits lost a change: %q, %v", got, err)
	}
}

func TestSaveRequiresAtLeastOneEdit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("log_level: info\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{ConfigPath: path}
	if err := cfg.Save(); err == nil || !strings.Contains(err.Error(), "no config edits") {
		t.Fatalf("Save() = %v, want a missing edits error", err)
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
