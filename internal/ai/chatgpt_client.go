package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"ok-gobot/internal/logger"
)

const (
	defaultChatGPTBaseURL = "https://chatgpt.com/backend-api"
	chatGPTCodexPath      = "/codex/responses"
)

var (
	errChatGPTNoUsableOutput   = errors.New("ChatGPT API returned no usable text or tool calls")
	errChatGPTStreamEndedEarly = fmt.Errorf("ChatGPT API stream ended without a completed response: %w", io.ErrUnexpectedEOF)
)

// ChatGPTClient implements Client and StreamingClient for ChatGPT's Codex Responses API.
// This uses the chatgpt.com/backend-api/codex/responses endpoint which follows the
// OpenAI Responses API SSE format, authenticated from the Codex-owned auth cache.
type ChatGPTClient struct {
	config       ProviderConfig
	streamClient *http.Client
	auth         *chatGPTAuthManager
}

// SupportsVision reports whether this client currently accepts multimodal user blocks.
func (c *ChatGPTClient) SupportsVision() bool {
	return true
}

// NewChatGPTClient creates a new ChatGPT Codex Responses API client.
func NewChatGPTClient(config ProviderConfig) *ChatGPTClient {
	if config.BaseURL == "" {
		config.BaseURL = defaultChatGPTBaseURL
	}
	if config.Model == "" {
		config.Model = "gpt-5.6-sol"
	}
	return &ChatGPTClient{
		config:       config,
		streamClient: streamHTTPClient(config.StreamTimeouts),
		auth:         newChatGPTAuthManager(config),
	}
}

// chatGPTRequest represents the request body for the Codex Responses API.
type chatGPTRequest struct {
	Model        string             `json:"model"`
	Instructions string             `json:"instructions"`
	Input        []chatGPTInputItem `json:"input"`
	Stream       bool               `json:"stream"`
	Store        bool               `json:"store"`
	Reasoning    *chatGPTReasoning  `json:"reasoning,omitempty"`
	Tools        []chatGPTToolDef   `json:"tools,omitempty"`
}

type chatGPTReasoning struct {
	Effort string `json:"effort"`
}

func (c *ChatGPTClient) reasoning() *chatGPTReasoning {
	effort := strings.ToLower(strings.TrimSpace(c.config.ThinkLevel))
	if effort == "off" {
		effort = "none"
	}
	switch effort {
	case "none", "low", "medium", "high", "xhigh", "max":
		return &chatGPTReasoning{Effort: effort}
	default:
		return nil
	}
}

// chatGPTInputItem represents an input item in the Responses API format.
// Items can be messages (role+content), function_call, or function_call_output.
type chatGPTInputItem map[string]interface{}

// chatGPTToolDef represents a tool definition for the Codex Responses API.
// The Responses API uses a flat format: {type, name, description, parameters}
// NOT the nested Chat Completions format: {type, function: {name, ...}}
type chatGPTToolDef struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// chatGPTSSEEvent identifies a parsed SSE event from the Codex API.
type chatGPTSSEEvent struct {
	Type string `json:"type"`
}

