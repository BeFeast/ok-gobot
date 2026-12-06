package bot

import (
	"errors"

	"gopkg.in/telebot.v4"
)

const (
	approveEndpoint    = "approve"
	approveRunEndpoint = "approve_run"
	denyEndpoint       = "deny"
)

// RegisterApprovalHandlers installs the inline button endpoints before polling starts.
func (b *Bot) RegisterApprovalHandlers() {
	if b.approvalManager == nil {
		return
	}

	b.api.Handle(&telebot.InlineButton{Unique: approveEndpoint}, func(c telebot.Context) error {
		return b.handleApprovalButton(c, approvalOnce)
	})
	b.api.Handle(&telebot.InlineButton{Unique: approveRunEndpoint}, func(c telebot.Context) error {
		return b.handleApprovalButton(c, approvalForRun)
	})
	b.api.Handle(&telebot.InlineButton{Unique: denyEndpoint}, func(c telebot.Context) error {
		return b.handleApprovalButton(c, approvalDenied)
	})
}

func (b *Bot) handleApprovalButton(c telebot.Context, decision approvalDecision) error {
	callback := c.Callback()
	if callback.Message == nil || callback.Message.Chat == nil || callback.Sender == nil {
		return c.Respond(&telebot.CallbackResponse{Text: "Invalid approval button"})
	}
	err := b.approvalManager.resolveTelegram(callback.Data, decision, callback.Message.Chat.ID, callback.Sender.ID, b.adminID)
	if err != nil {
		return c.Respond(&telebot.CallbackResponse{Text: err.Error()})
	}
	respondErr := c.Respond()
	text := "❌ Command denied"
	switch decision {
	case approvalOnce:
		text = "✅ Command approved"
	case approvalForRun:
		text = "✅ Approved for this run"
	}
	return errors.Join(respondErr, c.Edit(text))
}
