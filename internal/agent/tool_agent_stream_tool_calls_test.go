package agent

import (
	"context"
	"slices"
	"strings"
	"testing"

	"ok-gobot/internal/ai"
)

func TestToolAgentStreamsTextSeparatelyFromToolCalls(t *testing.T) {
	const prefix = "Example output"
	const marker = "\n__TOOL_CALLS__:"
	const example = `[{"id":"call_example","type":"function","function":{"name":"example","arguments":"{}"}}]`
	calls := []ai.ToolCall{
		{ID: "call_a", Type: "function", Function: ai.FunctionCall{Name: "lookup", Arguments: `{"item":"a"}`}},
		{ID: "call_b", Type: "function", Function: ai.FunctionCall{Name: "lookup", Arguments: `{"item":"b"}`}},
	}
	for _, test := range []struct {
		name       string
		chunks     []ai.StreamChunk
		wantText   string
		wantCalls  []ai.ToolCall
		wantFinish string
		wantResets int
	}{
		{
			name:       "literal marker and example payload",
			chunks:     []ai.StreamChunk{{Content: prefix + marker + example, Done: true}},
			wantText:   prefix + marker + example,
			wantFinish: "stop",
		},
		{
			name: "literal marker split across chunks",
			chunks: []ai.StreamChunk{
				{Content: prefix + "\n__TOOL_"},
				{Content: "CALLS__:" + example},
				{Done: true},
			},
			wantText:   prefix + marker + example,
			wantFinish: "stop",
		},
		{
			name: "split text alongside multiple structured tool calls",
			chunks: []ai.StreamChunk{
				{Content: prefix + "\n__TOOL_"},
				{Content: "CALLS__:" + example, ToolCalls: calls, Done: true},
			},
			wantText:   prefix + marker + example,
			wantCalls:  calls,
			wantFinish: "tool_calls",
			wantResets: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var deltas strings.Builder
			resets := 0
			client := thinkChunkClient{chunks: test.chunks}
			agent := &ToolCallingAgent{
				onDelta:      func(delta string) { deltas.WriteString(delta) },
				onDeltaReset: func() { resets++ },
			}
			response, err := agent.processWithStreamingClient(context.Background(), client, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			choice := response.Choices[0]
			if choice.Message.Content != test.wantText || deltas.String() != test.wantText {
				t.Errorf("content = %q, live deltas = %q, want %q", choice.Message.Content, deltas.String(), test.wantText)
			}
			if !slices.Equal(choice.Message.ToolCalls, test.wantCalls) {
				t.Errorf("tool calls = %+v, want %+v", choice.Message.ToolCalls, test.wantCalls)
			}
			if choice.FinishReason != test.wantFinish || resets != test.wantResets {
				t.Errorf("finish = %q, delta resets = %d, want %q and %d", choice.FinishReason, resets, test.wantFinish, test.wantResets)
			}
		})
	}
}