// chatGPTResponseCompleted is the response.completed event payload.
type chatGPTResponseCompleted struct {
	Type     string `json:"type"`
	Response struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Model  string `json:"model"`
		Output []struct {
			ID        string `json:"id"`
			Type      string `json:"type"`
			Status    string `json:"status"`
			Role      string `json:"role"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Refusal string `json:"refusal"`
			} `json:"content"`
		} `json:"output"`
		Usage *struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
	} `json:"response"`
}

// chatGPTResponseTerminalError is the shared envelope for terminal failure
// events emitted by the Responses API.
type chatGPTResponseTerminalError struct {
	Type     string `json:"type"`
	Response struct {
		Status string `json:"status"`
		Error  *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
	} `json:"response"`
}

func chatGPTFailureKindForCode(code string) BackendFailureKind {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "rate_limit_exceeded", "rate_limit_error":
		return BackendFailureRateLimit
	case "server_error", "internal_error", "internal_server_error", "service_unavailable", "unavailable":
		return BackendFailureUnavailable
	default:
		return BackendFailureNone
	}
}

func chatGPTStructuredFailure(prefix, code, detail string) error {
	prefix = strings.TrimSpace(prefix)
	code = strings.TrimSpace(code)
	detail = strings.TrimSpace(detail)
	combined := detail
	if code != "" {
		if combined != "" {
			combined = code + ": " + combined
		} else {
			combined = code
		}
	}
	if combined == "" {
		return errors.New(prefix)
	}
	message := prefix + ": " + combined
	kind := chatGPTFailureKindForCode(code)
	if kind == BackendFailureNone {
		return errors.New(message)
	}
	return &BackendFailureError{
		Provider: "ChatGPT",
		Kind:     kind,
		Code:     code,
		Detail:   detail,
		Message:  message,
	}
}

// chatGPTStreamErrorEvent decodes the top-level `error` SSE event, which is
// shaped differently from response.failed (no `response` envelope).
func chatGPTStreamErrorEvent(data []byte) error {
	var event struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return fmt.Errorf("ChatGPT API error event could not be decoded: %w", err)
	}
	if strings.TrimSpace(event.Code) == "" && strings.TrimSpace(event.Message) == "" {
		return errors.New("ChatGPT API error event")
	}
	return chatGPTStructuredFailure("ChatGPT API error event", event.Code, event.Message)
}

func chatGPTTerminalError(data []byte, eventType string) error {
	var event chatGPTResponseTerminalError
	if err := json.Unmarshal(data, &event); err != nil {
		return fmt.Errorf("ChatGPT API %s event could not be decoded: %w", eventType, err)
	}

	switch eventType {
	case "response.failed":
		if event.Response.Error != nil {
			if strings.TrimSpace(event.Response.Error.Code) != "" || strings.TrimSpace(event.Response.Error.Message) != "" {
				return chatGPTStructuredFailure("ChatGPT API response failed", event.Response.Error.Code, event.Response.Error.Message)
			}
		}
		return fmt.Errorf("ChatGPT API response failed")
	case "response.incomplete":
		if event.Response.IncompleteDetails != nil {
			if reason := strings.TrimSpace(event.Response.IncompleteDetails.Reason); reason != "" {
				return fmt.Errorf("ChatGPT API response incomplete: %s", reason)
			}
		}
		return fmt.Errorf("ChatGPT API response incomplete")
	default:
		return fmt.Errorf("ChatGPT API terminal error: %s", eventType)
	}
}

func parseChatGPTCompletion(data string) (chatGPTResponseCompleted, error) {
	payload := []byte(data)
	var completed chatGPTResponseCompleted
	var warning string
	if err := json.Unmarshal(payload, &completed); err != nil {
		// Read the terminal metadata without decoding the output fields.
		var metadata struct {
			Response struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"response"`
		}
		_ = json.Unmarshal(payload, &metadata)
		completed.Response.ID = metadata.Response.ID
		completed.Response.Status = metadata.Response.Status
		completed.Response.Output = nil
		warning = "could not decode completed response"
	}
	finishReason := "stop"
	switch completed.Response.Status {
	case "", "completed":
	case "failed", "incomplete":
		finishReason = completed.Response.Status
	default:
		completed.Response.Output = nil
		if warning == "" {
			warning = "completed response carried an unknown status"
		}
	}
	if warning != "" {
		logger.Warnf("ChatGPT %s: response_id=%q finish_reason=%q", warning, completed.Response.ID, finishReason)
	}
	if finishReason != "stop" {
		return completed, chatGPTTerminalError(payload, "response."+finishReason)
	}
	return completed, nil
}

type chatGPTOutput struct {
	hasText      bool
	leadingSpace strings.Builder
	refusal      strings.Builder
}

