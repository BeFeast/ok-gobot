package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/delegation"
	"ok-gobot/internal/tools"
	"ok-gobot/internal/untrusted"
)

// mockAIClient simulates an AI that returns tool calls
type mockAIClient struct {
	callCount int
	// First call returns a tool call, second call returns final text
	toolCallName string
	toolCallArgs string
	finalText    string
}

func (m *mockAIClient) Complete(ctx context.Context, messages []ai.Message) (string, error) {
	return m.finalText, nil
}

type recordingAIClient struct {
	finalText      string
	supportsVision bool
	lastMessages   []ai.ChatMessage
}

func (c *recordingAIClient) Complete(_ context.Context, _ []ai.Message) (string, error) {
	return c.finalText, nil
}

func (c *recordingAIClient) CompleteWithTools(_ context.Context, messages []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	c.lastMessages = append([]ai.ChatMessage(nil), messages...)
	return &ai.ChatCompletionResponse{
		Choices: []struct {
			Index        int            `json:"index"`
			Message      ai.ChatMessage `json:"message"`
			FinishReason string         `json:"finish_reason"`
		}{
			{
				Message:      ai.ChatMessage{Role: ai.RoleAssistant, Content: c.finalText},
				FinishReason: "stop",
			},
		},
	}, nil
}

func (c *recordingAIClient) SupportsVision() bool {
	return c.supportsVision
}

type budgetAIClient struct {
	callCount int
}

func (c *budgetAIClient) Complete(_ context.Context, _ []ai.Message) (string, error) {
	return "", nil
}

func (c *budgetAIClient) CompleteWithTools(_ context.Context, _ []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	c.callCount++
	if c.callCount > 1 {
		return &ai.ChatCompletionResponse{
			Choices: []struct {
				Index        int            `json:"index"`
				Message      ai.ChatMessage `json:"message"`
				FinishReason string         `json:"finish_reason"`
			}{
				{
					Message:      ai.ChatMessage{Role: ai.RoleAssistant, Content: "done"},
					FinishReason: "stop",
				},
			},
		}, nil
	}

	return &ai.ChatCompletionResponse{
		Choices: []struct {
			Index        int            `json:"index"`
			Message      ai.ChatMessage `json:"message"`
			FinishReason string         `json:"finish_reason"`
		}{
			{
				Message: ai.ChatMessage{
					Role: ai.RoleAssistant,
					ToolCalls: []ai.ToolCall{
						{
							ID:   "call_1",
							Type: "function",
							Function: ai.FunctionCall{
								Name:      "tool_one",
								Arguments: `{"input":"first"}`,
							},
						},
						{
							ID:   "call_2",
							Type: "function",
							Function: ai.FunctionCall{
								Name:      "tool_two",
								Arguments: `{"input":"second"}`,
							},
						},
					},
				},
				FinishReason: "tool_calls",
			},
		},
	}, nil
}

func (m *mockAIClient) CompleteWithTools(ctx context.Context, messages []ai.ChatMessage, toolDefs []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	m.callCount++

	if m.callCount == 1 && m.toolCallName != "" {
		// First call: return a tool call
		return &ai.ChatCompletionResponse{
			Choices: []struct {
				Index        int            `json:"index"`
				Message      ai.ChatMessage `json:"message"`
				FinishReason string         `json:"finish_reason"`
			}{
				{
					Message: ai.ChatMessage{
						Role: "assistant",
						ToolCalls: []ai.ToolCall{
							{
								ID:   "call_1",
								Type: "function",
								Function: ai.FunctionCall{
									Name:      m.toolCallName,
									Arguments: m.toolCallArgs,
								},
							},
						},
					},
					FinishReason: "tool_calls",
				},
			},
			Usage: &struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
				TotalTokens      int `json:"total_tokens"`
			}{10, 5, 15},
		}, nil
	}

	// Second call (or first if no tool call): return final text
	return &ai.ChatCompletionResponse{
		Choices: []struct {
			Index        int            `json:"index"`
			Message      ai.ChatMessage `json:"message"`
			FinishReason string         `json:"finish_reason"`
		}{
			{
				Message: ai.ChatMessage{
					Role:    "assistant",
					Content: m.finalText,
				},
				FinishReason: "stop",
			},
		},
		Usage: &struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		}{10, 5, 15},
	}, nil
}

// mockTool records calls for verification
type mockTool struct {
	name        string
	desc        string
	schema      map[string]interface{}
	output      string
	executedCmd string
	executedURL string
	allArgs     []string
}

func (t *mockTool) Name() string                      { return t.name }
func (t *mockTool) Description() string               { return t.desc }
func (t *mockTool) GetSchema() map[string]interface{} { return t.schema }
func (t *mockTool) Execute(ctx context.Context, args ...string) (string, error) {
	t.allArgs = args
	if len(args) > 0 {
		t.executedCmd = args[0]
	}
	if len(args) > 1 {
		t.executedURL = args[1]
	}
	if t.output != "" {
		return t.output, nil
	}
	return fmt.Sprintf("OK: executed %s with %v", t.name, args), nil
}

