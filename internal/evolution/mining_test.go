package evolution

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/evidence"
	"ok-gobot/internal/evolution/proposer"
	"ok-gobot/internal/reliability"
	"ok-gobot/internal/storage"
)

func miningStore(t *testing.T) *storage.Store {
	t.Helper()
	s, err := storage.New(filepath.Join(t.TempDir(), "mining.db") + "?_synchronous=OFF")
	mustMine(t, err)
	t.Cleanup(func() { s.Close() })
	return s
}

func mustMine(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestMineWeaknessesClustersAndEvidence(t *testing.T) {
	ctx := t.Context()
	store := miningStore(t)
	for _, job := range []storage.Job{
		{JobID: "timeout-a", Status: "timed_out", ModelTier: "model-a"},
		{JobID: "timeout-b", Status: "timed_out", ModelTier: "model-a"},
		{JobID: "timeout-c", Status: "timed_out", ModelTier: "model-b"},
		{JobID: "budget", Status: "budget_exceeded", ModelTier: "model-a"},
		{JobID: "preflight", Status: "preflight_failed"},
		{JobID: "ci", Status: "failed"},
		{JobID: "repeat", Status: "failed"},
		{JobID: "retry", Status: "failed"},
		{JobID: "progress", Status: "failed"},
		{JobID: "alternating-tools", Status: "failed"},
		{JobID: "passing", Status: "succeeded"},
	} {
		job.Kind = "test"
		mustMine(t, store.CreateJob(job))
	}
	// The corresponding task observation and job must count as one failure.
	mustMine(t, store.RecordTaskMetric(storage.EvolutionMetric{TaskID: "timeout-a"}))
	mustMine(t, store.AddEvidenceEvent(evidence.Event{JobID: "timeout-a", Type: evidence.EventFinalDecision, Status: "timed_out"}))
	mustMine(t, store.AddJobEvent(storage.JobEvent{JobID: "preflight", EventType: "preflight_failed"}))
	mustMine(t, store.AddEvidenceEvent(evidence.Event{
		JobID: "ci", Type: evidence.EventCheckRollup, Payload: map[string]any{"failed": 1},
	}))
	for _, status := range []string{"running", "running"} {
		mustMine(t, store.AddEvidenceEvent(evidence.Event{JobID: "retry", Type: evidence.EventRetryDecision, Status: status}))
	}
	for _, status := range []string{"running", "passed"} {
		mustMine(t, store.AddEvidenceEvent(evidence.Event{JobID: "progress", Type: evidence.EventRetryDecision, Status: status}))
	}
	for _, call := range []storage.ToolInvocation{
		{JobID: "repeat", ToolName: "read_file", Status: "error"},
		{JobID: "repeat", ToolName: "read_file", Status: "error"},
		{JobID: "repeat", ToolName: "read_file", Status: "error"},
		{JobID: "alternating-tools", ToolName: "read_file", Status: "error"},
		{JobID: "alternating-tools", ToolName: "find_file", Status: "error"},
		{JobID: "alternating-tools", ToolName: "read_file", Status: "error"},
		{JobID: "alternating-tools", ToolName: "read_file", Status: "ok"},
		{JobID: "alternating-tools", ToolName: "read_file", Status: "error"},
	} {
		mustMine(t, store.AppendToolInvocation(call, "{}"))
	}

	to := time.Now().UTC().Truncate(time.Second)
	from := to.Add(-time.Hour)
	first, err := MineWeaknesses(ctx, store, nil, from, to)
	mustMine(t, err)
	second, err := MineWeaknesses(ctx, store, nil, from, to)
	mustMine(t, err)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("repeated mining changed clusters: %+v vs %+v", first, second)
	}
	persisted, err := store.ListWeaknessPatterns(ctx)
	mustMine(t, err)
	if !reflect.DeepEqual(first, persisted) || len(first) != 8 {
		t.Fatalf("expected eight persisted clusters in result order, got %+v", persisted)
	}
	byJob := make(map[string]storage.WeaknessPattern)
	for _, p := range persisted {
		if !reliability.ValidFailureCategory(p.Signature.Cause) || len(p.EvidenceRefs) == 0 {
			t.Fatalf("invalid persisted pattern: %+v", p)
		}
		for _, key := range p.Representatives {
			byJob[key.JobID] = p
		}
		for _, id := range p.EvidenceRefs {
			event, err := store.GetEvidenceEvent(ctx, id)
			mustMine(t, err)
			if event == nil || event.JobID == "" {
				t.Fatalf("evidence %d did not resolve to a source job: %+v", id, event)
			}
		}
	}
	for _, want := range []struct {
		job, mechanism string
		cause          reliability.FailureCategory
	}{
		{"timeout-a", "timeout", reliability.CategoryAgentFailure},
		{"timeout-c", "timeout", reliability.CategoryAgentFailure},
		{"budget", "budget_exhausted", reliability.CategoryPolicyGatedSkip},
		{"preflight", "preflight_failed", reliability.CategoryEnvironmentFailure},
		{"ci", "check-rollup-failure", reliability.CategoryCIFailure},
		{"repeat", "repeated-tool-failure", reliability.CategoryNone},
		{"retry", "retry-loop", reliability.CategoryNone},
		{"progress", "unclassified", reliability.CategoryNone},
		{"alternating-tools", "unclassified", reliability.CategoryNone},
	} {
		p := byJob[want.job]
		if p.Signature.Cause != want.cause || p.Signature.Mechanism != want.mechanism {
			t.Errorf("%s: got %+v, want %s / %s", want.job, p.Signature, want.cause, want.mechanism)
		}
	}
	if a, b, c := byJob["timeout-a"], byJob["timeout-b"], byJob["timeout-c"]; a.Support != 2 || a.ClusterID != b.ClusterID || a.ClusterID == c.ClusterID {
		t.Fatalf("unexpected timeout clusters: %+v %+v %+v", a, b, c)
	}
	reports, err := store.ListEvidenceEvents(MiningEvidenceSession, 10)
	mustMine(t, err)
	if len(reports) != 2 || reports[0].Type != evidence.EventWeaknessReport ||
		reports[0].Payload["records_scanned"] != float64(10) {
		t.Fatalf("expected one report per mining run: %+v", reports)
	}
	if timeline := evidence.RenderMarkdown(reports, evidence.RenderOptions{}); !strings.Contains(timeline, "Weakness report [completed]: 10 failed runs scanned, 8 clusters") {
		t.Fatalf("report missing from timeline: %s", timeline)
	}
}

