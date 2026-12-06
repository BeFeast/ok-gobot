package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/tools"
)

// scriptedAIClient returns one tool call, then whatever texts the script lists,
// one per subsequent round-trip.
type scriptedAIClient struct {
	toolName    string
	toolArgs    string
	finalTexts  []string
	calls       int
	lastMessage string
}

func (c *scriptedAIClient) Complete(context.Context, []ai.Message) (string, error) {
	return "", nil
}

func (c *scriptedAIClient) SupportsVision() bool { return false }

func (c *scriptedAIClient) chatResponse(msg ai.ChatMessage, finish string) *ai.ChatCompletionResponse {
	return &ai.ChatCompletionResponse{
		Choices: []struct {
			Index        int            `json:"index"`
			Message      ai.ChatMessage `json:"message"`
			FinishReason string         `json:"finish_reason"`
		}{{Message: msg, FinishReason: finish}},
	}
}

func (c *scriptedAIClient) CompleteWithTools(_ context.Context, messages []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	c.calls++
	if len(messages) > 0 {
		c.lastMessage = messages[len(messages)-1].Content
	}
	if c.calls == 1 {
		return c.chatResponse(ai.ChatMessage{
			Role: "assistant",
			ToolCalls: []ai.ToolCall{{
				ID: "call_1", Type: "function",
				Function: ai.FunctionCall{Name: c.toolName, Arguments: c.toolArgs},
			}},
		}, "tool_calls"), nil
	}
	idx := c.calls - 2
	text := ""
	if idx < len(c.finalTexts) {
		text = c.finalTexts[idx]
	}
	return c.chatResponse(ai.ChatMessage{Role: "assistant", Content: text}, "stop"), nil
}

func emptyFinalTestAgent(t *testing.T, client ai.Client, toolOutput string) *ToolCallingAgent {
	t.Helper()
	registry := tools.NewRegistry()
	registry.Register(&mockTool{
		name:   "probe",
		desc:   "probe",
		output: toolOutput,
		schema: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
	})
	return NewToolCallingAgent(client, registry, &Personality{Files: map[string]string{"IDENTITY.md": "Test Bot"}})
}

func TestChatGPTCompletionReachesTheAgentReply(t *testing.T) {
	const empty = `{"type":"response.completed","response":{"id":"resp_empty","status":"completed","output":[]}}`
	for _, tt := range []struct {
		name   string
		event  string
		legacy string
		want   string
		calls  int32
	}{
		{
			name:  "refusal",
			event: `{"type":"response.completed","response":{"id":"resp_refusal","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I can't provide that information."}]}]}}`,
			want:  "I can't provide that information.",
			calls: 1,
		},
		{
			name:   "legacy recovers empty completion",
			event:  empty,
			legacy: `{"type":"response.completed","response":{"id":"resp_legacy","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Recovered answer."}]}]}}`,
			want:   "Recovered answer.",
			calls:  2,
		},
		{
			name:   "empty legacy result reaches the delivery guard",
			event:  empty,
			legacy: empty,
			calls:  2,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, mode := range []string{"streaming", "buffered"} {
				t.Run(mode, func(t *testing.T) {
					var calls atomic.Int32
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						event := tt.event
						if calls.Add(1) > 1 {
							event = tt.legacy
						}
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
					}))
					t.Cleanup(server.Close)
					client := ai.NewChatGPTClient(ai.ProviderConfig{
						Name:    "chatgpt",
						BaseURL: server.URL,
						Model:   "test-model",
						APIKey:  "static-test-key",
					})
					agent := emptyFinalTestAgent(t, client, "")
					if mode == "streaming" {
						agent.SetDeltaCallback(func(string) {})
					}
					response, err := agent.ProcessRequest(context.Background(), "example", "")
					if err != nil {
						t.Fatalf("ProcessRequest: %v", err)
					}
					if response.Message != tt.want {
						t.Fatalf("reply = %q, want %q", response.Message, tt.want)
					}
					if got := calls.Load(); got != tt.calls {
						t.Fatalf("model requests = %d, want %d", got, tt.calls)
					}
				})
			}
		})
	}
}

// An empty final turn on top of finished tool work used to end the run. Asking
// once more costs one round-trip and recovers the answer.
func TestEmptyFinalTurnGetsOneSecondChance(t *testing.T) {
	client := &scriptedAIClient{
		toolName:   "probe",
		toolArgs:   `{}`,
		finalTexts: []string{"", "Here is the answer."},
	}
	agent := emptyFinalTestAgent(t, client, "fetched content")

	resp, err := agent.ProcessRequest(context.Background(), "why", "")
	if err != nil {
		t.Fatalf("ProcessRequest: %v", err)
	}
	if resp.Message != "Here is the answer." {
		t.Fatalf("Message = %q, want the recovered answer", resp.Message)
	}
	if resp.IsFallback {
		t.Fatal("a recovered run must not be marked as a fallback")
	}
	if client.calls != 3 {
		t.Fatalf("calls = %d, want 3 (tool call, empty turn, retry)", client.calls)
	}
	if !strings.Contains(client.lastMessage, "produced no text") {
		t.Fatalf("retry nudge not sent; last message = %q", client.lastMessage)
	}
}

// The retry is bounded: a model that keeps returning nothing must not spin.
func TestEmptyFinalTurnRetriesOnlyOnceAndKeepsToolOutput(t *testing.T) {
	client := &scriptedAIClient{
		toolName:   "probe",
		toolArgs:   `{}`,
		finalTexts: []string{"", "", "", ""},
	}
	agent := emptyFinalTestAgent(t, client, "fetched content worth keeping")

	resp, err := agent.ProcessRequest(context.Background(), "why", "")
	if err != nil {
		t.Fatalf("ProcessRequest: %v", err)
	}
	if client.calls != 3 {
		t.Fatalf("calls = %d, want exactly 3 — the retry must not loop", client.calls)
	}
	if !resp.IsFallback {
		t.Fatal("giving up must be reported as a fallback")
	}
	if !strings.Contains(resp.Message, "fetched content worth keeping") {
		t.Fatalf("tool output was discarded:\n%s", resp.Message)
	}
}

func TestTruncateToolSummaryMarksTheCut(t *testing.T) {
	long := strings.Repeat("я", maxInlinedToolSummary+500)
	got := truncateToolSummary([]string{long}, maxInlinedToolSummary)
	if !strings.HasSuffix(got, "[…tool output truncated]") {
		t.Fatalf("truncation not marked: %q", got[len(got)-40:])
	}
	if strings.Count(got, "�") > 0 {
		t.Fatalf("truncation split a multi-byte rune")
	}
	short := truncateToolSummary([]string{"a", "b"}, maxInlinedToolSummary)
	if short != "a\n\nb" {
		t.Fatalf("short output altered: %q", short)
	}
}