func TestToolCallingAgent_BrowserNavigate(t *testing.T) {
	browserTool := &mockTool{
		name: "browser",
		desc: "Browser automation",
		schema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"command": map[string]interface{}{"type": "string"},
				"url":     map[string]interface{}{"type": "string"},
			},
			"required": []string{"command"},
		},
	}

	registry := tools.NewRegistry()
	registry.Register(browserTool)

	mockAI := &mockAIClient{
		toolCallName: "browser",
		toolCallArgs: `{"command":"navigate","url":"https://aliexpress.com"}`,
		finalText:    "Done! Opened aliexpress.com",
	}

	personality := &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	}

	agent := NewToolCallingAgent(mockAI, registry, personality)

	resp, err := agent.ProcessRequest(context.Background(), "open aliexpress.com", "")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	// Verify tool was called
	if !resp.ToolUsed {
		t.Fatal("Expected tool to be used")
	}
	if resp.ToolName != "browser" {
		t.Fatalf("Expected tool 'browser', got '%s'", resp.ToolName)
	}

	// Verify browser got correct args
	if browserTool.executedCmd != "navigate" {
		t.Fatalf("Expected command 'navigate', got '%s'", browserTool.executedCmd)
	}
	if browserTool.executedURL != "https://aliexpress.com" {
		t.Fatalf("Expected URL 'https://aliexpress.com', got '%s'", browserTool.executedURL)
	}

	t.Logf("Browser args: %v", browserTool.allArgs)
	t.Logf("Response: %s", resp.Message)
}

func TestToolCallingAgent_BrowserClickBySnapshotRef(t *testing.T) {
	browserTool := &mockTool{
		name: "browser",
		desc: "Browser automation",
		schema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"command":     map[string]interface{}{"type": "string"},
				"snapshot_id": map[string]interface{}{"type": "string"},
				"ref":         map[string]interface{}{"type": "string"},
			},
			"required": []string{"command", "snapshot_id", "ref"},
		},
	}

	registry := tools.NewRegistry()
	registry.Register(browserTool)

	mockAI := &mockAIClient{
		toolCallName: "browser",
		toolCallArgs: `{"command":"click","snapshot_id":"snap-123","ref":"r7"}`,
		finalText:    "Clicked",
	}

	personality := &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	}

	agent := NewToolCallingAgent(mockAI, registry, personality)
	_, err := agent.ProcessRequest(context.Background(), "click the continue button", "")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	want := []string{"click", "snap-123", "r7"}
	if !reflect.DeepEqual(browserTool.allArgs, want) {
		t.Fatalf("browser args = %v, want %v", browserTool.allArgs, want)
	}
}

type multiToolTurnHistoryClient struct {
	callCount    int
	nextMessages []ai.ChatMessage
}

func (c *multiToolTurnHistoryClient) Complete(_ context.Context, _ []ai.Message) (string, error) {
	return "", nil
}

func (c *multiToolTurnHistoryClient) CompleteWithTools(_ context.Context, messages []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	c.callCount++
	if c.callCount > 1 {
		c.nextMessages = append([]ai.ChatMessage(nil), messages...)
		return &ai.ChatCompletionResponse{
			Choices: []struct {
				Index        int            `json:"index"`
				Message      ai.ChatMessage `json:"message"`
				FinishReason string         `json:"finish_reason"`
			}{{
				Message:      ai.ChatMessage{Role: ai.RoleAssistant, Content: "both fetches are summarized"},
				FinishReason: "stop",
			}},
		}, nil
	}

	return &ai.ChatCompletionResponse{
		Choices: []struct {
			Index        int            `json:"index"`
			Message      ai.ChatMessage `json:"message"`
			FinishReason string         `json:"finish_reason"`
		}{{
			Message: ai.ChatMessage{
				Role:    ai.RoleAssistant,
				Content: "I'll fetch both URLs for you.",
				ToolCalls: []ai.ToolCall{
					{
						ID:   "call_a",
						Type: "function",
						Function: ai.FunctionCall{
							Name:      "web_fetch",
							Arguments: `{"input":"first"}`,
						},
					},
					{
						ID:   "call_b",
						Type: "function",
						Function: ai.FunctionCall{
							Name:      "tool_two",
							Arguments: `{"input":"second"}`,
						},
					},
				},
			},
			FinishReason: "tool_calls",
		}},
	}, nil
}

func TestToolCallingAgent_PreservesMultiToolTurnWithContentInHistory(t *testing.T) {
	registry := tools.NewRegistry()
	registry.Register(&mockTool{name: "web_fetch", desc: "first tool", output: "Sample page"})
	registry.Register(&mockTool{name: "tool_two", desc: "second tool"})

	client := &multiToolTurnHistoryClient{}
	agent := NewToolCallingAgent(client, registry, &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	})

	ctx := untrusted.WithRun(t.Context())
	agent.SetToolEventCallback(func(event ToolEvent) {
		if event.Type == ToolEventStarted && event.ToolName == "tool_two" && !untrusted.Seen(ctx) {
			t.Error("first tool result must mark the run before the second tool starts")
		}
	})
	resp, err := agent.ProcessRequest(ctx, "fetch two pages", "")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}
	if resp.Message != "both fetches are summarized" {
		t.Fatalf("unexpected final message: %q", resp.Message)
	}

	wantAssistantIdx := -1
	for i, msg := range client.nextMessages {
		if msg.Role == ai.RoleAssistant && len(msg.ToolCalls) == 2 {
			wantAssistantIdx = i
			if msg.Content != "I'll fetch both URLs for you." {
				t.Fatalf("assistant content = %q, want preserved commentary", msg.Content)
			}
			if msg.ToolCalls[0].ID != "call_a" || msg.ToolCalls[1].ID != "call_b" {
				t.Fatalf("unexpected tool call ids: %+v", msg.ToolCalls)
			}
			break
		}
	}
	if wantAssistantIdx < 0 {
		t.Fatalf("no single assistant message with two tool calls in follow-up history: %+v", client.nextMessages)
	}

	if wantAssistantIdx+2 >= len(client.nextMessages) {
		t.Fatalf("expected tool results after assistant turn, got %d messages from index %d", len(client.nextMessages)-wantAssistantIdx, wantAssistantIdx)
	}
	if client.nextMessages[wantAssistantIdx+1].Role != ai.RoleTool || client.nextMessages[wantAssistantIdx+1].ToolCallID != "call_a" {
		t.Fatalf("first tool result missing or mis-paired: %+v", client.nextMessages[wantAssistantIdx+1])
	}
	if client.nextMessages[wantAssistantIdx+2].Role != ai.RoleTool || client.nextMessages[wantAssistantIdx+2].ToolCallID != "call_b" {
		t.Fatalf("second tool result missing or mis-paired: %+v", client.nextMessages[wantAssistantIdx+2])
	}
	assistantToolTurns := 0
	for _, msg := range client.nextMessages {
		if msg.Role == ai.RoleAssistant && len(msg.ToolCalls) > 0 {
			assistantToolTurns++
		}
	}
	if assistantToolTurns != 1 {
		t.Fatalf("expected exactly one assistant tool-call turn in follow-up history, got %d", assistantToolTurns)
	}
}

