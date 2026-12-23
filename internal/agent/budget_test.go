package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/delegation"
	"ok-gobot/internal/gateway"
	"ok-gobot/internal/tools"
)

// scriptedClient replays responses; the last one repeats.
type scriptedClient struct {
	responses     []*ai.ChatCompletionResponse
	err           error
	legacy        []string
	calls         int
	legacyCalls   int
	lastToolReply string
}

func (c *scriptedClient) Complete(context.Context, []ai.Message) (string, error) {
	reply := c.legacy[min(c.legacyCalls, len(c.legacy)-1)]
	c.legacyCalls++
	return reply, nil
}

func (c *scriptedClient) CompleteWithTools(_ context.Context, messages []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	if last := messages[len(messages)-1]; last.Role == ai.RoleTool {
		c.lastToolReply = last.Content
	}
	index := min(c.calls, len(c.responses)-1)
	c.calls++
	if c.err != nil {
		return nil, c.err
	}
	return c.responses[index], nil
}

func scriptedTurn(text, tool string, usage *ai.TokenUsage) *ai.ChatCompletionResponse {
	response := &ai.ChatCompletionResponse{Usage: usage}
	response.Choices = append(response.Choices, struct {
		Index        int            `json:"index"`
		Message      ai.ChatMessage `json:"message"`
		FinishReason string         `json:"finish_reason"`
	}{Message: ai.ChatMessage{Role: ai.RoleAssistant, Content: text}, FinishReason: "stop"})
	if tool != "" {
		response.Choices[0].FinishReason = "tool_calls"
		response.Choices[0].Message.ToolCalls = []ai.ToolCall{{
			ID: "call", Type: "function",
			Function: ai.FunctionCall{Name: tool, Arguments: `{"input":"x"}`},
		}}
	}
	return response
}

type countingTool struct {
	name  string
	calls int
}

func (c *countingTool) Name() string        { return c.name }
func (c *countingTool) Description() string { return "test tool" }
func (c *countingTool) Execute(context.Context, ...string) (string, error) {
	c.calls++
	return "tool output", nil
}

func newBudgetTestAgent(t *testing.T, client ai.Client, tool tools.Tool, cfg gateway.Config, scope gateway.Scope) *ToolCallingAgent {
	t.Helper()
	gw, err := gateway.New(cfg)
	if err != nil {
		t.Fatalf("gateway.New() failed: %v", err)
	}
	registry := tools.NewRegistry()
	registry.Register(tool)
	a := NewToolCallingAgent(client, registry, &Personality{})
	a.SetModel("m")
	a.SetGateway(gw, scope)
	return a
}

func usage(prompt, completion int) *ai.TokenUsage {
	return &ai.TokenUsage{PromptTokens: prompt, CompletionTokens: completion, TotalTokens: prompt + completion}
}

func TestGatewayStopsRunAtTokenAndCostCaps(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		limits gateway.Limits
		reason delegation.LimitReason
	}{
		"run tokens":   {gateway.Limits{MaxTokensPerRun: 20}, delegation.LimitTokens},
		"daily tokens": {gateway.Limits{DailyTokens: 20}, delegation.LimitTokens},
		"daily cost":   {gateway.Limits{DailyCostUSD: 20}, delegation.LimitCost},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := &scriptedClient{responses: []*ai.ChatCompletionResponse{scriptedTurn("", "probe", usage(8, 2))}}
			tool := &countingTool{name: "probe"}
			a := newBudgetTestAgent(t, client, tool, gateway.Config{
				Limits: tt.limits,
				Rates:  map[string]gateway.Rate{"m": {InputPerMTok: 1e6, OutputPerMTok: 1e6}},
			}, gateway.Scope{ChatID: 1})

			result, err := a.ProcessRequest(context.Background(), "go", "")
			var stopped *delegation.BudgetExceededError
			if !errors.Is(err, gateway.ErrBudgetExceeded) || !errors.As(err, &stopped) || stopped.Reason != tt.reason {
				t.Fatalf("error = %v, want %s budget stop", err, tt.reason)
			}
			// The second turn reaches the cap, so its tool call must not run.
			if client.calls != 2 || tool.calls != 1 {
				t.Fatalf("model calls = %d, tool calls = %d, want 2 and 1", client.calls, tool.calls)
			}
			if result == nil || !result.BudgetExceeded || result.ToolCallsUsed != 1 ||
				!strings.Contains(result.Message, "budget exceeded") || !strings.Contains(result.Message, "tool output") {
				t.Fatalf("result = %+v", result)
			}
		})
	}
}

func TestGatewayExhaustedDailyBudgetPreventsModelCall(t *testing.T) {
	t.Parallel()

	client := &scriptedClient{responses: []*ai.ChatCompletionResponse{scriptedTurn("answer", "", usage(8, 2))}}
	a := newBudgetTestAgent(t, client, &countingTool{name: "probe"}, gateway.Config{Limits: gateway.Limits{DailyTokens: 10}}, gateway.Scope{})

	// The answer that crosses the cap is already paid for and is delivered.
	result, err := a.ProcessRequest(context.Background(), "go", "")
	if err != nil || result.Message != "answer" {
		t.Fatalf("first run = %+v, %v", result, err)
	}
	if _, err = a.ProcessRequest(context.Background(), "go", ""); !errors.Is(err, gateway.ErrBudgetExceeded) {
		t.Fatalf("second run error = %v", err)
	}
	if client.calls != 1 {
		t.Fatalf("model calls = %d, want 1", client.calls)
	}
}

