package evolution

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/reliability"
)

type scriptedClient struct {
	t       *testing.T
	turns   []string
	failure error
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
		if s.failure != nil {
			return nil, s.failure
		}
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

const artifactTurn = `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"write_artifact","arguments":"{\"input\":\"result/report.txt\\nhello\"}"}}]},"finish_reason":"tool_calls"}]}`
const answerTurn = `{"choices":[{"message":{"role":"assistant","content":"done 42"},"finish_reason":"stop"}]}`

func TestTaskAttemptIsolationAndBudget(t *testing.T) {
	doc, err := os.ReadFile("../bootstrap/HARNESS.md")
	if err != nil {
		t.Fatal(err)
	}
	splits, err := LoadBenchmarkSplits(benchmarkFixture(t, "held_in: [a.md]\nheld_out: [b.md]"))
	if err != nil {
		t.Fatal(err)
	}
	const partial = `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`
	for _, tc := range []struct {
		name     string
		turns    []string
		statuses []reliability.EventStatus
		want     reliability.Outcome
	}{
		{"stop after a pass", []string{artifactTurn, answerTurn}, []reliability.EventStatus{reliability.EventStatusPassed}, reliability.OutcomeMergeReady},
		{"pass after a failed check", []string{partial, artifactTurn, answerTurn}, []reliability.EventStatus{reliability.EventStatusFailed, reliability.EventStatusPassed}, reliability.OutcomeMergeReady},
		{"checks cannot span attempts", []string{artifactTurn, partial, answerTurn}, []reliability.EventStatus{reliability.EventStatusFailed, reliability.EventStatusFailed}, reliability.OutcomeBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &scriptedClient{t: t, turns: tc.turns}
			result, err := (Executor{Client: client, Attempts: 2}).runTask(t.Context(), string(doc), splits.HeldIn[0])
			if err != nil || len(client.turns) != 0 || result.Outcome != tc.want || len(result.Lifecycle) != len(tc.statuses) {
				t.Fatalf("result %+v, remaining=%d error=%v", result, len(client.turns), err)
			}
			for i, status := range tc.statuses {
				if result.Lifecycle[i].Status != status {
					t.Fatalf("attempt %d: %+v", i+1, result.Lifecycle[i])
				}
			}
			if tc.want == reliability.OutcomeMergeReady && result.Reason != "all checks passed" {
				t.Fatalf("successful task reason: %s", result.Reason)
			}
		})
	}
	client := &scriptedClient{t: t, turns: []string{artifactTurn, strings.Replace(answerTurn, `"choices"`, `"usage":{"total_tokens":64001},"choices"`, 1)}}
	_, err = (Executor{Client: client, Attempts: 2}).runTask(t.Context(), string(doc), splits.HeldIn[0])
	if err == nil || !strings.Contains(err.Error(), "token budget") {
		t.Fatalf("budget error: %v", err)
	}
}

func TestTaskRetriesIncompleteAttempts(t *testing.T) {
	doc, err := os.ReadFile("../bootstrap/HARNESS.md")
	if err != nil {
		t.Fatal(err)
	}
	task := CheckedBenchmarkTask{BenchmarkTask: BenchmarkTask{Description: "write report"}, Checks: []BenchmarkCheck{{Kind: OutputContains, Value: "done 42"}}}
	var toolResponse ai.ChatCompletionResponse
	if err := json.Unmarshal([]byte(artifactTurn), &toolResponse); err != nil {
		t.Fatal(err)
	}
	message := &toolResponse.Choices[0].Message
	call := message.ToolCalls[0]
	for i := 2; i <= 9; i++ {
		call.ID = "call_" + strconv.Itoa(i)
		message.ToolCalls = append(message.ToolCalls, call)
	}
	toolLimit, err := json.Marshal(toolResponse)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ turn, reason string }{
		{string(toolLimit), "tool call limit reached"},
		{strings.Replace(answerTurn, `"stop"`, `"incomplete"`, 1), "incomplete agent response"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			client := &scriptedClient{t: t, turns: []string{tc.turn, answerTurn}}
			result, err := (Executor{Client: client, Attempts: 2}).runTask(t.Context(), string(doc), task)
			if err != nil || result.Outcome != reliability.OutcomeMergeReady || result.Reason != "all checks passed" ||
				len(result.Lifecycle) != 2 || result.Lifecycle[0].Detail != tc.reason || result.Lifecycle[1].Status != reliability.EventStatusPassed {
				t.Fatalf("result: %+v, %v", result, err)
			}
		})
	}
}

func TestProviderFailureAfterToolAbortsTaskAndStaysLatched(t *testing.T) {
	doc, err := os.ReadFile("../bootstrap/HARNESS.md")
	if err != nil {
		t.Fatal(err)
	}
	task := CheckedBenchmarkTask{BenchmarkTask: BenchmarkTask{Description: "write report"}}
	providerErr := errors.New("provider unavailable")
	client := &scriptedClient{t: t, turns: []string{artifactTurn}, failure: providerErr}
	ctx, cancel := context.WithTimeout(t.Context(), taskTimeout)
	defer cancel()
	budget := &budgetClient{client: client, remaining: taskTokens}
	failure, err := runAttempt(ctx, budget, string(doc), task)
	if failure != "" || !errors.Is(err, providerErr) {
		t.Fatalf("attempt failure %q, error %v", failure, err)
	}
	client.turns = []string{answerTurn}
	if _, err := budget.CompleteWithTools(ctx, nil, nil); !errors.Is(err, providerErr) || len(client.turns) != 1 {
		t.Fatalf("latched completion: %v, remaining turns: %d", err, len(client.turns))
	}
}

type cancelingClient struct {
	ai.Client
	cancel context.CancelFunc
}

func (c cancelingClient) CompleteWithTools(ctx context.Context, messages []ai.ChatMessage, defs []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	response, err := c.Client.CompleteWithTools(ctx, messages, defs)
	c.cancel()
	return response, err
}

func TestTaskCancellationAbortsPassingResponse(t *testing.T) {
	doc, err := os.ReadFile("../bootstrap/HARNESS.md")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := cancelingClient{Client: &scriptedClient{t: t, turns: []string{answerTurn}}, cancel: cancel}
	task := CheckedBenchmarkTask{BenchmarkTask: BenchmarkTask{Description: "check output"}, Checks: []BenchmarkCheck{{Kind: OutputContains, Value: "done 42"}}}
	result, err := (Executor{Client: client, Attempts: 2}).runTask(ctx, string(doc), task)
	if !errors.Is(err, context.Canceled) || result.Outcome == reliability.OutcomeMergeReady {
		t.Fatalf("result: %+v, error: %v", result, err)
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
