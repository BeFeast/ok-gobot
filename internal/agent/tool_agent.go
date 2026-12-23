package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/delegation"
	"ok-gobot/internal/gateway"
	"ok-gobot/internal/logger"
	"ok-gobot/internal/memory"
	"ok-gobot/internal/tools"
	"ok-gobot/internal/untrusted"
)

// DefaultToolTimeout is how long a chat waits before reporting that a tool
// is still running in the background.
var DefaultToolTimeout = 20 * time.Second

// ToolEventType constants for tool lifecycle events
const (
	ToolEventStarted  = "started"
	ToolEventFinished = "finished"
)

// ToolEvent represents a tool lifecycle event fired during ProcessRequest
type ToolEvent struct {
	ToolName   string
	Type       string            // ToolEventStarted or ToolEventFinished
	Input      string            // raw JSON arguments (populated on Started)
	Output     string            // truncated result text for display (populated on Finished)
	FullOutput string            // untruncated result text for internal consumers only
	Err        error             // non-nil if Type is ToolEventFinished and tool failed
	Denial     *tools.ToolDenial // non-nil when the tool was blocked by policy
}

type toolResult struct {
	output string
	err    error
}

// A true return transfers cancellation and result delivery to the callback.
type toolTimeoutFunc func(ctx context.Context, cancel context.CancelFunc, toolName string, result <-chan toolResult) bool

// ToolCallingAgent handles AI requests with tool invocation
type ToolCallingAgent struct {
	aiClient       ai.Client
	tools          *tools.Registry
	personality    *Personality
	modelAliases   map[string]string
	ThinkLevel     string      // "off", "low", "medium", "high" — controls extended thinking
	PromptMode     string      // "full", "minimal", "none" — controls system prompt verbosity
	MemoryMode     string      // "eager" (default), "retrieval_first", or "startup_recent" — controls daily-note injection
	MaxToolCalls   int         // max number of tool executions allowed for this run (0 = default/unlimited)
	iterationLimit int         // test override for the model-loop cap; 0 = iterationBudget(MaxToolCalls)
	contextMode    ContextMode // chat vs job context assembly strategy
	model          string      // model name for token budget calculation
	onToolEvent    func(event ToolEvent)
	onDelta        func(delta string) // fired for each streamed text token
	onDeltaReset   func()             // fired when tool calls follow streaming text (content discarded)
	ToolTimeout    time.Duration      // foreground wait before offering handoff (0 = no handoff)
	onToolTimeout  toolTimeoutFunc
	hookRunner     *HookRunner // lifecycle hook executor (nil = no hooks)
	reflector      *Reflector  // optional; when set, tool failures trigger async reflection

	onToolCompleted func(name, output string)

	memoryContextBuilder *memory.ContextPackBuilder
	memoryContextScope   memory.ContextPackScope
	memoryContextBudget  memory.ContextPackBudget
	memoryPolicy         *memory.RecallPolicy

	gateway      *gateway.Gateway // optional; nil = no budget or policy checks
	gatewayScope gateway.Scope
}

// SetToolEventCallback sets a callback that fires on tool lifecycle events.
// It is called with ToolEventStarted before execution and ToolEventFinished after.
func (a *ToolCallingAgent) SetToolEventCallback(cb func(event ToolEvent)) {
	a.onToolEvent = cb
}

// SetDeltaCallback sets a callback that fires for each streamed text token.
// When the AI client supports streaming, tokens are emitted in real time.
// For non-streaming clients the callback is not called.
func (a *ToolCallingAgent) SetDeltaCallback(cb func(delta string)) {
	a.onDelta = cb
}

// SetDeltaResetCallback sets a callback fired when the model returns tool calls
// after emitting some streamed text. The caller should discard any accumulated
// streaming content because tool calls will be executed next.
func (a *ToolCallingAgent) SetDeltaResetCallback(cb func()) {
	a.onDeltaReset = cb
}

// setToolTimeoutCallback offers the in-flight result for background delivery
// when a tool call exceeds the foreground wait.
func (a *ToolCallingAgent) setToolTimeoutCallback(timeout time.Duration, cb toolTimeoutFunc) {
	a.ToolTimeout = timeout
	a.onToolTimeout = cb
}

// SetHookRunner attaches a HookRunner that fires deterministic lifecycle hooks
// at SessionStart, PreToolUse, PostToolUse, and SessionEnd.
// Pass nil to disable hooks.
func (a *ToolCallingAgent) SetHookRunner(hr *HookRunner) {
	a.hookRunner = hr
}

// SetReflector attaches a Reflector that analyses tool failures asynchronously.
// Reflection never blocks the main response flow.
func (a *ToolCallingAgent) SetReflector(r *Reflector) {
	a.reflector = r
}

// SetMemoryContextBuilder attaches active memory recall for prompt assembly.
func (a *ToolCallingAgent) SetMemoryContextBuilder(builder *memory.ContextPackBuilder, scope memory.ContextPackScope, budget memory.ContextPackBudget) {
	a.memoryContextBuilder = builder
	a.memoryContextScope = scope
	a.memoryContextBudget = budget
}

// NewToolCallingAgent creates a new agent
func NewToolCallingAgent(aiClient ai.Client, toolRegistry *tools.Registry, personality *Personality) *ToolCallingAgent {
	return &ToolCallingAgent{
		aiClient:    aiClient,
		tools:       toolRegistry,
		personality: personality,
		PromptMode:  "full",
	}
}

// SetThinkLevel sets the thinking/reasoning level for the agent
func (a *ToolCallingAgent) SetThinkLevel(level string) {
	a.ThinkLevel = level
}

// SetPromptMode sets the prompt verbosity mode ("full", "minimal", "none")
func (a *ToolCallingAgent) SetPromptMode(mode string) {
	a.PromptMode = mode
}

// SetMemoryMode sets the memory prompt mode. Recognized values:
// "eager" (default), "retrieval_first", "startup_recent". Invalid or empty
// values fall back to eager during prompt assembly.
func (a *ToolCallingAgent) SetMemoryMode(mode string) {
	a.MemoryMode = mode
}

