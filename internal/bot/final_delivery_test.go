package bot

import (
	"context"
	"net/http"
	"strings"
	"testing"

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
	const shortReply = "Here is the answer."
	longReply := strings.Repeat("x", maxTelegramRichMessageLen) + "Last part."
	for _, tc := range []struct {
		name         string
		reply        string
		failChunk    int
		rejectDelete bool
		rejectEdit   bool
	}{
		{name: "normal reply", reply: shortReply},
		{name: "multipart reply", reply: longReply},
		{name: "first chunk rejected", reply: longReply, failChunk: 1},
		{name: "last chunk rejected", reply: longReply, failChunk: 2},
		{name: "delete rejected", reply: shortReply, rejectDelete: true},
		{name: "edits and delete rejected", reply: shortReply, rejectDelete: true, rejectEdit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg := newFakeTelegramAPI(t)
			richCalls := 0
			tg.rejectRequest = func(req telegramRequest) (int, string) {
				switch req.Method {
				case "sendRichMessage":
					richCalls++
					if richCalls == tc.failChunk {
						return http.StatusInternalServerError, "Internal Server Error"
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
			b, _ := newChatPolicyTestBot(t, tg, "standby")
			b.resolver.AIConfig.DefaultClient = finalDeliveryClient(tc.reply)
			chat := &telebot.Chat{ID: 4242, Type: telebot.ChatPrivate}
			ack := b.sendImmediateAck(chat, 1)
			if ack == nil {
				t.Fatal("missing initial progress message")
			}
			key := sessionKeyForChat(chat)
			if err := b.processViaHub(t.Context(), telegramDelivery{Chat: chat}, key, "Answer this.", ""); err != nil {
				t.Fatal(err)
			}

			var sent strings.Builder
			var deletes int
			var failure, receipt bool
			for _, req := range tg.snapshotRequests() {
				switch req.Method {
				case "sendRichMessage":
					sent.WriteString(req.Text)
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
						failure = failure || strings.Contains(req.Text, replyDeliveryFailureDetail)
						receipt = receipt || req.Text == replyDeliveredDetail
					}
				}
			}
			if sent.String() != tc.reply {
				t.Fatalf("attempted reply length = %d, want %d", sent.Len(), len(tc.reply))
			}
			if tc.failChunk > 0 {
				if deletes != 0 || !failure {
					t.Fatalf("incomplete delivery: deletes = %d, failure edit = %t", deletes, failure)
				}
			} else if deletes != 1 || failure || receipt != tc.rejectDelete {
				t.Fatalf("complete delivery: deletes = %d, failure edit = %t, receipt edit = %t", deletes, failure, receipt)
			}
			if b.ackManager.Exists(chat.ID) {
				t.Fatal("finished turn retained its tracked placeholder")
			}
		})
	}
}