type miningCompletion func(context.Context, []ai.Message) (string, error)

func (c miningCompletion) Complete(ctx context.Context, messages []ai.Message) (string, error) {
	return c(ctx, messages)
}

func TestMineWeaknessesRefinementRedactionAndAtomicity(t *testing.T) {
	store := miningStore(t)
	const planted = "test-only-sensitive-value"
	const session = "dm:42"
	mustMine(t, store.CreateJob(storage.Job{
		JobID: "old-job", Kind: "test", Status: "failed", Error: "password=" + planted,
	}))
	mustMine(t, store.AddJobEvent(storage.JobEvent{
		JobID: "old-job", EventType: "failed", Message: "api_key=" + planted, Payload: `{"secret":"` + planted + `"}`,
	}))
	mustMine(t, store.RecordTaskMetric(storage.EvolutionMetric{TaskID: "turn", SessionKey: session}))
	mustMine(t, store.AddEvidenceEvent(evidence.Event{
		SessionKey: session, Type: evidence.EventBackendModel, Summary: "TOKEN=" + planted,
		Payload: map[string]any{"run_id": "turn", "model": "model-c", "backend": "backend-a", "secret": planted},
	}))
	mustMine(t, store.AddEvidenceEvent(evidence.Event{
		SessionKey: session, Type: evidence.EventFinalDecision, Status: "timed_out",
		Payload: map[string]any{"run_id": "other-turn"},
	}))
	mustMine(t, store.AppendToolInvocation(storage.ToolInvocation{
		SessionKey: session, RunID: "turn", ToolName: "read_file", Status: "error", ErrorText: `upstream rejected {"token":"` + planted + `"}`,
	}, "password="+planted))

	ctx := t.Context()
	until := time.Now()
	calls := 0
	output := `[{"cause":"review_failure","mechanism":"review-rejected"},{"cause":"bogus","mechanism":"bad"}]`
	client := miningCompletion(func(_ context.Context, messages []ai.Message) (string, error) {
		calls++
		data := messages[1].Content
		if strings.Contains(data, planted) || strings.Contains(data, "other-turn") || strings.Contains(data, "timed_out") {
			t.Fatalf("unexpected data in refinement digest: %s", data)
		}
		for _, want := range []string{"model-c", "backend-a", "job_events", "read_file", "final_error"} {
			if !strings.Contains(data, want) {
				t.Errorf("refinement digest is missing %q: %s", want, data)
			}
		}
		return output, nil
	})
	_, err := MineWeaknesses(ctx, store, client, until.Add(-time.Hour), until)
	if err == nil || calls != 1 {
		t.Fatalf("malformed refinement did not fail after exactly one completion: calls=%d err=%v", calls, err)
	}
	rows, err := store.ListWeaknessPatterns(ctx)
	mustMine(t, err)
	reports, err := store.ListEvidenceEvents(MiningEvidenceSession, 10)
	mustMine(t, err)
	if len(rows) != 0 || len(reports) != 0 {
		t.Fatalf("malformed refinement wrote patterns or reports: %+v %+v", rows, reports)
	}

	output = `[{"cause":"review_failure","mechanism":"review-rejected"},{"cause":"review_failure","mechanism":"review-rejected"}]`
	rows, err = MineWeaknesses(ctx, store, client, until.Add(-time.Hour), until)
	mustMine(t, err)
	if len(rows) != 2 || calls != 2 {
		t.Fatalf("expected two model-specific refined patterns from one completion, got %+v", rows)
	}
	for _, p := range rows {
		if p.Signature.Cause != reliability.CategoryReviewFailure || p.Signature.Mechanism != "review-rejected" {
			t.Fatalf("refinement was not applied: %+v", p)
		}
	}
}