// SetMaxToolCalls sets the per-run tool-call budget.
func (a *ToolCallingAgent) SetMaxToolCalls(limit int) {
	a.MaxToolCalls = limit
}

// SetContextMode sets the context assembly strategy (chat vs job).
func (a *ToolCallingAgent) SetContextMode(mode ContextMode) {
	a.contextMode = mode
}

// SetModel sets the model name used for token budget calculation.
func (a *ToolCallingAgent) SetModel(model string) {
	a.model = model
}

// SetModelAliases sets the model alias map for system prompt generation.
func (a *ToolCallingAgent) SetModelAliases(aliases map[string]string) {
	a.modelAliases = aliases
}

// SetMemoryRecallPolicy attaches the scoped memory policy for this run.
func (a *ToolCallingAgent) SetMemoryRecallPolicy(policy *memory.RecallPolicy) {
	a.memoryPolicy = policy
}

// ProcessRequest handles a user request, potentially invoking tools
func (a *ToolCallingAgent) ProcessRequest(ctx context.Context, userMessage string, session string) (*AgentResponse, error) {
	return a.ProcessRequestWithContent(ctx, userMessage, nil, session, nil)
}

// ProcessRequestWithHistory handles a user request with full conversation history.
func (a *ToolCallingAgent) ProcessRequestWithHistory(ctx context.Context, userMessage string, session string, history []ai.ChatMessage) (*AgentResponse, error) {
	return a.ProcessRequestWithContent(ctx, userMessage, nil, session, history)
}

