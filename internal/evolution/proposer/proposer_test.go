package proposer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/evidence"
	"ok-gobot/internal/reliability"
	"ok-gobot/internal/storage"
)

type mockCompletion func(context.Context, []ai.Message) (string, error)

func (f mockCompletion) Complete(ctx context.Context, messages []ai.Message) (string, error) {
	return f(ctx, messages)
}

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	requireOK(t, err)
	return string(data)
}

func TestProposalsValidatePersistAndRememberOutcomes(t *testing.T) {
	ctx := t.Context()
	store, err := storage.New(filepath.Join(t.TempDir(), "evolution.db") + "?_synchronous=OFF")
	requireOK(t, err)
	t.Cleanup(func() { store.Close() })
	now := time.Now()
	pattern := storage.WeaknessPattern{
		ClusterID: strings.Repeat("b", 64), Support: 4, LastSeen: now, MinedAt: now,
		Signature: storage.WeaknessSignature{Cause: reliability.CategoryAgentFailure, Mechanism: "retry-loop"},
		Symptoms:  "Production retry behavior", EvidenceRefs: []int64{1},
	}
	requireOK(t, store.CommitWeaknessMining(ctx, evidence.Event{
		Type: evidence.EventWeaknessReport, SessionKey: "mining-test",
	}, []storage.WeaknessPattern{pattern}, nil))
	requireOK(t, store.CreateJob(storage.Job{JobID: "passed-job", Kind: "successful-workflow", Status: "succeeded"}))
	requireOK(t, store.RecordTaskMetric(storage.EvolutionMetric{Success: true, ToolCalls: []string{"passing-tool"}}))
	requireOK(t, store.RecordTaskMetric(storage.EvolutionMetric{Success: false, ToolCalls: []string{"failing-tool"}}))

	base := readFile(t, "../../bootstrap/HARNESS.md")
	workspace, output := t.TempDir(), t.TempDir()
	requireOK(t, os.WriteFile(filepath.Join(workspace, "HARNESS.md"), []byte(base), 0600))

	draft := func(section, doc, effect string) candidate {
		return candidate{pattern.ClusterID, section, effect, []string{"Extra verification latency"}, doc}
	}
	edit := func(doc, heading, line string) string {
		return strings.Replace(doc, "## "+heading+"\n\n", "## "+heading+"\n\n"+line+"\n", 1)
	}
	valid := draft("Verification", edit(base, "Verification", "Verify the exit status."), "Check task success")
	second := draft("Retry discipline", edit(base, "Retry discipline", "Record each retry cause."), "Explain each attempt")
	wrongSection := valid
	wrongSection.EditedSection = "Execution"
	twoSections := valid
	twoSections.Harness = edit(valid.Harness, "Retry discipline", "Stop after a repeated error.")
	undeclared := valid
	undeclared.Harness += "\n## Unknown\n\nSome guidance\n"
	unknownPattern := valid
	unknownPattern.TargetedPatternID = "unknown"

	run := func(width int, drafts ...candidate) (Result, string) {
		t.Helper()
		payload, err := json.Marshal(drafts)
		requireOK(t, err)
		var prompt string
		result, err := Run(ctx, store, Request{
			Workspace: workspace, OutputDir: output, Width: width,
			OpenClient: func() (Client, error) {
				return mockCompletion(func(_ context.Context, messages []ai.Message) (string, error) {
					prompt = messages[1].Content
					return string(payload), nil
				}), nil
			},
		})
		requireOK(t, err)
		return result, prompt
	}

	result, prompt := run(7, wrongSection, twoSections, undeclared, unknownPattern, valid, valid, second)
	if result.Count != 2 {
		t.Fatalf("expected 2 valid distinct proposals, got %+v", result)
	}
	for _, want := range []string{pattern.ClusterID, pattern.Symptoms, "passing-tool", "successful-workflow", "current_harness"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("proposal context missing %q", want)
		}
	}
	if strings.Contains(prompt, "failing-tool") {
		t.Error("failed task appeared in the passing-task summaries")
	}
	assertNoBenchmarkText(t, prompt)

	for i, expected := range []candidate{valid, second} {
		dir := filepath.Join(output, "candidates", result.CycleID, fmt.Sprint(i+1))
		entries, err := os.ReadDir(dir)
		requireOK(t, err)
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		if !reflect.DeepEqual(names, []string{"audit.json", "candidate.md", "diff.md"}) {
			t.Fatalf("unexpected candidate files: %v", names)
		}
		doc := readFile(t, filepath.Join(dir, "candidate.md"))
		requireOK(t, bootstrap.ValidateHarnessDoc(doc))
		if doc != expected.Harness {
			t.Error("candidate bytes differ from the validated model output")
		}
		diff := readFile(t, filepath.Join(dir, "diff.md"))
		if !strings.HasPrefix(diff, "--- a/HARNESS.md\n+++ b/HARNESS.md\n@@ ") {
			t.Errorf("invalid unified diff: %s", diff)
		}
		audit := readFile(t, filepath.Join(dir, "audit.json"))
		checkAudit(t, store, audit, diff, expected, result.CycleID, i+1)
	}
	events, err := store.ListEvidenceEvents(storage.ProposalEvidenceSession, 10)
	requireOK(t, err)
	if len(events) != 2 {
		t.Fatalf("expected two proposal events, got %+v", events)
	}
	for _, event := range events {
		if event.Type != evidence.EventProposalCreated || event.Payload["targeted_pattern_prefix"] != pattern.ClusterID[:12] {
			t.Errorf("unexpected evidence event: %+v", event)
		}
	}
	requireOK(t, store.SetProposalOutcome(ctx, result.CycleID, 1, storage.ProposalRejected))
	requireOK(t, store.SetProposalOutcome(ctx, result.CycleID, 2, storage.ProposalAccepted))

	repeated, prompt := run(1, valid, second)
	if repeated.Count != 0 || repeated.CycleID != "" {
		t.Fatalf("rejected diff or over-width proposal was re-emitted: %+v", repeated)
	}
	for _, want := range []string{`"outcome":"accepted"`, `"outcome":"rejected"`, valid.ExpectedEffect, second.ExpectedEffect} {
		if !strings.Contains(prompt, want) {
			t.Errorf("proposal context missing history %q", want)
		}
	}
	events, err = store.ListEvidenceEvents(storage.ProposalEvidenceSession, 10)
	requireOK(t, err)
	if len(events) != 2 {
		t.Fatalf("dropped proposals added evidence: %+v", events)
	}
	cycles, err := os.ReadDir(filepath.Join(output, "candidates"))
	requireOK(t, err)
	if len(cycles) != 1 {
		t.Fatalf("rejected diff left a cycle directory: %+v", cycles)
	}
}

