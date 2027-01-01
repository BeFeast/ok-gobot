package evolution

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/evidence"
)

const acceptedReport = `{"decision":"accept","delta_held_in":0.1,"delta_held_out":0,"baseline":{"held_in":0.7,"held_out":0.8},"candidate":{"held_in":0.8,"held_out":0.8}}`

func reportWithCandidate(report string, candidate []byte) string {
	return strings.TrimSuffix(report, "}") + `,"candidate_sha256":"` + digest(candidate) + `"}`
}

func stageHarness(t *testing.T, e *Engine, suffix string) string {
	t.Helper()
	dir := filepath.Join(e.cfg.EvolutionDir, "candidate")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	candidate := bootstrap.DefaultHarness() + suffix
	for name, content := range map[string]string{"candidate.md": candidate, "audit.json": "{}", "gate-report.json": reportWithCandidate(acceptedReport, []byte(candidate))} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func requestHarness(t *testing.T, e *Engine, suffix string) int64 {
	t.Helper()
	cards := make(chan ApprovalCard, 1)
	e.SetApprovalSender(func(c ApprovalCard) error { cards <- c; return nil })
	if err := e.ProposeHarness(stageHarness(t, e, suffix)); err != nil {
		t.Fatal(err)
	}
	return (<-cards).ID
}

func checkFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("unexpected content at %s: %v", path, err)
	}
}

func TestHarnessApplyRollback(t *testing.T) {
	e, s := testEngine(t)
	live := filepath.Join(e.cfg.SoulPath, harness)
	base := bootstrap.DefaultHarness()
	original := base + "\r\ninitial\r\n"
	mustMine(t, os.WriteFile(live, []byte(original), 0600))
	for _, suffix := range []string{"first", "second"} {
		id := requestHarness(t, e, suffix)
		mustMine(t, e.ResolveApproval(id, true))
		checkFile(t, live, base+suffix)
	}
	dir := filepath.Join(e.cfg.EvolutionDir, "v2")
	checkFile(t, filepath.Join(dir, harness), base+"first")
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	mustMine(t, err)
	var m manifest
	mustMine(t, json.Unmarshal(raw, &m))
	if m.Parent != 1 || m.Files[harness] != digest([]byte(base+"first")) || m.Audit != "audit.json" || !strings.Contains(string(m.Report), "accept") {
		t.Fatal(string(raw))
	}
	active, err := s.GetLatestEvolutionVersion()
	if err != nil || active == nil || active.Version != 2 || active.ConfigHash != digest([]byte(base+"second")) {
		t.Fatalf("active: %+v %v", active, err)
	}
	mustMine(t, s.SetEmergencyStopEnabled(true))
	e.cfg.Enabled = false
	for i, want := range []string{base + "first", original} {
		parent, err := e.Rollback(0)
		if err != nil || parent != 1-i {
			t.Fatalf("parent=%d %v", parent, err)
		}
		checkFile(t, live, want)
	}
	events, err := s.ListEvidenceEvents("evolution", 20)
	if err != nil || len(events) != 6 || events[0].Payload["decision"] != "approve" || events[1].Type != evidence.EventEvolutionApply || events[3].Type != "apply" || events[4].Type != "rollback" || events[5].Type != "rollback" {
		t.Fatalf("%+v %v", events, err)
	}
}