// ProcessRequestWithContent handles a user request with optional multimodal user blocks.
func (a *ToolCallingAgent) ProcessRequestWithContent(
	ctx context.Context,
	userMessage string,
	userContent []ai.ContentBlock,
	session string,
	history []ai.ChatMessage,
) (result *AgentResponse, err error) {
	ctx = untrusted.WithRun(ctx)
	ctx, clearWebFetchCache := tools.WithWebFetchRunCache(ctx)
	defer clearWebFetchCache()
	logger.Debugf(
		"ToolAgent: processing request, message len=%d, blocks=%d, history=%d",
		len(userMessage),
		len(userContent),
		len(history),
	)

	// Fire SessionStart hook before any LLM work begins.
	a.hookRunner.RunSessionStart(ctx, userMessage)

	// Build system prompt
	systemPrompt := a.buildSystemPrompt()
	memoryPack := a.buildMemoryContextPack(ctx, userMessage)
	if memoryPack != nil && memoryPack.HasContent() {
		systemPrompt = appendMemoryContextPack(systemPrompt, memoryPack)
	}
	logger.Debugf("ToolAgent: system prompt len=%d", len(systemPrompt))
	logger.Tracef("ToolAgent: system prompt: %.2000s", systemPrompt)

	// Prepare messages using mode-appropriate context assembly.
	// Legacy session string is promoted to a single-message history when
	// no v2 transcript is available.
	hist := history
	if len(hist) == 0 && session != "" {
		hist = []ai.ChatMessage{{Role: ai.RoleAssistant, Content: session}}
	}

	userMsg := ai.ChatMessage{Role: ai.RoleUser, Content: userMessage}
	userMsg.ContentBlocks = userContent
	for _, block := range userContent {
		if block.Type == "image" || untrusted.Present(block.Text) {
			untrusted.Mark(ctx)
		}
	}
	if len(userContent) > 0 && !ai.SupportsVision(a.aiClient) {
		var dropped int
		userMsg.Content, dropped = textOnlyContent(userMsg)
		userMsg.ContentBlocks = nil
		defer func() { reportDroppedContent(result, dropped, "the selected model does not support image inputs") }()
	}

	messages := AssembleContext(a.contextMode, systemPrompt, hist, userMsg, a.model)
	for _, message := range messages {
		if untrusted.Present(message.Content) || strings.Contains(message.Content, ActiveMemoryOpenTag) {
			untrusted.Mark(ctx)
		}
		for _, block := range message.ContentBlocks {
			if block.Type == "image" || untrusted.Present(block.Text) {
				untrusted.Mark(ctx)
			}
		}
	}

	// Get tool definitions
	toolDefinitions := tools.ToOpenAITools(a.tools.List())
	budget := a.newBudgetRun(toolDefinitions)
	defer budget.end()

	// The model loop is a second budget besides MaxToolCalls. A browser_task
	// job advertises 150 calls / 10 minutes; a hardcoded 50-iteration cap
	// made that dead config. Measured 2026-08-30 00:02 IDT: the laptop
	// search worker extracted live seller pages and then died on this cap
	// after 50 browser calls / 5.4 minutes, with ~4.5 minutes of clock left.
	maxToolCalls := a.MaxToolCalls
	maxIterations := a.iterationLimit
	if maxIterations <= 0 {
		maxIterations = iterationBudget(maxToolCalls)
	}
	var finalResponse string
	var usedTools []string
	var toolResults []string
	var inlineImages []ai.InlineImage
	var lastPromptTokens, totalCompletionTokens, lastTotalTokens int
	var usageReported bool
	var terminalFinishReason string
	completed := false
	incomplete := false
	toolCallsUsed := 0
	emptyFinalRetries := 0

	// Fire SessionEnd hook when the function returns, capturing the final state.
	defer func() {
		a.hookRunner.RunSessionEnd(ctx, finalResponse, usedTools)
	}()

	// Resolve streaming client once so we don't re-type-assert on every iteration.
	streamClient, _ := a.aiClient.(ai.StreamingClient)
	if a.onDelta == nil {
		streamClient = nil
	}

	// stopForBudget ends the run but keeps the work the tools already did.
	stopForBudget := func(cause error) (*AgentResponse, error) {
		finalResponse = budgetStopMessage(cause, toolResults)
		return &AgentResponse{
			Message:          finalResponse,
			ToolUsed:         len(usedTools) > 0,
			ToolName:         strings.Join(usedTools, ", "),
			ToolResult:       strings.Join(toolResults, "\n\n"),
			PromptTokens:     lastPromptTokens,
			CompletionTokens: totalCompletionTokens,
			TotalTokens:      lastTotalTokens,
			UsageReported:    usageReported,
			IsFallback:       true,
			BudgetExceeded:   errors.Is(cause, gateway.ErrBudgetExceeded),
			ToolCallsUsed:    toolCallsUsed,
			MemoryContext:    memoryPack,
		}, budgetStopError(cause, toolCallsUsed, maxToolCalls)
	}

iterationLoop:
	for iteration := 0; iteration < maxIterations; iteration++ {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		logger.Debugf("ToolAgent: iteration %d/%d", iteration+1, maxIterations)
		if err := budget.check(ctx); err != nil {
			if ctx.Err() != nil {
				return nil, context.Cause(ctx)
			}
			return stopForBudget(err)
		}
		response, err := a.completeWithTools(ctx, streamClient, messages, toolDefinitions)

		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		if err != nil {
			logger.Warnf("ToolAgent: CompleteWithTools failed on iteration %d: %v", iteration+1, err)
			// If we already executed tools, return collected results instead of fallback
			if len(toolResults) > 0 {
				summary := strings.Join(toolResults, "\n\n")
				if finalResponse == "" {
					finalResponse = "⚠️ Tool executed but model failed to analyze results:\n\n" + truncateToolSummary(toolResults, maxInlinedToolSummary)
				}
				return &AgentResponse{
					Message:          finalResponse,
					ToolUsed:         true,
					ToolName:         strings.Join(usedTools, ", "),
					ToolResult:       summary,
					PromptTokens:     lastPromptTokens,
					CompletionTokens: totalCompletionTokens,
					TotalTokens:      lastTotalTokens,
					UsageReported:    usageReported,
					IsFallback:       true,
					MemoryContext:    memoryPack,
				}, nil
			}
			if streamClient != nil && errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, err
			}
			// First iteration — fallback to legacy
			legacyResp, legacyErr := a.processLegacyToolCall(ctx, messages, budget)
			if legacyResp != nil {
				legacyResp.MemoryContext = memoryPack
			}
			return legacyResp, legacyErr
		}

		// Track token usage
		if response.Usage != nil {
			usageReported = true
			lastPromptTokens = response.Usage.PromptTokens
			totalCompletionTokens += response.Usage.CompletionTokens
			lastTotalTokens = response.Usage.TotalTokens
		}
		budgetErr := budget.recordResponse(messages, response)

		if len(response.Choices) == 0 {
			return nil, fmt.Errorf("no response from model")
		}

		choice := response.Choices[0]
		message := choice.Message
		inlineImages = append(inlineImages, message.Images...)

		// An incomplete stream has already emitted whatever partial text is safe
		// to show. Stop here: retrying through the legacy client would replace or
		// append to that text, and an incomplete tool-call payload must never run.
		if choice.FinishReason == "incomplete" {
			terminalFinishReason = choice.FinishReason
			finalResponse = strings.TrimSpace(message.Content)
			incomplete = true
			logger.Warnf("ToolAgent: model stream ended incomplete after %d chars", len(finalResponse))
			break
		}

		// A final answer that crosses a cap is still delivered; more work is not.
		if budgetErr != nil && len(message.ToolCalls) > 0 {
			return stopForBudget(budgetErr)
		}

		// Check if model wants to call tools
		if len(message.ToolCalls) > 0 {
			type executedToolTurn struct {
				call   ai.ToolCall
				result string
			}
			var executedTurn []executedToolTurn
			budgetStopped := false

			// Tool calls from one model turn run sequentially; history records
			// them as one assistant message (content + all tool_calls) followed
			// by the matching tool result messages.
			for _, toolCall := range message.ToolCalls {
				if toolCall.Type != "function" {
					continue
				}
				if maxToolCalls > 0 && toolCallsUsed >= maxToolCalls {
					finalResponse = fmt.Sprintf("⚠️ Reached tool-call budget (%d/%d). Task not finished.\n\n%s", toolCallsUsed, maxToolCalls, truncateToolSummary(toolResults, maxInlinedToolSummary))
					completed = false
					budgetStopped = true
					break
				}

				functionName := toolCall.Function.Name
				arguments := toolCall.Function.Arguments
				logger.Debugf("ToolAgent: calling tool %s args_len=%d", functionName, len(arguments))
				logger.Tracef("ToolAgent: tool %s raw args: %s", functionName, arguments)

				// Fire started event
				if a.onToolEvent != nil {
					a.onToolEvent(ToolEvent{ToolName: functionName, Type: ToolEventStarted, Input: arguments})
				}

				var result string
				var err error
				if blocked := budget.checkTool(ctx, functionName, arguments); blocked != nil {
					err = blocked
				} else {
					// Fire PreToolUse lifecycle hook.
					a.hookRunner.RunPreToolUse(ctx, functionName, arguments)

					// Execute tool with optional background handoff.
					result, err = a.executeToolWithTimeout(ctx, functionName, arguments)
				}

				// Check for structured denial (estop / policy block).
				var denial *tools.ToolDenial
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if d, ok := tools.IsToolDenial(err); ok {
						denial = d
						result = d.FormatPlain()
					} else {
						logger.Debugf("ToolAgent: tool %s error: %v", functionName, err)
						if strings.TrimSpace(result) == "" {
							result = fmt.Sprintf("Error executing tool: %v", err)
						}
						// Trigger async reflection on real tool failures (not denials).
						if a.reflector != nil {
							a.reflector.RecordFailureAsync(functionName, arguments, err)
						}
					}
				}

				// Fire finished event
				if a.onToolEvent != nil {
					out := result
					if len(out) > 300 {
						out = out[:300] + "…"
					}
					a.onToolEvent(ToolEvent{ToolName: functionName, Type: ToolEventFinished, Output: out, FullOutput: result, Err: err, Denial: denial})
				}

				logger.Tracef("ToolAgent: tool %s result (%d chars): %.500s", functionName, len(result), result)

				executedTurn = append(executedTurn, executedToolTurn{
					call:   toolCall,
					result: modelToolResult(ctx, functionName, result, denial != nil),
				})

				toolCallsUsed++
				usedTools = append(usedTools, functionName)
				toolResults = append(toolResults, result)
			}

			if len(executedTurn) > 0 {
				toolCalls := make([]ai.ToolCall, len(executedTurn))
				for i, item := range executedTurn {
					toolCalls[i] = item.call
				}
				messages = append(messages, ai.ChatMessage{
					Role:      ai.RoleAssistant,
					Content:   message.Content,
					ToolCalls: toolCalls,
				})
				for _, item := range executedTurn {
					name := item.call.Function.Name
					messages = append(messages, ai.ChatMessage{
						Role:       ai.RoleTool,
						Content:    item.result,
						ToolCallID: item.call.ID,
						Name:       name,
					})
				}
			}

			if budgetStopped {
				break iterationLoop
			}

			// Continue the loop to get the final response
			continue
		}

		// No more tool calls, we have the final response
		finalResponse = strings.TrimSpace(message.Content)
		terminalFinishReason = choice.FinishReason
		logger.Tracef("ToolAgent: final response (%d chars): %.500s", len(finalResponse), finalResponse)

		// An empty final turn on top of completed tool work throws that work away.
		// Ask once more before giving up — bounded by a run-scoped counter, so a
		// model that keeps returning nothing cannot spin the loop.
		if finalResponse == "" && len(toolResults) > 0 && emptyFinalRetries < maxEmptyFinalRetries {
			emptyFinalRetries++
			logger.Warnf("ToolAgent: empty final turn after %d tool calls, asking once more", toolCallsUsed)
			messages = append(messages, ai.ChatMessage{
				Role:    ai.RoleUser,
				Content: emptyFinalRetryPrompt,
			})
			continue
		}

		completed = true
		break
	}

	// A worker that only emitted tool calls until the loop cap still holds
	// the extracted pages. Ask once for a written answer before we give up.
	if finalResponse == "" && len(toolResults) > 0 && !completed && !incomplete && ctx.Err() == nil {
		if err := budget.check(ctx); err != nil && ctx.Err() == nil {
			return stopForBudget(err)
		}
		messages = append(messages, ai.ChatMessage{
			Role:    ai.RoleUser,
			Content: iterationBudgetRetryPrompt,
		})
		response, synthErr := a.completeWithTools(ctx, streamClient, messages, toolDefinitions)
		if synthErr == nil {
			// The run ends here either way; record logs a crossed cap.
			_ = budget.recordResponse(messages, response)
		}
		if synthErr == nil && response != nil && len(response.Choices) > 0 {
			choice := response.Choices[0]
			// The retry turn can answer with a picture too, and it is the last
			// response the run ever reads — images not collected here are gone.
			inlineImages = append(inlineImages, choice.Message.Images...)
			if choice.FinishReason != "incomplete" && len(choice.Message.ToolCalls) == 0 {
				text := strings.TrimSpace(choice.Message.Content)
				if text != "" {
					finalResponse = text
					completed = true
					terminalFinishReason = choice.FinishReason
				}
			}
		}
	}

	// Only flag budget_exceeded when the limit actually interrupted execution.
	// If the model used exactly maxToolCalls tools and then gave a normal final
	// response (completed == true), the run succeeded — it was not stopped by
	// the budget.
	budgetHit := maxToolCalls > 0 && toolCallsUsed >= maxToolCalls && !completed

	// Build a BudgetExceededError when the tool-call limit was reached so that
	// callers (especially the durable job runner) can distinguish budget stops
	// from normal completions.
	var budgetErr error
	if budgetHit {
		budgetErr = &delegation.BudgetExceededError{
			Reason: delegation.LimitToolCalls,
			Report: delegation.RunReport{
				Status:        "budget_exceeded",
				LimitReason:   delegation.LimitToolCalls,
				ToolCallsUsed: toolCallsUsed,
				ToolCallMax:   maxToolCalls,
				Summary:       fmt.Sprintf("Reached tool-call budget (%d/%d)", toolCallsUsed, maxToolCalls),
			},
		}
	}

	// An answer that is only a picture is still an answer. A natively
	// image-capable backend returns the image in the assistant message with no
	// text beside it, which every emptiness check below would otherwise report
	// as a failure while the picture is thrown away.
	if finalResponse == "" && len(inlineImages) > 0 {
		return &AgentResponse{
			Message:          "",
			Images:           inlineImages,
			ToolUsed:         len(usedTools) > 0,
			ToolName:         strings.Join(usedTools, ", "),
			ToolResult:       strings.Join(toolResults, "\n\n"),
			PromptTokens:     lastPromptTokens,
			CompletionTokens: totalCompletionTokens,
			TotalTokens:      lastTotalTokens,
			UsageReported:    usageReported,
			FinishReason:     terminalFinishReason,
			ToolCallsUsed:    toolCallsUsed,
			MemoryContext:    memoryPack,
		}, nil
	}

	if finalResponse == "" {
		switch {
		case budgetHit:
			finalResponse = fmt.Sprintf("⚠️ Reached tool-call budget (%d/%d). Task not finished.\n\n%s", toolCallsUsed, maxToolCalls, truncateToolSummary(toolResults, maxInlinedToolSummary))
		case len(toolResults) > 0 && !completed:
			finalResponse = fmt.Sprintf("⚠️ Reached iteration limit (%d). Task not finished. Here is what the tools already returned:\n\n%s", maxIterations, truncateToolSummary(toolResults, maxInlinedToolSummary))
		case len(toolResults) > 0:
			// The run holds real work — often tens of kilobytes of fetched content.
			// Handing back an apology alone discards it and leaves the user with
			// nothing to act on, so surface the results the way the round-trip
			// error branch above already does.
			finalResponse = "⚠️ I ran the tools but could not turn the results into an answer. Here is what they returned:\n\n" +
				truncateToolSummary(toolResults, maxInlinedToolSummary)
		default:
			finalResponse = "⚠️ I couldn't generate a response (empty model output). Please retry."
		}
		return &AgentResponse{
			Message:          finalResponse,
			ToolUsed:         len(usedTools) > 0,
			ToolName:         strings.Join(usedTools, ", "),
			ToolResult:       strings.Join(toolResults, "\n\n"),
			PromptTokens:     lastPromptTokens,
			CompletionTokens: totalCompletionTokens,
			TotalTokens:      lastTotalTokens,
			UsageReported:    usageReported,
			IsFallback:       true,
			FinishReason:     terminalFinishReason,
			BudgetExceeded:   budgetHit,
			ToolCallsUsed:    toolCallsUsed,
			MemoryContext:    memoryPack,
		}, budgetErr
	}

	return &AgentResponse{
		Message:          finalResponse,
		Images:           inlineImages,
		ToolUsed:         len(usedTools) > 0,
		ToolName:         strings.Join(usedTools, ", "),
		ToolResult:       strings.Join(toolResults, "\n\n"),
		PromptTokens:     lastPromptTokens,
		CompletionTokens: totalCompletionTokens,
		TotalTokens:      lastTotalTokens,
		UsageReported:    usageReported,
		IsFallback:       incomplete,
		FinishReason:     terminalFinishReason,
		BudgetExceeded:   budgetHit,
		ToolCallsUsed:    toolCallsUsed,
		MemoryContext:    memoryPack,
	}, budgetErr
}

