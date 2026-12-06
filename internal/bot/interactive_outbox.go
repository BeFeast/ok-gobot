package bot

import (
	"encoding/json"
	"fmt"
	"log"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/storage"
)

const interactiveReplyOutboxOrigin = "interactive_reply"

type interactiveReplyDelivery struct {
	ReplyToID    int  `json:"reply_to_id,omitempty"`
	AckMessageID int  `json:"ack_message_id,omitempty"`
	KeepAck      bool `json:"keep_ack,omitempty"`
	NextChunk    int  `json:"next_chunk,omitempty"`
}

// prepareInteractiveReply saves the reply while the turn still owns its
// placeholder. The returned sender can run after the turn releases the queue.
func (b *Bot) prepareInteractiveReply(chat *telebot.Chat, text string, replyToID int, ack *AckHandle, fallback bool) func() {
	meta := interactiveReplyDelivery{ReplyToID: replyToID, KeepAck: fallback}
	if ack != nil && ack.Message != nil {
		meta.AckMessageID = ack.Message.ID
	}
	var encoded string
	id, release, err := b.beginDirectOutbox(func() (int64, error) {
		data, err := json.Marshal(meta)
		if err != nil {
			return 0, err
		}
		encoded = string(data)
		return b.store.EnqueueOutboxSendingWithMetadata(chat.ID, text, interactiveReplyOutboxOrigin, encoded)
	})
	if err != nil {
		// Without a durable row, still try the direct send the bot used before
		// the outbox: losing durability must not also lose the answer.
		log.Printf("[outbox] could not persist interactive reply for chat=%d, sending directly: %v", chat.ID, err)
		return func() { b.deliverHubReply(chat, text, replyToID, ack, fallback) }
	}
	return func() {
		defer release()
		b.deliverInteractiveOutbox(storage.OutboxMessage{
			ID: id, ChatID: chat.ID, Text: text, Attempts: 1, DeliveryMetadata: encoded,
		}, ack)
	}
}

func (b *Bot) deliverInteractiveOutbox(msg storage.OutboxMessage, ack *AckHandle) {
	var meta interactiveReplyDelivery
	if err := json.Unmarshal([]byte(msg.DeliveryMetadata), &meta); err != nil {
		b.recordInteractiveDeliveryFailure(msg, fmt.Errorf("invalid delivery metadata: %w", err))
		return
	}
	chunks := splitMessage(msg.Text, maxTelegramRichMessageLen)
	if meta.NextChunk < 0 || meta.NextChunk >= len(chunks) {
		b.recordInteractiveDeliveryFailure(msg, fmt.Errorf("invalid next chunk: %d", meta.NextChunk))
		return
	}
	if ack == nil && meta.AckMessageID > 0 {
		chat := &telebot.Chat{ID: msg.ChatID, Type: telebot.ChatPrivate}
		ack = &AckHandle{ChatID: msg.ChatID, Message: &telebot.Message{ID: meta.AckMessageID, Chat: chat}}
	}
	if meta.KeepAck && msg.Attempts == 1 {
		b.updateAckStatus(ack, jobStatusFailed, fallbackStatusDetail)
	}

	var sent *telebot.Message
	for i := meta.NextChunk; i < len(chunks); i++ {
		opts := &telebot.SendOptions{}
		if i == 0 && meta.ReplyToID > 0 {
			opts.ReplyTo = &telebot.Message{ID: meta.ReplyToID}
			opts.AllowWithoutReply = true
		}
		var err error
		sent, err = b.sendTelegramRichMarkdown(telebot.ChatID(msg.ChatID), chunks[i], opts)
		if err != nil {
			if msg.Attempts == 1 && !meta.KeepAck {
				b.updateAckStatus(ack, jobStatusQueued, replyDeliveryQueuedDetail)
			}
			b.recordInteractiveDeliveryFailure(msg, err)
			return
		}
		if i+1 < len(chunks) {
			meta.NextChunk = i + 1
			encoded, err := json.Marshal(meta)
			if err == nil {
				err = b.store.CheckpointOutboxDelivery(msg.ID, string(encoded))
			}
			if err != nil {
				log.Printf("[outbox] could not checkpoint interactive reply id=%d: %v", msg.ID, err)
				return
			}
		}
	}

	var sentID int64
	if sent != nil {
		sentID = int64(sent.ID)
	}
	if err := b.store.MarkOutboxDelivered(msg.ID, sentID); err != nil {
		log.Printf("[outbox] could not mark interactive reply delivered id=%d: %v", msg.ID, err)
		return
	}
	if !meta.KeepAck {
		b.removeAckAfterReply(ack)
	}
}

func (b *Bot) recordInteractiveDeliveryFailure(msg storage.OutboxMessage, err error) {
	log.Printf("[outbox] interactive reply failed id=%d chat=%d attempt=%d: %v", msg.ID, msg.ChatID, msg.Attempts, err)
	if err := b.store.RecordOutboxFailure(msg.ID, err.Error()); err != nil {
		log.Printf("[outbox] could not record interactive reply failure id=%d: %v", msg.ID, err)
	}
}
