package agent

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/delegation"
	"ok-gobot/internal/tools"
	"ok-gobot/internal/untrusted"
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
	for _, name := range []string{"exec", "local", "browser"} {
		registry.Register(&mockTool{name: name})
	}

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
		SessionKey:  key,
		ChatID:      999,
		Content:     untrusted.Wrap("document", "read a slow page"),
		Context:     ctx,
		ExecAllowed: true,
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
	if !untrusted.Seen(toolCtx) {
		t.Fatal("slow invocation lost its parent run's taint")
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
		if !hub.CancelChat(key, 999) {
			t.Fatal("explicit stop did not find the background tool")
		}
		select {
		case err := <-tool.finished:
			if err != context.Canceled {
				t.Fatalf("tool error = %v, want context.Canceled", err)
			}
		case <-ctx.Done():
			t.Fatal("stop did not reach background invocation")
		}
	} else {
		hub.CancelActiveRun(key)
		for event := range hub.Submit(RunRequest{SessionKey: key, Context: ctx, Content: "follow-up"}) {
			if event.Type != RunEventDone {
				t.Fatalf("follow-up run: %+v", event)
			}
		}
		if toolCtx.Err() != nil {
			t.Fatalf("interrupt or new Submit cancelled the handed-off tool: %v", toolCtx.Err())
		}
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
	if stop {
		select {
		case result := <-results:
			if result.output != "" || !errors.Is(result.err, context.Canceled) {
				t.Fatalf("stop notice received %+v", result)
			}
		case <-ctx.Done():
			t.Fatal("stop did not deliver a cancellation notice")
		}
	}
	if count := tool.calls.Load(); count != 1 {
		t.Fatalf("tool invoked %d times, want 1", count)
	}
	wantCalls := int32(2)
	if !stop {
		wantCalls++
	}
	if count := client.calls.Load(); count != wantCalls {
		t.Fatalf("model called %d times, want %d foreground calls and no retry agent", count, wantCalls)
	}
}

func TestRuntimeHub_BackgroundDeadlineDrainsPartialOutput(t *testing.T) {
	for _, returnsOutput := range []bool{true, false} {
		name := "partial output"
		if !returnsOutput {
			name = "grace expires"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hub := NewRuntimeHub(nil)
				ctx := t.Context()
				toolCtx, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				results := make(chan toolResult, 1)
				delivered := make(chan toolResult, 1)
				req := RunRequest{SessionKey: "dm:1", Context: ctx, OnBackgroundToolResult: func(_ string, output string, err error) {
					delivered <- toolResult{output, err}
				}}
				if !hub.trackBackgroundTool(ctx, req, toolCtx, cancel, "local", results) {
					t.Fatal("tool was not handed off")
				}
				<-toolCtx.Done()
				synctest.Wait()
				wantOutput := ""
				if returnsOutput {
					wantOutput = "partial output"
					results <- toolResult{output: wantOutput}
				}
				select {
				case got := <-delivered:
					if got.output != wantOutput || !errors.Is(got.err, context.DeadlineExceeded) {
						t.Fatalf("background result = %+v, want deadline with output %q", got, wantOutput)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("background tool did not finish within the grace period")
				}
			})
		})
	}
}

func TestRuntimeHub_StopDuringBackgroundDeadlineGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewRuntimeHub(nil)
		ctx := t.Context()
		toolCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		delivered := make(chan toolResult, 1)
		req := RunRequest{SessionKey: "dm:1", Context: ctx, OnBackgroundToolResult: func(_ string, output string, err error) {
			delivered <- toolResult{output, err}
		}}
		if !hub.trackBackgroundTool(ctx, req, toolCtx, cancel, "local", make(chan toolResult)) {
			t.Fatal("tool was not handed off")
		}
		<-toolCtx.Done()
		synctest.Wait()
		hub.Cancel(req.SessionKey)
		synctest.Wait()
		select {
		case got := <-delivered:
			if got.output != "" || !errors.Is(got.err, context.Canceled) {
				t.Fatalf("background result = %+v, want cancellation", got)
			}
		default:
			t.Fatal("stop did not interrupt the deadline grace")
		}
	})
}

func TestRuntimeHub_CancelsRunWithoutWaitingForUncooperativeTool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resolver := newTestResolver("unused")
		resolver.AIConfig.DefaultClient = &timeoutNotificationAIClient{}
		tool := &stubbornTestTool{started: make(chan context.Context, 1), release: make(chan struct{})}
		resolver.ToolRegistry.Register(tool)
		defer close(tool.release)
		hub := NewRuntimeHub(resolver)
		const key SessionKey = "dm:1"
		events := hub.Submit(RunRequest{SessionKey: key, Content: "run long command", Context: t.Context(), ExecAllowed: true})
		toolCtx := <-tool.started
		hub.Cancel(key)
		synctest.Wait()
		select {
		case event := <-events:
			if event.Type != RunEventError || !errors.Is(event.Err, context.Canceled) {
				t.Fatalf("run event = %+v, want cancellation", event)
			}
		default:
			t.Fatal("cancelled run is still waiting for the tool to return")
		}
		if !errors.Is(toolCtx.Err(), context.Canceled) {
			t.Fatalf("tool context = %v, want cancellation", toolCtx.Err())
		}
	})
}

type stubbornTestTool struct {
	started chan context.Context
	release chan struct{}
}

func (*stubbornTestTool) Name() string        { return "local" }
func (*stubbornTestTool) Description() string { return "tool that ignores cancellation" }
func (tool *stubbornTestTool) Execute(ctx context.Context, _ ...string) (string, error) {
	tool.started <- ctx
	<-tool.release
	return "late tool output", nil
}

type timeoutNotificationAIClient struct{ calls atomic.Int32 }

type handoffTestTool struct {
	started  chan context.Context
	release  chan struct{}
	finished chan error
	calls    atomic.Int32
}

func (tool *handoffTestTool) Name() string { return "web_fetch" }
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
	c.calls.Add(1)

	if last.Role == ai.RoleUser {
		if last.Content == "follow-up" {
			return timeoutAITextResponse("done"), nil
		}
		if untrusted.Present(last.Content) {
			return timeoutAIToolCallResponse("web_fetch", `{"input":"sample page"}`), nil
		}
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