func modelToolResult(ctx context.Context, name, result string, denied bool) string {
	if denied || strings.TrimSpace(result) == "" {
		return result
	}
	switch name {
	case "web_fetch", "browser", "browser_task", "search", "memory_search", "session_search", "obsidian", "search_file", "grep":
	case "host_task", "deep_think":
		if !untrusted.Seen(ctx) {
			return result
		}
	default:
		return result
	}
	untrusted.Mark(ctx)
	return untrusted.Wrap(name, result)
}

// maxEmptyFinalRetries bounds the second chance given to a model that returns an
// empty final turn while tool results are already in hand.
const maxEmptyFinalRetries = 1

// emptyFinalRetryPrompt nudges the model to convert the tool output it already
// has into an answer, without re-running any tools.
const emptyFinalRetryPrompt = "Your last turn produced no text. Write the answer for the user now, using the tool results above. Do not call any more tools."

// defaultMaxIterations is the runaway guard when MaxToolCalls is unset.
const defaultMaxIterations = 50

// iterationBudgetRetryPrompt is the one extra turn after the model-loop cap.
// The worker already has the page text; this asks it to write that down
// instead of discarding the run as an empty fallback.
const iterationBudgetRetryPrompt = "You have used the iteration budget. Write the answer now from the tool results above. Return the extracted findings even if incomplete. Do not call any more tools."

