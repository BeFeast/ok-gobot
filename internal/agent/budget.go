package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/delegation"
	"ok-gobot/internal/gateway"
	"ok-gobot/internal/logger"
	"ok-gobot/internal/tools"
)

// SetGateway attaches the budget and tool policy gateway. scope identifies the
// spender; an empty scope.RunID gives every request its own run budget, while
// a non-empty one is shared across requests until the caller ends the run.
// A nil gateway disables all checks.
func (a *ToolCallingAgent) SetGateway(gw *gateway.Gateway, scope gateway.Scope) {
	a.gateway = gw
	a.gatewayScope = scope
}

// budgetRun applies the gateway to one request. A nil budgetRun allows all.
type budgetRun struct {
	gw       *gateway.Gateway
	scope    gateway.Scope
	model    string
	toolDefs []ai.ToolDefinition
	ownsRun  bool
}

func (a *ToolCallingAgent) newBudgetRun(toolDefs []ai.ToolDefinition) *budgetRun {
	if a.gateway == nil {
		return nil
	}
	run := &budgetRun{gw: a.gateway, scope: a.gatewayScope, model: a.model, toolDefs: toolDefs}
	if run.scope.RunID == "" {
		run.scope.RunID = rand.Text()
		run.ownsRun = true
	}
	return run
}

func (r *budgetRun) end() {
	if r != nil && r.ownsRun {
		r.gw.EndRun(r.scope.RunID)
	}
}

// check reports whether the run may make another model call.
func (r *budgetRun) check(ctx context.Context) error {
	if r == nil {
		return nil
	}
	return r.gw.CheckBudget(ctx, r.scope)
}

// checkTool returns a denial when the gateway blocks the tool call.
func (r *budgetRun) checkTool(ctx context.Context, name, arguments string) *tools.ToolDenial {
	if r == nil {
		return nil
	}
	decision := r.gw.CheckTool(ctx, gateway.ToolRequest{Scope: r.scope, Tool: name, Arguments: arguments})
	if decision.Allowed {
		return nil
	}
	return &tools.ToolDenial{
		ToolName:    name,
		Family:      "gateway",
		Reason:      decision.Reason,
		Remediation: "Ask the operator to update the gateway policy or budget.",
	}
}

// recordResponse charges a structured completion. Providers that omit usage
// are charged an estimate, otherwise they would bypass every cap.
func (r *budgetRun) recordResponse(messages []ai.ChatMessage, response *ai.ChatCompletionResponse) error {
	if r == nil || response == nil {
		return nil
	}
	model := r.model
	if model == "" || r.gw.HasRate(response.Model) {
		model = response.Model // a failover may have served another model
	}
	if u := response.Usage; u != nil {
		prompt, completion := int64(u.PromptTokens), int64(u.CompletionTokens)
		if prompt == 0 && completion == 0 {
			prompt = int64(u.TotalTokens)
		}
		if prompt > 0 || completion > 0 {
			return r.record(prompt, completion, model)
		}
	}

	var prompt, completion int64
	for _, message := range messages {
		prompt += estimateMessageTokens(message)
	}
	for _, def := range r.toolDefs {
		prompt += estimateTokens(def.Function.Name + def.Function.Description + string(def.Function.Parameters))
	}
	for _, choice := range response.Choices {
		completion += estimateMessageTokens(choice.Message)
	}
	return r.record(prompt, completion, model)
}

// recordText charges a legacy text completion, which never reports usage.
func (r *budgetRun) recordText(messages []ai.Message, response string) error {
	if r == nil {
		return nil
	}
	var prompt int64
	for _, message := range messages {
		prompt += messageOverheadTokens + estimateTokens(message.Content)
	}
	return r.record(prompt, estimateTokens(response), r.model)
}

func (r *budgetRun) record(prompt, completion int64, model string) error {
	err := r.gw.RecordUsage(r.scope, prompt, completion, model)
	if err != nil {
		logger.Warnf("ToolAgent: budget gateway: %v", err)
	}
	return err
}

const (
	messageOverheadTokens = 4
	imageTokenEstimate    = 1600
)

// estimateTokens rounds up at three bytes per token, slightly above typical
// English usage, so that estimates err towards stopping early.
func estimateTokens(text string) int64 {
	return int64(len(text)+2) / 3
}

func estimateMessageTokens(message ai.ChatMessage) int64 {
	text := message.Content
	total := int64(messageOverheadTokens)
	if len(message.ContentBlocks) > 0 {
		text = "" // blocks replace Content on the wire
	}
	for _, block := range message.ContentBlocks {
		if block.Type == "image" {
			total += imageTokenEstimate
		} else {
			total += estimateTokens(block.Text)
		}
	}
	total += estimateTokens(text)
	for _, call := range message.ToolCalls {
		total += estimateTokens(call.Function.Name + call.Function.Arguments)
	}
	return total + int64(len(message.Images))*imageTokenEstimate
}

// budgetStopMessage explains the stop and keeps the finished tool work.
func budgetStopMessage(cause error, toolResults []string) string {
	message := fmt.Sprintf("⚠️ Run stopped: %v. Task not finished.", cause)
	if len(toolResults) > 0 {
		message += "\n\n" + truncateToolSummary(toolResults, maxInlinedToolSummary)
	}
	return strings.TrimSpace(message)
}

// budgetStopError makes an exhausted cap match both the gateway error and the
// delegation error that the durable job runner records as budget_exceeded.
func budgetStopError(cause error, toolCallsUsed, maxToolCalls int) error {
	var exceeded *gateway.BudgetExceededError
	if !errors.As(cause, &exceeded) {
		return cause
	}
	reason := delegation.LimitTokens
	if exceeded.Limit.IsCost() {
		reason = delegation.LimitCost
	}
	return fmt.Errorf("%w: %w", &delegation.BudgetExceededError{
		Reason: reason,
		Report: delegation.RunReport{
			Status:        "budget_exceeded",
			LimitReason:   reason,
			ToolCallsUsed: toolCallsUsed,
			ToolCallMax:   maxToolCalls,
			Summary:       cause.Error(),
		},
	}, cause)
}