func TestGatewayRunBudgetResetsBetweenRequests(t *testing.T) {
	t.Parallel()

	client := &scriptedClient{responses: []*ai.ChatCompletionResponse{scriptedTurn("answer", "", usage(8, 2))}}
	a := newBudgetTestAgent(t, client, &countingTool{name: "probe"}, gateway.Config{Limits: gateway.Limits{MaxTokensPerRun: 10}}, gateway.Scope{})
	for range 2 {
		if _, err := a.ProcessRequest(context.Background(), "go", ""); err != nil {
			t.Fatalf("ProcessRequest() failed: %v", err)
		}
	}
}

func TestGatewayChargesEstimateWhenUsageIsMissing(t *testing.T) {
	t.Parallel()

	client := &scriptedClient{responses: []*ai.ChatCompletionResponse{scriptedTurn("", "probe", nil)}}
	tool := &countingTool{name: "probe"}
	a := newBudgetTestAgent(t, client, tool, gateway.Config{Limits: gateway.Limits{MaxTokensPerRun: 1}}, gateway.Scope{})
	if _, err := a.ProcessRequest(context.Background(), "go", ""); !errors.Is(err, gateway.ErrBudgetExceeded) {
		t.Fatalf("error = %v", err)
	}
	if client.calls != 1 || tool.calls != 0 {
		t.Fatalf("model calls = %d, tool calls = %d", client.calls, tool.calls)
	}
}

func TestGatewayDeniesToolBeforeInvocation(t *testing.T) {
	t.Parallel()

	client := &scriptedClient{responses: []*ai.ChatCompletionResponse{
		scriptedTurn("", "probe", usage(1, 1)),
		scriptedTurn("done", "", usage(1, 1)),
	}}
	tool := &countingTool{name: "probe"}
	a := newBudgetTestAgent(t, client, tool, gateway.Config{DefaultPolicy: gateway.ToolPolicy{Deny: []string{"probe"}}}, gateway.Scope{})
	var denial *tools.ToolDenial
	a.SetToolEventCallback(func(event ToolEvent) {
		if event.Type == ToolEventFinished {
			denial = event.Denial
		}
	})

	result, err := a.ProcessRequest(context.Background(), "go", "")
	if err != nil || result.Message != "done" {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if tool.calls != 0 {
		t.Fatal("denied tool was invoked")
	}
	if denial == nil || denial.Family != "gateway" || !strings.Contains(client.lastToolReply, "DENIED") {
		t.Fatalf("denial = %+v, model saw %q", denial, client.lastToolReply)
	}
}

func TestGatewayRefusesAutonomousRunWithoutCaps(t *testing.T) {
	t.Parallel()

	client := &scriptedClient{responses: []*ai.ChatCompletionResponse{scriptedTurn("answer", "", usage(1, 1))}}
	a := newBudgetTestAgent(t, client, &countingTool{name: "probe"}, gateway.Config{}, gateway.Scope{Autonomous: true})
	result, err := a.ProcessRequest(context.Background(), "go", "")
	if !errors.Is(err, gateway.ErrAutonomyBudgetRequired) {
		t.Fatalf("error = %v", err)
	}
	if client.calls != 0 || result == nil || result.BudgetExceeded {
		t.Fatalf("model calls = %d, result = %+v", client.calls, result)
	}
}

func TestGatewayCoversLegacyFallback(t *testing.T) {
	t.Parallel()

	const call = `{"tool":"probe","args":{"input":"x"}}`
	newClient := func() *scriptedClient {
		return &scriptedClient{
			responses: []*ai.ChatCompletionResponse{nil},
			err:       errors.New("tools unsupported"),
			legacy:    []string{call, "done"},
		}
	}

	client, tool := newClient(), &countingTool{name: "probe"}
	a := newBudgetTestAgent(t, client, tool, gateway.Config{Limits: gateway.Limits{DailyTokens: 1}}, gateway.Scope{})
	if _, err := a.ProcessRequest(context.Background(), "go", ""); !errors.Is(err, gateway.ErrBudgetExceeded) {
		t.Fatalf("error = %v", err)
	}
	if client.legacyCalls != 1 || tool.calls != 0 {
		t.Fatalf("legacy calls = %d, tool calls = %d", client.legacyCalls, tool.calls)
	}

	client, tool = newClient(), &countingTool{name: "probe"}
	a = newBudgetTestAgent(t, client, tool, gateway.Config{DefaultPolicy: gateway.ToolPolicy{Deny: []string{"probe"}}}, gateway.Scope{})
	result, err := a.ProcessRequest(context.Background(), "go", "")
	if err != nil || !strings.Contains(result.Message, "deny list") || tool.calls != 0 {
		t.Fatalf("result = %+v, %v, tool calls = %d", result, err, tool.calls)
	}
}