// iterationBudget is the model-loop cap. Each iteration is one model
// round-trip and can execute one or more tools. When a job sets MaxToolCalls,
// the loop must be able to spend that budget and still have one turn left
// for the final text response.
func iterationBudget(maxToolCalls int) int {
	if maxToolCalls > 0 && maxToolCalls+1 > defaultMaxIterations {
		return maxToolCalls + 1
	}
	return defaultMaxIterations
}

// maxInlinedToolSummary caps raw tool output inlined into a fallback reply so a
// failed run cannot flood the chat with tens of kilobytes of fetched pages.
const maxInlinedToolSummary = 4000

// truncateToolSummary joins tool results and caps them at max runes, marking the
// cut so the reader knows the output continued.
func truncateToolSummary(results []string, max int) string {
	joined := strings.Join(results, "\n\n")
	if runes := []rune(joined); len(runes) > max {
		return strings.TrimSpace(string(runes[:max])) + "\n\n[…tool output truncated]"
	}
	return joined
}

// completeWithTools returns the first choice's text with think tags filtered
// exactly once, regardless of whether the provider used streaming.
func (a *ToolCallingAgent) completeWithTools(
	ctx context.Context,
	streamClient ai.StreamingClient,
	messages []ai.ChatMessage,
	toolDefs []ai.ToolDefinition,
) (*ai.ChatCompletionResponse, error) {
	if streamClient != nil {
		return a.processWithStreamingClient(ctx, streamClient, messages, toolDefs)
	}
	response, err := a.aiClient.CompleteWithTools(ctx, messages, toolDefs)
	if err == nil && response != nil && len(response.Choices) > 0 {
		message := &response.Choices[0].Message
		message.Content = StripThinkTags(message.Content)
	}
	return response, err
}

// processWithStreamingClient executes one AI round-trip using the streaming API.
// Text content deltas are filtered before being forwarded to onDelta.
// If the model returns tool calls, onDeltaReset is called (if set) to signal that
// any accumulated streaming text should be discarded, and the tool calls are returned
// in the response so the main loop can execute them.
func (a *ToolCallingAgent) processWithStreamingClient(
	ctx context.Context,
	streamClient ai.StreamingClient,
	messages []ai.ChatMessage,
	toolDefs []ai.ToolDefinition,
) (*ai.ChatCompletionResponse, error) {
	ch := streamClient.CompleteStreamWithTools(ctx, messages, toolDefs)
	drain := func() {
		go func() {
			timer := time.NewTimer(time.Second)
			defer timer.Stop()
			for {
				select {
				case <-timer.C:
					return
				case _, open := <-ch:
					if !open {
						return
					}
				}
			}
		}()
	}

	var contentBuilder strings.Builder
	filter := thinkFilter{emit: func(text string) {
		contentBuilder.WriteString(text)
		if a.onDelta != nil {
			a.onDelta(text)
		}
	}}
	var toolCalls []ai.ToolCall
	var terminalFinishReason string
	var streamedImages []ai.InlineImage
	var usage *ai.TokenUsage
	receivedText := false
	chunksSeen := 0

	for {
		var chunk ai.StreamChunk
		var open bool
		select {
		case <-ctx.Done():
			drain()
			return nil, ctx.Err()
		case chunk, open = <-ch:
		}
		if !open {
			break
		}
		chunksSeen++
		if chunk.FinishReason != "" {
			terminalFinishReason = chunk.FinishReason
		}
		if chunk.Error != nil {
			drain()
			if ctx.Err() == nil && errors.Is(chunk.Error, io.ErrUnexpectedEOF) && (receivedText || len(streamedImages) > 0) {
				terminalFinishReason = "incomplete"
				break
			}
			return nil, chunk.Error
		}

		if chunk.Usage != nil {
			usage = chunk.Usage
		}

		streamedImages = append(streamedImages, chunk.Images...)

		if chunk.Content != "" {
			receivedText = true
			filter.write(chunk.Content)
		}

		if chunk.Done {
			toolCalls = chunk.ToolCalls
			break
		}
	}

	// A client that closes its channel without emitting anything has told us
	// nothing — but synthesizing a response here would present it to the caller
	// as a model that deliberately answered with silence. Every in-tree client
	// is expected to emit at least one chunk or an error; hold them to it.
	if chunksSeen == 0 {
		return nil, errors.New("streaming client closed without emitting any chunk")
	}

	filter.finish()

	finishReason := terminalFinishReason
	if len(toolCalls) > 0 && finishReason != "incomplete" {
		// When tool calls follow streamed text, signal the caller to discard the text.
		if a.onDeltaReset != nil {
			a.onDeltaReset()
		}
		finishReason = "tool_calls"
	} else if finishReason == "" {
		finishReason = "stop"
	}

	return &ai.ChatCompletionResponse{
		Usage: usage,
		Choices: []struct {
			Index        int            `json:"index"`
			Message      ai.ChatMessage `json:"message"`
			FinishReason string         `json:"finish_reason"`
		}{{
			Index: 0,
			Message: ai.ChatMessage{
				Role:      ai.RoleAssistant,
				Content:   contentBuilder.String(),
				ToolCalls: toolCalls,
				Images:    streamedImages,
			},
			FinishReason: finishReason,
		}},
	}, nil
}

