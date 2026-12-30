package evolution

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/reliability"
)

type scriptedClient struct {
	t     *testing.T
	turns []string
}

func (s *scriptedClient) Complete(context.Context, []ai.Message) (string, error) {
	s.t.Fatal("unexpected legacy completion")
	return "", nil
}

func (s *scriptedClient) CompleteWithTools(ctx context.Context, messages []ai.ChatMessage, defs []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	s.t.Helper()
	if _, ok := ctx.Deadline(); !ok {
		s.t.Fatal("missing task deadline")
	}
	if len(defs) != 1 || defs[0].Function.Name != "write_artifact" {
		s.t.Fatalf("unexpected tool set: %+v", defs)
	}
	if len(s.turns) == 0 {
		s.t.Fatal("unexpected completion")
	}
	turn := s.turns[0]
	s.turns = s.turns[1:]
	var response ai.ChatCompletionResponse
	if err := json.Unmarshal([]byte(turn), &response); err != nil {
		s.t.Fatal(err)
	}
	return &response, nil
}

func TestTaskAttemptIsolationAndBudget(t *testing.T) {
	doc, err := os.ReadFile("../bootstrap/HARNESS.md")
	if err != nil {
		t.Fatal(err)
	}
	splits, err := LoadBenchmarkSplits(benchmarkFixture(t, "held_in: [a.md]\nheld_out: [b.md]"))
	if err != nil {
		t.Fatal(err)
	}
	const write = `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"write_artifact","arguments":"{\"input\":\"result/report.txt\\nhello\"}"}}]},"finish_reason":"tool_calls"}]}`
	const answer = `{"choices":[{"message":{"role":"assistant","content":"done 42"},"finish_reason":"stop"}]}`
	const partial = `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`
	for _, tc := range []struct {
		name  string
		first string
		want  reliability.Outcome
	}{
		{"all checks in one attempt", answer, reliability.OutcomeMergeReady},
		{"checks cannot span attempts", partial, reliability.OutcomeBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &scriptedClient{t, []string{write, tc.first, answer}}
			result, err := (Executor{Client: client, Attempts: 2}).runTask(t.Context(), string(doc), splits.HeldIn[0])
			if err != nil || len(client.turns) != 0 || result.Outcome != tc.want || len(result.Lifecycle) != 2 || result.Lifecycle[1].Status != reliability.EventStatusFailed {
				t.Fatalf("result %+v, remaining=%d error=%v", result, len(client.turns), err)
			}
		})
	}
	client := &scriptedClient{t, []string{strings.Replace(answer, `"choices"`, `"usage":{"total_tokens":64001},"choices"`, 1)}}
	_, err = (Executor{Client: client, Attempts: 2}).runTask(t.Context(), string(doc), splits.HeldIn[0])
	if err == nil || !strings.Contains(err.Error(), "token budget") {
		t.Fatalf("budget error: %v", err)
	}
}

func TestCandidateInputAgreement(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "HARNESS.md"), []byte("proposal"), 0600); err != nil {
		t.Fatal(err)
	}
	if doc, err := readCandidate(dir); err != nil || doc != "proposal" {
		t.Fatalf("standalone harness: %q %v", doc, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "candidate.md"), []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readCandidate(dir); err == nil {
		t.Fatal("conflicting candidates accepted")
	}
}
