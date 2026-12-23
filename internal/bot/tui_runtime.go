package bot

import (
	"context"
	"fmt"
	"log"
	"time"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/control"
	"ok-gobot/internal/cron"
	"ok-gobot/internal/delegation"
)

// SubmitTUIRun submits an isolated TUI run through the bot's legacy RuntimeHub
// compatibility path. TUI runs intentionally use ChatID=0 so they stay
// independent from Telegram chat sessions while still reusing the same
// resolver, tools, and personality.
func (b *Bot) SubmitTUIRun(ctx context.Context, req control.TUIRunRequest) <-chan agent.RunEvent {
	if ctx == nil {
		ctx = context.Background()
	}

	var overrides *agent.RunOverrides
	if req.Model != "" {
		overrides = &agent.RunOverrides{Model: req.Model}
	}

	return b.hub.Submit(agent.RunRequest{
		SessionKey:   agent.SessionKey(req.SessionKey),
		ChatID:       0,
		Content:      req.Content,
		UserContent:  req.UserContent,
		Session:      req.Session,
		History:      req.History,
		Context:      ctx,
		OnToolEvent:  req.OnToolEvent,
		OnDelta:      req.OnDelta,
		OnDeltaReset: req.OnDeltaReset,
		Overrides:    overrides,
		Job:          req.Job,
		// The TUI is the operator's console behind the control server's
		// own auth; it keeps the host-command tools.
		ExecAllowed: true,
	})
}

// AbortTUIRun cancels the active isolated TUI run for the provided session key.
func (b *Bot) AbortTUIRun(sessionKey string) {
	b.hub.Cancel(agent.SessionKey(sessionKey))
}

// LogTUIExchange writes a TUI conversation turn to the session store (chatID=-1).
// Intentionally does NOT write to daily memory to avoid polluting the context window.
func (b *Bot) LogTUIExchange(userText, assistantText string) {
	if assistantText != "" {
		if err := b.store.SaveSession(-1, assistantText); err != nil {
			log.Printf("[tui] failed to save tui session: %v", err)
		}
	}
}

// GetStatusText returns a formatted status string for the TUI /status command.
// Reuses the same logic as the Telegram /status handler.
func (b *Bot) GetStatusText(sessionID string) string {
	return b.buildStatusString(-1)
}

// RunCronTask processes a cron job's task description through the agent.
// The result is sent to the job's associated chat.
// budget is optional; when non-nil it carries role/subagent budget constraints
// (max tool calls, duration, memory policy, etc.) that the agent runtime enforces.
// It follows the cron.JobExecutor contract: nil means the result reached the chat.
func (b *Bot) RunCronTask(ctx context.Context, chatID int64, task string, budget *delegation.Job) error {
	subKey := agent.SessionKey(fmt.Sprintf("cron:%d:%d", chatID, time.Now().UnixNano()))

	events := b.hub.Submit(agent.RunRequest{
		SessionKey:  subKey,
		ChatID:      chatID,
		Content:     task,
		Context:     ctx,
		Job:         budget,
		MemoryScope: b.memoryRecallContext(chatID, 0, "", subKey),
		// A scheduled job has no sender: only jobs of the operator's chat
		// get host-command tools, so a job created elsewhere cannot gain
		// them when it fires.
		ExecAllowed: b.ScheduledOperatorChat(chatID),
	})

	outcome := cron.ErrNoOutput
	for ev := range events {
		switch ev.Type {
		case agent.RunEventDone:
			if msg := ev.Result.Message; msg != "" {
				outcome = nil
				if err := b.SendMessage(chatID, msg); err != nil {
					outcome = &cron.OutputDeliveryError{Err: err}
				}
			}
		case agent.RunEventError:
			return ev.Err
		}
	}
	return outcome
}