type multiToolTurnStreamingClient struct {
	callCount    int
	nextMessages []ai.ChatMessage
}

func (c *multiToolTurnStreamingClient) Complete(_ context.Context, _ []ai.Message) (string, error) {
	return "", nil
}

func (c *multiToolTurnStreamingClient) CompleteWithTools(context.Context, []ai.ChatMessage, []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	return nil, errors.New("streaming client should not use buffered CompleteWithTools")
}

func (c *multiToolTurnStreamingClient) CompleteStream(context.Context, []ai.Message) <-chan ai.StreamChunk {
	ch := make(chan ai.StreamChunk)
	close(ch)
	return ch
}

func (c *multiToolTurnStreamingClient) CompleteStreamWithTools(_ context.Context, messages []ai.ChatMessage, _ []ai.ToolDefinition) <-chan ai.StreamChunk {
	c.callCount++
	ch := make(chan ai.StreamChunk, 4)
	if c.callCount > 1 {
		c.nextMessages = append([]ai.ChatMessage(nil), messages...)
		ch <- ai.StreamChunk{Content: "both fetches are summarized"}
		ch <- ai.StreamChunk{Done: true}
		close(ch)
		return ch
	}

	toolCalls := []ai.ToolCall{
		{ID: "call_a", Type: "function", Function: ai.FunctionCall{Name: "tool_one", Arguments: `{"input":"first"}`}},
		{ID: "call_b", Type: "function", Function: ai.FunctionCall{Name: "tool_two", Arguments: `{"input":"second"}`}},
	}
	ch <- ai.StreamChunk{Content: "I'll fetch both URLs for you."}
	ch <- ai.StreamChunk{ToolCalls: toolCalls, Done: true}
	close(ch)
	return ch
}

func TestToolCallingAgent_PreservesMultiToolTurnWithContentInStreamingHistory(t *testing.T) {
	registry := tools.NewRegistry()
	registry.Register(&mockTool{name: "tool_one", desc: "first tool"})
	registry.Register(&mockTool{name: "tool_two", desc: "second tool"})

	client := &multiToolTurnStreamingClient{}
	agent := NewToolCallingAgent(client, registry, &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	})
	agent.SetDeltaCallback(func(string) {})

	resp, err := agent.ProcessRequest(context.Background(), "fetch two pages", "")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}
	if resp.Message != "both fetches are summarized" {
		t.Fatalf("unexpected final message: %q", resp.Message)
	}

	wantAssistantIdx := -1
	for i, msg := range client.nextMessages {
		if msg.Role == ai.RoleAssistant && len(msg.ToolCalls) == 2 {
			wantAssistantIdx = i
			if msg.Content != "I'll fetch both URLs for you." {
				t.Fatalf("assistant content = %q, want preserved commentary", msg.Content)
			}
			break
		}
	}
	if wantAssistantIdx < 0 {
		t.Fatalf("no single assistant message with two tool calls in streaming follow-up history: %+v", client.nextMessages)
	}
	if client.nextMessages[wantAssistantIdx+1].ToolCallID != "call_a" || client.nextMessages[wantAssistantIdx+2].ToolCallID != "call_b" {
		t.Fatalf("tool results mis-paired after streaming turn: %+v", client.nextMessages[wantAssistantIdx:])
	}
}

