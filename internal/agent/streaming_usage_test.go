package agent

import (
	"context"
	"testing"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/tools"
)

func TestStreamingUsageReachesAgentResponse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		usage *ai.TokenUsage
	}{
		{"reported", &ai.TokenUsage{PromptTokens: 11, CompletionTokens: 3, TotalTokens: 14}},
		{"reported zero", &ai.TokenUsage{}},
		{"unreported", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := thinkChunkClient{chunks: []ai.StreamChunk{
				{Content: "Answer"},
				{Done: true, FinishReason: "stop", Usage: tc.usage},
			}}
			agent := NewToolCallingAgent(client, tools.NewRegistry(), &Personality{
				Files: map[string]string{"IDENTITY.md": "Test Bot"},
			})
			ctx := context.Background()
			completion, err := agent.processWithStreamingClient(ctx, client, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if completion.Usage != tc.usage {
				t.Fatalf("completion usage = %+v, want %+v", completion.Usage, tc.usage)
			}

			agent.SetDeltaCallback(func(string) {})
			result, err := agent.ProcessRequest(ctx, "Question", "")
			if err != nil {
				t.Fatal(err)
			}
			if result.Message != "Answer" || result.IsFallback {
				t.Fatalf("unexpected result: %+v", result)
			}
			if result.UsageReported != (tc.usage != nil) {
				t.Fatalf("UsageReported = %v for usage %+v", result.UsageReported, tc.usage)
			}
			got := ai.TokenUsage{
				PromptTokens:     result.PromptTokens,
				CompletionTokens: result.CompletionTokens,
				TotalTokens:      result.TotalTokens,
			}
			var want ai.TokenUsage
			if tc.usage != nil {
				want = *tc.usage
			}
			if got != want {
				t.Fatalf("agent usage = %+v, want %+v", got, want)
			}
		})
	}
}
