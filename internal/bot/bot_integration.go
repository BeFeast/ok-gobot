package bot

import (
	"errors"

	"gopkg.in/telebot.v4"
)

const (
	approveEndpoint = "approve"
	denyEndpoint    = "deny"
)

// RegisterApprovalHandlers installs the inline button endpoints before polling starts.
func (b *Bot) RegisterApprovalHandlers() {
	if b.approvalManager == nil {
		return
	}

	b.api.Handle(&telebot.InlineButton{Unique: approveEndpoint}, func(c telebot.Context) error {
		return b.handleApprovalButton(c, true)
	})
	b.api.Handle(&telebot.InlineButton{Unique: denyEndpoint}, func(c telebot.Context) error {
		return b.handleApprovalButton(c, false)
	})
}

func (b *Bot) handleApprovalButton(c telebot.Context, approved bool) error {
	callback := c.Callback()
	if callback.Message == nil || callback.Message.Chat == nil || callback.Sender == nil {
		return c.Respond(&telebot.CallbackResponse{Text: "Invalid approval button"})
	}
	err := b.approvalManager.resolveTelegram(callback.Data, approved, callback.Message.Chat.ID, callback.Sender.ID, b.adminID)
	if err != nil {
		return c.Respond(&telebot.CallbackResponse{Text: err.Error()})
	}
	respondErr := c.Respond()
	text := "❌ Command denied"
	if approved {
		text = "✅ Command approved"
	}
	return errors.Join(respondErr, c.Edit(text))
}
