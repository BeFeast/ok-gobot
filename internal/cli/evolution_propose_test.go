package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ok-gobot/internal/config"
	"ok-gobot/internal/evolution"
	"ok-gobot/internal/storage"
)

func TestEvolutionProposeCommand(t *testing.T) {
	workspace := t.TempDir()
	output := t.TempDir()
	cfg := &config.Config{
		StoragePath: filepath.Join(t.TempDir(), "propose.db") + cliTestDSNOptions,
		SoulPath:    workspace,
		Evolution:   config.EvolutionConfig{EvolutionDir: output},
	}
	t.Setenv("OKGOBOT_SOUL_PATH", "")
	run := func() string {
		t.Helper()
		var out bytes.Buffer
		cmd := newEvolutionCommand(cfg)
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"propose"})
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := run(); !strings.Contains(got, "No stored failure patterns") {
		t.Fatalf("unexpected output: %q", got)
	}
	store, err := storage.New(cfg.StoragePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	events, err := store.ListEvidenceEvents(storage.ProposalEvidenceSession, 10)
	if err != nil || len(events) != 0 {
		t.Fatalf("unexpected no-pattern evidence: %v, %v", events, err)
	}
	if _, err := os.Stat(filepath.Join(output, "candidates")); !os.IsNotExist(err) {
		t.Fatalf("no-pattern run created candidate artifacts: %v", err)
	}
	if err := store.CreateJob(storage.Job{JobID: "propose-job", Kind: "test", Status: "timed_out"}); err != nil {
		t.Fatal(err)
	}
	until := time.Now()
	patterns, err := evolution.MineWeaknesses(t.Context(), store, nil, until.Add(-time.Hour), until)
	if err != nil || len(patterns) != 1 {
		t.Fatalf("could not seed stored pattern: %v, %v", patterns, err)
	}

	base, err := os.ReadFile("../bootstrap/HARNESS.md")
	if err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(workspace, "HARNESS.md")
	if err := os.WriteFile(live, base, 0600); err != nil {
		t.Fatal(err)
	}
	candidate := strings.Replace(string(base), "Check the requested outcome", "Verify the final output and check the requested outcome", 1)
	payload, err := json.Marshal([]map[string]any{{
		"targeted_pattern_id": patterns[0].ClusterID, "edited_section": "Verification",
		"expected_effect": "Catch unusable output", "regression_risks": []string{}, "harness": candidate,
	}})
	if err != nil {
		t.Fatal(err)
	}
	var pauseDuringCompletion atomic.Bool
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if pauseDuringCompletion.Load() {
			if err := store.SetEvolutionPaused(true); err != nil {
				t.Errorf("pause evolution during completion: %v", err)
			}
		}
		var req map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req["tools"] != nil {
			t.Errorf("expected text-only completion request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{
			"message": map[string]string{"role": "assistant", "content": string(payload)},
		}}})
	}))
	defer server.Close()
	cfg.AI.Provider, cfg.AI.BaseURL = "openai", server.URL
	if err := store.SetEmergencyStopEnabled(true); err != nil {
		t.Fatal(err)
	}
	if got := run(); !strings.Contains(got, "Proposals skipped (estop)") || calls.Load() != 0 {
		t.Fatalf("estop should block completion, got %q and %d calls", got, calls.Load())
	}
	if err := store.SetEmergencyStopEnabled(false); err != nil {
		t.Fatal(err)
	}
	pauseDuringCompletion.Store(true)
	if got := run(); !strings.Contains(got, "Proposals skipped (paused)") || calls.Load() != 1 {
		t.Fatalf("pause should drop in-flight proposals, got %q and %d calls", got, calls.Load())
	}
	if _, err := os.Stat(filepath.Join(output, "candidates")); !os.IsNotExist(err) {
		t.Fatalf("paused run created candidate artifacts: %v", err)
	}
	events, err = store.ListEvidenceEvents(storage.ProposalEvidenceSession, 10)
	if err != nil || len(events) != 0 {
		t.Fatalf("unexpected frozen proposal evidence: %v, %v", events, err)
	}
	gateEvents, err := store.ListEvidenceEvents("evolution", 10)
	if err != nil || len(gateEvents) != 2 {
		t.Fatalf("expected evidence for both blocked stages: %v, %v", gateEvents, err)
	}
	pauseDuringCompletion.Store(false)
	if err := store.SetEvolutionPaused(false); err != nil {
		t.Fatal(err)
	}
	if got := run(); !strings.Contains(got, "Created 1 proposal") {
		t.Fatalf("unexpected output: %q", got)
	}
	after, err := os.ReadFile(live)
	if err != nil || sha256.Sum256(after) != sha256.Sum256(base) {
		t.Fatalf("live HARNESS.md changed: %v", err)
	}
	events, err = store.ListEvidenceEvents(storage.ProposalEvidenceSession, 10)
	if err != nil || len(events) != 1 || events[0].Type != "proposal_created" {
		t.Fatalf("unexpected evidence after propose: %v, %v", events, err)
	}
}