func TestHarnessApprovalRetriesAfterSnapshotWriteFailure(t *testing.T) {
	e, s := testEngine(t)
	live := filepath.Join(e.cfg.SoulPath, harness)
	base := bootstrap.DefaultHarness()
	mustMine(t, os.WriteFile(live, []byte(base), 0600))
	id := requestHarness(t, e, "next")

	e.writeSnapshotFile = func(path string, data []byte, mode os.FileMode) error {
		if filepath.Base(path) == "manifest.json" {
			return &os.PathError{Op: "write", Path: path, Err: syscall.ENOSPC}
		}
		return os.WriteFile(path, data, mode)
	}
	if err := e.ResolveApproval(id, true); !errors.Is(err, syscall.ENOSPC) || !strings.Contains(err.Error(), "incomplete snapshot") {
		t.Fatalf("expected snapshot write failure, got %v", err)
	}
	pending, err := s.PendingProposal()
	if err != nil || pending == nil || pending.ID != id {
		t.Fatalf("pending proposal: %+v %v", pending, err)
	}
	checkFile(t, live, base)
	if version, err := s.GetLatestEvolutionVersion(); err != nil || version != nil {
		t.Fatalf("version after snapshot failure: %+v %v", version, err)
	}

	e.writeSnapshotFile = os.WriteFile
	mustMine(t, e.ResolveApproval(id, true))
	checkFile(t, live, base+"next")
	if pending, err := s.PendingProposal(); err != nil || pending != nil {
		t.Fatalf("pending proposal after retry: %+v %v", pending, err)
	}
}

func TestHarnessRejectsInconsistentSplitReport(t *testing.T) {
	for _, tc := range []struct{ name, report, want string }{
		{"regression", strings.Replace(acceptedReport, `"candidate":{"held_in":0.8`, `"candidate":{"held_in":0.6`, 1), "split rates imply regressed_held_in"},
		{"wrong delta", strings.Replace(acceptedReport, `"delta_held_in":0.1`, `"delta_held_in":0.2`, 1), "split deltas disagree"},
		{"null rate", strings.Replace(acceptedReport, `"candidate":{"held_in":0.8`, `"candidate":{"held_in":null`, 1), "missing or invalid pass rate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, store := testEngine(t)
			dir := stageHarness(t, e, "\nCheck the result.\n")
			mustMine(t, os.WriteFile(filepath.Join(dir, "gate-report.json"), []byte(reportWithCandidate(tc.report, []byte(bootstrap.DefaultHarness()+"\nCheck the result.\n"))), 0600))
			if err := e.ProposeHarness(dir); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("proposal: %v", err)
			}
			if pending, err := store.PendingProposal(); err != nil || pending != nil {
				t.Fatalf("invalid report created a pending proposal: %+v %v", pending, err)
			}
		})
	}
}

func TestHarnessRefusal(t *testing.T) {
	for _, reason := range []string{"missing", "regressed_held_in", "regressed_held_out", "no_improvement", "changed", "reject", "estop", "paused", "disabled", "db"} {
		t.Run(reason, func(t *testing.T) {
			e, s := testEngine(t)
			live := filepath.Join(e.cfg.SoulPath, harness)
			base := bootstrap.DefaultHarness()
			mustMine(t, os.WriteFile(live, []byte(base), 0600))
			id := requestHarness(t, e, "new")
			dir := filepath.Join(e.cfg.EvolutionDir, "candidate")
			report := filepath.Join(dir, "gate-report.json")
			switch reason {
			case "missing":
				mustMine(t, os.Remove(report))
			case "changed":
				mustMine(t, os.WriteFile(filepath.Join(dir, "candidate.md"), []byte(base+"other"), 0600))
			case "estop":
				mustMine(t, s.SetEmergencyStopEnabled(true))
			case "paused":
				mustMine(t, s.SetEvolutionPaused(true))
			case "disabled":
				e.cfg.Enabled = false
			case "reject":
				mustMine(t, e.ResolveApproval(id, false))
			case "db":
				_, err := s.DB().Exec(`CREATE TRIGGER fail_apply BEFORE INSERT ON evidence_events WHEN NEW.event_type='apply' BEGIN SELECT RAISE(ABORT,'fail'); END`)
				mustMine(t, err)
			default:
				mustMine(t, os.WriteFile(report, []byte(reportWithCandidate(strings.Replace(acceptedReport, "accept", reason, 1), []byte(base+"new"))), 0600))
			}
			err := e.ResolveApproval(id, true)
			if err == nil {
				t.Fatal("unexpected approval")
			}
			if reason == "estop" || reason == "paused" || reason == "disabled" {
				var refusal *Refusal
				if !errors.As(err, &refusal) || refusal.Reason != reason {
					t.Fatalf("refusal: %v", err)
				}
			}
			snapshot := filepath.Join(e.cfg.EvolutionDir, "v1")
			if reason == "db" {
				if !strings.Contains(err.Error(), snapshot) {
					t.Fatal(err)
				}
				checkFile(t, filepath.Join(snapshot, harness), base)
			} else if _, err := os.Stat(snapshot); !os.IsNotExist(err) {
				t.Fatal("unexpected snapshot")
			}
			checkFile(t, live, base)
			if v, err := s.GetLatestEvolutionVersion(); err != nil || v != nil {
				t.Fatalf("%+v %v", v, err)
			}
		})
	}
}

