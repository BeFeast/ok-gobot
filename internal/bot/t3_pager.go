package bot

import (
	"context"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/t3pager"
)

// t3PagerCallback is the inline-button endpoint of pager messages.
const t3PagerCallback = "tp"

// SetT3Pager enables the T3 pager buttons and replies. Call before Start.
func (b *Bot) SetT3Pager(svc *t3pager.Service) {
	b.t3Pager = svc
}

// T3PagerMessenger adapts the bot to t3pager.Messenger.
func (b *Bot) T3PagerMessenger() t3pager.Messenger {
	return t3PagerMessenger{b: b}
}

type t3PagerMessenger struct{ b *Bot }

func pagerMarkup(rows [][]t3pager.Button) *telebot.ReplyMarkup {
	kb := &telebot.ReplyMarkup{}
	if len(rows) == 0 {
		return kb
	}
	tr := make([]telebot.Row, 0, len(rows))
	for _, row := range rows {
		btns := make([]telebot.Btn, 0, len(row))
		for _, btn := range row {
			btns = append(btns, kb.Data(btn.Text, t3PagerCallback, btn.Args...))
		}
		tr = append(tr, kb.Row(btns...))
	}
	kb.Inline(tr...)
	return kb
}

func (m t3PagerMessenger) Send(chatID int64, text string, rows [][]t3pager.Button) (int, error) {
	if m.b.api == nil {
		return 0, errors.New("telegram is not connected")
	}
	opts := telebot.SendOptions{DisableWebPagePreview: true}
	if len(rows) > 0 {
		opts.ReplyMarkup = pagerMarkup(rows)
	}
	chat := &telebot.Chat{ID: chatID}
	msg, err := sendHTMLWithPlainFallback(m.b.api, chat, text, opts)
	var flood telebot.FloodError
	if errors.As(err, &flood) {
		time.Sleep(time.Duration(flood.RetryAfter+1) * time.Second)
		msg, err = sendHTMLWithPlainFallback(m.b.api, chat, text, opts)
	}
	if err != nil {
		return 0, err
	}
	return msg.ID, nil
}

func (m t3PagerMessenger) Edit(chatID int64, messageID int, text string, rows [][]t3pager.Button) error {
	if m.b.api == nil {
		return errors.New("telegram is not connected")
	}
	opts := &telebot.SendOptions{ParseMode: telebot.ModeHTML, DisableWebPagePreview: true, ReplyMarkup: pagerMarkup(rows)}
	_, err := m.b.api.Edit(telebot.StoredMessage{MessageID: strconv.Itoa(messageID), ChatID: chatID}, text, opts)
	if err != nil && strings.Contains(err.Error(), "message is not modified") {
		return nil
	}
	return err
}

func (b *Bot) registerT3PagerHandlers() {
	if b.t3Pager == nil {
		return
	}
	b.api.Handle(&telebot.InlineButton{Unique: t3PagerCallback}, b.handleT3PagerCallback)
}

func (b *Bot) handleT3PagerCallback(c telebot.Context) error {
	cb := c.Callback()
	if cb == nil || cb.Message == nil || cb.Message.Chat == nil || c.Sender() == nil || b.t3Pager == nil {
		return c.Respond()
	}
	parent := b.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	toast := b.t3Pager.HandleCallback(ctx, c.Sender().ID, cb.Message.Chat.ID, strings.Split(cb.Data, "|"))
	if toast == "" {
		return c.Respond()
	}
	return c.Respond(&telebot.CallbackResponse{Text: toast})
}

// handleT3PagerReply consumes a text reply to a pager question card.
func (b *Bot) handleT3PagerReply(ctx context.Context, c telebot.Context) (bool, error) {
	msg := c.Message()
	if b.t3Pager == nil || msg == nil || msg.ReplyTo == nil || msg.Chat == nil || msg.Sender == nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	handled, reply := b.t3Pager.HandleReply(ctx, msg.Sender.ID, msg.Chat.ID, msg.ReplyTo.ID, msg.Text)
	if !handled {
		return false, nil
	}
	if reply == "" {
		return true, nil
	}
	if err := c.Send(reply); err != nil {
		log.Printf("[t3_pager] reply: %v", err)
	}
	return true, nil
}