func textOnlyContent(message ai.ChatMessage) (string, int) {
	if len(message.ContentBlocks) == 0 {
		return message.Content, 0
	}
	original := "\n" + message.Content + "\n"
	parts := []string{message.Content}
	dropped := 0
	for _, block := range message.ContentBlocks {
		if block.Type != "text" {
			dropped++
		} else if block.Text != "" && !strings.Contains(original, "\n"+block.Text+"\n") {
			parts = append(parts, block.Text)
		}
	}
	if dropped > 0 {
		parts = append(parts, fmt.Sprintf("[%s in text-only mode.]", droppedContent(dropped)))
	}
	return strings.TrimPrefix(strings.Join(parts, "\n"), "\n"), dropped
}

func droppedContent(count int) string {
	if count == 1 {
		return "1 image could not be processed"
	}
	return fmt.Sprintf("%d images could not be processed", count)
}

func reportDroppedContent(result *AgentResponse, dropped int, reason string) {
	if result == nil || dropped == 0 {
		return
	}
	notice := fmt.Sprintf("⚠️ %s: %s.", droppedContent(dropped), reason)
	switch strings.TrimSpace(result.Message) {
	case "", "SILENT_REPLY", "HEARTBEAT_OK":
		result.Message = notice
	default:
		result.Message = notice + "\n\n" + result.Message
	}
}

// processLegacyToolCall handles the old text-based tool calling format as fallback.
func (a *ToolCallingAgent) processLegacyToolCall(ctx context.Context, messages []ai.ChatMessage, budget *budgetRun) (result *AgentResponse, err error) {
	legacyMessages := make([]ai.Message, len(messages))
	dropped := 0
	for i, msg := range messages {
		text, count := textOnlyContent(msg)
		legacyMessages[i] = ai.Message{Role: msg.Role, Content: text}
		dropped += count
	}
	defer func() { reportDroppedContent(result, dropped, "the request fell back to text-only mode") }()

	// Get initial response
	response, err := a.aiClient.Complete(ctx, legacyMessages)
	if err != nil {
		if dropped > 0 && ctx.Err() == nil {
			return &AgentResponse{Message: "The text-only retry also failed.", IsFallback: true}, nil
		}
		return nil, err
	}

	budgetErr := budget.recordText(legacyMessages, response)

	// Check if response contains a tool call
	toolCall := a.parseToolCall(response)
	if toolCall == nil {
		// No tool call, return direct response
		return &AgentResponse{
			Message:  response,
			ToolUsed: false,
		}, nil
	}

	stopForBudget := func(cause error, toolResults []string) (*AgentResponse, error) {
		return &AgentResponse{
			Message:        budgetStopMessage(cause, toolResults),
			ToolUsed:       len(toolResults) > 0,
			ToolName:       toolCall.Name,
			ToolResult:     strings.Join(toolResults, "\n\n"),
			IsFallback:     true,
			BudgetExceeded: errors.Is(cause, gateway.ErrBudgetExceeded),
			ToolCallsUsed:  len(toolResults),
		}, budgetStopError(cause, len(toolResults), a.MaxToolCalls)
	}
	if budgetErr != nil {
		return stopForBudget(budgetErr, nil)
	}

	// Execute tool. Legacy arguments reach the tool as unordered key/value
	// pairs, so the gateway judges the call by the tool's worst case.
	var toolResult string
	if blocked := budget.checkTool(ctx, toolCall.Name, ""); blocked != nil {
		err = blocked
	} else {
		toolResult, err = a.executeTool(ctx, toolCall)
	}
	if err != nil {
		return &AgentResponse{
			Message:  fmt.Sprintf("❌ Tool execution failed: %v", err),
			ToolUsed: true,
			ToolName: toolCall.Name,
		}, nil
	}

	// Get final response with tool result
	finalMessages := append(legacyMessages,
		ai.Message{Role: ai.RoleAssistant, Content: fmt.Sprintf("I'll help you with that. Let me use the %s tool.", toolCall.Name)},
		ai.Message{Role: ai.RoleSystem, Content: fmt.Sprintf("Tool %s returned: %s", toolCall.Name, modelToolResult(ctx, toolCall.Name, toolResult, false))},
	)

	if err := budget.check(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return stopForBudget(err, []string{toolResult})
	}
	finalResponse, err := a.aiClient.Complete(ctx, finalMessages)
	if err == nil {
		// The run ends here either way; record logs a crossed cap.
		_ = budget.recordText(finalMessages, finalResponse)
	}
	if err != nil {
		return &AgentResponse{
			Message:    toolResult, // Return raw tool result if AI fails
			ToolUsed:   true,
			ToolName:   toolCall.Name,
			ToolResult: toolResult,
		}, nil
	}

	return &AgentResponse{
		Message:    finalResponse,
		ToolUsed:   true,
		ToolName:   toolCall.Name,
		ToolResult: toolResult,
	}, nil
}

