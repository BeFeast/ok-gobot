package ai

import (
	"context"
	"net/http"
	"strings"
	"time"

	"ok-gobot/internal/logger"
)

// HermesClient wraps an OpenAI-compatible HTTP client to support the native
// Hermes tool call format used by NousResearch Hermes models.
//
// When running Hermes models locally (e.g. hermes3 via Ollama, or any model
// via vLLM with --tool-call-parser hermes), the model embeds tool calls as
// <tool_call>...</tool_call> blocks in the response content rather than
// using the OpenAI tool_calls field.
//
// HermesClient post-processes every CompleteWithTools response:
//  1. If tool_calls are already present in the response (vLLM native path),
//     no extra work is done.
//  2. Otherwise, the response content is scanned for <tool_call> blocks via
//     ParseHermesToolCalls and extracted into the ToolCalls field.
//
// For streaming, the content is scanned at the end and extracted calls are
// returned in the terminal chunk's ToolCalls field.
type HermesClient struct {
	inner  *OpenAICompatibleClient
	config ProviderConfig
}

// SupportsVision delegates to the inner client.
func (c *HermesClient) SupportsVision() bool {
	return c.inner.SupportsVision()
}

// newHermesClient creates a HermesClient backed by an OpenAICompatibleClient.
func newHermesClient(config ProviderConfig) *HermesClient {
	inner := &OpenAICompatibleClient{
		config:     config,
		httpClient: &http.Client{Timeout: 120 * time.Second},
	}
	return &HermesClient{inner: inner, config: config}
}

// Complete delegates to the inner client (no tool calls involved).
func (c *HermesClient) Complete(ctx context.Context, messages []Message) (string, error) {
	return c.inner.Complete(ctx, messages)
}

// CompleteWithTools calls the inner OpenAI-compatible endpoint and
// post-processes the response to extract Hermes-format tool calls from
// the content when the model did not use the structured tool_calls field.
func (c *HermesClient) CompleteWithTools(ctx context.Context, messages []ChatMessage, tools []ToolDefinition) (*ChatCompletionResponse, error) {
	resp, err := c.inner.CompleteWithTools(ctx, messages, tools)
	if err != nil {
		return nil, err
	}

	if len(resp.Choices) == 0 {
		return resp, nil
	}

	choice := &resp.Choices[0]

	// If the model already returned structured tool calls, nothing to do.
	if len(choice.Message.ToolCalls) > 0 {
		return resp, nil
	}

	// Attempt to extract Hermes-format tool calls from the content.
	cleanContent, toolCalls := ParseHermesToolCalls(choice.Message.Content)
	if len(toolCalls) == 0 {
		return resp, nil
	}

	logger.Debugf("HermesClient: extracted %d tool call(s) from content", len(toolCalls))

	choice.Message.Content = cleanContent
	choice.Message.ToolCalls = toolCalls
	choice.FinishReason = "tool_calls"

	return resp, nil
}

// CompleteStream delegates to the inner client (no Hermes-specific handling needed).
func (c *HermesClient) CompleteStream(ctx context.Context, messages []Message) <-chan StreamChunk {
	return c.inner.CompleteStream(ctx, messages)
}

// CompleteStreamWithTools streams text and extracts Hermes-format tool calls
// at the end when the provider did not supply structured calls.
func (c *HermesClient) CompleteStreamWithTools(ctx context.Context, messages []ChatMessage, tools []ToolDefinition) <-chan StreamChunk {
	ch := make(chan StreamChunk, 100)

	go func() {
		defer close(ch)

		inner := c.inner.CompleteStreamWithTools(ctx, messages, tools)

		var contentBuf strings.Builder
		var usage *TokenUsage

		for chunk := range inner {
			if chunk.Error != nil || len(chunk.ToolCalls) > 0 || (chunk.Done && chunk.FinishReason == "incomplete") {
				ch <- chunk
				return
			}

			// Buffer content to scan for Hermes tags at the end.
			if chunk.Content != "" {
				contentBuf.WriteString(chunk.Content)
				// Forward content delta to caller so streaming text appears live.
				ch <- StreamChunk{Content: chunk.Content}
			}

			if chunk.Done {
				usage = chunk.Usage
				break
			}
		}

		_, toolCalls := ParseHermesToolCalls(contentBuf.String())

		if len(toolCalls) == 0 {
			ch <- StreamChunk{Done: true, FinishReason: "stop", Usage: usage}
			return
		}

		logger.Debugf("HermesClient stream: extracted %d tool call(s) from content", len(toolCalls))

		// The streaming text already forwarded the raw content (with <tool_call>
		// blocks). Signal the tool-agent to discard accumulated text and use
		// the extracted tool calls instead.
		ch <- StreamChunk{ToolCalls: toolCalls, FinishReason: "tool_calls", Usage: usage, Done: true}
	}()

	return ch
}
