package bot

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"gopkg.in/telebot.v4"

	artifactview "ok-gobot/internal/artifacts"
	"ok-gobot/internal/cron"
	"ok-gobot/internal/t3pager"
)

func TestCronCompletionRetriesPlainText(t *testing.T) {
	const chatID = 99
	const output = "unmatched * output"
	report := cron.JobReport{CronJobID: 1, Status: "succeeded", Summary: output}
	for _, tc := range []struct {
		name string
		text string
		send func(*Bot) error
	}{
		{"scheduled report", report.FormatTelegram(), func(b *Bot) error { return b.SendMessage(chatID, report.FormatTelegram()) }},
		{"legacy exec notification", "Cron job #1 completed:\n\n" + output, func(b *Bot) error {
			return b.SendMessage(chatID, "Cron job #1 completed:\n\n"+output)
		}},
		{"scheduled LLM result", policyAnswer, func(b *Bot) error {
			return b.RunCronTask(context.Background(), chatID, "scheduled question", nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg := newFakeTelegramAPI(t)
			tg.failNextMarkdownSend()
			b, _ := newChatPolicyTestBot(t, tg, "standby")
			if err := tc.send(b); err != nil {
				t.Fatal(err)
			}
			assertCompletionFallback(t, tg.snapshotRequests(), "sendMessage", tc.text)
		})
	}
}

func TestRoleProofAttachmentNoticeRetriesPlainText(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	tg.failNextMarkdownSend()
	b := newTelegramRichTestBot(t, tg.server)
	b.sendRoleJobAttachmentFallback(&telebot.Chat{ID: 99}, "job-example", artifactview.Info{ID: 12})
	assertCompletionFallback(t, tg.snapshotRequests(), "sendMessage", "Proof image artifact #12 could not be attached. Use `/job job-example` for durable artifact details.")
}

func TestScheduledHTMLNotificationsRetryPlainTextWithButtons(t *testing.T) {
	const chatID = 99
	const formatted = "<b>Result:</b> &lt;value&gt; &amp; more"
	const plain = "Result: <value> & more"
	for _, tc := range []struct {
		name string
		send func(*Bot) error
	}{
		{"Gmail triage digest", func(b *Bot) error {
			markup := &telebot.ReplyMarkup{}
			markup.Inline(markup.Row(markup.Data("Open", "test")))
			_, err := b.sendTriage(&telebot.Chat{ID: chatID}, formatted, markup)
			return err
		}},
		{"T3 pager milestone", func(b *Bot) error {
			rows := [][]t3pager.Button{{{Text: "Open", Args: []string{"test"}}}}
			_, err := b.T3PagerMessenger().Send(chatID, formatted, rows)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg := newFakeTelegramAPI(t)
			tg.rejectRequest = func(req telegramRequest) (int, string) {
				if req.ParseMode == telebot.ModeHTML {
					return http.StatusBadRequest, "Bad Request: can't parse entities"
				}
				return 0, ""
			}
			b := newTelegramRichTestBot(t, tg.server)
			if err := tc.send(b); err != nil {
				t.Fatal(err)
			}
			attempts := tg.snapshotRequests()
			if len(attempts) != 2 || attempts[0].ParseMode != telebot.ModeHTML || attempts[0].Text != formatted ||
				attempts[1].ParseMode != "" || attempts[1].Text != plain ||
				!strings.Contains(attempts[0].Markup, "Open") || attempts[0].Markup != attempts[1].Markup {
				t.Fatalf("expected HTML then plain text with the same buttons, got %+v", attempts)
			}
		})
	}
}

func TestBtwCompletionRetriesPlainText(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		block  string
	}{
		{name: "edit acknowledgment", method: "editMessageText"},
		{name: "send when edit fails", method: "sendMessage", block: "editMessageText"},
		{name: "send without acknowledgment", method: "sendMessage", block: "ack"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg := newFakeTelegramAPI(t)
			tg.rejectRequest = func(req telegramRequest) (int, string) {
				if tc.block == "ack" && strings.Contains(req.Text, "Answering") {
					return http.StatusBadRequest, "Bad Request: chat unavailable"
				}
				if !strings.Contains(req.Text, policyAnswer) {
					return 0, ""
				}
				if req.Method == tc.block {
					return http.StatusBadRequest, "Bad Request: message can't be edited"
				}
				if req.ParseMode != "" {
					return http.StatusBadRequest, "Bad Request: can't parse entities"
				}
				return 0, ""
			}
			b, _ := newChatPolicyTestBot(t, tg, "standby")
			command := dmContext(1, "/btw quick question")
			command.msg.Payload = "quick question"
			if err := b.handleBtwCommand(command); err != nil {
				t.Fatal(err)
			}
			tg.waitForRequest(t, "plain side query answer", 5*time.Second, func(req telegramRequest) bool {
				return req.Method == tc.method && req.ParseMode == "" && strings.Contains(req.Text, policyAnswer)
			})
			var attempts []telegramRequest
			for _, req := range tg.snapshotRequests() {
				if req.Method == tc.method && strings.Contains(req.Text, policyAnswer) {
					attempts = append(attempts, req)
				}
			}
			assertCompletionFallback(t, attempts, tc.method, "💬 *Side query:* _quick question_\n\n"+policyAnswer)
		})
	}
}

func assertCompletionFallback(t *testing.T, attempts []telegramRequest, method, text string) {
	t.Helper()
	if len(attempts) != 2 || attempts[0].Method != method || attempts[1].Method != method ||
		attempts[0].ParseMode != telebot.ModeMarkdown || attempts[1].ParseMode != "" ||
		attempts[0].Text != text || attempts[1].Text != text {
		t.Fatalf("expected %s with Markdown then plain text %q, got %+v", method, text, attempts)
	}
}