// AgentResponse represents the agent's response
type AgentResponse struct {
	Message          string
	ToolUsed         bool
	ToolName         string
	ToolResult       string
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	UsageReported    bool // true even when all reported counts are zero
	IsFallback       bool // true when the response is a synthetic fallback, not model-generated
	FinishReason     string
	BudgetExceeded   bool // true when the run was stopped because a budget limit was hit
	ToolCallsUsed    int  // number of tool calls consumed during this run
	MemoryContext    *memory.ContextPack
	// Images the model returned inside its own message. A natively
	// image-capable backend answers an image request this way instead of
	// calling a tool, and the assistant message then has no text at all —
	// dropping these is what turns a delivered picture into "empty output".
	Images []ai.InlineImage
}

// ToolCall represents a tool invocation (legacy format)
type ToolCall struct {
	Name string                 `json:"tool"`
	Args map[string]interface{} `json:"args"`
}

// buildSystemPrompt creates the system prompt with tool descriptions
func (a *ToolCallingAgent) buildSystemPrompt() string {
	var allowMemory func(string) bool
	var sanitizeMemory func(string, string) string
	memorySummary := ""
	if a.memoryPolicy != nil {
		allowMemory = a.memoryPolicy.AllowSource
		sanitizeMemory = func(_ string, content string) string {
			return memory.SanitizeSnippet(content)
		}
		memorySummary = a.memoryPolicy.Summary()
	}
	prompt := bootstrap.BuildPrompt(a.personality.Loader(), a.tools, bootstrap.PromptOptions{
		Mode:                   a.PromptMode,
		ThinkLevel:             a.ThinkLevel,
		MemoryMode:             a.MemoryMode,
		ModelAliases:           a.modelAliases,
		MemorySourceAllowed:    allowMemory,
		MemoryContentSanitizer: sanitizeMemory,
		MemoryPolicySummary:    memorySummary,
	})
	return appendNativeRuntimeGuard(prompt)
}

func (a *ToolCallingAgent) buildMemoryContextPack(ctx context.Context, query string) *memory.ContextPack {
	if a.memoryContextBuilder == nil || strings.TrimSpace(query) == "" {
		return nil
	}

	pack, err := a.memoryContextBuilder.Build(ctx, memory.ContextPackRequest{
		Query:  query,
		Scope:  a.memoryContextScope,
		Budget: a.memoryContextBudget,
	})
	if err != nil {
		logger.Warnf("ToolAgent: memory context pack failed: %v", err)
		return nil
	}
	return &pack
}

func appendMemoryContextPack(systemPrompt string, pack *memory.ContextPack) string {
	if pack == nil || !pack.HasContent() || strings.TrimSpace(pack.Text) == "" {
		return systemPrompt
	}

	var out strings.Builder
	out.WriteString(systemPrompt)
	if !strings.HasSuffix(systemPrompt, "\n") {
		out.WriteString("\n")
	}
	out.WriteString("\n")
	out.WriteString(untrusted.Wrap("retrieved memory", strings.TrimRight(pack.Text, "\n")))
	out.WriteString("\n")
	out.WriteString("Use this cited memory only when relevant to the user's request.\n")
	return out.String()
}

// parseToolCall extracts tool call from AI response (legacy fallback)
func (a *ToolCallingAgent) parseToolCall(response string) *ToolCall {
	// Look for JSON in the response
	start := strings.Index(response, "{")
	end := strings.LastIndex(response, "}")

	if start == -1 || end == -1 || end <= start {
		return nil
	}

	jsonStr := response[start : end+1]

	var toolCall ToolCall
	if err := json.Unmarshal([]byte(jsonStr), &toolCall); err != nil {
		return nil
	}

	// Validate tool exists
	if _, ok := a.tools.Get(toolCall.Name); !ok {
		return nil
	}

	return &toolCall
}

// executeToolWithTimeout can hand off a slow tool's eventual result without
// cancelling or restarting the invocation.
func (a *ToolCallingAgent) executeToolWithTimeout(ctx context.Context, toolName, argsJSON string) (string, error) {
	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	// Tools that manage their own deadline (browser_task via SubmitAndWait,
	// image_gen via the AI client's internal timeout) skip handoff.
	tool, _ := a.tools.Get(toolName)
	toolCtx := ctx
	var toolCancel context.CancelFunc
	var foreground <-chan time.Time
	var capDone <-chan struct{}
	detached := false
	if a.ToolTimeout > 0 && a.onToolTimeout != nil && !tools.OwnsTimeout(tool) && !tools.KeepUntrustedApprovalForeground(ctx, toolName) {
		toolCtx, toolCancel = context.WithTimeout(context.WithoutCancel(ctx), delegation.DefaultMaxDuration)
		capDone = toolCtx.Done()
		defer func() {
			if !detached {
				toolCancel()
			}
		}()
		timer := time.NewTimer(a.ToolTimeout)
		defer timer.Stop()
		foreground = timer.C
	}

	start := time.Now()
	ch := make(chan toolResult, 1)
	go func() {
		output, toolErr := a.executeToolFromJSON(toolCtx, toolName, argsJSON)
		if toolErr == nil && a.onToolCompleted != nil {
			a.onToolCompleted(toolName, output)
		}
		a.hookRunner.RunPostToolUse(toolCtx, toolName, argsJSON, output, toolErr)
		// The run may have returned on cancellation or handed off the tool.
		logToolCall(toolName, start, len(output), toolErr)
		ch <- toolResult{output, toolErr}
	}()

	for {
		select {
		case result := <-ch:
			return result.output, result.err
		case <-ctx.Done():
			return "", ctx.Err()
		case <-capDone:
			return "", toolCtx.Err()
		case <-foreground:
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			select {
			case result := <-ch:
				return result.output, result.err
			default:
			}
			if a.onToolTimeout(toolCtx, toolCancel, toolName, ch) {
				detached = true
				return fmt.Sprintf("Tool '%s' is still running in the background. The result will arrive separately; do not run it again.", toolName), nil
			}
		}
	}
}

