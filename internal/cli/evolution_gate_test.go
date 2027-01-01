package cli

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"ok-gobot/internal/config"
	"ok-gobot/internal/evidence"
	"ok-gobot/internal/evolution"
	"ok-gobot/internal/storage"
)

const gateDoc = "## Execution\n%s\n## Output discipline\nAnswer.\n## Verification\nCheck.\n## Failure recovery\nRecover.\n## Retry discipline\nRetry."

func gateWrite(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestEvolutionGateHonorsFreeze(t *testing.T) {
	for _, reason := range []string{"estop", "paused"} {
		t.Run(reason, func(t *testing.T) {
			cfg, dir := gateFixture(t)
			store, err := storage.New(cfg.StoragePath)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			set := store.SetEmergencyStopEnabled
			if reason == "paused" {
				set = store.SetEvolutionPaused
			}
			if err := set(true); err != nil {
				t.Fatal(err)
			}
			gateWrite(t, dir, "gate-report.json", `{"decision":"accept"}`)
			if err := executeGate(cfg, dir); err == nil || !strings.Contains(err.Error(), "gate skipped ("+reason+")") {
				t.Fatalf("error: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "gate-report.json")); !os.IsNotExist(err) {
				t.Fatal("stale acceptance")
			}
			events, err := store.ListEvidenceEvents("evolution", 10)
			if err != nil || len(events) != 1 || events[0].Type != evidence.EventEvolutionSkipped ||
				events[0].Payload["stage"] != "gate" || events[0].Payload["reason"] != reason {
				t.Fatalf("skip evidence: %+v %v", events, err)
			}
		})
	}
}

func gateFixture(t *testing.T) (*config.Config, string) {
	t.Helper()
	t.Setenv("OKGOBOT_SOUL_PATH", "")
	cfg := &config.Config{StoragePath: filepath.Join(t.TempDir(), "gate.db") + cliTestDSNOptions, SoulPath: t.TempDir()}
	cfg.Evolution.GateAttempts = 2
	dir := t.TempDir()
	cfg.Evolution.BenchmarksDir = dir
	gateWrite(t, dir, "splits.yaml", "held_in: [in.md]\nheld_out: [out.md]\n")
	for _, task := range []string{"in", "out"} {
		gateWrite(t, dir, task+".md", "# "+task+"\n## Description\nsolve-"+task+"\n## Checks\n- output-contains: PASS\n- output-regex: '^PASS [0-9]+$'\n")
	}
	candidate := t.TempDir()
	gateWrite(t, cfg.SoulPath, "HARNESS.md", fmt.Sprintf(gateDoc, "ACTIVE_MARKER"))
	gateWrite(t, candidate, "candidate.md", fmt.Sprintf(gateDoc, "PROPOSAL_MARKER"))
	cfg.AI.Provider = "scripted"
	cfg.AI.BaseURL = "http://invalid.invalid"
	return cfg, candidate
}

func executeGate(cfg *config.Config, dir string, flags ...string) error {
	cmd := NewRootCommand(cfg, nil)
	cmd.SetArgs(append([]string{"evolution", "gate", "--candidate", dir}, flags...))
	cmd.SetOut(io.Discard)
	return cmd.Execute()
}

func TestEvolutionGateCLI(t *testing.T) {
	for _, tc := range []struct {
		decision                 string
		in, out, nextIn, nextOut int
	}{
		{"accept", 1, 0, 1, 1},
		{"regressed_held_in", 1, 0, 0, 0},
		{"no_improvement", 1, 0, 1, 0},
		{"regressed_held_out", 0, 1, 1, 0},
	} {
		t.Run(tc.decision, func(t *testing.T) {
			cfg, dir := gateFixture(t)
			var active, proposal atomic.Int32
			// The first attempt satisfies only one check. The second follows the script.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Messages []struct{ Role, Content string }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) < 2 {
					t.Errorf("request: %v", err)
					http.Error(w, "bad request", 400)
					return
				}
				prompt := req.Messages[0].Content
				question := req.Messages[len(req.Messages)-1].Content
				in, out, count := tc.in, tc.out, &active
				if strings.Contains(prompt, "PROPOSAL_MARKER") {
					in, out, count = tc.nextIn, tc.nextOut, &proposal
				} else if !strings.Contains(prompt, "ACTIVE_MARKER") {
					t.Error("missing harness")
				}
				if question != "solve-in" && question != "solve-out" {
					t.Errorf("unexpected task %q", question)
				}
				answer := "PASS partial"
				if count.Add(1)%2 == 0 && ((question == "solve-in" && in == 1) || (question == "solve-out" && out == 1)) {
					answer = "PASS 42"
				}
				fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, answer)
			}))
			defer server.Close()
			cfg.AI.BaseURL = server.URL
			for run := 1; run <= 2; run++ {
				var flags []string
				if run == 2 {
					flags = []string{"--fail-on-reject"}
				}
				err := executeGate(cfg, dir, flags...)
				if (err == nil) != (tc.decision == "accept") || err != nil && !strings.Contains(err.Error(), tc.decision) {
					t.Fatalf("exit error: %v", err)
				}
				if active.Load() != 4 || proposal.Load() != int32(4*run) {
					t.Fatalf("run %d calls: %d/%d", run, active.Load(), proposal.Load())
				}
			}
			data, err := os.ReadFile(filepath.Join(dir, "gate-report.json"))
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			candidate := fmt.Sprintf(gateDoc, "PROPOSAL_MARKER")
			want := map[string]any{"candidate_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(candidate))),
				"decision": tc.decision, "delta_held_in": float64(tc.nextIn - tc.in), "delta_held_out": float64(tc.nextOut - tc.out),
				"baseline":  map[string]any{"held_in": float64(tc.in), "held_out": float64(tc.out)},
				"candidate": map[string]any{"held_in": float64(tc.nextIn), "held_out": float64(tc.nextOut)}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("report: %s want %v", data, want)
			}
			md, err := os.ReadFile(filepath.Join(dir, "gate-report.md"))
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range []string{tc.decision, "in.md", "out.md", "attempt_1:failed", "attempt_2:passed", "held_in", "held_out", "Δ (pp)", fmt.Sprintf("%+.2f", 100*float64(tc.nextOut-tc.out))} {
				if !strings.Contains(string(md), part) {
					t.Errorf("missing %q in %s", part, md)
				}
			}
			store, err := storage.New(cfg.StoragePath)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			events, err := store.ListEvidenceEvents("evolution:gate", 10)
			if err != nil || len(events) != 2 {
				t.Fatalf("events: %v %v", events, err)
			}
			wantPayload := evidence.SanitizeEvent(evidence.Event{Payload: want}).Payload
			for _, event := range events {
				if event.Type != "gate_result" || event.Status != tc.decision {
					t.Errorf("event: %+v", event)
				}
				for key, value := range wantPayload {
					if !reflect.DeepEqual(event.Payload[key], value) {
						t.Errorf("event %s: %v want %v", key, event.Payload[key], value)
					}
				}
			}
			if tc.decision == evolution.Accept {
				gateWrite(t, dir, "audit.json", "{}")
				cfg.Evolution.Enabled = true
				cfg.Evolution.EvolutionDir = t.TempDir()
				engine := evolution.NewConfigured(cfg, store)
				engine.SetApprovalSender(func(evolution.ApprovalCard) error { return nil })
				gateWrite(t, dir, "candidate.md", fmt.Sprintf(gateDoc, "REPLACEMENT_MARKER"))
				if err := engine.ProposeHarness(dir); err == nil || !strings.Contains(err.Error(), "candidate_sha256 does not match") {
					t.Fatalf("swapped candidate: %v", err)
				}
				if pending, err := store.PendingProposal(); err != nil || pending != nil {
					t.Fatalf("swapped candidate created a pending proposal: %+v, %v", pending, err)
				}
				gateWrite(t, dir, "candidate.md", candidate)
				if err := engine.ProposeHarness(dir); err != nil {
					t.Fatal(err)
				}
				pending, err := store.PendingProposal()
				if err != nil || pending == nil {
					t.Fatalf("pending proposal: %+v, %v", pending, err)
				}
				if err := engine.ResolveApproval(pending.ID, true); err != nil {
					t.Fatal(err)
				}
				active, err := os.ReadFile(filepath.Join(cfg.SoulPath, "HARNESS.md"))
				if err != nil || string(active) != candidate {
					t.Fatalf("applied harness: %q, %v", active, err)
				}
				if _, err := engine.Rollback(0); err != nil {
					t.Fatal(err)
				}
				active, err = os.ReadFile(filepath.Join(cfg.SoulPath, "HARNESS.md"))
				if err != nil || string(active) != fmt.Sprintf(gateDoc, "ACTIVE_MARKER") {
					t.Fatalf("rolled back harness: %q, %v", active, err)
				}
			}
		})
	}
}

func TestEvolutionGateFailsClosed(t *testing.T) {
	for _, tc := range []struct{ name, manifest, want string }{
		{"missing directory", "", "missing-benchmarks"},
		{"missing manifest", "", "splits.yaml"},
		{"empty held_out", "held_in: [in.md, out.md]\nheld_out: []", "held_out: empty split"},
		{"invalid manifest", "held_in: [", "splits.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, dir := gateFixture(t)
			benchmarks := cfg.Evolution.BenchmarksDir
			switch tc.name {
			case "missing directory":
				cfg.Evolution.BenchmarksDir = filepath.Join(benchmarks, "missing-benchmarks")
			case "missing manifest":
				if err := os.Remove(filepath.Join(benchmarks, "splits.yaml")); err != nil {
					t.Fatal(err)
				}
			default:
				gateWrite(t, benchmarks, "splits.yaml", tc.manifest)
			}
			gateWrite(t, dir, "gate-report.json", `{"decision":"accept"}`)
			if err := executeGate(cfg, dir); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "gate-report.json")); !os.IsNotExist(err) {
				t.Fatal("stale acceptance")
			}
		})
	}
}
