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
			// The engine's analysis notes cannot produce a proposal on their own.
			// Start with a stored candidate that passed the non-regression gate.
			candidate := evolution.CandidateMutation{
				Files: map[string]string{"candidate.md": "evaluated harness"},
				GateResult: &evolution.GateResult{
					Decision:    evolution.Accept,
					Baseline:    evolution.Rates{HeldIn: 0.5, HeldOut: 0.5},
					Candidate:   evolution.Rates{HeldIn: 1, HeldOut: 0.5},
					DeltaHeldIn: 0.5,
				},
			}
			data, err := json.Marshal(candidate)
			if err != nil {
				t.Fatal(err)
			}
			id, err := store.CreateProposal(string(data), 0.75, false)
			if err != nil {
				t.Fatal(err)
			}
			if err := bot.sendEvolutionApproval(evolution.ApprovalCard{
				ID: id, Pattern: "high_failure_rate", Section: "candidate.md",
				Gate: "held_in +50.00 pp, held_out +0.00 pp", Diff: "+ check",
			}); err != nil {
				t.Fatal(err)
			}
			prompt := tg.waitForText(t, "Evolution proposal #", botIntegrationWait)
			if prompt.ChatID != bot.adminID || prompt.ParseMode != "" || !strings.Contains(prompt.Text, "high_failure_rate") || !strings.Contains(prompt.Text, "Section: candidate.md") || !strings.Contains(prompt.Text, "Gate: held_in +50.00 pp, held_out +0.00 pp") || !strings.Contains(prompt.Text, "Diff:") {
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