func (output *chatGPTOutput) appendDelta(eventType, data string) string {
	var event struct {
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal([]byte(data), &event); err != nil {
		return ""
	}
	if eventType == "response.refusal.delta" {
		output.refusal.WriteString(event.Delta)
		return ""
	}
	if output.hasText {
		return event.Delta
	}
	// A whitespace-only delta must not count as a partial answer for failover.
	if strings.TrimSpace(event.Delta) == "" {
		output.leadingSpace.WriteString(event.Delta)
		return ""
	}
	output.hasText = true
	text := output.leadingSpace.String() + event.Delta
	output.leadingSpace.Reset()
	return text
}

// completionText returns only content that has not been streamed already.
// Buffer refusals until completion so a refusal in the final response can be
// shown once, as a separate paragraph even when ordinary text was streamed.
func (output *chatGPTOutput) completionText(event chatGPTResponseCompleted) string {
	var text, refusal strings.Builder
	for _, item := range event.Response.Output {
		for _, content := range item.Content {
			switch content.Type {
			case "output_text":
				if !output.hasText {
					text.WriteString(content.Text)
				}
			case "refusal":
				if strings.TrimSpace(content.Refusal) != "" {
					if refusal.Len() > 0 {
						refusal.WriteString("\n\n")
					}
					refusal.WriteString(content.Refusal)
				}
			}
		}
	}
	refusalText := refusal.String()
	if refusalText == "" {
		refusalText = output.refusal.String()
	}
	if strings.TrimSpace(refusalText) != "" {
		if output.hasText || strings.TrimSpace(text.String()) != "" {
			text.WriteString("\n\n")
		}
		text.WriteString(refusalText)
	}
	return text.String()
}

func (output *chatGPTOutput) complete(event chatGPTResponseCompleted, hasToolCalls bool) (string, string, error) {
	text := output.completionText(event)
	if hasToolCalls {
		return text, "tool_calls", nil
	}
	if !output.hasText && strings.TrimSpace(text) == "" {
		logger.Warnf("ChatGPT completed without usable output: response_id=%q finish_reason=%q", event.Response.ID, "stop")
		return "", "stop", errChatGPTNoUsableOutput
	}
	return text, "stop", nil
}

func completedChatGPTToolCalls(event chatGPTResponseCompleted) []ToolCall {
	toolCalls := make([]ToolCall, 0)
	for _, item := range event.Response.Output {
		if item.Type != "function_call" || item.Name == "" {
			continue
		}
		toolCalls = append(toolCalls, ToolCall{
			ID:   item.CallID,
			Type: "function",
			Function: FunctionCall{
				Name:      item.Name,
				Arguments: item.Arguments,
			},
		})
	}
	return toolCalls
}

func orderedChatGPTToolCalls(toolCallsMap map[int]*ToolCall) []ToolCall {
	indexes := make([]int, 0, len(toolCallsMap))
	for index := range toolCallsMap {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)

	toolCalls := make([]ToolCall, 0, len(indexes))
	for _, index := range indexes {
		if toolCall := toolCallsMap[index]; toolCall != nil {
			toolCalls = append(toolCalls, *toolCall)
		}
	}
	return toolCalls
}

// buildRequest creates an HTTP request for the Codex Responses API.
func (c *ChatGPTClient) buildRequest(ctx context.Context, body []byte, creds chatGPTCredentials) (*http.Request, error) {
	url := strings.TrimRight(c.config.BaseURL, "/") + chatGPTCodexPath

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+creds.accessToken)
	if creds.accountID != "" {
		req.Header.Set("ChatGPT-Account-ID", creds.accountID)
	}
	req.Header.Set("Accept", "text/event-stream")
	// Browser-like headers to pass Cloudflare
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Origin", "https://chatgpt.com")
	req.Header.Set("Referer", "https://chatgpt.com/")

	return req, nil
}

// convertMessages converts ok-gobot Message types to Codex API input format.
// The first system message becomes the "instructions" field.
func (c *ChatGPTClient) convertMessages(messages []Message) (string, []chatGPTInputItem) {
	instructions := "You are a helpful assistant."
	var input []chatGPTInputItem

	for _, msg := range messages {
		if msg.Role == "system" {
			instructions = msg.Content
			continue
		}
		input = append(input, chatGPTInputItem{
			"role":    msg.Role,
			"content": msg.Content,
		})
	}

	return instructions, input
}

