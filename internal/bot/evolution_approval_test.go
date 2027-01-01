package bot

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/evolution"
	"ok-gobot/internal/tools"
)

func TestEvolutionTelegramApproval(t *testing.T) {
	for _, decision := range []string{"approve", "reject"} {
		t.Run(decision, func(t *testing.T) {
			tg := newFakeTelegramAPI(t)
			bot, store := newHubTestBot(t, tg, &approvalAIClient{}, &tools.LocalCommand{WorkDir: t.TempDir()})
			bot.adminID = 101
			root, soul := t.TempDir(), t.TempDir()
			dir := filepath.Join(root, "candidate")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			next := bootstrap.DefaultHarness() + "\nCheck the result.\n"
			for name, content := range map[string]string{"candidate.md": next, "audit.json": "{}", "gate-report.json": fmt.Sprintf(`{"candidate_sha256":"%x","decision":"accept","delta_held_in":0.1,"delta_held_out":0,"baseline":{"held_in":0.7,"held_out":0.8},"candidate":{"held_in":0.8,"held_out":0.8}}`, sha256.Sum256([]byte(next)))} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			engine := evolution.New(evolution.Config{Enabled: true, TasksPerCycle: 1, EvolutionDir: root, SoulPath: soul}, store)
			bot.RegisterEvolutionApprovals(engine)
			engine.ObserveTask("failed", "chat", false, 10, 20, 0, nil)
			prompt := tg.waitForText(t, "Evolution proposal #", botIntegrationWait)
			if prompt.ChatID != bot.adminID || prompt.ParseMode != "" || !strings.Contains(prompt.Text, "Check the result.") || !strings.Contains(prompt.Text, "Section: HARNESS.md") || !strings.Contains(prompt.Text, "Gate: accept") || !strings.Contains(prompt.Text, "Diff:") {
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
			live, err := os.ReadFile(filepath.Join(soul, "HARNESS.md"))
			count := 1
			if decision == "approve" {
				count++
				if err != nil || string(live) != next {
					t.Fatalf("live harness: %v", err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("rejected file: %v", err)
			}
			events, err := store.ListEvidenceEvents("evolution", 10)
			if err != nil || len(events) != count || events[0].Payload["decision"] != decision || events[0].Payload["source"] != "telegram" {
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
