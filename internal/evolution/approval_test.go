package evolution

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ok-gobot/internal/evidence"
	"ok-gobot/internal/storage"
)

func testEngine(t *testing.T) (*Engine, *storage.Store) {
	t.Helper()
	store, err := storage.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return New(Config{Enabled: true, TasksPerCycle: 1, EvolutionDir: t.TempDir()}, store), store
}

func TestGate(t *testing.T) {
	if reason, err := Gate(true, nil); reason != "estop" || err == nil {
		t.Fatalf("missing gate state must fail closed: %q, %v", reason, err)
	}
	_, store := testEngine(t)
	for mask, want := range []string{"disabled", "", "disabled", "paused", "estop", "estop", "estop", "estop"} {
		if err := store.SetEmergencyStopEnabled(mask&4 != 0); err != nil {
			t.Fatal(err)
		}
		if err := store.SetEvolutionPaused(mask&2 != 0); err != nil {
			t.Fatal(err)
		}
		if got, err := Gate(mask&1 != 0, store); err != nil || got != want {
			t.Fatalf("mask %03b: got %q %v, want %q", mask, got, err, want)
		}
	}
}

func TestEvolutionFreeze(t *testing.T) {
	for _, reason := range []string{"estop", "paused"} {
		t.Run(reason, func(t *testing.T) {
			engine, store := testEngine(t)
			set := store.SetEmergencyStopEnabled
			if reason == "paused" {
				set = store.SetEvolutionPaused
			}
			if err := store.RecordTaskMetric(storage.EvolutionMetric{TaskID: "failed"}); err != nil {
				t.Fatal(err)
			}
			if err := set(true); err != nil {
				t.Fatal(err)
			}
			engine.maybeEvolve()
			if pending, err := store.PendingProposal(); err != nil || pending != nil {
				t.Fatalf("unexpected proposal: %+v %v", pending, err)
			}
			events, err := store.ListEvidenceEvents("evolution", 10)
			if err != nil || len(events) != 1 || events[0].Type != evidence.EventEvolutionSkipped || events[0].Payload["reason"] != reason {
				t.Fatalf("skip: %+v %v", events, err)
			}
			if err := set(false); err != nil {
				t.Fatal(err)
			}
			cards := make(chan ApprovalCard, 1)
			engine.SetApprovalSender(func(card ApprovalCard) error { cards <- card; return nil })
			engine.maybeEvolve()
			if pending, err := store.PendingProposal(); err != nil || pending != nil {
				t.Fatalf("analysis notes created a proposal: %+v %v", pending, err)
			}
			// Exercise approval with a candidate that has passed both splits.
			candidate := &CandidateMutation{Files: map[string]string{"candidate.md": "evaluated harness"}}
			result := compare(Rates{HeldIn: 0.5, HeldOut: 0.5}, Rates{HeldIn: 1, HeldOut: 0.5})
			if outcome, err := engine.promote(candidate, result); err != nil || outcome != "hold" {
				t.Fatalf("promotion: %s %v", outcome, err)
			}
			var card ApprovalCard
			select {
			case card = <-cards:
			case <-time.After(time.Second):
				t.Fatal("no proposal after thaw")
			}
			if err := set(true); err != nil {
				t.Fatal(err)
			}
			if err := engine.ResolveApproval(card.ID, true); err == nil {
				t.Fatal("applied while frozen")
			}
			if err := set(false); err != nil {
				t.Fatal(err)
			}
			if err := engine.ResolveApproval(card.ID, true); err != nil {
				t.Fatal(err)
			}
			if err := set(true); err != nil {
				t.Fatal(err)
			}
			engine.rollback(1)
			if version, err := store.GetLatestEvolutionVersion(); err != nil || version != nil {
				t.Fatalf("rollback blocked: %+v %v", version, err)
			}
		})
	}
}

