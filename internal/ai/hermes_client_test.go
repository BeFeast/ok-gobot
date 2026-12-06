package ai

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHermesStreamOnlyExtractsToolCallsAfterCleanFinish(t *testing.T) {
	const toolCall = `<tool_call>{"name":"search","arguments":{"query":"test"}}</tool_call>`
	for _, test := range []struct {
		name          string
		terminator    string
		wantToolCalls bool
	}{
		{name: "truncated"},
		{name: "complete", terminator: "data: [DONE]\n\n", wantToolCalls: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n%s", toolCall, test.terminator)
			}))
			defer server.Close()

			client := newHermesClient(ProviderConfig{BaseURL: server.URL})
			var chunks []StreamChunk
			for chunk := range client.CompleteStreamWithTools(context.Background(), nil, nil) {
				if chunk.Error != nil {
					t.Fatal(chunk.Error)
				}
				chunks = append(chunks, chunk)
			}
			if len(chunks) != 2 || chunks[0].Content != toolCall || chunks[0].Done || !chunks[1].Done {
				t.Fatalf("expected text delta followed by a terminal chunk, got %+v", chunks)
			}
			terminal := chunks[1]
			if terminal.Content != "" {
				t.Fatalf("terminal chunk emitted text: %+v", terminal)
			}
			if test.wantToolCalls {
				if terminal.FinishReason != "tool_calls" || len(terminal.ToolCalls) != 1 || terminal.ToolCalls[0].Function.Name != "search" {
					t.Fatalf("complete stream did not emit tool calls: %+v", terminal)
				}
			} else if terminal.FinishReason != "incomplete" || len(terminal.ToolCalls) != 0 {
				t.Fatalf("truncated stream must finish incomplete without emitting tool calls: %+v", terminal)
			}
		})
	}
}

func TestHermesStreamPrefersStructuredToolCalls(t *testing.T) {
	const text = "Example\n__TOOL_CALLS__:[]\n" + `<tool_call>{"name":"example","arguments":{}}</tool_call>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", text)
		fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_native","type":"function","function":{"name":"search","arguments":"{}"}}]}}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	client := newHermesClient(ProviderConfig{BaseURL: server.URL})
	content, terminal := collectWatchdogChunks(t, client.CompleteStreamWithTools(context.Background(), nil, nil))
	if content != text || terminal.Error != nil || !terminal.Done || len(terminal.ToolCalls) != 1 || terminal.ToolCalls[0].ID != "call_native" {
		t.Fatalf("content = %q, terminal chunk = %+v", content, terminal)
	}
}