// convertChatMessages converts ChatMessage types to Codex Responses API input format.
// The Responses API uses a different format than Chat Completions:
//   - assistant messages with tool calls become one or more function_call items
//   - tool result messages become function_call_output items
//   - regular messages stay as role+content items
func (c *ChatGPTClient) convertChatMessages(messages []ChatMessage) (string, []chatGPTInputItem) {
	instructions := "You are a helpful assistant."
	var input []chatGPTInputItem

	for _, msg := range messages {
		if msg.Role == "system" {
			instructions = msg.Content
			continue
		}

		if msg.Role == "assistant" && len(msg.ToolCalls) > 0 {
			// Emit text content as a message if present
			if msg.Content != "" {
				input = append(input, chatGPTInputItem{
					"type":    "message",
					"role":    "assistant",
					"content": msg.Content,
				})
			}
			// Emit each tool call as a function_call item
			for _, tc := range msg.ToolCalls {
				input = append(input, chatGPTInputItem{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Function.Name,
					"arguments": tc.Function.Arguments,
				})
			}
			continue
		}

		if msg.Role == "tool" {
			// Tool results become function_call_output items
			input = append(input, chatGPTInputItem{
				"type":    "function_call_output",
				"call_id": msg.ToolCallID,
				"output":  msg.Content,
			})
			continue
		}

		// Multimodal user messages: serialize text + image blocks as
		// Responses content parts. Without this the images are silently
		// dropped and the model only ever sees the text placeholder.
		if msg.Role == RoleUser && len(msg.ContentBlocks) > 0 {
			if parts := chatGPTContentParts(msg); len(parts) > 0 {
				input = append(input, chatGPTInputItem{
					"role":    msg.Role,
					"content": parts,
				})
				continue
			}
		}

		input = append(input, chatGPTInputItem{
			"role":    msg.Role,
			"content": msg.Content,
		})
	}

	return instructions, input
}

// chatGPTContentParts converts a multimodal ChatMessage into Codex Responses
// content parts: input_text for the text, input_image with a base64 data URL
// for each image block. When the blocks already carry text (the caption),
// msg.Content is skipped so the caption is not sent twice.
func chatGPTContentParts(msg ChatMessage) []map[string]interface{} {
	hasTextBlock := false
	for _, block := range msg.ContentBlocks {
		if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
			hasTextBlock = true
			break
		}
	}
	parts := make([]map[string]interface{}, 0, len(msg.ContentBlocks)+1)
	if !hasTextBlock && strings.TrimSpace(msg.Content) != "" {
		parts = append(parts, map[string]interface{}{"type": "input_text", "text": msg.Content})
	}
	for _, block := range msg.ContentBlocks {
		switch block.Type {
		case "text":
			if strings.TrimSpace(block.Text) != "" {
				parts = append(parts, map[string]interface{}{"type": "input_text", "text": block.Text})
			}
		case "image":
			if block.Source != nil && block.Source.Data != "" {
				parts = append(parts, map[string]interface{}{
					"type":      "input_image",
					"image_url": "data:" + block.Source.MediaType + ";base64," + block.Source.Data,
				})
			}
		}
	}
	return parts
}

// Complete sends messages and returns the full response (non-streaming).
func (c *ChatGPTClient) Complete(ctx context.Context, messages []Message) (string, error) {
	logger.Debugf("ChatGPT Complete: model=%s messages=%d", c.config.Model, len(messages))

	instructions, input := c.convertMessages(messages)

	reqBody := chatGPTRequest{
		Model:        c.config.Model,
		Instructions: instructions,
		Input:        input,
		Stream:       true, // API requires stream:true always
		Store:        false,
		Reasoning:    c.reasoning(),
	}

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("failed to marshal request: %w", err)
	}

	stream := newStreamWatchdog(ctx, c.config)
	defer stream.close()
	resp, err := c.doRequest(stream.ctx, jsonData, c.streamClient)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", &BackendHTTPError{Provider: "ChatGPT", StatusCode: resp.StatusCode}
	}

	// The API returns SSE even for Complete.
	var output chatGPTOutput
	var text strings.Builder
	var completedResponse chatGPTResponseCompleted
	stream.start()
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	completed := false
	for scanner.Scan() {
		if err := stream.readError(nil); err != nil {
			return "", err
		}
		data, ok := streamData(scanner.Text())
		if !ok {
			continue
		}
		if data == "[DONE]" {
			completed = true
			break
		}
		var event chatGPTSSEEvent
		ok, err := stream.parse(data, &event)
		if err != nil {
			return "", err
		}
		if !ok {
			continue
		}
		switch event.Type {
		case "response.output_text.delta", "response.refusal.delta":
			text.WriteString(output.appendDelta(event.Type, data))
		case "response.completed":
			completedResponse, err = parseChatGPTCompletion(data)
			if err != nil {
				return "", err
			}
			completed = true
		case "response.failed", "response.incomplete":
			return "", chatGPTTerminalError([]byte(data), event.Type)
		case "error":
			return "", chatGPTStreamErrorEvent([]byte(data))
		default:
			continue
		}
		if completed {
			break
		}
	}
	if err := stream.readError(scanner.Err()); err != nil {
		return "", fmt.Errorf("ChatGPT API stream read error: %w", err)
	}
	if !completed {
		return "", errChatGPTStreamEndedEarly
	}

	// Legacy callers can pass an empty completion to the delivery guard.
	tail, _, _ := output.complete(completedResponse, false)
	content := text.String() + tail
	logger.Debugf("ChatGPT Complete response: len=%d", len(content))
	return content, nil
}

