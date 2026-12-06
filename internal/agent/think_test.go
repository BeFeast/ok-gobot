package agent

import (
	"context"
	"strings"
	"testing"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/tools"
)

var thinkTagCases = []struct {
	name, input, want string
}{
	{"empty", "", ""},
	{"whitespace only", " \n\t", " \n\t"},
	{"no tags", " \nAnswer\t ", " \nAnswer\t "},
	{"one block", "<think>internal</think>answer", "answer"},
	{"nested", "<think>outer<think>inner</think>outer</think>answer", "answer"},
	{"nested only", "<think>a<think>b</think>REAL ANSWER</think>", "<think>a<think>b</think>REAL ANSWER</think>"},
	{"repeated", "a<think>one</think>b<think>two\nlines</think>c", "abc"},
	{"wrapped answer", "<think>entire answer</think>", "<think>entire answer</think>"},
	{"wrapped answer with padding", "\u2003<think>entire answer</think>\n ", "\u2003<think>entire answer</think>\n "},
	{"only balanced blocks", "<think>one</think> <think>two</think>", "<think>one</think> <think>two</think>"},
	{"unclosed opener", "prefix <think>answer", "prefix answer"},
	{"unclosed outer with closed inner", "<think>answer<think>internal</think> more answer", "answer more answer"},
	{"orphan closer", "answer</think> tail", "answer tail"},
	{"only orphan tags", "</think> <think>", " "},
	{"preserve outside bytes", " \tα\r\n<think>internal</think>  β \n", " \tα\r\n  β \n"},
	{"partial tag at EOF", "answer<think", "answer<think"},
	{"lookalikes", "<thinking>word</thinking> <Think> < <th", "<thinking>word</thinking> <Think> < <th"},
	{"new tag formed by joining outside text", "<thi<think>internal</think>nk> answer", "<think> answer"},
}

func TestStripThinkTags(t *testing.T) {
	for _, tc := range thinkTagCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripThinkTags(tc.input); got != tc.want {
				t.Errorf("StripThinkTags(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

type thinkChunkClient struct {
	ai.StreamingClient
	chunks []ai.StreamChunk
}

func (client thinkChunkClient) CompleteWithTools(context.Context, []ai.ChatMessage, []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	var content strings.Builder
	for _, chunk := range client.chunks {
		content.WriteString(chunk.Content)
	}
	return &ai.ChatCompletionResponse{
		Choices: []struct {
			Index        int            `json:"index"`
			Message      ai.ChatMessage `json:"message"`
			FinishReason string         `json:"finish_reason"`
		}{{Message: ai.ChatMessage{Role: ai.RoleAssistant, Content: content.String()}, FinishReason: "stop"}},
	}, nil
}

func (client thinkChunkClient) CompleteStreamWithTools(context.Context, []ai.ChatMessage, []ai.ToolDefinition) <-chan ai.StreamChunk {
	stream := make(chan ai.StreamChunk, len(client.chunks))
	for _, chunk := range client.chunks {
		stream <- chunk
	}
	close(stream)
	return stream
}

func TestThinkTagsStreamsVisibleTextBeforeFinish(t *testing.T) {
	var deltas strings.Builder
	filter := thinkFilter{emit: func(delta string) { deltas.WriteString(delta) }}
	filter.write("First <thi")
	if got := deltas.String(); got != "First " {
		t.Fatalf("deltas before open tag = %q, want %q", got, "First ")
	}
	filter.write("nk>outer<think>inner</think>still hidden</thi")
	if got := deltas.String(); got != "First " {
		t.Fatalf("deltas inside open block = %q, want %q", got, "First ")
	}
	filter.write("nk>second")
	if got := deltas.String(); got != "First second" {
		t.Fatalf("deltas before EOF = %q, want %q", got, "First second")
	}
}

func TestToolCallingAgentFiltersThinkTagsOnce(t *testing.T) {
	for _, tc := range thinkTagCases {
		want := strings.TrimSpace(tc.want)
		if want == "" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			client := thinkChunkClient{chunks: []ai.StreamChunk{{Content: tc.input, Done: true}}}
			for _, mode := range []string{"buffered", "streamed"} {
				t.Run(mode, func(t *testing.T) {
					agent := NewToolCallingAgent(client, tools.NewRegistry(), &Personality{})
					if mode == "streamed" {
						agent.SetDeltaCallback(func(string) {})
					}
					resp, err := agent.ProcessRequest(context.Background(), "answer", "")
					if err != nil {
						t.Fatal(err)
					}
					if resp.Message != want || resp.IsFallback {
						t.Errorf("message = %q (fallback = %t), want %q (not a fallback)", resp.Message, resp.IsFallback, want)
					}
				})
			}
		})
	}
}

func TestThinkTagsStreaming(t *testing.T) {
	for _, tc := range thinkTagCases {
		t.Run(tc.name, func(t *testing.T) {
			client := thinkChunkClient{}
			for idx := 0; idx < len(tc.input); idx++ {
				client.chunks = append(client.chunks, ai.StreamChunk{Content: tc.input[idx : idx+1]})
			}
			client.chunks = append(client.chunks, ai.StreamChunk{Done: true})
			var deltas strings.Builder
			agent := &ToolCallingAgent{onDelta: func(delta string) { deltas.WriteString(delta) }}
			resp, err := agent.processWithStreamingClient(context.Background(), client, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := resp.Choices[0].Message.Content; got != tc.want {
				t.Errorf("stream result = %q, want %q", got, tc.want)
			}
			if got := deltas.String(); got != tc.want {
				t.Errorf("stream deltas = %q, want %q", got, tc.want)
			}
		})
	}
}
