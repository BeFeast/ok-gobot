package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOpenAIStreamingUsage(t *testing.T) {
	const finish = "data: {\"choices\":[{\"delta\":{\"content\":\"Answer\"},\"finish_reason\":\"stop\"}]}\n\n"
	for _, tc := range []struct {
		name     string
		provider string
		trailer  string
		want     *TokenUsage
	}{
		{"trailer", "openai", `data: {"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`, &TokenUsage{PromptTokens: 11, CompletionTokens: 3, TotalTokens: 14}},
		{"empty usage", "openai", `data: {"choices":[],"usage":{}}`, &TokenUsage{}},
		{"compatible provider reports usage", "compatible", `data: {"choices":[],"usage":{"total_tokens":7}}`, &TokenUsage{TotalTokens: 7}},
		{"no usage or done marker", "compatible", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var body ChatCompletionRequest
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Errorf("decode request: %v", err)
				}
				requestedUsage := body.StreamOptions != nil && body.StreamOptions.IncludeUsage
				if requestedUsage != (tc.provider == "openai") {
					t.Errorf("stream_options: %+v", body.StreamOptions)
				}
				fmt.Fprint(w, finish)
				if tc.trailer != "" {
					fmt.Fprint(w, tc.trailer+"\n\ndata: [DONE]\n\n")
				}
			}))
			defer server.Close()
			client := &OpenAICompatibleClient{config: ProviderConfig{Name: tc.provider, BaseURL: server.URL}}
			assertStreamUsage(t, client.CompleteStream(context.Background(), nil), tc.want)
			assertStreamUsage(t, client.CompleteStreamWithTools(context.Background(), nil, nil), tc.want)
		})
	}
}

func TestChatGPTStreamingUsage(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		want        *TokenUsage
	}{
		{"reported", `,"usage":{"input_tokens":11,"output_tokens":3,"total_tokens":14}`, &TokenUsage{PromptTokens: 11, CompletionTokens: 3, TotalTokens: 14}},
		{"empty usage", `,"usage":{}`, &TokenUsage{}},
		{"absent", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := `data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"Answer"}` + "\n\n" +
				`data: {"type":"response.completed","response":{"status":"completed","output":[]` + tc.usage + "}}\n\n"
			client := newChatGPTSSETestClient(t, stream)
			assertStreamUsage(t, client.CompleteStream(context.Background(), nil), tc.want)
			assertStreamUsage(t, client.CompleteStreamWithTools(context.Background(), nil, nil), tc.want)
		})
	}
}

func TestAnthropicStreamingUsage(t *testing.T) {
	for _, tc := range []struct {
		name, update string
		want         TokenUsage
	}{
		{"cumulative output", `{"output_tokens":3}`, TokenUsage{PromptTokens: 11, CompletionTokens: 3, TotalTokens: 14}},
		{"explicit zero output", `{"output_tokens":0}`, TokenUsage{PromptTokens: 11, TotalTokens: 11}},
		{"empty update preserves prior counts", `{}`, TokenUsage{PromptTokens: 11, CompletionTokens: 1, TotalTokens: 12}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := `data: {"type":"message_start","message":{"usage":{"input_tokens":11,"output_tokens":1}}}` + "\n\n" +
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Answer"}}` + "\n\n" +
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":` + tc.update + "}\n\n" +
				`data: {"type":"message_stop"}` + "\n\n"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, stream)
			}))
			defer server.Close()
			client := NewAnthropicClient(ProviderConfig{BaseURL: server.URL, APIKey: "test"})
			assertStreamUsage(t, client.CompleteStreamWithTools(context.Background(), nil, nil), &tc.want)
		})
	}
}

func assertStreamUsage(t *testing.T, chunks <-chan StreamChunk, want *TokenUsage) {
	t.Helper()
	var terminal StreamChunk
	for chunk := range chunks {
		if chunk.Error != nil {
			t.Fatalf("stream: %v", chunk.Error)
		}
		if chunk.Done {
			if terminal.Done {
				t.Fatal("multiple terminal chunks")
			}
			terminal = chunk
		}
	}
	if !terminal.Done || terminal.FinishReason != "stop" {
		t.Fatalf("expected a successful terminal chunk, got %+v", terminal)
	}
	got := terminal.Usage
	switch {
	case want == nil && got != nil:
		t.Fatalf("usage = %+v, want nil", got)
	case want != nil && (got == nil || *got != *want):
		t.Fatalf("usage = %+v, want %+v", got, want)
	}
}
