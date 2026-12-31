package bot

import (
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/evolution"
	"ok-gobot/internal/tools"
)

func TestEvolutionTelegramApproval(t *testing.T) {
	for _, decision := range []string{"approve", "reject"} {
		t.Run(decision, func(t *testing.T) {
			tg := newFakeTelegramAPI(t)
			bot, store := newHubTestBot(t, tg, &approvalAIClient{}, &tools.LocalCommand{WorkDir: t.TempDir()})
			bot.adminID = 101
			engine := evolution.New(evolution.Config{Enabled: true, TasksPerCycle: 1, EvolutionDir: t.TempDir()}, store)
			bot.RegisterEvolutionApprovals(engine)
			// Use a gated snapshot to exercise the Telegram decision flow.
			candidate := evolution.CandidateMutation{
				Patterns: []string{"retry-loop"}, PromptDiff: "+ Verify before retrying",
				PromptDiffPercent: 0.05, Files: map[string]string{"candidate.md": "Review snapshot"},
			}
			payload, err := json.Marshal(candidate)
			if err != nil {
				t.Fatal(err)
			}
			id, err := store.CreateProposal(string(payload), 0.9, false)
			if err != nil || id == 0 {
				t.Fatalf("queue approval: id=%d err=%v", id, err)
			}
			if err := bot.sendEvolutionApproval(evolution.ApprovalCard{
				ID: id, Pattern: "retry-loop", Section: "Retry discipline", Diff: candidate.PromptDiff, Gate: "0.90",
			}); err != nil {
				t.Fatal(err)
			}
			prompt := tg.waitForText(t, "Evolution proposal #", botIntegrationWait)
			if prompt.ChatID != bot.adminID || prompt.ParseMode != "" || !strings.Contains(prompt.Text, "retry-loop") || !strings.Contains(prompt.Text, "Section: Retry discipline") || !strings.Contains(prompt.Text, "Gate: 0.90") || !strings.Contains(prompt.Text, "Diff:") {
				t.Fatalf("bad card: %+v", prompt)
			}
			var markup telebot.ReplyMarkup
			if err := json.Unmarshal([]byte(prompt.Markup), &markup); err != nil || len(markup.InlineKeyboard) != 1 || len(markup.InlineKeyboard[0]) != 2 {
				t.Fatalf("bad keyboard: %s", prompt.Markup)
			}
			buttons := markup.InlineKeyboard[0]
			press := func(index int, sender, chat int64) {
				bot.api.ProcessUpdate(telebot.Update{Callback: &telebot.Callback{ID: "click", Sender: &telebot.User{ID: sender}, Data: buttons[index].Data, Message: &telebot.Message{ID: prompt.MessageID, Chat: &telebot.Chat{ID: chat, Type: telebot.ChatPrivate}}}})
			}
			press(0, 202, 101)
			press(0, 101, 202)
			if pending, err := store.PendingProposal(); err != nil || pending == nil {
				t.Fatalf("lost pending approval: %v %v", pending, err)
			}
			if decision == "approve" {
				press(0, 101, 101)
			} else {
				press(1, 101, 101)
			}
			version, err := store.GetLatestEvolutionVersion()
			if err != nil || (version != nil) != (decision == "approve") {
				t.Fatalf("version: %+v %v", version, err)
			}
			events, err := store.ListEvidenceEvents("evolution", 10)
			if err != nil || len(events) != 1 || events[0].Payload["decision"] != decision || events[0].Payload["source"] != "telegram" {
				t.Fatalf("decision: %+v %v", events, err)
			}
		})
	}
}

func TestEvolutionCardPreview(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	bot, _ := newHubTestBot(t, tg, &approvalAIClient{}, &tools.LocalCommand{WorkDir: t.TempDir()})
	bot.adminID = 101
	if err := bot.sendEvolutionApproval(evolution.ApprovalCard{ID: 1, Diff: "+ password=examplevalue \u202e" + strings.Repeat("sample text ", 200)}); err != nil {
		t.Fatal(err)
	}
	text := tg.waitForText(t, "Evolution proposal #", botIntegrationWait).Text
	if strings.Contains(text, "examplevalue") || strings.Contains(text, "\u202e") || !strings.HasSuffix(text, "…") {
		t.Fatal("unsafe or unbounded excerpt")
	}
}
