package ai

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
			if test.wantToolCalls {
				if !strings.HasPrefix(terminal.Content, "\n__TOOL_CALLS__:") {
					t.Fatalf("complete stream did not emit tool calls: %+v", terminal)
				}
			} else if terminal.FinishReason != "incomplete" || terminal.Content != "" {
				t.Fatalf("truncated stream must finish incomplete without emitting tool calls: %+v", terminal)
			}
		})
	}
}