func TestToolCallingAgent_MaxToolCallsStopsFurtherExecution(t *testing.T) {
	registry := tools.NewRegistry()
	first := &mockTool{name: "tool_one", desc: "first tool"}
	second := &mockTool{name: "tool_two", desc: "second tool"}
	registry.Register(first)
	registry.Register(second)

	agent := NewToolCallingAgent(&budgetAIClient{}, registry, &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	})
	agent.SetMaxToolCalls(1)

	resp, err := agent.ProcessRequest(context.Background(), "use both tools", "")

	// ProcessRequest must return a BudgetExceededError when the budget stops the run.
	var budgetErr *delegation.BudgetExceededError
	if !errors.As(err, &budgetErr) {
		t.Fatalf("expected BudgetExceededError, got %v", err)
	}
	if budgetErr.Reason != delegation.LimitToolCalls {
		t.Fatalf("expected LimitToolCalls reason, got %q", budgetErr.Reason)
	}

	if !strings.Contains(resp.Message, "Reached tool-call budget") {
		t.Fatalf("expected tool budget warning, got %q", resp.Message)
	}
	if !strings.Contains(resp.Message, "OK: executed tool_one") {
		t.Fatalf("tool-call budget fallback discarded tool output:\n%s", resp.Message)
	}
	if !resp.BudgetExceeded {
		t.Fatal("expected BudgetExceeded = true")
	}
	if resp.ToolCallsUsed != 1 {
		t.Fatalf("expected ToolCallsUsed = 1, got %d", resp.ToolCallsUsed)
	}
	if len(first.allArgs) == 0 {
		t.Fatal("expected first tool to execute")
	}
	if len(second.allArgs) != 0 {
		t.Fatalf("expected second tool to be skipped, got args %v", second.allArgs)
	}
}

func TestToolCallingAgent_ExactLimitCompletionIsNotBudgetExceeded(t *testing.T) {
	// When the model uses exactly maxToolCalls tools and then gives a normal
	// final text response, the run completed successfully — BudgetExceeded
	// should be false and no error should be returned.
	registry := tools.NewRegistry()
	registry.Register(&mockTool{name: "browser", desc: "browser"})

	mockAI := &mockAIClient{
		toolCallName: "browser",
		toolCallArgs: `{"command":"navigate"}`,
		finalText:    "All done!",
	}

	agent := NewToolCallingAgent(mockAI, registry, &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	})
	agent.SetMaxToolCalls(1) // exactly 1 tool call allowed

	resp, err := agent.ProcessRequest(context.Background(), "navigate", "")
	if err != nil {
		t.Fatalf("exact-limit completion should not return error, got %v", err)
	}
	if resp.BudgetExceeded {
		t.Fatal("exact-limit completion should not set BudgetExceeded")
	}
	if resp.Message != "All done!" {
		t.Fatalf("unexpected message: %q", resp.Message)
	}
	if resp.ToolCallsUsed != 1 {
		t.Fatalf("expected ToolCallsUsed = 1, got %d", resp.ToolCallsUsed)
	}
}

func TestToolCallingAgent_FileRead(t *testing.T) {
	fileTool := &mockTool{
		name: "file",
		desc: "File operations",
		schema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"command": map[string]interface{}{"type": "string"},
				"path":    map[string]interface{}{"type": "string"},
			},
			"required": []string{"command", "path"},
		},
	}

	registry := tools.NewRegistry()
	registry.Register(fileTool)

	mockAI := &mockAIClient{
		toolCallName: "file",
		toolCallArgs: `{"command":"read","path":"SOUL.md"}`,
		finalText:    "Here's the content of SOUL.md",
	}

	personality := &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	}

	agent := NewToolCallingAgent(mockAI, registry, personality)
	resp, err := agent.ProcessRequest(context.Background(), "read SOUL.md", "")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if fileTool.executedCmd != "read" {
		t.Fatalf("Expected command 'read', got '%s'", fileTool.executedCmd)
	}
	if fileTool.executedURL != "SOUL.md" {
		t.Fatalf("Expected path 'SOUL.md', got '%s'", fileTool.executedURL)
	}

	t.Logf("File args: %v", fileTool.allArgs)
	t.Logf("Response: %s", resp.Message)
}

func TestToolCallingAgent_MessageTool(t *testing.T) {
	msgTool := &mockTool{
		name: "message",
		desc: "Send messages",
		schema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"to":   map[string]interface{}{"type": "string"},
				"text": map[string]interface{}{"type": "string"},
			},
			"required": []string{"to", "text"},
		},
	}

	registry := tools.NewRegistry()
	registry.Register(msgTool)

	mockAI := &mockAIClient{
		toolCallName: "message",
		toolCallArgs: `{"to":"wife","text":"I'll be late"}`,
		finalText:    "Message sent!",
	}

	personality := &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	}

	agent := NewToolCallingAgent(mockAI, registry, personality)
	resp, err := agent.ProcessRequest(context.Background(), "tell wife I'll be late", "")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if msgTool.executedCmd != "wife" {
		t.Fatalf("Expected 'to' = 'wife', got '%s'", msgTool.executedCmd)
	}
	if msgTool.executedURL != "I'll be late" {
		t.Fatalf("Expected text 'I'll be late', got '%s'", msgTool.executedURL)
	}

	t.Logf("Message args: %v", msgTool.allArgs)
	t.Logf("Response: %s", resp.Message)
}

func TestToolCallingAgent_MemorySearchTool(t *testing.T) {
	memSearchTool := &mockTool{
		name: "memory_search",
		desc: "Search markdown memory chunks",
		schema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"query": map[string]interface{}{"type": "string"},
				"limit": map[string]interface{}{"type": "integer"},
			},
			"required": []string{"query"},
		},
	}

	registry := tools.NewRegistry()
	registry.Register(memSearchTool)

	mockAI := &mockAIClient{
		toolCallName: "memory_search",
		toolCallArgs: `{"query":"past decisions on memory v2","limit":3}`,
		finalText:    "Here are relevant memories.",
	}

	personality := &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	}

	agent := NewToolCallingAgent(mockAI, registry, personality)
	_, err := agent.ProcessRequest(context.Background(), "what did we decide about memory?", "")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if memSearchTool.executedCmd != "past decisions on memory v2" {
		t.Fatalf("unexpected query arg: %q", memSearchTool.executedCmd)
	}
	if memSearchTool.executedURL != "3" {
		t.Fatalf("unexpected limit arg: %q", memSearchTool.executedURL)
	}
}