// JSONExecutor is implemented by tools that accept structured JSON params
// directly, bypassing positional arg conversion.
type JSONExecutor interface {
	ExecuteJSON(ctx context.Context, params map[string]string) (string, error)
}

// executeToolFromJSON executes a tool with JSON arguments
func (a *ToolCallingAgent) executeToolFromJSON(ctx context.Context, toolName string, argsJSON string) (string, error) {
	tool, ok := a.tools.Get(toolName)
	if !ok {
		return "", fmt.Errorf("tool not found: %s", toolName)
	}

	// Parse arguments
	var argsMap map[string]interface{}
	if err := json.Unmarshal([]byte(argsJSON), &argsMap); err != nil {
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}

	// If the tool supports structured JSON params, use that path directly.
	// This preserves all named params (e.g. snapshot_id, ref) without loss.
	if je, ok := tool.(JSONExecutor); ok {
		strParams := make(map[string]string, len(argsMap))
		for k, v := range argsMap {
			strParams[k] = fmt.Sprintf("%v", v)
		}
		return je.ExecuteJSON(ctx, strParams)
	}

	// Convert args map to string slice
	var args []string

	// Handle simple "input" parameter (default schema)
	if input, ok := argsMap["input"].(string); ok {
		args = []string{input}
		// Append optional extra params (e.g. grep: input + path)
		for _, key := range []string{"path", "directory"} {
			if v, ok := argsMap[key].(string); ok {
				args = append(args, v)
			}
		}
	} else if to, ok := argsMap["to"].(string); ok {
		// Message-style tool with "to" + "text" fields
		args = []string{to}
		if text, ok := argsMap["text"].(string); ok {
			args = append(args, text)
		}
	} else if cmd, ok := argsMap["command"].(string); ok {
		// Structured tool with "command" field (e.g. browser, file)
		args = []string{cmd}
		// Append known positional params in order
		for _, key := range []string{"url", "path", "snapshot_id", "ref", "selector", "value", "query", "content", "expression", "task"} {
			if v, ok := argsMap[key]; ok {
				if rendered := stringifyToolArg(v); rendered != "" {
					args = append(args, rendered)
				}
			}
		}

		// Append common optional flags used by structured tools.
		for _, key := range []string{"category", "limit", "person"} {
			if v, ok := argsMap[key]; ok {
				if rendered := stringifyToolArg(v); rendered != "" {
					args = append(args, fmt.Sprintf("--%s=%s", key, rendered))
				}
			}
		}

		// Preserve nested filter objects as JSON for tools that support it.
		if filter, ok := argsMap["filter"]; ok {
			if raw, err := json.Marshal(filter); err == nil && string(raw) != "null" {
				args = append(args, "--filter="+string(raw))
			}
		}

		// `forget`-style commands expect ID as positional argument.
		if id, ok := argsMap["id"]; ok {
			if rendered := stringifyToolArg(id); rendered != "" {
				args = append(args, rendered)
			}
		}
	} else if op, ok := argsMap["operation"].(string); ok {
		// Structured tool with "operation" field
		args = []string{op}
		for _, key := range []string{"path", "content", "value"} {
			if v, ok := argsMap[key].(string); ok {
				args = append(args, v)
			}
		}
	} else if query, ok := argsMap["query"].(string); ok {
		// Structured tools with query + optional numeric/string limit (e.g. memory_search)
		args = []string{query}
		if limitRaw, ok := argsMap["limit"]; ok {
			switch limit := limitRaw.(type) {
			case float64:
				if limit > 0 {
					args = append(args, strconv.Itoa(int(limit)))
				}
			case string:
				if strings.TrimSpace(limit) != "" {
					args = append(args, strings.TrimSpace(limit))
				}
			}
		}
	} else if source, ok := argsMap["source"].(string); ok {
		// Structured tools with source + optional header path (e.g. memory_get)
		args = []string{source}
		if headerPath, ok := argsMap["header_path"].(string); ok && strings.TrimSpace(headerPath) != "" {
			args = append(args, strings.TrimSpace(headerPath))
		}
	} else {
		// Fallback: pass values only (skip keys)
		for _, value := range argsMap {
			args = append(args, fmt.Sprintf("%v", value))
		}
	}

	return tool.Execute(ctx, args...)
}

func stringifyToolArg(value interface{}) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	case float64:
		if v == float64(int64(v)) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case bool:
		return strconv.FormatBool(v)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// executeTool runs the specified tool (legacy format)
func (a *ToolCallingAgent) executeTool(ctx context.Context, toolCall *ToolCall) (string, error) {
	start := time.Now()
	out, err := a.executeToolInner(ctx, toolCall)
	logToolCall(toolCall.Name, start, len(out), err)
	return out, err
}

func (a *ToolCallingAgent) executeToolInner(ctx context.Context, toolCall *ToolCall) (string, error) {
	tool, ok := a.tools.Get(toolCall.Name)
	if !ok {
		return "", fmt.Errorf("tool not found: %s", toolCall.Name)
	}

	// Convert args map to string slice
	var args []string
	for key, value := range toolCall.Args {
		args = append(args, key)
		args = append(args, fmt.Sprintf("%v", value))
	}

	return tool.Execute(ctx, args...)
}

// GetAvailableTools returns a list of available tool names and descriptions
func (a *ToolCallingAgent) GetAvailableTools() []string {
	var list []string
	for _, tool := range a.tools.List() {
		list = append(list, fmt.Sprintf("• %s: %s", tool.Name(), tool.Description()))
	}
	return list
}

// GetTools returns the tool registry
func (a *ToolCallingAgent) GetTools() *tools.Registry {
	return a.tools
}
