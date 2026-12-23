package bot

import (
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/config"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/tools"
)

const agentTestChat = int64(1019)

func newAgentCommandBot(t *testing.T) (*Bot, *storage.Store, *fakeTelegramAPI) {
	t.Helper()
	tg := newFakeTelegramAPI(t)
	b, store := newHubTestBot(t, tg, &approvalAIClient{}, &tools.LocalCommand{})
	registry, err := agent.NewProfileRegistry(agent.RegistryOptions{
		Model:              "vendor/base_model",
		DefaultPersonality: b.personality,
		BlessedProfiles:    true,
	})
	if err != nil {
		t.Fatalf("NewProfileRegistry: %v", err)
	}
	b.agentRegistry = registry
	b.registerAgentHandlers()
	return b, store, tg
}

func sendAgentCommand(b *Bot, text string) {
	b.api.ProcessUpdate(telebot.Update{Message: &telebot.Message{
		ID: 1, Text: text,
		Sender: &telebot.User{ID: agentTestChat},
		Chat:   &telebot.Chat{ID: agentTestChat, Type: telebot.ChatPrivate},
	}})
}

func pressAgentButton(b *Bot, id, data string) {
	b.api.ProcessUpdate(telebot.Update{Callback: &telebot.Callback{
		ID: id, Data: data,
		Sender:  &telebot.User{ID: agentTestChat},
		Message: &telebot.Message{ID: 77, Chat: &telebot.Chat{ID: agentTestChat, Type: telebot.ChatPrivate}},
	}})
}

func agentRequests(tg *fakeTelegramAPI, method string) []telegramRequest {
	var out []telegramRequest
	for _, req := range tg.snapshotRequests() {
		if req.Method == method {
			out = append(out, req)
		}
	}
	return out
}

func agentButtons(t *testing.T, markup string) map[string]string {
	t.Helper()
	var kb telebot.ReplyMarkup
	if err := json.Unmarshal([]byte(markup), &kb); err != nil {
		t.Fatalf("invalid keyboard %q: %v", markup, err)
	}
	buttons := map[string]string{}
	for _, row := range kb.InlineKeyboard {
		for _, button := range row {
			buttons[button.Data] = button.Text
		}
	}
	return buttons
}

func assertActiveAgent(t *testing.T, store *storage.Store, want string) {
	t.Helper()
	if got, err := store.GetActiveAgent(agentTestChat); err != nil || got != want {
		t.Fatalf("active agent = %q, %v, want %q", got, err, want)
	}
}

func TestAgentCommandShowsProfileKeyboard(t *testing.T) {
	b, _, tg := newAgentCommandBot(t)
	sendAgentCommand(b, "/agent")

	sent := agentRequests(tg, "sendMessage")
	if len(sent) != 1 || sent[0].ParseMode != telebot.ModeHTML {
		t.Fatalf("unexpected messages: %+v", sent)
	}
	for _, want := range []string{
		"✅ <b>default</b> (active)", "<b>strategist</b>", "<b>coder</b>", "<b>free-local-researcher</b>",
		"<code>vendor/base_model</code>", "Think: <code>high</code>", "Think: <code>medium</code>", "Think: <code>low</code>",
		"High-reasoning strategy and planning",
	} {
		if !strings.Contains(sent[0].Text, want) {
			t.Errorf("menu lacks %q:\n%s", want, sent[0].Text)
		}
	}
	buttons := agentButtons(t, sent[0].Markup)
	want := map[string]string{
		"agent:switch:default":               "✅ default",
		"agent:switch:strategist":            "strategist",
		"agent:switch:coder":                 "coder",
		"agent:switch:free-local-researcher": "free-local-researcher",
	}
	if len(buttons) != len(want) {
		t.Fatalf("buttons = %v, want %v", buttons, want)
	}
	for data, label := range want {
		if buttons[data] != label {
			t.Errorf("button %q = %q, want %q", data, buttons[data], label)
		}
	}
}

