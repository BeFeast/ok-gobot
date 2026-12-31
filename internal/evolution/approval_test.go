package evolution

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/evidence"
	"ok-gobot/internal/storage"
)

func testEngine(t *testing.T) (*Engine, *storage.Store) {
	t.Helper()
	store, err := storage.New(filepath.Join(t.TempDir(), "state.db") + "?_synchronous=OFF")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return New(Config{Enabled: true, TasksPerCycle: 1, SoulPath: t.TempDir(), EvolutionDir: t.TempDir()}, store), store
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
			stageHarness(t, engine, "extra")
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
			suffix := "\nCheck the result.\n"
			if decision == "auto-reject" {
				suffix = strings.Repeat("change ", len(bootstrap.DefaultHarness()))
			}
			dir := stageHarness(t, engine, suffix)
			done := make(chan error, 1)
			go func() { done <- engine.ProposeHarness(dir) }()
			select {
			case err := <-done:
				if decision == "auto-reject" {
					if err == nil || !strings.Contains(err.Error(), "auto-reject") {
						t.Fatalf("oversized proposal: %v", err)
					}
				} else if err != nil {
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
					if card.ID != pending.ID || !strings.Contains(card.Gate, "held_in +10.00 pp, held_out +0.00 pp") {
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
					if err := os.Remove(filepath.Join(dir, "gate-report.json")); err != nil {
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
			wantEvents := 1
			live := filepath.Join(engine.cfg.SoulPath, harness)
			if decision == "approve" {
				if status != "approved" {
					t.Fatalf("approval status: %s", status)
				}
				checkFile(t, live, bootstrap.DefaultHarness()+suffix)
				wantEvents++
			} else if _, err := os.Stat(live); status != "rejected" || !os.IsNotExist(err) {
				t.Fatalf("status %s, workspace override stat: %v", status, err)
			}
			events, err := store.ListEvidenceEvents("evolution", 10)
			if err != nil || len(events) != wantEvents || events[0].Type != evidence.EventProposalDecision || events[0].Payload["decision"] != decision {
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