func checkAudit(t *testing.T, store *storage.Store, text, diff string, expected candidate, cycleID string, ordinal int) {
	t.Helper()
	var fields map[string]json.RawMessage
	requireOK(t, json.Unmarshal([]byte(text), &fields))
	for _, key := range []string{"targeted_pattern_id", "edited_section", "expected_effect", "regression_risks", "diff_hash", "cycle_id", "ordinal"} {
		if _, ok := fields[key]; !ok {
			t.Errorf("missing audit field %q", key)
		}
	}
	if len(fields) != 7 {
		t.Errorf("unexpected audit keys: %s", text)
	}
	var audit storage.ProposalArtifactAudit
	requireOK(t, json.Unmarshal([]byte(text), &audit))
	patterns, err := store.ListWeaknessPatterns(t.Context())
	requireOK(t, err)
	if audit.CycleID != cycleID || audit.Ordinal != ordinal ||
		len(patterns) != 1 || audit.TargetedPatternID != patterns[0].ClusterID ||
		audit.EditedSection != expected.EditedSection || audit.ExpectedEffect != expected.ExpectedEffect ||
		!reflect.DeepEqual(audit.RegressionRisks, expected.RegressionRisks) ||
		audit.DiffHash != fmt.Sprintf("%x", sha256.Sum256([]byte(diff))) {
		t.Errorf("unexpected audit: %+v", audit)
	}
}

func assertNoBenchmarkText(t *testing.T, prompt string) {
	t.Helper()
	files, err := filepath.Glob("../../../benchmarks/*.md")
	requireOK(t, err)
	if len(files) == 0 {
		t.Fatal("missing benchmark fixtures")
	}
	for _, file := range files {
		for _, line := range strings.Split(readFile(t, file), "\n") {
			line = strings.TrimSpace(line)
			// Ignore shared punctuation and generic headings such as "## Checks".
			if len(line) >= 20 && strings.Contains(prompt, line) {
				t.Errorf("proposal context includes a benchmark line from %s: %q", file, line)
			}
		}
	}
}

func TestRunUsesDefaultHarnessWhenWorkspaceFileIsMissing(t *testing.T) {
	ctx := t.Context()
	store, err := storage.New(filepath.Join(t.TempDir(), "evolution.db") + "?_synchronous=OFF")
	requireOK(t, err)
	t.Cleanup(func() { store.Close() })
	now := time.Now()
	pattern := storage.WeaknessPattern{
		ClusterID: strings.Repeat("b", 64), Support: 4, LastSeen: now, MinedAt: now,
		Signature: storage.WeaknessSignature{Cause: reliability.CategoryAgentFailure, Mechanism: "retry-loop"},
		Symptoms:  "Production retry behavior", EvidenceRefs: []int64{1},
	}
	requireOK(t, store.CommitWeaknessMining(ctx, evidence.Event{
		Type: evidence.EventWeaknessReport, SessionKey: "mining-test",
	}, []storage.WeaknessPattern{pattern}, nil))

	base := bootstrap.DefaultHarness()
	draft := candidate{
		TargetedPatternID: pattern.ClusterID,
		EditedSection:     "Verification",
		ExpectedEffect:    "Check task success",
		RegressionRisks:   []string{},
		Harness: strings.Replace(base, "## Verification\n\n",
			"## Verification\n\nVerify the exit status.\n", 1),
	}
	payload, err := json.Marshal([]candidate{draft})
	requireOK(t, err)
	workspace, output := t.TempDir(), t.TempDir()
	result, err := Run(ctx, store, Request{
		Workspace: workspace, OutputDir: output,
		OpenClient: func() (Client, error) {
			return mockCompletion(func(_ context.Context, _ []ai.Message) (string, error) {
				return string(payload), nil
			}), nil
		},
	})
	requireOK(t, err)
	if result.Count != 1 {
		t.Fatalf("expected one proposal based on the embedded harness, got %+v", result)
	}
	doc := readFile(t, filepath.Join(output, "candidates", result.CycleID, "1", "candidate.md"))
	if doc != draft.Harness {
		t.Error("candidate differs from the edit of the embedded harness")
	}
	if _, err := os.Stat(filepath.Join(workspace, "HARNESS.md")); !os.IsNotExist(err) {
		t.Fatalf("expected the workspace harness to remain absent, got %v", err)
	}
}
