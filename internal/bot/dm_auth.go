package bot

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/logger"
)

const unauthorizedDMMessage = "🔒 Not authorized. Please contact the bot administrator."

func unauthorizedDMReply(userID int64) string {
	return fmt.Sprintf("%s Your Telegram user ID: %d", unauthorizedDMMessage, userID)
}

// unauthorizedReply is the denial text for a chat: the sender's own ID only in
// a private chat, so a refused command in a group does not post a member's
// numeric ID to everyone there.
func unauthorizedReply(chat *telebot.Chat, userID int64) string {
	if chat != nil && chat.Type == telebot.ChatPrivate {
		return unauthorizedDMReply(userID)
	}
	return unauthorizedDMMessage
}

// isPairCommand reports whether text is the /pair command itself (optionally
// addressed as /pair@botname), not any text that merely starts with "/pair".
func isPairCommand(text string) bool {
	cmd, _, _ := strings.Cut(strings.TrimSpace(text), " ")
	cmd, _, _ = strings.Cut(cmd, "@")
	return cmd == "/pair"
}

// DenyAuditEntry is a structured record emitted for every unauthorized access
// attempt. It is serialised to JSON on a single log line for easy ingestion by
// log aggregators.
type DenyAuditEntry struct {
	Timestamp int64  `json:"ts"`        // Unix timestamp of the attempt
	SenderID  int64  `json:"sender_id"` // Telegram user ID
	Username  string `json:"username"`  // @handle (empty if not set)
	ChatID    int64  `json:"chat_id"`   // Telegram chat ID
	ChatType  string `json:"chat_type"` // "private", "group", "supergroup", "channel"
}

// logDeniedAccess emits a WARN-level structured audit entry for a denied access
// attempt. It must be called before any session/transcript state is written so
// there are zero side-effects on agent:main:main or any other runtime session.
func logDeniedAccess(senderID int64, username string, chatID int64, chatType string) {
	entry := DenyAuditEntry{
		Timestamp: time.Now().Unix(),
		SenderID:  senderID,
		Username:  username,
		ChatID:    chatID,
		ChatType:  chatType,
	}

	data, _ := json.Marshal(entry)
	logger.Warnf("[AUDIT] deny %s", data)
}

// denyUnauthorizedDirectMessage reports (and audits) a message whose sender
// may not use the bot. Private chats check the sender alone; groups use the
// same CheckAccess as plain text, so a slash command from a sender who is not
// allowed is refused in a group too.
func (b *Bot) denyUnauthorizedDirectMessage(msg *telebot.Message) bool {
	if msg == nil || msg.Chat == nil || msg.Sender == nil {
		return false
	}
	var allowed bool
	if msg.Chat.Type == telebot.ChatPrivate {
		allowed = b.authManager.CheckDirectMessageAccess(msg.Sender.ID)
	} else {
		allowed = b.authManager.CheckAccess(msg.Sender.ID, msg.Chat.ID)
	}
	if allowed {
		return false
	}

	logDeniedAccess(msg.Sender.ID, msg.Sender.Username, msg.Chat.ID, string(msg.Chat.Type))
	return true
}

func (b *Bot) guardUnauthorizedDM(allowUnauthorizedDM bool, handler telebot.HandlerFunc) telebot.HandlerFunc {
	return func(c telebot.Context) error {
		if !allowUnauthorizedDM && b.denyUnauthorizedDirectMessage(c.Message()) {
			return c.Send(unauthorizedReply(c.Chat(), c.Sender().ID))
		}
		return handler(c)
	}
}
