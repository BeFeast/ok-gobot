package agent

import (
	"context"
	"strings"
	"sync"
	"testing"

	"ok-gobot/internal/ai"
)

func TestEffectiveContextLimit(t *testing.T) {
	if got := EffectiveContextLimit("gpt-4o", 0); got != ModelLimits("gpt-4o") {
		t.Errorf("without a budget = %d, want the model limit", got)
	}
	if got := EffectiveContextLimit("gpt-4o", 5000); got != 5000 {
		t.Errorf("with a budget = %d, want 5000", got)
	}
}

// historyCountClient records how many messages the model was sent.
type historyCountClient struct {
	stubAIClient
	mu    sync.Mutex
	count int
}

func (c *historyCountClient) CompleteWithTools(ctx context.Context, messages []ai.ChatMessage, defs []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	c.mu.Lock()
	c.count = len(messages)
	c.mu.Unlock()
	return c.stubAIClient.CompleteWithTools(ctx, messages, defs)
}

func TestRuntimeHubAppliesContextBudget(t *testing.T) {
	// 40 messages of about 200 tokens. The unknown test model has a window of
	// 8192 tokens, so without a budget part of the history is dropped.
	var history []ai.ChatMessage
	for i := 0; i < 20; i++ {
		history = append(history,
			ai.ChatMessage{Role: ai.RoleUser, Content: strings.Repeat("q", 800)},
			ai.ChatMessage{Role: ai.RoleAssistant, Content: strings.Repeat("a", 800)})
	}
	sent := func(budget int) int {
		client := &historyCountClient{stubAIClient: stubAIClient{response: "ok"}}
		resolver := newTestResolver("")
		resolver.AIConfig.DefaultClient = client
		for ev := range NewRuntimeHub(resolver).Submit(RunRequest{
			SessionKey: "dm:1", ChatID: 1, Content: "hi", History: history,
			Context: context.Background(), ContextBudget: budget,
		}) {
			if ev.Err != nil {
				t.Fatalf("budget %d: %v", budget, ev.Err)
			}
		}
		client.mu.Lock()
		defer client.mu.Unlock()
		return client.count - 2 // system prompt and the new message
	}

	model, small, large := sent(0), sent(1000), sent(100000)
	if small != chatTailProtected {
		t.Errorf("small budget kept %d messages, want the protected %d", small, chatTailProtected)
	}
	if model <= small || model >= len(history) {
		t.Errorf("model default kept %d messages, want between %d and %d", model, small, len(history))
	}
	if large != len(history) {
		t.Errorf("large budget kept %d messages, want all %d", large, len(history))
	}
}
