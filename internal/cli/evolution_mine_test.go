package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"ok-gobot/internal/config"
	"ok-gobot/internal/evidence"
	"ok-gobot/internal/storage"
)

func TestEvolutionMineCommand(t *testing.T) {
	cfg := &config.Config{StoragePath: filepath.Join(t.TempDir(), "mining.db") + cliTestDSNOptions}
	run := func() string {
		t.Helper()
		var out bytes.Buffer
		cmd := newEvolutionCommand(cfg)
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"mine", "--since", "168h"})
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := run(); !strings.Contains(got, "No patterns") || strings.Contains(got, "|") {
		t.Fatalf("unexpected empty output: %q", got)
	}
	store, err := storage.New(cfg.StoragePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateJob(storage.Job{JobID: "job-1", Kind: "test", Status: "timed_out", ModelTier: "model-a"}); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []struct {
		reason string
		set    func(bool) error
	}{
		{"estop", store.SetEmergencyStopEnabled},
		{"paused", store.SetEvolutionPaused},
	} {
		if err := flag.set(true); err != nil {
			t.Fatal(err)
		}
		if got := run(); !strings.Contains(got, "Mining skipped ("+flag.reason+")") {
			t.Fatalf("unexpected output with %s enabled: %q", flag.reason, got)
		}
		if err := flag.set(false); err != nil {
			t.Fatal(err)
		}
	}
	events, err := store.ListEvidenceEvents("evolution", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Type != evidence.EventEvolutionSkipped || events[1].Type != evidence.EventEvolutionSkipped {
		t.Fatalf("expected two skip events: %+v", events)
	}
	if got := run(); !strings.Contains(got, "| Cluster | Support | Model | Mechanism |") ||
		!strings.Contains(got, "| 1 | model-a | timeout | job-1 |") {
		t.Fatalf("unexpected ranked table: %q", got)
	}
}