func TestToolCallingAgent_MemoryGetTool(t *testing.T) {
	memGetTool := &mockTool{
		name: "memory_get",
		desc: "Read markdown memory sections",
		schema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"source":      map[string]interface{}{"type": "string"},
				"header_path": map[string]interface{}{"type": "string"},
			},
			"required": []string{"source"},
		},
	}

	registry := tools.NewRegistry()
	registry.Register(memGetTool)

	mockAI := &mockAIClient{
		toolCallName: "memory_get",
		toolCallArgs: `{"source":"MEMORY.md","header_path":"Projects > OK Gobot"}`,
		finalText:    "Loaded that section.",
	}

	personality := &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	}

	agent := NewToolCallingAgent(mockAI, registry, personality)
	_, err := agent.ProcessRequest(context.Background(), "open the project section", "")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if memGetTool.executedCmd != "MEMORY.md" {
		t.Fatalf("unexpected source arg: %q", memGetTool.executedCmd)
	}
	if memGetTool.executedURL != "Projects > OK Gobot" {
		t.Fatalf("unexpected header_path arg: %q", memGetTool.executedURL)
	}
}

func TestToolCallingAgent_NoToolCall(t *testing.T) {
	registry := tools.NewRegistry()

	mockAI := &mockAIClient{
		finalText: "Hello! How can I help you?",
	}

	personality := &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	}

	agent := NewToolCallingAgent(mockAI, registry, personality)
	resp, err := agent.ProcessRequest(context.Background(), "hello", "")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if resp.ToolUsed {
		t.Fatal("Expected no tool to be used")
	}
	if resp.Message != "Hello! How can I help you?" {
		t.Fatalf("Unexpected message: %s", resp.Message)
	}
}

func TestToolSchemaGeneration(t *testing.T) {
	browserTool := &mockTool{
		name: "browser",
		desc: "Browser tool",
		schema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"command": map[string]interface{}{
					"type": "string",
					"enum": []string{"navigate", "click"},
				},
				"url": map[string]interface{}{
					"type": "string",
				},
			},
			"required": []string{"command"},
		},
	}

	registry := tools.NewRegistry()
	registry.Register(browserTool)

	defs := tools.ToOpenAITools(registry.List())
	if len(defs) != 1 {
		t.Fatalf("Expected 1 tool definition, got %d", len(defs))
	}

	def := defs[0]
	if def.Function.Name != "browser" {
		t.Fatalf("Expected name 'browser', got '%s'", def.Function.Name)
	}

	// Verify schema is the custom one, not default
	var schema map[string]interface{}
	if err := json.Unmarshal(def.Function.Parameters, &schema); err != nil {
		t.Fatalf("Failed to parse schema: %v", err)
	}

	props, ok := schema["properties"].(map[string]interface{})
	if !ok {
		t.Fatal("Expected properties in schema")
	}

	if _, hasCommand := props["command"]; !hasCommand {
		t.Fatal("Expected 'command' in schema properties")
	}
	if _, hasURL := props["url"]; !hasURL {
		t.Fatal("Expected 'url' in schema properties")
	}
	// Should NOT have default "input" field
	if _, hasInput := props["input"]; hasInput {
		t.Fatal("Should not have default 'input' field when custom schema is provided")
	}

	t.Logf("Schema: %s", string(def.Function.Parameters))
}

func TestToolCallingAgent_EventCallback(t *testing.T) {
	browserTool := &mockTool{
		name: "browser",
		desc: "Browser automation",
		schema: map[string]interface{}{
			"type":       "object",
			"properties": map[string]interface{}{"command": map[string]interface{}{"type": "string"}},
			"required":   []string{"command"},
		},
	}

	registry := tools.NewRegistry()
	registry.Register(browserTool)

	mockAI := &mockAIClient{
		toolCallName: "browser",
		toolCallArgs: `{"command":"navigate","url":"https://example.com"}`,
		finalText:    "Done",
	}

	personality := &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	}

	ta := NewToolCallingAgent(mockAI, registry, personality)

	var events []ToolEvent
	ta.SetToolEventCallback(func(e ToolEvent) {
		events = append(events, e)
	})

	_, err := ta.ProcessRequest(context.Background(), "navigate to example.com", "")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if len(events) != 2 {
		t.Fatalf("expected 2 events (started + finished), got %d", len(events))
	}
	if events[0].Type != ToolEventStarted || events[0].ToolName != "browser" {
		t.Errorf("unexpected started event: %+v", events[0])
	}
	if events[1].Type != ToolEventFinished || events[1].ToolName != "browser" {
		t.Errorf("unexpected finished event: %+v", events[1])
	}
	if events[1].Err != nil {
		t.Errorf("expected no error in finished event, got %v", events[1].Err)
	}
}

