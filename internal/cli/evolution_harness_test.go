package cli

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/config"
	"ok-gobot/internal/evolution"
	"ok-gobot/internal/storage"
)

func TestEvolutionStatusAndRollback(t *testing.T) {
	t.Setenv("OKGOBOT_SOUL_PATH", t.TempDir())
	cfg := &config.Config{StoragePath: filepath.Join(t.TempDir(), "state.db") + cliTestDSNOptions, Evolution: config.EvolutionConfig{Enabled: true, EvolutionDir: t.TempDir()}}
	s, err := storage.New(cfg.StoragePath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := evolution.NewConfigured(cfg, s)
	cards := make(chan evolution.ApprovalCard, 1)
	e.SetApprovalSender(func(c evolution.ApprovalCard) error { cards <- c; return nil })
	live := filepath.Join(cfg.GetSoulPath(), "HARNESS.md")
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := newEvolutionCommand(cfg)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs(args)
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	for i := 1; i <= 3; i++ {
		dir := t.TempDir()
		candidate := bootstrap.DefaultHarness() + fmt.Sprint(i)
		write(filepath.Join(dir, "audit.json"), "{}")
		write(filepath.Join(dir, "gate-report.json"), fmt.Sprintf(`{"candidate_sha256":"%x","decision":"accept","delta_held_in":0.1,"delta_held_out":0,"baseline":{"held_in":0.7,"held_out":0.8},"candidate":{"held_in":0.8,"held_out":0.8}}`, sha256.Sum256([]byte(candidate))))
		write(filepath.Join(dir, "candidate.md"), candidate)
		if err := e.ProposeHarness(dir); err != nil {
			t.Fatal(err)
		}
		if err := e.ResolveApproval((<-cards).ID, true); err != nil {
			t.Fatal(err)
		}
	}
	hash, err := e.LiveHash()
	if got := run("status"); err != nil || !strings.Contains(got, hash) || !strings.Contains(got, "v3") || !strings.Contains(got, "Snapshot match: yes") {
		t.Fatalf("%s %v", got, err)
	}
	write(live, "manual edit")
	if got := run("status"); !strings.Contains(got, "drift detected") {
		t.Fatal(got)
	}
	if err := s.SetEmergencyStopEnabled(true); err != nil {
		t.Fatal(err)
	}
	cfg.Evolution.Enabled = false
	run("rollback", "v2")
	if got := run("status"); !strings.Contains(got, "v1") || !strings.Contains(got, "Snapshot match: yes") {
		t.Fatal(got)
	}
	run("rollback")
	if _, err := os.Stat(live); !os.IsNotExist(err) {
		t.Fatalf("expected absent override: %v", err)
	}
}