// CompleteWithTools sends messages with tool definitions and returns the full response.
func (c *ChatGPTClient) CompleteWithTools(ctx context.Context, messages []ChatMessage, tools []ToolDefinition) (*ChatCompletionResponse, error) {
	logger.Debugf("ChatGPT CompleteWithTools: model=%s messages=%d tools=%d", c.config.Model, len(messages), len(tools))

	instructions, input := c.convertChatMessages(messages)

	// Convert tool definitions to Codex Responses API format (flat, not nested)
	var codexTools []chatGPTToolDef
	for _, tool := range tools {
		codexTools = append(codexTools, chatGPTToolDef{
			Type:        "function",
			Name:        tool.Function.Name,
			Description: tool.Function.Description,
			Parameters:  tool.Function.Parameters,
		})
	}

	reqBody := chatGPTRequest{
		Model:        c.config.Model,
		Instructions: instructions,
		Input:        input,
		Stream:       true, // Always stream for tool calls to parse SSE
		Store:        false,
		Reasoning:    c.reasoning(),
		Tools:        codexTools,
	}

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	stream := newStreamWatchdog(ctx, c.config)
	defer stream.close()
	resp, err := c.doRequest(stream.ctx, jsonData, c.streamClient)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, &BackendHTTPError{Provider: "ChatGPT", StatusCode: resp.StatusCode}
	}

	// Parse SSE stream to collect the full response
	var output chatGPTOutput
	var text strings.Builder
	var completed chatGPTResponseCompleted
	var toolCalls []ToolCall
	toolCallsMap := make(map[int]*ToolCall)
	var terminalErr error
	completedResponse := false

	scanner := bufio.NewScanner(resp.Body)
	// Increase buffer size for large SSE events
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024)

	stream.start()
	for scanner.Scan() {
		if err := stream.readError(nil); err != nil {
			return nil, err
		}
		data, ok := streamData(scanner.Text())
		if !ok {
			continue
		}
		if data == "[DONE]" {
			break
		}

		var event chatGPTSSEEvent
		ok, err := stream.parse(data, &event)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}

		switch event.Type {
		case "response.output_text.delta", "response.refusal.delta":
			text.WriteString(output.appendDelta(event.Type, data))
		case "response.output_item.added":
			var item struct {
				OutputIndex int `json:"output_index"`
				Item        struct {
					CallID string `json:"call_id"`
					Type   string `json:"type"`
					Name   string `json:"name"`
				} `json:"item"`
			}
			if err := json.Unmarshal([]byte(data), &item); err == nil && item.Item.Type == "function_call" {
				toolCallsMap[item.OutputIndex] = &ToolCall{
					ID:   item.Item.CallID,
					Type: "function",
					Function: FunctionCall{
						Name: item.Item.Name,
					},
				}
			}
		case "response.function_call_arguments.delta":
			var delta struct {
				OutputIndex int    `json:"output_index"`
				Delta       string `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &delta); err == nil {
				if toolCall := toolCallsMap[delta.OutputIndex]; toolCall != nil {
					toolCall.Function.Arguments += delta.Delta
				}
			}
		case "response.function_call_arguments.done":
			var done struct {
				OutputIndex int    `json:"output_index"`
				Arguments   string `json:"arguments"`
			}
			if err := json.Unmarshal([]byte(data), &done); err == nil && done.Arguments != "" {
				if toolCall := toolCallsMap[done.OutputIndex]; toolCall != nil {
					toolCall.Function.Arguments = done.Arguments
				}
			}
		case "response.output_item.done":
			var done struct {
				OutputIndex int `json:"output_index"`
				Item        struct {
					CallID    string `json:"call_id"`
					Type      string `json:"type"`
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"item"`
			}
			if err := json.Unmarshal([]byte(data), &done); err == nil && done.Item.Type == "function_call" {
				toolCall := toolCallsMap[done.OutputIndex]
				if toolCall == nil {
					toolCall = &ToolCall{Type: "function"}
					toolCallsMap[done.OutputIndex] = toolCall
				}
				if done.Item.CallID != "" {
					toolCall.ID = done.Item.CallID
				}
				if done.Item.Name != "" {
					toolCall.Function.Name = done.Item.Name
				}
				if done.Item.Arguments != "" {
					toolCall.Function.Arguments = done.Item.Arguments
				}
			}
		case "response.completed":
			completed, err = parseChatGPTCompletion(data)
			if err != nil {
				return nil, err
			}
			completedResponse = true
			toolCalls = completedChatGPTToolCalls(completed)
		case "response.failed", "response.incomplete":
			terminalErr = chatGPTTerminalError([]byte(data), event.Type)
		}
		if terminalErr != nil || completedResponse {
			break
		}
	}

	if err := stream.readError(scanner.Err()); err != nil {
		return nil, fmt.Errorf("ChatGPT API stream read error: %w", err)
	}
	if terminalErr != nil {
		return nil, terminalErr
	}
	if !completedResponse {
		return nil, errChatGPTStreamEndedEarly
	}
	if len(toolCalls) == 0 {
		toolCalls = orderedChatGPTToolCalls(toolCallsMap)
	}
	tail, finishReason, err := output.complete(completed, len(toolCalls) > 0)
	if err != nil {
		return nil, err
	}
	content := text.String() + tail

	// Build ChatCompletionResponse
	result := &ChatCompletionResponse{
		Model: c.config.Model,
		Choices: []struct {
			Index        int         `json:"index"`
			Message      ChatMessage `json:"message"`
			FinishReason string      `json:"finish_reason"`
		}{
			{
				Index: 0,
				Message: ChatMessage{
					Role:      "assistant",
					Content:   content,
					ToolCalls: toolCalls,
				},
				FinishReason: finishReason,
			},
		},
	}

	logger.Debugf("ChatGPT CompleteWithTools response: content_len=%d tool_calls=%d", len(content), len(toolCalls))
	return result, nil
}