func TestToolCallingAgent_EventCallbackIncludesFullOutput(t *testing.T) {
	fullOutput := `{"match":true,"feedback":"` + strings.Repeat("verbose ", 60) + `","screenshot_path":"/tmp/proof.png"}`
	registry := tools.NewRegistry()
	registry.Register(&mockTool{
		name:   "frontend_verify",
		desc:   "Verify frontend",
		schema: map[string]interface{}{"type": "object"},
		output: fullOutput,
	})

	mockAI := &mockAIClient{
		toolCallName: "frontend_verify",
		toolCallArgs: `{"url":"http://localhost:3000"}`,
		finalText:    "Done",
	}

	ta := NewToolCallingAgent(mockAI, registry, &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	})
	var events []ToolEvent
	ta.SetToolEventCallback(func(e ToolEvent) {
		events = append(events, e)
	})

	_, err := ta.ProcessRequest(context.Background(), "verify UI", "")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(events))
	}
	finished := events[1]
	if finished.Type != ToolEventFinished || finished.ToolName != "frontend_verify" {
		t.Fatalf("unexpected finished event: %+v", finished)
	}
	if finished.Output == fullOutput || strings.Contains(finished.Output, "screenshot_path") {
		t.Fatalf("display output was not truncated before screenshot path: %q", finished.Output)
	}
	if finished.FullOutput != fullOutput || !strings.Contains(finished.FullOutput, "screenshot_path") {
		t.Fatalf("full output did not preserve raw tool result: %q", finished.FullOutput)
	}
}

func TestToolCallingAgent_EventCallbackIncludesPolicyDenial(t *testing.T) {
	registry := tools.NewRegistry()
	registry.Register(&mockTool{
		name:   "web_fetch",
		desc:   "Fetch URL",
		schema: map[string]interface{}{"type": "object"},
	})
	registry = tools.ApplyPolicy(registry, &tools.CapabilityPolicy{
		Shell:            true,
		Network:          true,
		Cron:             true,
		MemoryWrite:      true,
		Spawn:            true,
		NetworkAllowlist: []string{"github.com"},
	})

	mockAI := &mockAIClient{
		toolCallName: "web_fetch",
		toolCallArgs: `{"url":"https://evil.com"}`,
		finalText:    "Denied host was reported",
	}

	ta := NewToolCallingAgent(mockAI, registry, &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	})

	var events []ToolEvent
	ta.SetToolEventCallback(func(e ToolEvent) {
		events = append(events, e)
	})

	resp, err := ta.ProcessRequest(context.Background(), "fetch evil.com", "")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}
	if resp == nil || !resp.ToolUsed {
		t.Fatalf("expected tool use in response, got %#v", resp)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(events))
	}
	finished := events[1]
	if finished.Type != ToolEventFinished || finished.ToolName != "web_fetch" {
		t.Fatalf("unexpected finished event: %+v", finished)
	}
	if finished.Denial == nil {
		t.Fatalf("expected denial on finished event, got %+v", finished)
	}
	if finished.Denial.Family != "network" || !strings.Contains(finished.Output, "DENIED:") {
		t.Fatalf("expected network denial output, got denial=%+v output=%q", finished.Denial, finished.Output)
	}
}

func TestToolCallingAgent_ProcessRequestWithContentVisionEnabled(t *testing.T) {
	registry := tools.NewRegistry()
	client := &recordingAIClient{
		finalText:      "done",
		supportsVision: true,
	}
	agent := NewToolCallingAgent(client, registry, &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	})

	userBlocks := []ai.ContentBlock{
		{
			Type: "image",
			Source: &ai.ContentSource{
				Type:      "base64",
				MediaType: "image/jpeg",
				Data:      "aGVsbG8=",
			},
		},
		{Type: "text", Text: "describe this image"},
	}

	_, err := agent.ProcessRequestWithContent(context.Background(), "[Photo attached: ...]", userBlocks, "", nil)
	if err != nil {
		t.Fatalf("ProcessRequestWithContent failed: %v", err)
	}

	if len(client.lastMessages) == 0 {
		t.Fatal("expected recorded messages")
	}

	user := client.lastMessages[len(client.lastMessages)-1]
	if user.Role != ai.RoleUser {
		t.Fatalf("expected last message role user, got %s", user.Role)
	}
	if len(user.ContentBlocks) != 2 {
		t.Fatalf("expected multimodal content blocks to be preserved, got %d", len(user.ContentBlocks))
	}
}

func TestToolCallingAgent_ProcessRequestWithContentVisionDisabledFallsBackToText(t *testing.T) {
	registry := tools.NewRegistry()
	client := &recordingAIClient{
		finalText:      "done",
		supportsVision: false,
	}
	agent := NewToolCallingAgent(client, registry, &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	})

	result, err := agent.ProcessRequestWithContent(context.Background(), "[Photo attached: fallback]", []ai.ContentBlock{
		{Type: "image"},
		{Type: "text", Text: "caption"},
	}, "", nil)
	if err != nil {
		t.Fatalf("ProcessRequestWithContent failed: %v", err)
	}

	user := client.lastMessages[len(client.lastMessages)-1]
	if !strings.Contains(user.Content, "caption") {
		t.Errorf("non-vision path lost caption: %q", user.Content)
	}
	if !strings.Contains(result.Message, "1 image could not be processed") {
		t.Errorf("non-vision path silently dropped image: %q", result.Message)
	}
	if len(user.ContentBlocks) != 0 {
		t.Fatalf("expected no multimodal blocks for non-vision client, got %d", len(user.ContentBlocks))
	}
}

type legacyPhotoClient struct {
	legacyMessages []ai.Message
}

func (*legacyPhotoClient) SupportsVision() bool { return true }