func TestMineWeaknessesEmptyWindow(t *testing.T) {
	store := miningStore(t)
	ctx := t.Context()
	mustMine(t, store.RecordTaskMetric(storage.EvolutionMetric{TaskID: "older"}))
	cutoff := time.Now().UTC().Truncate(time.Second)
	empty, err := MineWeaknesses(ctx, store, nil, cutoff.Add(-2*time.Hour), cutoff.Add(-time.Hour))
	mustMine(t, err)
	if len(empty) != 0 {
		t.Fatalf("historical window returned patterns: %+v", empty)
	}
	rows, err := store.ListWeaknessPatterns(ctx)
	mustMine(t, err)
	if len(rows) != 0 {
		t.Fatalf("empty window persisted patterns: %+v", rows)
	}
}

func TestClusterRunsUsesRecencyAndCapsRepresentatives(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	var runs []minedRun
	for _, fixture := range []struct {
		job, model string
		minutesAgo time.Duration
	}{
		{"job-1", "most-common", 1},
		{"job-2", "most-common", 2},
		{"job-3", "most-common", 3},
		{"job-4", "most-common", 4},
		{"job-5", "newer", 0},
		{"job-6", "older", 5},
	} {
		runs = append(runs, minedRun{
			run:    storage.FailedRun{TaskID: fixture.job, FinishedAt: now.Add(-fixture.minutesAgo * time.Minute)},
			digest: traceDigest{Signature: storage.WeaknessSignature{Model: fixture.model, Cause: reliability.CategoryNone, Mechanism: "unclassified"}},
		})
	}
	patterns, _ := clusterRuns(runs, now)
	if len(patterns) != 3 || patterns[0].Support != 4 || len(patterns[0].Representatives) != 3 ||
		patterns[1].Signature.Model != "newer" || patterns[2].Signature.Model != "older" {
		t.Fatalf("unexpected representative count or ordering: %+v", patterns)
	}
}

func TestEngineCycleMinesDurableFailures(t *testing.T) {
	testGeneratedProposalApproval(t, true)
}

func TestRejectedApprovalSuppressesRepeatedDiff(t *testing.T) {
	testGeneratedProposalApproval(t, false)
}