// CompleteStream sends messages and returns a channel of streamed chunks.
func (c *ChatGPTClient) CompleteStream(ctx context.Context, messages []Message) <-chan StreamChunk {
	ch := make(chan StreamChunk, 100)

	go func() {
		defer close(ch)

		instructions, input := c.convertMessages(messages)

		reqBody := chatGPTRequest{
			Model:        c.config.Model,
			Instructions: instructions,
			Input:        input,
			Stream:       true,
			Store:        false,
			Reasoning:    c.reasoning(),
		}

		jsonData, err := json.Marshal(reqBody)
		if err != nil {
			ch <- StreamChunk{Error: fmt.Errorf("failed to marshal request: %w", err)}
			return
		}

		stream := newStreamWatchdog(ctx, c.config)
		defer stream.close()
		resp, err := c.doRequest(stream.ctx, jsonData, c.streamClient)
		if err != nil {
			ch <- StreamChunk{Error: err}
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			ch <- StreamChunk{Error: &BackendHTTPError{Provider: "ChatGPT", StatusCode: resp.StatusCode}}
			return
		}

		scanner := bufio.NewScanner(resp.Body)
		buf := make([]byte, 0, 64*1024)
		scanner.Buffer(buf, 1024*1024)
		var output chatGPTOutput
		var terminalErr error

		stream.start()
		for scanner.Scan() {
			select {
			case <-stream.ctx.Done():
				ch <- StreamChunk{Error: context.Cause(stream.ctx), Done: true}
				return
			default:
			}

			data, ok := streamData(scanner.Text())
			if !ok {
				continue
			}
			if data == "[DONE]" {
				break
			}

			var event chatGPTSSEEvent
			ok, err := stream.parse(data, &event)
			if err != nil {
				ch <- StreamChunk{Error: err, Done: true}
				return
			}
			if !ok {
				continue
			}

			switch event.Type {
			case "response.output_text.delta", "response.refusal.delta":
				if delta := output.appendDelta(event.Type, data); delta != "" {
					ch <- StreamChunk{Content: delta}
				}
			case "response.failed", "response.incomplete":
				terminalErr = chatGPTTerminalError([]byte(data), event.Type)
			case "error":
				terminalErr = chatGPTStreamErrorEvent([]byte(data))
			case "response.completed":
				completed, err := parseChatGPTCompletion(data)
				if err != nil {
					terminalErr = err
					break
				}
				tail, finishReason, err := output.complete(completed, false)
				ch <- StreamChunk{
					Content:      tail,
					Done:         true,
					FinishReason: finishReason,
					Error:        err,
				}
				return
			}

			if terminalErr != nil {
				break
			}
		}

		if err := stream.readError(scanner.Err()); err != nil {
			ch <- StreamChunk{Error: fmt.Errorf("stream read error: %w", err)}
			return
		}

		// Same rule as the tool-calling stream: never close the channel silently.
		if output.hasText {
			reason := "stream ended before completion"
			if terminalErr != nil {
				reason = terminalErr.Error()
			}
			logger.Warnf("ChatGPT stream truncated after partial text: %s", reason)
			ch <- StreamChunk{Done: true, FinishReason: "incomplete"}
			return
		}
		if terminalErr != nil {
			ch <- StreamChunk{Error: terminalErr}
			return
		}
		ch <- StreamChunk{Error: errChatGPTStreamEndedEarly}
	}()

	return ch
}

