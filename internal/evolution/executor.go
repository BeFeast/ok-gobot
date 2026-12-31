package evolution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/ai"
	"ok-gobot/internal/delegation"
	"ok-gobot/internal/reliability"
	"ok-gobot/internal/tools"
)

const (
	taskTimeout = 2 * time.Minute
	taskTokens  = 64000
)

func (g Executor) runTask(parent context.Context, doc string, task CheckedBenchmarkTask) (reliability.ScenarioResult, error) {
	ctx, cancel := context.WithTimeout(parent, taskTimeout)
	defer cancel()
	client := &budgetClient{client: g.Client, remaining: taskTokens}
	result := reliability.ScenarioResult{ID: filepath.Base(task.Path), Title: task.Name, Outcome: reliability.OutcomeBlocked, FailureCategory: reliability.CategoryAgentFailure}
	if task.Description == "" {
		return result, fmt.Errorf("empty task description")
	}
	var failures []string
	for i := 1; i <= g.Attempts; i++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		failure, err := runAttempt(ctx, client, doc, task)
		if err != nil {
			return result, fmt.Errorf("attempt %d: %w", i, err)
		}
		event := reliability.LifecycleEvent{State: reliability.LifecycleState(fmt.Sprintf("attempt_%d", i)), Status: reliability.EventStatusPassed}
		if failure == "" {
			result.Outcome = reliability.OutcomeMergeReady
			result.FailureCategory = reliability.CategoryNone
			result.Reason = "all checks passed"
			result.Lifecycle = append(result.Lifecycle, event)
			break
		}
		event.Status = reliability.EventStatusFailed
		event.Detail = failure
		result.Lifecycle = append(result.Lifecycle, event)
		failures = append(failures, fmt.Sprintf("%d: %s", i, failure))
	}
	if result.Outcome == reliability.OutcomeBlocked {
		result.Reason = "failed checks by attempt: " + strings.Join(failures, ", ")
	}
	return result, ctx.Err()
}

func runAttempt(ctx context.Context, client *budgetClient, doc string, task CheckedBenchmarkTask) (string, error) {
	dir, err := os.MkdirTemp("", "evolution-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "HARNESS.md"), []byte(doc), 0600); err != nil {
		return "", err
	}
	personality, err := agent.NewPersonality(dir)
	if err != nil {
		return "", err
	}
	if personality.Files["HARNESS.md"] != doc {
		return "", fmt.Errorf("harness did not load")
	}
	// Keep produced artifacts separate from bootstrap inputs.
	workspace, err := os.MkdirTemp(dir, "artifacts-*")
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return "", err
	}
	defer root.Close()
	registry := tools.NewRegistry()
	registry.Register(artifactWriter{root})
	runner := agent.NewToolCallingAgent(client, registry, personality)
	runner.SetMaxToolCalls(8)
	response, err := runner.ProcessRequest(ctx, task.Description, "")
	if client.failure != nil {
		return "", client.failure
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err != nil {
		var budgetErr *delegation.BudgetExceededError
		if errors.As(err, &budgetErr) && budgetErr.Reason == delegation.LimitToolCalls {
			return "tool call limit reached", nil
		}
		return "", err
	}
	if response.IsFallback {
		return "incomplete agent response", nil
	}
	for i, c := range task.Checks {
		var ok bool
		switch c.Kind {
		case OutputContains:
			ok = strings.Contains(response.Message, c.Value)
		case OutputRegex:
			ok = regexp.MustCompile(c.Value).MatchString(response.Message)
		case ArtifactFileExists:
			info, err := root.Stat(c.Value)
			if err != nil && !os.IsNotExist(err) {
				return "", err
			}
			ok = err == nil && info.Mode().IsRegular()
		default:
			return "", fmt.Errorf("unsupported check %q", c.Kind)
		}
		if !ok {
			return fmt.Sprintf("check %d (%s)", i+1, c.Kind), nil
		}
	}
	return "", nil
}

// The gate exposes only a workspace-local writer, never the runtime registry.
type artifactWriter struct{ root *os.Root }

func (artifactWriter) Name() string { return "write_artifact" }
func (artifactWriter) Description() string {
	return "Write a task artifact. Supply input as a relative filename followed by a newline and the file contents."
}
func (w artifactWriter) Execute(ctx context.Context, args ...string) (string, error) {
	if len(args) != 1 {
		return "", fmt.Errorf("expected filename and contents")
	}
	path, body, ok := strings.Cut(args[0], "\n")
	if !ok || !filepath.IsLocal(path) {
		return "", fmt.Errorf("expected relative filename and contents")
	}
	if err := w.root.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	if err := w.root.WriteFile(path, []byte(body), 0600); err != nil {
		return "", err
	}
	return "written", nil
}

// Charge all attempts and tool turns to one task. Never retry a provider
// error via the agent's unmetered legacy completion fallback.
type budgetClient struct {
	client    ai.Client
	remaining int
	failure   error
}

func (b *budgetClient) Complete(context.Context, []ai.Message) (string, error) {
	if b.failure != nil {
		return "", b.failure
	}
	return "", fmt.Errorf("legacy completion disabled for gate")
}
func (b *budgetClient) CompleteWithTools(ctx context.Context, messages []ai.ChatMessage, defs []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	response, err := b.complete(ctx, messages, defs)
	if b.failure == nil && err != nil {
		b.failure = err
	}
	return response, err
}
func (b *budgetClient) complete(ctx context.Context, messages []ai.ChatMessage, defs []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	if b.failure != nil {
		return nil, b.failure
	}
	counter := agent.NewTokenCounter()
	input, err := json.Marshal([]any{messages, defs})
	if err != nil {
		return nil, err
	}
	estimate := counter.CountTokens(string(input))
	if estimate >= b.remaining {
		return nil, fmt.Errorf("task token budget exhausted")
	}
	response, err := b.client.CompleteWithTools(ctx, messages, defs)
	if err != nil {
		return nil, err
	}
	if response == nil {
		return nil, fmt.Errorf("missing model response")
	}
	used := 0
	if u := response.Usage; u != nil {
		used = max(u.TotalTokens, u.PromptTokens+u.CompletionTokens)
	}
	if used <= 0 {
		output, err := json.Marshal(response.Choices)
		if err != nil {
			return nil, err
		}
		used = estimate + counter.CountTokens(string(output))
	}
	b.remaining -= used
	if b.remaining < 0 {
		return nil, fmt.Errorf("task token budget exceeded")
	}
	return response, nil
}