func testGeneratedProposalApproval(t *testing.T, approve bool) {
	t.Helper()
	engine, store := testEngine(t)
	mustMine(t, store.CreateJob(storage.Job{JobID: "engine-job", Kind: "test"}))
	mustMine(t, store.MarkJobTimedOut("engine-job", "deadline exceeded"))
	mustMine(t, store.RecordTaskMetric(storage.EvolutionMetric{TaskID: "engine-job"}))

	base := bootstrap.DefaultHarness()
	candidate := strings.Replace(base, "Check the requested outcome", "Verify the requested outcome", 1)
	live := filepath.Join(engine.cfg.SoulPath, harness)
	mustMine(t, os.WriteFile(live, []byte(base), 0600))
	calls := 0
	engine.cfg.Proposal = proposer.Request{
		Workspace: engine.cfg.SoulPath, OutputDir: engine.cfg.EvolutionDir,
		OpenClient: func() (proposer.Client, error) {
			return miningCompletion(func(ctx context.Context, _ []ai.Message) (string, error) {
				calls++
				patterns, err := store.ListWeaknessPatterns(ctx)
				mustMine(t, err)
				if len(patterns) != 1 || patterns[0].Signature.Mechanism != "timeout" {
					t.Fatalf("engine cycle did not use durable mining: %+v", patterns)
				}
				payload, err := json.Marshal([]map[string]any{{
					"targeted_pattern_id": patterns[0].ClusterID, "edited_section": "Verification",
					"expected_effect": "Catch incomplete results", "regression_risks": []string{}, "harness": candidate,
				}})
				return string(payload), err
			}), nil
		},
	}

	engine.maybeEvolve()
	events, err := store.ListEvidenceEvents(storage.ProposalEvidenceSession, 10)
	mustMine(t, err)
	if calls != 1 || len(events) != 1 || events[0].Type != evidence.EventProposalCreated {
		t.Fatalf("expected one generated proposal, got %d model calls and events %+v", calls, events)
	}
	if pending, err := store.PendingProposal(); err != nil || pending != nil {
		t.Fatalf("ungated proposal entered approval: %+v %v", pending, err)
	}
	checkFile(t, live, base)

	cycle, ok := events[0].Payload["cycle_id"].(string)
	if !ok || cycle == "" {
		t.Fatalf("missing proposal cycle: %+v", events[0])
	}
	generated := filepath.Join(engine.cfg.EvolutionDir, "candidates", cycle, "1")
	staged := filepath.Join(engine.cfg.EvolutionDir, "candidate")
	mustMine(t, os.Mkdir(staged, 0700))
	for _, name := range []string{"candidate.md", "audit.json"} {
		data, err := os.ReadFile(filepath.Join(generated, name))
		mustMine(t, err)
		mustMine(t, os.WriteFile(filepath.Join(staged, name), data, 0600))
	}
	stagedCandidate, err := os.ReadFile(filepath.Join(staged, "candidate.md"))
	mustMine(t, err)
	mustMine(t, os.WriteFile(filepath.Join(staged, "gate-report.json"), []byte(reportWithCandidate(acceptedReport, stagedCandidate)), 0600))
	cards := make(chan ApprovalCard, 1)
	engine.SetApprovalSender(func(card ApprovalCard) error { cards <- card; return nil })
	engine.maybeEvolve()
	var card ApprovalCard
	select {
	case card = <-cards:
		if !strings.HasPrefix(card.Gate, Accept+" (") || calls != 1 {
			t.Fatalf("expected staged proposal without another completion, got %+v and %d calls", card, calls)
		}
	case <-time.After(time.Second):
		t.Fatal("staged proposal did not enter approval")
	}
	checkFile(t, live, base)
	mustMine(t, engine.ResolveApproval(card.ID, approve))
	outcomes, err := store.RecentProposalOutcomes(t.Context(), 1)
	mustMine(t, err)
	want := storage.ProposalRejected
	if approve {
		want = storage.ProposalAccepted
	}
	if len(outcomes) != 1 || outcomes[0].Outcome != string(want) {
		t.Fatalf("expected %s outcome, got %+v", want, outcomes)
	}
	if approve {
		checkFile(t, live, candidate)
		return
	}
	checkFile(t, live, base)
	repeated, err := proposer.Run(t.Context(), store, engine.cfg.Proposal)
	mustMine(t, err)
	if calls != 2 || repeated.Count != 0 || repeated.CycleID != "" {
		t.Fatalf("rejected diff was not suppressed: %+v after %d model calls", repeated, calls)
	}
	events, err = store.ListEvidenceEvents(storage.ProposalEvidenceSession, 10)
	mustMine(t, err)
	if len(events) != 1 {
		t.Fatalf("retry recorded another proposal: %+v", events)
	}
}