// CompleteStreamWithTools sends messages with tool definitions and streams chunks.
func (c *ChatGPTClient) CompleteStreamWithTools(ctx context.Context, messages []ChatMessage, tools []ToolDefinition) <-chan StreamChunk {
	ch := make(chan StreamChunk, 100)

	go func() {
		defer close(ch)

		instructions, input := c.convertChatMessages(messages)

		var codexTools []chatGPTToolDef
		for _, tool := range tools {
			codexTools = append(codexTools, chatGPTToolDef{
				Type:        "function",
				Name:        tool.Function.Name,
				Description: tool.Function.Description,
				Parameters:  tool.Function.Parameters,
			})
		}

		reqBody := chatGPTRequest{
			Model:        c.config.Model,
			Instructions: instructions,
			Input:        input,
			Stream:       true,
			Store:        false,
			Reasoning:    c.reasoning(),
			Tools:        codexTools,
		}

		jsonData, err := json.Marshal(reqBody)
		if err != nil {
			ch <- StreamChunk{Error: fmt.Errorf("failed to marshal request: %w", err)}
			return
		}

		stream := newStreamWatchdog(ctx, c.config)
		defer stream.close()
		resp, err := c.doRequest(stream.ctx, jsonData, c.streamClient)
		if err != nil {
			ch <- StreamChunk{Error: err}
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			ch <- StreamChunk{Error: &BackendHTTPError{Provider: "ChatGPT", StatusCode: resp.StatusCode}}
			return
		}

		var toolCallsMap = make(map[int]*ToolCall)

		scanner := bufio.NewScanner(resp.Body)
		buf := make([]byte, 0, 64*1024)
		scanner.Buffer(buf, 1024*1024)
		var output chatGPTOutput
		var terminalErr error
		// Counted so a silent stream can say what it did see. Without this the
		// three ways to end up with no answer leave byte-identical traces.
		eventsSeen, unhandledEvents := 0, 0
		lastEventType := ""

		stream.start()
		for scanner.Scan() {
			select {
			case <-stream.ctx.Done():
				ch <- StreamChunk{Error: context.Cause(stream.ctx), Done: true}
				return
			default:
			}

			data, ok := streamData(scanner.Text())
			if !ok {
				continue
			}
			if data == "[DONE]" {
				lastEventType = "[DONE]"
				break
			}

			var event chatGPTSSEEvent
			ok, err := stream.parse(data, &event)
			if err != nil {
				ch <- StreamChunk{Error: err, Done: true}
				return
			}
			if !ok {
				continue
			}
			eventsSeen++
			lastEventType = event.Type

			switch event.Type {
			case "response.output_text.delta", "response.refusal.delta":
				if delta := output.appendDelta(event.Type, data); delta != "" {
					ch <- StreamChunk{Content: delta}
				}
			case "response.function_call_arguments.delta":
				// Function call argument streaming — accumulate
				var fcDelta struct {
					OutputIndex int    `json:"output_index"`
					Delta       string `json:"delta"`
				}
				if err := json.Unmarshal([]byte(data), &fcDelta); err == nil {
					if tc, ok := toolCallsMap[fcDelta.OutputIndex]; ok {
						tc.Function.Arguments += fcDelta.Delta
					}
				}
			case "response.output_item.added":
				// New output item — could be a function call
				var item struct {
					OutputIndex int `json:"output_index"`
					Item        struct {
						ID     string `json:"id"`
						CallID string `json:"call_id"`
						Type   string `json:"type"`
						Name   string `json:"name"`
					} `json:"item"`
				}
				if err := json.Unmarshal([]byte(data), &item); err == nil {
					if item.Item.Type == "function_call" {
						toolCallsMap[item.OutputIndex] = &ToolCall{
							ID:   item.Item.CallID,
							Type: "function",
							Function: FunctionCall{
								Name:      item.Item.Name,
								Arguments: "",
							},
						}
					}
				}
			case "response.function_call_arguments.done":
				var done struct {
					OutputIndex int    `json:"output_index"`
					Arguments   string `json:"arguments"`
				}
				if err := json.Unmarshal([]byte(data), &done); err == nil && done.Arguments != "" {
					if tc := toolCallsMap[done.OutputIndex]; tc != nil {
						tc.Function.Arguments = done.Arguments
					}
				}
			case "response.output_item.done":
				var done struct {
					OutputIndex int `json:"output_index"`
					Item        struct {
						CallID    string `json:"call_id"`
						Type      string `json:"type"`
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"item"`
				}
				if err := json.Unmarshal([]byte(data), &done); err == nil && done.Item.Type == "function_call" {
					tc := toolCallsMap[done.OutputIndex]
					if tc == nil {
						tc = &ToolCall{Type: "function"}
						toolCallsMap[done.OutputIndex] = tc
					}
					if done.Item.CallID != "" {
						tc.ID = done.Item.CallID
					}
					if done.Item.Name != "" {
						tc.Function.Name = done.Item.Name
					}
					if done.Item.Arguments != "" {
						tc.Function.Arguments = done.Item.Arguments
					}
				}
			case "response.failed", "response.incomplete":
				terminalErr = chatGPTTerminalError([]byte(data), event.Type)
			case "error":
				terminalErr = chatGPTStreamErrorEvent([]byte(data))
			case "response.completed":
				completed, err := parseChatGPTCompletion(data)
				if err != nil {
					terminalErr = err
					break
				}
				toolCalls := completedChatGPTToolCalls(completed)
				if len(toolCalls) == 0 {
					toolCalls = orderedChatGPTToolCalls(toolCallsMap)
				}
				tail, finishReason, err := output.complete(completed, len(toolCalls) > 0)
				if len(toolCalls) > 0 {
					toolCallsJSON, _ := json.Marshal(toolCalls)
					tail += "\n__TOOL_CALLS__:" + string(toolCallsJSON)
				}
				ch <- StreamChunk{
					Content:      tail,
					Done:         true,
					FinishReason: finishReason,
					Error:        err,
				}
				return
			default:
				unhandledEvents++
			}

			if terminalErr != nil {
				break
			}
		}

		if err := stream.readError(scanner.Err()); err != nil {
			ch <- StreamChunk{Error: fmt.Errorf("stream read error: %w", err)}
			return
		}

		// Past this point the stream ended without response.completed. Closing the
		// channel here would look identical to a successful empty answer, so every
		// remaining path emits something, and says what it saw.
		trace := fmt.Sprintf("events=%d unhandled=%d last=%q", eventsSeen, unhandledEvents, lastEventType)
		if output.hasText {
			// Text already reached the user; keep it rather than replacing a partial
			// answer with an error, but do not pretend the turn finished cleanly.
			reason := "ended before completion"
			if terminalErr != nil {
				reason = terminalErr.Error()
			}
			logger.Warnf("ChatGPT stream truncated after partial text: %s (%s)", reason, trace)
			ch <- StreamChunk{Done: true, FinishReason: "incomplete"}
			return
		}
		if terminalErr != nil {
			logger.Warnf("ChatGPT stream failed: %v (%s)", terminalErr, trace)
			ch <- StreamChunk{Error: terminalErr}
			return
		}
		logger.Warnf("ChatGPT stream produced no output (%s)", trace)
		ch <- StreamChunk{Error: fmt.Errorf("%w (%s)", errChatGPTStreamEndedEarly, trace)}
	}()

	return ch
}
