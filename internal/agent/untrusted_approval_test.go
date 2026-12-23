package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/delegation"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/tools"
	"ok-gobot/internal/untrusted"
)

func TestUntrustedToolApproval(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   string
		output string
	}{
		{"host_task", `{"task":"inspect host"}`, "worker finished"},
		{"local", `{"input":"echo local-ran"}`, "local-ran"},
		{"exec", `{"command":"echo exec-ran"}`, "exec-ran"},
		{"cron", `{"command":"add","type":"exec","expression":"0 9 * * *","task":"echo scheduled"}`, "created (exec)"},
		{"cron", `{"command":"toggle","id":"1","state":"on"}`, "Job #1 enabled"},
		{"ssh", `{"input":"echo remote"}`, "ssh-ran"},
	} {
		for _, decision := range []string{"clean", "allow", "deny", "unavailable", "disabled"} {
			t.Run(tc.name+"/"+decision, func(t *testing.T) {
				workDir := t.TempDir()
				if err := os.WriteFile(filepath.Join(workDir, "ssh"), []byte("#!/bin/sh\necho ssh-ran\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", workDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				worker := &approvalTestWorker{}
				scheduler := &approvalTestCron{}
				legacyCalls := 0
				registry := tools.NewRegistry()
				registry.Register(&mockTool{name: "web_fetch", output: "Sample web page"})
				registry.Register(tools.NewHostTaskTool(worker, 1))
				registry.Register(&tools.LocalCommand{WorkDir: workDir, ApprovalFunc: func(context.Context, int64, string) (bool, error) {
					legacyCalls++
					return true, nil
				}})
				registry.Register(tools.NewExecTool(workDir))
				registry.Register(tools.NewCronTool(scheduler, 1).WithExecJobs(true))
				registry.Register(&tools.SSHTool{})
				client := &approvalSequenceClient{name: tc.name, args: tc.args, fetch: decision != "clean"}
				ctx := tools.WithUntrustedApprovalMode(t.Context(), decision == "disabled")
				prompts := 0
				if decision != "unavailable" {
					ctx = tools.WithUntrustedApproval(ctx, func(_ context.Context, action string) (bool, error) {
						prompts++
						if !strings.HasPrefix(action, tc.name+": ") || worker.calls != 0 || scheduler.calls != 0 {
							t.Errorf("confirmation for %q came after execution or did not name the tool", action)
						}
						return decision == "allow", nil
					})
				}
				agent := NewToolCallingAgent(client, registry, &Personality{})
				var denial *tools.ToolDenial
				agent.SetToolEventCallback(func(event ToolEvent) {
					if event.ToolName == tc.name && event.Type == ToolEventFinished {
						denial = event.Denial
					}
				})
				if _, err := agent.ProcessRequest(ctx, "Check the result", ""); err != nil {
					t.Fatal(err)
				}
				wantPrompts := 0
				if decision == "allow" || decision == "deny" {
					wantPrompts = 1
				}
				if prompts != wantPrompts {
					t.Fatalf("approval prompts = %d, want %d", prompts, wantPrompts)
				}
				if decision == "clean" || decision == "allow" || decision == "disabled" {
					if denial != nil || !strings.Contains(client.result, tc.output) {
						t.Fatalf("tool did not run: result=%q denial=%v", client.result, denial)
					}
					if tc.name == "host_task" && (worker.calls != 1 || worker.seen != client.fetch) {
						t.Fatalf("host worker calls=%d tainted=%v, want 1 and %v", worker.calls, worker.seen, client.fetch)
					}
				} else {
					if denial == nil || !strings.Contains(client.result, "DENIED") || !strings.Contains(client.result, decisionWord(decision)) {
						t.Fatalf("missing tool denial: result=%q denial=%v", client.result, denial)
					}
					if worker.calls != 0 || scheduler.calls != 0 {
						t.Fatal("a denied tool executed")
					}
				}
				if tc.name == "local" && (legacyCalls == 1) != (decision == "clean" || decision == "disabled") {
					t.Fatalf("legacy local approval calls = %d for %s", legacyCalls, decision)
				}
			})
		}
	}
}

func TestTaintedApprovalDoesNotHandOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = untrusted.WithRun(ctx)
		untrusted.Mark(ctx)
		prompted := make(chan struct{})
		ctx = tools.WithUntrustedApproval(ctx, func(ctx context.Context, _ string) (bool, error) {
			close(prompted)
			<-ctx.Done()
			return true, nil
		})
		registry := tools.NewRegistry()
		registry.Register(&tools.SSHTool{})
		agent := NewToolCallingAgent(nil, registry, &Personality{})
		handedOff := make(chan struct{}, 1)
		agent.setToolTimeoutCallback(time.Second, func(context.Context, context.CancelFunc, string, <-chan toolResult) bool {
			handedOff <- struct{}{}
			return false
		})
		done := make(chan toolResult, 1)
		go func() {
			output, err := agent.executeToolWithTimeout(ctx, "ssh", `{"input":"echo must-not-run"}`)
			done <- toolResult{output, err}
		}()
		<-prompted
		time.Sleep(2 * time.Second)
		select {
		case <-handedOff:
			t.Fatal("pending confirmation triggered a handoff")
		default:
		}
		cancel()
		if result := <-done; !errors.Is(result.err, context.Canceled) || result.output != "" {
			t.Fatalf("late approval was accepted after interrupt: %+v", result)
		}
	})
}

func decisionWord(decision string) string {
	if decision == "deny" {
		return "denied confirmation"
	}
	return "confirmation unavailable"
}

type approvalSequenceClient struct {
	name, args, result string
	fetch              bool
	requested          bool
}

func (*approvalSequenceClient) Complete(context.Context, []ai.Message) (string, error) {
	return "done", nil
}

func (client *approvalSequenceClient) CompleteWithTools(_ context.Context, messages []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	last := messages[len(messages)-1]
	switch last.Role {
	case ai.RoleUser:
		if client.fetch {
			return timeoutAIToolCallResponse("web_fetch", `{"input":"sample page"}`), nil
		}
		return timeoutAIToolCallResponse(client.name, client.args), nil
	case ai.RoleTool:
		if client.fetch && !client.requested && untrusted.Present(last.Content) {
			client.requested = true
			return timeoutAIToolCallResponse(client.name, client.args), nil
		}
		client.result = last.Content
	}
	return timeoutAITextResponse("done"), nil
}

type approvalTestWorker struct {
	calls int
	seen  bool
}

func (worker *approvalTestWorker) SubmitAndWait(ctx context.Context, _ int64, _ string, _ delegation.Job) (string, error) {
	worker.calls++
	worker.seen = untrusted.Seen(ctx)
	return "worker finished", nil
}

type approvalTestCron struct {
	tools.CronScheduler
	calls int
}

func (cron *approvalTestCron) ListAllJobs() ([]storage.CronJob, error) {
	return []storage.CronJob{{ID: 1, ChatID: 1, Type: "exec", Task: "echo tick"}}, nil
}

func (cron *approvalTestCron) ToggleJob(_ int64, _ bool) error {
	cron.calls++
	return nil
}

func (cron *approvalTestCron) AddExecJob(_, _ string, _ int64, _ int) (int64, error) {
	cron.calls++
	return 1, nil
}

func (*approvalTestCron) GetCronRuns(int64, int) ([]storage.CronRun, error) {
	return nil, nil
}

func (*approvalTestCron) GetLatestCronRunsByJob() (map[int64]storage.CronRun, error) {
	return nil, nil
}

func (*approvalTestCron) GetNextRun(_ int64) (time.Time, error) {
	return time.Time{}, nil
}