func TestAgentCallbackSwitchesBlessedProfiles(t *testing.T) {
	b, store, tg := newAgentCommandBot(t)
	think := map[string]string{
		agent.ProfileStrategist: "high", agent.ProfileCoder: "medium", agent.ProfileFreeLocalResearcher: "low",
	}
	for _, name := range []string{agent.ProfileStrategist, agent.ProfileCoder, agent.ProfileFreeLocalResearcher} {
		if err := store.SetSessionOption(agentTestChat, "think_level", "off"); err != nil {
			t.Fatal(err)
		}
		pressAgentButton(b, "tap-"+name, "agent:switch:"+name)

		assertActiveAgent(t, store, name)
		if level, _ := store.GetSessionOption(agentTestChat, "think_level"); level != "" {
			t.Errorf("%s: stale think override %q survived the switch", name, level)
		}
		if got := b.profileThinkLevel(agentTestChat); got != think[name] {
			t.Errorf("%s: think level = %q, want %q", name, got, think[name])
		}
		answers := agentRequests(tg, "answerCallbackQuery")
		if last := answers[len(answers)-1]; last.CallbackID != "tap-"+name || last.Text != "Switched to "+name {
			t.Errorf("%s: callback answer = %+v", name, last)
		}
		edits := agentRequests(tg, "editMessageText")
		if len(edits) != len(answers) {
			t.Fatalf("%s: %d edits for %d taps", name, len(edits), len(answers))
		}
		last := edits[len(edits)-1]
		if last.MessageID != 77 || !strings.Contains(last.Text, "✅ <b>"+name+"</b> (active)") {
			t.Errorf("%s: edited message = %+v", name, last)
		}
		if label := agentButtons(t, last.Markup)["agent:switch:"+name]; label != "✅ "+name {
			t.Errorf("%s: button label = %q", name, label)
		}
	}
}

func TestAgentCallbackRejectsUnknownProfile(t *testing.T) {
	b, store, tg := newAgentCommandBot(t)
	pressAgentButton(b, "ok", "agent:switch:coder")
	edits := len(agentRequests(tg, "editMessageText"))

	for _, data := range []string{"agent:switch:missing", "agent:switch:", "something-else"} {
		pressAgentButton(b, data, data)
		assertActiveAgent(t, store, agent.ProfileCoder)
		answers := agentRequests(tg, "answerCallbackQuery")
		last := answers[len(answers)-1]
		if last.CallbackID != data {
			t.Fatalf("%q was not answered", data)
		}
		if strings.HasPrefix(data, "agent:switch:") && !strings.Contains(last.Text, "no longer available") {
			t.Errorf("%q answered with %q", data, last.Text)
		}
	}
	if got := len(agentRequests(tg, "editMessageText")); got != edits {
		t.Fatalf("rejected callbacks edited the message (%d edits, want %d)", got, edits)
	}
}

func TestAgentCallbackRequiresAuthorization(t *testing.T) {
	b, store, tg := newAgentCommandBot(t)
	b.authManager.config = config.AuthConfig{Mode: "allowlist", AllowedUsers: []int64{5}}
	pressAgentButton(b, "stranger", "agent:switch:coder")

	assertActiveAgent(t, store, "default")
	answers := agentRequests(tg, "answerCallbackQuery")
	if len(answers) != 1 || !strings.Contains(answers[0].Text, "Not authorized") {
		t.Fatalf("answers = %+v", answers)
	}
}

func TestAgentCommandSwitchesByName(t *testing.T) {
	b, store, tg := newAgentCommandBot(t)

	sendAgentCommand(b, "/agent coder")
	assertActiveAgent(t, store, agent.ProfileCoder)
	sendAgentCommand(b, "/agent missing")
	assertActiveAgent(t, store, agent.ProfileCoder)
	if err := store.SetSessionOption(agentTestChat, "think_level", "high"); err != nil {
		t.Fatal(err)
	}
	sendAgentCommand(b, "/agent default")
	assertActiveAgent(t, store, "default")
	if level, _ := store.GetSessionOption(agentTestChat, "think_level"); level != "high" {
		t.Errorf("think override = %q, a profile without its own level must keep it", level)
	}
	sendAgentCommand(b, "/agent list")

	sent := agentRequests(tg, "sendMessage")
	if len(sent) != 4 {
		t.Fatalf("messages = %+v, want 4", sent)
	}
	for i, want := range []string{
		"✅ Switched to agent: `coder`\n\nModel: `vendor/base_model`",
		"❌ Agent 'missing' not found",
		"✅ Switched to agent: `default`\n\nModel: `vendor/base_model`",
		"Available Agents",
	} {
		if !strings.Contains(sent[i].Text, want) {
			t.Errorf("message %d = %q, want %q", i, sent[i].Text, want)
		}
	}
}

func TestAgentCommandWithoutRegistry(t *testing.T) {
	b, _, tg := newAgentCommandBot(t)
	b.agentRegistry = nil
	sendAgentCommand(b, "/agent")
	pressAgentButton(b, "tap", "agent:switch:coder")

	if sent := agentRequests(tg, "sendMessage"); len(sent) != 1 || !strings.Contains(sent[0].Text, "not configured") {
		t.Fatalf("messages = %+v", sent)
	}
	if answers := agentRequests(tg, "answerCallbackQuery"); len(answers) != 1 || !strings.Contains(answers[0].Text, "not configured") {
		t.Fatalf("answers = %+v", answers)
	}
}
