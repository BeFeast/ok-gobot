package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const streamTestContent = `data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n"

func testStreamConfig(provider, url string) ProviderConfig {
	return ProviderConfig{
		Name: provider, BaseURL: url, Model: "primary", APIKey: "test",
		StreamTimeouts: StreamTimeouts{Header: 200 * time.Millisecond, Idle: 200 * time.Millisecond},
	}
}

func collectWatchdogChunks(t *testing.T, chunks <-chan StreamChunk) (string, StreamChunk) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	var content strings.Builder
	var last StreamChunk
	for {
		select {
		case chunk, open := <-chunks:
			if !open {
				return content.String(), last
			}
			content.WriteString(chunk.Content)
			last = chunk
		case <-deadline.C:
			t.Fatal("stream did not terminate")
		}
	}
}

func streamComments(w http.ResponseWriter, req *http.Request) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-req.Context().Done():
			return
		case <-ticker.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}
}

func TestStreamWatchdogIgnoresSSEComments(t *testing.T) {
	for _, test := range []struct{ provider, content string }{
		{"custom", streamTestContent},
		{"anthropic", `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"partial"}}` + "\n\n"},
		{"chatgpt", `data: {"type":"response.output_text.delta","delta":"partial"}` + "\n\n"},
	} {
		t.Run(test.provider, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, test.content)
				w.(http.Flusher).Flush()
				streamComments(w, req)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			client, err := NewClient(testStreamConfig(test.provider, server.URL))
			if err != nil {
				t.Fatal(err)
			}
			content, last := collectWatchdogChunks(t, client.(StreamingClient).CompleteStreamWithTools(ctx, nil, nil))
			var idle *streamIdleError
			if content != "partial" || !errors.As(last.Error, &idle) || ClassifyBackendError(last.Error) != BackendFailureUnavailable {
				t.Fatalf("content = %q, terminal chunk = %+v", content, last)
			}
		})
	}
}

func TestStreamTimeoutsFailOverBeforeContent(t *testing.T) {
	for _, stall := range []string{"header", "idle"} {
		t.Run(stall, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var body struct{ Model string }
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					http.Error(w, "invalid payload", http.StatusBadRequest)
					return
				}
				if body.Model == "backup" {
					io.WriteString(w, `data: {"choices":[{"delta":{"content":"fallback"},"finish_reason":"stop"}]}`+"\n\n")
					return
				}
				if stall == "header" {
					<-req.Context().Done()
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.(http.Flusher).Flush()
				streamComments(w, req)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			client, err := NewClientWithFailover(testStreamConfig("custom", server.URL), []string{"backup"})
			if err != nil {
				t.Fatal(err)
			}
			content, last := collectWatchdogChunks(t, client.CompleteStreamWithTools(ctx, nil, nil))
			if content != "fallback" || !last.Done || last.Error != nil {
				t.Fatalf("content = %q, terminal chunk = %+v", content, last)
			}
		})
	}
}

func TestStreamToolFragmentsRefreshIdleWindow(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":"probe","arguments":"{"}}]}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for range 12 {
			select {
			case <-req.Context().Done():
				return
			case <-ticker.C:
				io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":" "}}]}}]}`+"\n\n")
				w.(http.Flusher).Flush()
			}
		}
		io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n")
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	client, err := NewClient(testStreamConfig("custom", server.URL))
	if err != nil {
		t.Fatal(err)
	}
	content, last := collectWatchdogChunks(t, client.(StreamingClient).CompleteStreamWithTools(ctx, nil, nil))
	if content != "" || !last.Done || last.FinishReason != "tool_calls" || last.Error != nil || len(last.ToolCalls) != 1 {
		t.Fatalf("content = %q, terminal chunk = %+v", content, last)
	}
}

func TestStreamMalformedAndTruncatedEvents(t *testing.T) {
	for _, test := range []struct {
		name, provider, payload, content string
		malformed                        bool
	}{
		{name: "malformed", provider: "custom", payload: strings.Repeat("data: unparseable\n\n: ping\n\n", maxMalformedStreamEvents), malformed: true},
		{name: "truncated text", provider: "custom", payload: streamTestContent, content: "partial"},
		{name: "truncated tool", provider: "anthropic", payload: `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call","name":"probe","input":{}}}` + "\n\n" +
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}` + "\n\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, test.payload)
			}))
			defer server.Close()
			client, err := NewClient(testStreamConfig(test.provider, server.URL))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			content, last := collectWatchdogChunks(t, client.(StreamingClient).CompleteStreamWithTools(ctx, nil, nil))
			if test.malformed {
				if last.Error == nil || !strings.Contains(last.Error.Error(), "consecutive malformed") {
					t.Fatalf("terminal chunk = %+v", last)
				}
			} else if content != test.content || !last.Done || last.FinishReason != "incomplete" || last.Error != nil || len(last.ToolCalls) != 0 {
				t.Fatalf("content = %q, terminal chunk = %+v", content, last)
			}
		})
	}
}
