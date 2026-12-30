package bot

import (
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"unicode"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/evolution"
	"ok-gobot/internal/redact"
)

const (
	evolutionApprove = "evo_approve"
	evolutionReject  = "evo_reject"
)

func (b *Bot) RegisterEvolutionApprovals(engine *evolution.Engine) {
	engine.SetApprovalSender(b.sendEvolutionApproval)
	for _, endpoint := range []string{evolutionApprove, evolutionReject} {
		b.api.Handle(&telebot.InlineButton{Unique: endpoint}, func(ctx telebot.Context) error {
			callback := ctx.Callback()
			if b.adminID <= 0 || callback.Sender == nil || callback.Sender.ID != b.adminID || callback.Message == nil || callback.Message.Chat == nil || callback.Message.Chat.ID != b.adminID {
				return ctx.Respond(&telebot.CallbackResponse{Text: "Admin chat only"})
			}
			id, err := strconv.ParseInt(callback.Data, 10, 64)
			if err != nil || id <= 0 {
				return ctx.Respond(&telebot.CallbackResponse{Text: "Invalid proposal"})
			}
			approve := endpoint == evolutionApprove
			if err := engine.ResolveApproval(id, approve); err != nil {
				log.Printf("[evolution] resolve proposal %d: %v", id, err)
				return ctx.Respond(&telebot.CallbackResponse{Text: "Proposal unavailable or evolution frozen"})
			}
			text := "Evolution proposal rejected"
			if approve {
				text = "Evolution proposal approved"
			}
			return errors.Join(ctx.Respond(), ctx.Edit(text))
		})
	}
}

func (b *Bot) sendEvolutionApproval(card evolution.ApprovalCard) error {
	if b.adminID <= 0 {
		return errors.New("evolution requires an admin ID")
	}
	id := strconv.FormatInt(card.ID, 10)
	keyboard := &telebot.ReplyMarkup{}
	keyboard.Inline(keyboard.Row(keyboard.Data("Approve", evolutionApprove, id), keyboard.Data("Reject", evolutionReject, id)))
	preview := func(value string, limit int) string {
		clean := strings.Map(func(char rune) rune {
			if unicode.Is(unicode.Cf, char) || (unicode.IsControl(char) && char != '\n') {
				return -1
			}
			return char
		}, value)
		return approvalPreview(redact.Redact(redact.Assignments(clean)), limit)
	}
	text := fmt.Sprintf("Evolution proposal #%s\nFailure pattern: %s\nSection: %s\nGate: %s\nDiff:\n%s", id, preview(card.Pattern, 320), preview(card.Section, 160), preview(card.Gate, 120), preview(card.Diff, 1200))
	_, err := b.api.Send(telebot.ChatID(b.adminID), text, &telebot.SendOptions{ParseMode: telebot.ModeDefault, ReplyMarkup: keyboard, DisableWebPagePreview: true})
	return err
}
