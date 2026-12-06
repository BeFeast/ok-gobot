package bot

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/ai"
)

type finalDeliveryClient string

func (c finalDeliveryClient) Complete(context.Context, []ai.Message) (string, error) {
	return string(c), nil
}

func (c finalDeliveryClient) CompleteWithTools(context.Context, []ai.ChatMessage, []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	return aiTextResponse(string(c)), nil
}

func TestFinalReplyPlaceholderFollowsDelivery(t *testing.T) {
	const shortReply = "### Here is the answer.\n\n- **Done**"
	longReply := strings.Repeat("x", maxTelegramRichMessageLen) + "Last part."
	for _, tc := range []struct {
		name         string
		reply        string
		failChunk    int
		rejectRich   bool
		rejectDelete bool
		rejectEdit   bool
	}{
		{name: "normal reply", reply: shortReply},
		{name: "multipart reply", reply: longReply},
		{name: "first chunk rejected", reply: longReply, failChunk: 1},
		{name: "last chunk rejected", reply: longReply, failChunk: 2},
		{name: "formatting fallback on retry", reply: shortReply, failChunk: 1, rejectRich: true},
		{name: "delete rejected", reply: shortReply, rejectDelete: true},
		{name: "edits and delete rejected", reply: shortReply, rejectDelete: true, rejectEdit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg := newFakeTelegramAPI(t)
			b, _ := newChatPolicyTestBot(t, tg, "standby")
			richCalls := 0
			tg.rejectRequest = func(req telegramRequest) (int, string) {
				switch req.Method {
				case "sendRichMessage":
					richCalls++
					if richCalls == 1 {
						var saved string
						err := b.store.DB().QueryRow(`SELECT text FROM outbox WHERE origin = ? AND state = 'sending'`, interactiveReplyOutboxOrigin).Scan(&saved)
						if err != nil || saved != tc.reply {
							t.Errorf("reply was not persisted before its first send: %v", err)
						}
					}
					if richCalls == tc.failChunk {
						return http.StatusInternalServerError, "Internal Server Error"
					}
					if tc.rejectRich {
						return http.StatusBadRequest, "Bad Request: can't parse entities"
					}
				case "deleteMessage":
					if tc.rejectDelete {
						return http.StatusBadRequest, "Bad Request: message can't be deleted"
					}
				case "editMessageText":
					if tc.rejectEdit {
						return http.StatusBadRequest, "Bad Request: message can't be edited"
					}
				}
				return 0, ""
			}
			b.resolver.AIConfig.DefaultClient = finalDeliveryClient(replyCurrentTag + tc.reply)
			chat := &telebot.Chat{ID: 4242, Type: telebot.ChatPrivate}
			ack := b.sendImmediateAck(chat, 1)
			if ack == nil {
				t.Fatal("missing initial progress message")
			}
			key := sessionKeyForChat(chat)
			delivery := telegramDelivery{Chat: chat, Message: &telebot.Message{ID: 1, Chat: chat}}
			if err := b.processViaHub(t.Context(), delivery, key, "Answer this.", ""); err != nil {
				t.Fatal(err)
			}
			if b.ackManager.Exists(chat.ID) {
				t.Fatal("finished turn retained its tracked placeholder")
			}
			if tc.failChunk > 0 {
				pending, err := b.store.PendingOutbox(10)
				if err != nil || len(pending) != 1 || pending[0].Attempts != 1 {
					t.Fatalf("pending deliveries after a failed send = %+v, %v", pending, err)
				}
				for _, req := range tg.snapshotRequests() {
					if req.Method == "deleteMessage" {
						t.Fatal("placeholder was deleted after an incomplete delivery")
					}
				}
			}
			// A fresh bot has no in-memory acknowledgement handle or chunk progress.
			retryBot := &Bot{api: b.api, store: b.store}
			retryBot.drainOutbox()
			retryBot.drainOutbox()

			var sent strings.Builder
			var attempted []string
			var deletes, richAttempts, sentID int
			var queued, receipt bool
			chunks := splitMessage(tc.reply, maxTelegramRichMessageLen)
			for _, req := range tg.snapshotRequests() {
				switch req.Method {
				case "sendRichMessage":
					richAttempts++
					attempted = append(attempted, req.Text)
					if req.Text == chunks[0] && req.ReplyToID != 1 {
						t.Errorf("rich reply target = %d, want 1", req.ReplyToID)
					}
					if richAttempts == tc.failChunk || tc.rejectRich {
						continue
					}
					sent.WriteString(req.Text)
					sentID = req.MessageID
				case "sendMessage":
					if req.Text == tc.reply {
						if !tc.rejectRich || req.ParseMode != "" || req.ReplyToID != 1 {
							t.Errorf("unexpected plain-text send: %+v", req)
						}
						sent.WriteString(req.Text)
						sentID = req.MessageID
					}
				case "deleteMessage":
					deletes++
					if req.MessageID != ack.Message.ID || sent.String() != tc.reply {
						t.Fatal("placeholder deletion did not follow all reply chunks")
					}
				case "editMessageText":
					if strings.HasPrefix(req.Text, telegramStatusPhrase(jobStatusCompleted)) {
						t.Fatal("reply was accompanied by a completion acknowledgement")
					}
					if req.MessageID == ack.Message.ID {
						queued = queued || strings.Contains(req.Text, replyDeliveryQueuedDetail)
						receipt = receipt || req.Text == replyDeliveredDetail
					}
				}
			}
			wantAttempts := chunks
			if tc.failChunk > 0 {
				i := tc.failChunk - 1
				wantAttempts = slices.Insert(wantAttempts, i, wantAttempts[i])
			}
			if !slices.Equal(attempted, wantAttempts) {
				t.Fatalf("rich attempts = %d, want %d in chunk order with only the failed chunk repeated", len(attempted), len(wantAttempts))
			}
			if sent.String() != tc.reply || deletes != 1 || queued != (tc.failChunk > 0) || receipt != tc.rejectDelete {
				t.Fatalf("delivery: reply bytes = %d, deletes = %d, queued edit = %t, receipt edit = %t", sent.Len(), deletes, queued, receipt)
			}
			var state string
			var attempts, storedID int
			err := b.store.DB().QueryRow(`SELECT state, attempts, sent_message_id FROM outbox WHERE origin = ?`, interactiveReplyOutboxOrigin).
				Scan(&state, &attempts, &storedID)
			wantCount := 1
			if tc.failChunk > 0 {
				wantCount++
			}
			if err != nil || state != "delivered" || attempts != wantCount || sentID == 0 || storedID != sentID {
				t.Fatalf("outbox state = %q, attempts = %d, Telegram ID = %d (want %d), err = %v", state, attempts, storedID, sentID, err)
			}
		})
	}
}

