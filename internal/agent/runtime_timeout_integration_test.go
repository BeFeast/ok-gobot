package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/delegation"
	"ok-gobot/internal/tools"
)

func TestRuntimeHub_ToolTimeoutHandsOffOnce(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "deliver original result"
		if stop {
			name = "stop after foreground completes"
		}
		t.Run(name, func(t *testing.T) { testToolHandoff(t, stop) })
	}
}

func testToolHandoff(t *testing.T, stop bool) {
	t.Helper()

	previousTimeout := DefaultToolTimeout
	DefaultToolTimeout = 25 * time.Millisecond
	t.Cleanup(func() {
		DefaultToolTimeout = previousTimeout
	})

	tool := &handoffTestTool{
		started:  make(chan context.Context, 1),
		release:  make(chan struct{}),
		finished: make(chan error, 1),
	}
	registry := tools.NewRegistry()
	registry.Register(tool)

	results := make(chan toolResult, 1)
	client := &timeoutNotificationAIClient{}
	resolver := &RunResolver{
		Store: &stubStore{},
		AIConfig: AIResolverConfig{
			Provider:      "test",
			Model:         "test-model",
			DefaultClient: client,
			ModelAliases:  map[string]string{},
		},
		DefaultPersonality: &Personality{
			Files: map[string]string{"IDENTITY.md": "Test Bot"},
		},
		ToolRegistry: registry,
	}
	hub := NewRuntimeHub(resolver)

	const key SessionKey = "dm:999"
	t.Cleanup(func() { hub.Cancel(key) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	events := hub.Submit(RunRequest{
		SessionKey: key,
		ChatID:     999,
		Content:    "run long command",
		Context:    ctx,
		OnBackgroundToolResult: func(_ string, output string, err error) {
			results <- toolResult{output, err}
		},
	})

	var toolCtx context.Context
	select {
	case toolCtx = <-tool.started:
	case <-ctx.Done():
		t.Fatal("tool did not start")
	}

	select {
	case got := <-events:
		if got.Type != RunEventDone || got.Result == nil || !strings.Contains(got.Result.Message, "still running in the background") {
			t.Fatalf("expected foreground notice, got %+v", got)
		}
	case <-ctx.Done():
		t.Fatal("foreground run stayed blocked")
	}
	// Make sure foreground cleanup has run before checking /stop.
	<-events
	if !hub.IsActive(key) || toolCtx.Err() != nil {
		t.Fatal("background invocation did not survive foreground cleanup")
	}
	deadline, ok := toolCtx.Deadline()
	if !ok || time.Until(deadline) > delegation.DefaultMaxDuration {
		t.Fatal("original invocation lacked a hard deadline")
	}

	if stop {
		hub.Cancel(key)
		select {
		case err := <-tool.finished:
			if err != context.Canceled {
				t.Fatalf("tool error = %v, want context.Canceled", err)
			}
		case <-ctx.Done():
			t.Fatal("stop did not reach background invocation")
		}
	} else {
		close(tool.release)
		select {
		case result := <-results:
			if result.output != "slow result" || result.err != nil {
				t.Fatalf("follow-up received %+v", result)
			}
		case <-ctx.Done():
			t.Fatal("background result did not arrive")
		}
	}
	if count := tool.calls.Load(); count != 1 {
		t.Fatalf("tool invoked %d times, want 1", count)
	}
}

type timeoutNotificationAIClient struct{}

type handoffTestTool struct {
	started  chan context.Context
	release  chan struct{}
	finished chan error
	calls    atomic.Int32
}

func (tool *handoffTestTool) Name() string { return "local" }
func (tool *handoffTestTool) Description() string {
	return "slow tool for timeout integration testing"
}
func (tool *handoffTestTool) Execute(ctx context.Context, _ ...string) (string, error) {
	if tool.calls.Add(1) != 1 {
		return "duplicate invocation", nil
	}
	tool.started <- ctx
	select {
	case <-tool.release:
		tool.finished <- nil
		return "slow result", nil
	case <-ctx.Done():
		tool.finished <- ctx.Err()
		return "", ctx.Err()
	}
}

func (c *timeoutNotificationAIClient) Complete(_ context.Context, _ []ai.Message) (string, error) {
	return "", nil
}

func (c *timeoutNotificationAIClient) CompleteWithTools(_ context.Context, messages []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	last := messages[len(messages)-1]

	if last.Role == ai.RoleUser {
		return timeoutAIToolCallResponse("local", `{"command":"sleep 30"}`), nil
	}

	if last.Role == ai.RoleTool {
		return timeoutAITextResponse("Notification: " + last.Content), nil
	}

	return timeoutAITextResponse("done"), nil
}

func timeoutAIToolCallResponse(name, args string) *ai.ChatCompletionResponse {
	return &ai.ChatCompletionResponse{
		Choices: []struct {
			Index        int            `json:"index"`
			Message      ai.ChatMessage `json:"message"`
			FinishReason string         `json:"finish_reason"`
		}{
			{
				Index: 0,
				Message: ai.ChatMessage{
					Role: ai.RoleAssistant,
					ToolCalls: []ai.ToolCall{
						{
							ID:   "call_1",
							Type: "function",
							Function: ai.FunctionCall{
								Name:      name,
								Arguments: args,
							},
						},
					},
				},
				FinishReason: "tool_calls",
			},
		},
	}
}

func timeoutAITextResponse(text string) *ai.ChatCompletionResponse {
	return &ai.ChatCompletionResponse{
		Choices: []struct {
			Index        int            `json:"index"`
			Message      ai.ChatMessage `json:"message"`
			FinishReason string         `json:"finish_reason"`
		}{
			{
				Index:        0,
				Message:      ai.ChatMessage{Role: ai.RoleAssistant, Content: text},
				FinishReason: "stop",
			},
		},
	}
}