func (*legacyPhotoClient) CompleteWithTools(context.Context, []ai.ChatMessage, []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	return nil, errors.New("tool API unavailable")
}

func (client *legacyPhotoClient) Complete(_ context.Context, messages []ai.Message) (string, error) {
	client.legacyMessages = messages
	return "legacy reply", nil
}

func TestToolCallingAgent_LegacyFallbackReportsDroppedImages(t *testing.T) {
	client := &legacyPhotoClient{}
	agent := NewToolCallingAgent(client, tools.NewRegistry(), &Personality{Files: map[string]string{"IDENTITY.md": "Test Bot"}})
	result, err := agent.ProcessRequestWithContent(context.Background(), "[photos attached]", []ai.ContentBlock{
		{Type: "image"}, {Type: "text", Text: "first caption"}, {Type: "image"}, {Type: "text", Text: "second caption"},
	}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	user := client.legacyMessages[len(client.legacyMessages)-1]
	if !strings.Contains(user.Content, "first caption") || !strings.Contains(user.Content, "second caption") {
		t.Errorf("legacy fallback lost captions: %q", user.Content)
	}
	if !strings.Contains(result.Message, "2 images could not be processed") || !strings.Contains(result.Message, "legacy reply") {
		t.Errorf("legacy fallback silently dropped images: %q", result.Message)
	}
}

// slowTool simulates a tool that takes a configurable duration to complete.
type slowTool struct {
	name     string
	duration time.Duration
}

func (s *slowTool) Name() string                      { return s.name }
func (s *slowTool) Description() string               { return "slow tool for testing" }
func (s *slowTool) GetSchema() map[string]interface{} { return nil }
func (s *slowTool) Execute(ctx context.Context, args ...string) (string, error) {
	select {
	case <-time.After(s.duration):
		return "slow result", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestToolCallingAgent_FastToolNoTimeout(t *testing.T) {
	tool := &slowTool{name: "local", duration: 10 * time.Millisecond}

	registry := tools.NewRegistry()
	registry.Register(tool)

	mockAI := &mockAIClient{
		toolCallName: "local",
		toolCallArgs: `{"command":"echo hello"}`,
		finalText:    "Done",
	}

	personality := &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	}

	agent := NewToolCallingAgent(mockAI, registry, personality)

	detached := false
	agent.setToolTimeoutCallback(time.Second, func(context.Context, context.CancelFunc, string, <-chan toolResult) bool {
		detached = true
		return false
	})

	_, err := agent.ProcessRequest(context.Background(), "echo hello", "")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if detached {
		t.Fatal("fast tool should not detach")
	}
}

type failingTool struct {
	name   string
	output string
	err    error
}

func (t *failingTool) Name() string        { return t.name }
func (t *failingTool) Description() string { return "failing tool" }
func (t *failingTool) Execute(context.Context, ...string) (string, error) {
	return t.output, t.err
}

type blockingTool struct {
	name string
}

func (t *blockingTool) Name() string        { return t.name }
func (t *blockingTool) Description() string { return "blocking tool" }
func (t *blockingTool) Execute(ctx context.Context, _ ...string) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

func TestToolCallingAgent_ExecuteToolWithTimeout_PreservesToolOutputOnError(t *testing.T) {
	registry := tools.NewRegistry()
	registry.Register(&failingTool{
		name:   "local",
		output: "stderr: tests failed",
		err:    fmt.Errorf("exit status 1"),
	})

	agent := NewToolCallingAgent(nil, registry, &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	})
	agent.setToolTimeoutCallback(time.Second, func(context.Context, context.CancelFunc, string, <-chan toolResult) bool {
		return false
	})

	out, err := agent.executeToolWithTimeout(context.Background(), "local", `{"input":"go test ./..."}`)
	if err == nil {
		t.Fatal("expected tool error")
	}
	if out != "stderr: tests failed" {
		t.Fatalf("expected original tool output, got %q", out)
	}
}

func TestToolCallingAgent_ProcessRequest_PropagatesToolCancellation(t *testing.T) {
	registry := tools.NewRegistry()
	registry.Register(&blockingTool{name: "local"})

	mockAI := &mockAIClient{
		toolCallName: "local",
		toolCallArgs: `{"input":"sleep 30"}`,
		finalText:    "should not be reached",
	}

	agent := NewToolCallingAgent(mockAI, registry, &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	})
	agent.setToolTimeoutCallback(time.Second, func(context.Context, context.CancelFunc, string, <-chan toolResult) bool {
		return false
	})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	if _, err := agent.ProcessRequest(ctx, "run long command", ""); err == nil {
		t.Fatal("expected cancellation to propagate")
	} else if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestToolCallingAgent_ProcessRequest_DoesNotTreatWrappedToolTimeoutAsRunCancellation(t *testing.T) {
	registry := tools.NewRegistry()
	registry.Register(&failingTool{
		name:   "browser",
		output: "timeout waiting for element",
		err:    fmt.Errorf("timeout waiting for element: %w", context.DeadlineExceeded),
	})

	mockAI := &mockAIClient{
		toolCallName: "browser",
		toolCallArgs: `{"input":"wait"}`,
		finalText:    "I hit a browser timeout and can retry with a different selector.",
	}

	agent := NewToolCallingAgent(mockAI, registry, &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	})
	agent.setToolTimeoutCallback(time.Second, func(context.Context, context.CancelFunc, string, <-chan toolResult) bool {
		return false
	})

	resp, err := agent.ProcessRequest(context.Background(), "wait for selector", "")
	if err != nil {
		t.Fatalf("expected tool timeout to stay recoverable, got %v", err)
	}
	if resp.Message != "I hit a browser timeout and can retry with a different selector." {
		t.Fatalf("unexpected response message %q", resp.Message)
	}
	if resp.ToolResult != "timeout waiting for element" {
		t.Fatalf("expected tool output to be preserved, got %q", resp.ToolResult)
	}
}

