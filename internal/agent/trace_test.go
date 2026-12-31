package agent

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/delegation"
	"ok-gobot/internal/evidence"
	jobruntime "ok-gobot/internal/runtime"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/tools"
)

type traceClient struct{ toolCallingAIMock }

func (c *traceClient) CompleteWithTools(ctx context.Context, msg []ai.ChatMessage, defs []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	r, err := c.toolCallingAIMock.CompleteWithTools(ctx, msg, defs)
	if c.callCount == 1 {
		m := &r.Choices[0].Message
		second := m.ToolCalls[0]
		second.ID = "call_2"
		second.Function.Name = "broken"
		m.ToolCalls = append(m.ToolCalls, second)
	}
	return r, err
}

type failingTraceTool struct{ mockToolForHub }

func (*failingTraceTool) Execute(ctx context.Context, args ...string) (string, error) {
	time.Sleep(5 * time.Millisecond)
	return "", errors.New("failed " + strings.Join(args, " "))
}

// RunHubToolTraces keeps the in-package mocks available to the external
// integration test without importing the evolution executor back into agent.
func RunHubToolTraces(t *testing.T, observer func(*storage.Store) storage.TaskObserver) {
	for _, tc := range []struct {
		name, jobID string
		attempt     int
	}{{"chat", "", 0}, {"durable", "job-trace", 3}} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := storage.New(filepath.Join(t.TempDir(), "traces.db") + "?_busy_timeout=30000&_synchronous=OFF")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			const secret = "private-test-value"
			reg := tools.NewRegistry()
			reg.Register(&mockToolForHub{name: "working", desc: "working tool"})
			reg.Register(&failingTraceTool{mockToolForHub{name: "broken", desc: "broken tool"}})
			client := &traceClient{toolCallingAIMock{toolCallName: "working", toolCallArgs: `{"input":"GITHUB_TOKEN=` + secret + `"}`, finalText: "done"}}
			hub := NewRuntimeHub(&RunResolver{Store: store, AIConfig: AIResolverConfig{Provider: "test", Model: "test-model", DefaultClient: client}, DefaultPersonality: &Personality{Files: map[string]string{"IDENTITY.md": "Test Bot"}}, ToolRegistry: reg})
			obs := observer(store)
			hub.SetTaskObserver(obs)
			const key = "dm:42"
			run := func(ctx context.Context) error {
				ev := <-hub.Submit(RunRequest{Context: ctx, SessionKey: key, ChatID: 42, Content: "use tools"})
				return ev.Err
			}
			if tc.jobID == "" {
				if err := run(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				svc := jobruntime.NewJobService(store)
				svc.SetTaskObserver(obs)
				_, err := svc.StartDetached(t.Context(), jobruntime.JobSpec{JobID: tc.jobID, Kind: "test", Worker: "test", SessionKey: key, Attempt: tc.attempt, MaxAttempts: 3}, func(ctx context.Context, job *storage.Job, _ *jobruntime.JobService) (jobruntime.JobRunResult, error) {
					return jobruntime.JobRunResult{}, run(delegation.WithDurableJobID(ctx, job.JobID))
				})
				if err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(15 * time.Second)
				for {
					j, err := store.GetJob(tc.jobID)
					if err != nil {
						t.Fatal(err)
					}
					metrics, err := store.GetRecentTaskMetrics(1)
					if err != nil {
						t.Fatal(err)
					}
					if j.Status == "succeeded" && len(metrics) == 1 {
						rows, err := store.ListToolInvocationsForJob(j.JobID)
						if err != nil || len(rows) != 2 || j.ToolCallCount != len(rows) {
							t.Fatalf("job count=%d rows=%v err=%v", j.ToolCallCount, rows, err)
						}
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("job or task observation unfinished: job=%+v metrics=%+v", j, metrics)
					}
					time.Sleep(10 * time.Millisecond)
				}
				events, err := store.ListEvidenceEventsForJob(tc.jobID, 100)
				if err != nil {
					t.Fatal(err)
				}
				md := evidence.RenderMarkdown(events, evidence.RenderOptions{})
				if strings.Count(md, "trace summary") != 1 || !strings.Contains(md, "Tool calls: 2, errors: 1") || strings.Contains(md, secret) {
					t.Fatal(md)
				}
			}
			rows, err := store.ListToolInvocationsForSession(key)
			if err != nil || len(rows) != 2 {
				t.Fatalf("rows=%v err=%v", rows, err)
			}
			a, b := rows[0], rows[1]
			if a.ToolName != "working" || a.Status != "ok" || a.DurationMS < 0 || b.ToolName != "broken" || b.Status != "error" || b.DurationMS < 5 || !strings.Contains(b.ErrorText, "GITHUB_TOKEN=***") || a.RunID == "" || a.RunID != b.RunID || a.Model != "test-model" || a.JobID != tc.jobID {
				t.Fatalf("unexpected rows: %+v", rows)
			}
			var leaks int
			if err := store.DB().QueryRow(`SELECT COUNT(*) FROM tool_invocations WHERE length(args_digest)<>64 OR instr(args_digest||error_text,?)>0`, secret).Scan(&leaks); err != nil || leaks != 0 {
				t.Fatalf("leaks=%d err=%v", leaks, err)
			}
			metrics, err := store.GetRecentTaskMetrics(10)
			if err != nil || len(metrics) != 1 || metrics[0].Retries != tc.attempt || strings.Join(metrics[0].ToolCalls, ",") != "working,broken" {
				t.Fatalf("metrics=%+v err=%v", metrics, err)
			}
		})
	}
}