func TestBlockedFinalDMSendDoesNotHoldNextTurn(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	b, _ := newChatPolicyTestBot(t, tg, "standby")
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	tg.beforeResponse = func(req telegramRequest) {
		if req.Method == "sendRichMessage" && req.ReplyToID == 100 {
			close(started)
			<-release
		}
	}
	b.resolver.AIConfig.DefaultClient = finalDeliveryClient(replyCurrentTag + "Here is the answer.")
	first := dmContext(100, "Answer the first question.")
	if err := b.store.SetSessionOption(first.Chat().ID, "queue_mode", string(QueueCollect)); err != nil {
		t.Fatal(err)
	}
	if err := b.handleMessage(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(botIntegrationWait):
		t.Fatal("first send did not start")
	}
	firstAck := tg.waitForText(t, telegramStatusPhrase(jobStatusAccepted), botIntegrationWait)
	if err := b.handleMessage(t.Context(), dmContext(101, "Answer the second question.")); err != nil {
		t.Fatal(err)
	}
	tg.waitForRequest(t, "second answer", botIntegrationWait, func(req telegramRequest) bool {
		return req.Method == "sendRichMessage" && req.ReplyToID == 101
	})
	secondAck := tg.waitForRequest(t, "second placeholder", botIntegrationWait, func(req telegramRequest) bool {
		return req.Method == "sendMessage" && req.Text == telegramStatusPhrase(jobStatusAccepted) && req.MessageID != firstAck.MessageID
	})
	unblock()
	for _, ack := range []telegramRequest{firstAck, secondAck} {
		tg.waitForRequest(t, "placeholder removed", botIntegrationWait, func(req telegramRequest) bool {
			return req.Method == "deleteMessage" && req.MessageID == ack.MessageID
		})
	}
}