func TestHarnessSnapshotIntegrity(t *testing.T) {
	for _, file := range []string{harness, "manifest.json"} {
		t.Run(file, func(t *testing.T) {
			e, s := testEngine(t)
			mustMine(t, e.ResolveApproval(requestHarness(t, e, "next"), true))
			mustMine(t, os.WriteFile(filepath.Join(e.cfg.EvolutionDir, "v1", file), []byte("tampered"), 0600))
			if _, err := e.Rollback(1); err == nil || !strings.Contains(err.Error(), "integrity") {
				t.Fatalf("%v", err)
			}
			checkFile(t, filepath.Join(e.cfg.SoulPath, harness), bootstrap.DefaultHarness()+"next")
			if v, err := s.GetLatestEvolutionVersion(); err != nil || v == nil || v.Version != 1 {
				t.Fatalf("%+v %v", v, err)
			}
		})
	}
}

func TestHarnessStopDuringApproval(t *testing.T) {
	e, s := testEngine(t)
	id := requestHarness(t, e, "next")
	// Simulate an estop arriving after the initial gate and before publication.
	mustMine(t, s.SetEmergencyStopEnabled(false))
	_, err := s.DB().Exec(`CREATE TRIGGER freeze_after_approval AFTER UPDATE ON proposal_decision
 WHEN NEW.decision='approve' BEGIN UPDATE app_state SET value='1' WHERE key='estop_enabled'; END`)
	mustMine(t, err)
	err = e.ResolveApproval(id, true)
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Reason != "estop" {
		t.Fatalf("expected late stop, got %v", err)
	}
	if _, err = os.Stat(filepath.Join(e.cfg.SoulPath, harness)); !os.IsNotExist(err) {
		t.Fatalf("live override: %v", err)
	}
	if v, err := s.GetLatestEvolutionVersion(); err != nil || v != nil {
		t.Fatalf("version: %+v %v", v, err)
	}
	if pending, err := s.PendingProposal(); err != nil || pending == nil || pending.ID != id {
		t.Fatalf("pending proposal after late stop: %+v %v", pending, err)
	}
}

func TestReadHarnessProposalRejectsInvalidCandidateDigest(t *testing.T) {
	for _, tc := range []struct{ name, digestField, want string }{
		{"missing", "", "missing candidate_sha256"},
		{"empty", `,"candidate_sha256":""`, "missing candidate_sha256"},
		{"null", `,"candidate_sha256":null`, "missing candidate_sha256"},
		{"mismatch", `,"candidate_sha256":"` + digest([]byte("other candidate")) + `"`, "candidate_sha256 does not match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := testEngine(t)
			dir := stageHarness(t, e, "\nCheck the result.\n")
			report := strings.TrimSuffix(acceptedReport, "}") + tc.digestField + "}"
			mustMine(t, os.WriteFile(filepath.Join(dir, "gate-report.json"), []byte(report), 0600))
			if _, _, err := readHarnessProposal(dir); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("proposal: %v", err)
			}
		})
	}
}