func TestProposalDecisions(t *testing.T) {
	for _, decision := range []string{"approve", "reject", "timeout", "auto-reject"} {
		t.Run(decision, func(t *testing.T) {
			engine, store := testEngine(t)
			cards := make(chan ApprovalCard, 1)
			release := make(chan struct{})
			defer close(release)
			engine.SetApprovalSender(func(card ApprovalCard) error { cards <- card; <-release; return nil })
			candidate := &CandidateMutation{Patterns: []string{"verification"}, PromptDiff: "+ check", PromptDiffPercent: 0.01, Files: map[string]string{"nested/candidate.md": "check"}}
			if decision == "auto-reject" {
				candidate.PromptDiffPercent = 0.21
			}
			done := make(chan error, 1)
			go func() {
				result := compare(Rates{HeldIn: 0.5, HeldOut: 0.5}, Rates{HeldIn: 1, HeldOut: 0.5})
				outcome, err := engine.promote(candidate, result)
				if decision != "auto-reject" && outcome != "hold" {
					t.Errorf("expected hold, got %q", outcome)
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("promotion blocked on delivery")
			}
			pending, err := store.PendingProposal()
			if err != nil {
				t.Fatal(err)
			}
			if decision == "auto-reject" {
				if pending != nil || len(cards) != 0 {
					t.Fatal("oversized proposal sent")
				}
			} else {
				if pending == nil {
					t.Fatal("missing pending proposal")
				}
				select {
				case card := <-cards:
					if card.ID != pending.ID || !strings.Contains(card.Gate, "held_in +50.00 pp, held_out +0.00 pp") {
						t.Fatalf("card: %+v", card)
					}
				case <-time.After(time.Second):
					t.Fatal("no card")
				}
				engine = New(engine.cfg, store)
				if decision == "timeout" {
					if _, err := store.DB().Exec(`UPDATE proposal_decision SET created_at=?`, time.Now().Add(-25*time.Hour).UnixMilli()); err != nil {
						t.Fatal(err)
					}
					engine.maybeEvolve()
				} else if err := engine.ResolveApproval(pending.ID, decision == "approve"); err != nil {
					t.Fatal(err)
				}
				if err := engine.ResolveApproval(pending.ID, true); err == nil {
					t.Fatal("replayed callback")
				}
			}
			var status string
			if err := store.DB().QueryRow(`SELECT status FROM proposal_decision`).Scan(&status); err != nil {
				t.Fatal(err)
			}
			files, err := os.ReadDir(engine.cfg.EvolutionDir)
			if err != nil {
				t.Fatal(err)
			}
			if decision == "approve" {
				data, err := os.ReadFile(filepath.Join(engine.cfg.EvolutionDir, "v1", "nested", "candidate.md"))
				if status != "approved" || err != nil || string(data) != "check" {
					t.Fatalf("approval: %s %s %v", status, data, err)
				}
			} else if status != "rejected" || len(files) != 0 {
				t.Fatalf("%s: %v", status, files)
			}
			events, err := store.ListEvidenceEvents("evolution", 10)
			if err != nil || len(events) != 1 || events[0].Type != evidence.EventProposalDecision || events[0].Payload["decision"] != decision {
				t.Fatalf("decision: %+v %v", events, err)
			}
			markdown := evidence.RenderMarkdown(events, evidence.RenderOptions{})
			for _, field := range []string{"Proposal decision", decision, " - ", events[0].Payload["source"].(string), events[0].Payload["timestamp"].(string)} {
				if field == "" || !strings.Contains(markdown, field) {
					t.Fatalf("missing %q in %s", field, markdown)
				}
			}
		})
	}
}

func TestApprovalRequiresNonRegressionGate(t *testing.T) {
	engine, store := testEngine(t)
	id, err := store.CreateProposal(`{"Files":{"candidate.md":"heuristically scored notes"}}`, 0.9, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.ResolveApproval(id, true); err == nil || !strings.Contains(err.Error(), "non-regression gate") {
		t.Fatalf("legacy approval: %v", err)
	}
	if proposal, err := store.PendingProposal(); err != nil || proposal != nil {
		t.Fatalf("legacy proposal still pending: %+v %v", proposal, err)
	}
	if version, err := store.GetLatestEvolutionVersion(); err != nil || version != nil {
		t.Fatalf("legacy proposal was applied: %+v %v", version, err)
	}
	events, err := store.ListEvidenceEvents("evolution", 10)
	if err != nil || len(events) != 1 || events[0].Payload["decision"] != "gate-required" {
		t.Fatalf("legacy decision evidence: %+v %v", events, err)
	}
}