type endlessToolCallClient struct{}

func (c *endlessToolCallClient) Complete(_ context.Context, _ []ai.Message) (string, error) {
	return "", nil
}

func (c *endlessToolCallClient) CompleteWithTools(_ context.Context, _ []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	return &ai.ChatCompletionResponse{
		Choices: []struct {
			Index        int            `json:"index"`
			Message      ai.ChatMessage `json:"message"`
			FinishReason string         `json:"finish_reason"`
		}{
			{
				Message: ai.ChatMessage{
					Role: ai.RoleAssistant,
					ToolCalls: []ai.ToolCall{{
						ID:   "call_loop",
						Type: "function",
						Function: ai.FunctionCall{
							Name:      "browser",
							Arguments: `{"command":"navigate","url":"https://example.com"}`,
						},
					}},
				},
				FinishReason: "tool_calls",
			},
		},
	}, nil
}

func TestIterationBudget(t *testing.T) {
	if got := iterationBudget(0); got != defaultMaxIterations {
		t.Fatalf("iterationBudget(0) = %d, want %d", got, defaultMaxIterations)
	}
	if got := iterationBudget(10); got != defaultMaxIterations {
		t.Fatalf("iterationBudget(10) = %d, want the chat runaway guard %d", got, defaultMaxIterations)
	}
	if got := iterationBudget(150); got != 151 {
		t.Fatalf("iterationBudget(150) = %d, want 151 so a browser_task job can spend 150 calls and still write an answer", got)
	}
}

func TestToolCallingAgent_IterationBudgetSynthesizesFindings(t *testing.T) {
	registry := tools.NewRegistry()
	registry.Register(&mockTool{
		name:   "browser",
		desc:   "Browser automation",
		output: "Yoga Slim 7 13, ₪4290, https://www.zap.co.il/listing/123",
		schema: map[string]interface{}{
			"type":       "object",
			"properties": map[string]interface{}{"command": map[string]interface{}{"type": "string"}},
		},
	})

	client := &synthesizeOnBudgetClient{}
	agent := NewToolCallingAgent(client, registry, &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	})
	agent.iterationLimit = 3

	resp, err := agent.ProcessRequest(context.Background(), "find a 13 inch laptop", "")
	if err != nil {
		t.Fatalf("ProcessRequest: %v", err)
	}
	if resp.IsFallback {
		t.Fatal("synthesized findings must not be marked as a fallback")
	}
	if !strings.Contains(resp.Message, "Yoga Slim 7") {
		t.Fatalf("synthesized answer missing listings:\n%s", resp.Message)
	}
	if client.calls != 4 {
		t.Fatalf("calls = %d, want 4 (3 tool loops + 1 synthesis)", client.calls)
	}
}

func TestToolCallingAgent_DoesNotUseFalseCompletedFallback(t *testing.T) {
	registry := tools.NewRegistry()
	registry.Register(&mockTool{
		name:   "browser",
		desc:   "Browser automation",
		output: "live seller page: ThinkPad X13, ₪3890",
		schema: map[string]interface{}{
			"type":       "object",
			"properties": map[string]interface{}{"command": map[string]interface{}{"type": "string"}},
		},
	})

	agent := NewToolCallingAgent(&endlessToolCallClient{}, registry, &Personality{
		Files: map[string]string{"IDENTITY.md": "Test Bot"},
	})
	agent.iterationLimit = 3

	resp, err := agent.ProcessRequest(context.Background(), "loop", "")
	if err != nil {
		t.Fatalf("ProcessRequest failed: %v", err)
	}

	if strings.Contains(resp.Message, "I've completed the requested actions.") {
		t.Fatalf("should not emit false completion fallback: %q", resp.Message)
	}
	if !resp.IsFallback {
		t.Fatalf("expected IsFallback=true for empty model response")
	}
	if !resp.ToolUsed {
		t.Fatalf("expected ToolUsed=true")
	}
	if !strings.Contains(resp.Message, "ThinkPad X13") {
		t.Fatalf("iteration-limit fallback discarded extracted listings:\n%s", resp.Message)
	}
}

type synthesizeOnBudgetClient struct {
	calls int
}

func (c *synthesizeOnBudgetClient) Complete(_ context.Context, _ []ai.Message) (string, error) {
	return "", nil
}

func (c *synthesizeOnBudgetClient) CompleteWithTools(_ context.Context, messages []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	c.calls++
	if len(messages) > 0 && strings.Contains(messages[len(messages)-1].Content, "iteration budget") {
		return &ai.ChatCompletionResponse{
			Choices: []struct {
				Index        int            `json:"index"`
				Message      ai.ChatMessage `json:"message"`
				FinishReason string         `json:"finish_reason"`
			}{{
				Message:      ai.ChatMessage{Role: ai.RoleAssistant, Content: "Yoga Slim 7 13, ₪4290 at zap.co.il"},
				FinishReason: "stop",
			}},
		}, nil
	}
	return (&endlessToolCallClient{}).CompleteWithTools(context.Background(), messages, nil)
}
