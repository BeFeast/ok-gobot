package bot

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf16"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/config"
	"ok-gobot/internal/storage"
)

const (
	sessionsChatID = int64(5150) // the private chat of dmContext
	sessionsKey    = "dm:5150"
)

func newSessionsTestBot(t *testing.T) *Bot {
	t.Helper()
	b, _ := newChatPolicyTestBot(t, newFakeTelegramAPI(t), "standby")
	return b
}

// operatorContext is a message from the bot admin's private chat.
func operatorContext(b *Bot) *fakeContext {
	b.adminID = sessionsChatID
	c := dmContext(1, "")
	c.msg.Sender.ID = sessionsChatID
	return c
}

func runSessions(t *testing.T, b *Bot, c *fakeContext, payload string) string {
	t.Helper()
	c.sent = nil
	c.msg.Payload = payload
	if err := b.handleSessionsCommand(c); err != nil {
		t.Fatalf("/sessions %s: %v", payload, err)
	}
	if len(c.sent) == 0 {
		t.Fatalf("/sessions %s sent nothing", payload)
	}
	for _, text := range c.sent {
		if n := len(utf16.Encode([]rune(text))); n > 4096 {
			t.Fatalf("/sessions %s sent %d UTF-16 units", payload, n)
		}
	}
	return strings.Join(c.sent, "\n")
}

func wantText(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

func sessionMeta(t *testing.T, b *Bot, key string) storage.SessionMeta {
	t.Helper()
	meta, err := b.store.GetSessionMeta(key)
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

func seedSession(t *testing.T, b *Bot, chatID int64, tokens int, name string) {
	t.Helper()
	if err := b.store.UpdateTokenUsage(chatID, tokens, 0, tokens); err != nil {
		t.Fatal(err)
	}
	if name != "" {
		if err := b.store.SetSessionName(storage.ChatSessionKey(chatID), name); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSessionsCommandListsPinnedFirstForOperator(t *testing.T) {
	b := newSessionsTestBot(t)
	c := operatorContext(b)
	seedSession(t, b, sessionsChatID, 12800, "")
	seedSession(t, b, -77, 25000, "Team_room")
	if err := b.store.SetSessionPinned("group:-77", true); err != nil {
		t.Fatal(err)
	}
	if err := b.store.SetSessionContextBudget("group:-77", 50000); err != nil {
		t.Fatal(err)
	}

	text := runSessions(t, b, c, "")
	wantText(t, text, "Sessions (2)", "📌 Team_room (group:-77)\n", "50% · 25.0k/50.0k (custom budget)",
		sessionsKey+" ◀ active", "10% · 12.8k/128.0k\n")
	if strings.Index(text, "group:-77") > strings.Index(text, sessionsKey) {
		t.Errorf("the pinned session is not first:\n%s", text)
	}
}

func TestSessionsCommandHidesOtherSessions(t *testing.T) {
	b := newSessionsTestBot(t)
	b.adminID = 7 // the sender of dmContext
	seedSession(t, b, 99, 100, "Private plans")

	user := dmContext(1, "")
	user.msg.Sender.ID = 8
	group := dmContext(1, "")
	group.msg.Chat = &telebot.Chat{ID: -5, Type: telebot.ChatSuperGroup}
	for name, c := range map[string]*fakeContext{"another user": user, "admin in a group": group} {
		text := runSessions(t, b, c, "")
		wantText(t, text, "Sessions (1)", string(sessionKeyForChat(c.msg.Chat))+" ◀ active")
		if strings.Contains(text, "Private plans") || strings.Contains(text, "dm:99") {
			t.Errorf("%s sees another session:\n%s", name, text)
		}
		for _, target := range []string{"Private plans", "dm:99"} {
			wantText(t, runSessions(t, b, c, "pin "+target), "Session not found")
		}
	}
	if sessionMeta(t, b, "dm:99").Pinned {
		t.Fatal("another chat's session was pinned")
	}
}

func TestSessionsCommandPin(t *testing.T) {
	b := newSessionsTestBot(t)
	c := operatorContext(b)
	seedSession(t, b, 1, 0, "Release work")
	seedSession(t, b, 2, 0, "Twin")
	seedSession(t, b, 3, 0, "twin")

	wantText(t, runSessions(t, b, c, "pin"), "📌 Pinned: "+sessionsKey)
	if !sessionMeta(t, b, sessionsKey).Pinned {
		t.Fatal("the current session is not pinned")
	}
	wantText(t, runSessions(t, b, c, "unpin"), "Unpinned: "+sessionsKey)
	if sessionMeta(t, b, sessionsKey).Pinned {
		t.Fatal("the current session is still pinned")
	}

	wantText(t, runSessions(t, b, c, "pin release WORK"), "Pinned: Release work (dm:1)")
	if !sessionMeta(t, b, "dm:1").Pinned {
		t.Fatal("pin by name failed")
	}
	wantText(t, runSessions(t, b, c, "unpin dm:1"), "Unpinned: Release work")
	if sessionMeta(t, b, "dm:1").Pinned {
		t.Fatal("unpin by key failed")
	}
	wantText(t, runSessions(t, b, c, "pin twin"), "Several sessions have this name")
	wantText(t, runSessions(t, b, c, "pin missing"), "Session not found")
	wantText(t, runSessions(t, b, c, "frobnicate"), "Usage:", "/sessions rename <title>")
}

func TestSessionsCommandRename(t *testing.T) {
	b := newSessionsTestBot(t)
	c := dmContext(1, "")

	wantText(t, runSessions(t, b, c, "rename  My \u202e release   work"), "renamed to: My release work")
	if name := sessionMeta(t, b, sessionsKey).Name; name != "My release work" {
		t.Fatalf("name = %q", name)
	}
	wantText(t, runSessions(t, b, c, ""), "My release work ("+sessionsKey+") ◀ active")
	wantText(t, runSessions(t, b, c, "rename"), "Usage: /sessions rename")
	wantText(t, runSessions(t, b, c, "rename "+strings.Repeat("x", storage.MaxSessionNameLen+1)), "longer than 64")
	if name := sessionMeta(t, b, sessionsKey).Name; name != "My release work" {
		t.Fatalf("a rejected rename changed the name to %q", name)
	}
}

func TestSessionsCommandBudget(t *testing.T) {
	b := newSessionsTestBot(t)
	c := dmContext(1, "")

	wantText(t, runSessions(t, b, c, "budget 50000"), "set to 50000 tokens", "model default: 128000")
	for _, bad := range []string{"budget", "budget lots", "budget 1.5", "budget -1", "budget 10000001", "budget 99999999999999999999"} {
		runSessions(t, b, c, bad)
		if got := sessionMeta(t, b, sessionsKey).ContextBudget; got != 50000 {
			t.Fatalf("/sessions %s changed the budget to %d", bad, got)
		}
	}
	for _, reset := range []string{"default", "0"} {
		if err := b.store.SetSessionContextBudget(sessionsKey, 50000); err != nil {
			t.Fatal(err)
		}
		wantText(t, runSessions(t, b, c, "budget "+reset), "model default: 128000")
		if got := sessionMeta(t, b, sessionsKey).ContextBudget; got != 0 {
			t.Fatalf("/sessions budget %s left %d", reset, got)
		}
	}
}

func TestSessionsCommandSplitsLongList(t *testing.T) {
	b := newSessionsTestBot(t)
	c := operatorContext(b)
	for id := int64(1); id <= maxListedSessions+5; id++ {
		seedSession(t, b, id, 0, strings.Repeat("🦞", storage.MaxSessionNameLen))
		if err := b.store.SetSessionPinned(fmt.Sprintf("dm:%d", id), true); err != nil {
			t.Fatal(err)
		}
	}
	text := runSessions(t, b, c, "")
	if len(c.sent) < 2 {
		t.Errorf("sent %d message(s), want the list split", len(c.sent))
	}
	// The active session is shown although it is past the limit.
	wantText(t, text, "… and 5 more", sessionsKey+" ◀ active")
}

func TestContextCommandShowsSessionMetaAndBudget(t *testing.T) {
	b := newSessionsTestBot(t)
	seedSession(t, b, sessionsChatID, 12800, "")
	show := func() string {
		c := dmContext(1, "/context")
		if err := b.handleContextCommand(c); err != nil {
			t.Fatal(err)
		}
		return c.sent[0]
	}
	wantText(t, show(), "Name: (unnamed)\n", "Used: 12.8k / 128.0k (10%)", "Budget: 128.0k (model default)")

	name, pinned, budget := "my_release", true, 25600
	if err := b.store.UpdateSessionMeta(sessionsKey, storage.SessionMetaPatch{Name: &name, Pinned: &pinned, ContextBudget: &budget}); err != nil {
		t.Fatal(err)
	}
	wantText(t, show(), `Name: my\_release 📌 pinned`, "Used: 12.8k / 25.6k (50%)",
		"Budget: 25.6k (session override, model default 128.0k)")
	wantText(t, b.buildStatusString(sessionsChatID), "Context: 12.8k/25.6k (50%)")
}

func TestContextBudgetTrimsRunHistory(t *testing.T) {
	for _, tc := range []struct {
		budget  int
		wantOld bool
	}{{0, true}, {2000, false}} {
		b, client := newChatPolicyTestBot(t, newFakeTelegramAPI(t), "standby")
		for i := 0; i < 20; i++ {
			question := fmt.Sprintf("question-%02d %s", i, strings.Repeat("x", 400))
			if err := b.store.SaveSessionMessagePairV2(sessionsKey, question, "answer", ""); err != nil {
				t.Fatal(err)
			}
		}
		if err := b.store.SetSessionContextBudget(sessionsKey, tc.budget); err != nil {
			t.Fatal(err)
		}
		chat := &telebot.Chat{ID: sessionsChatID, Type: telebot.ChatPrivate}
		if err := b.processViaHub(context.Background(), telegramDelivery{Chat: chat}, sessionKeyForChat(chat), "new turn", ""); err != nil {
			t.Fatal(err)
		}
		if !client.sawUserText("question-19") || !client.sawUserText("new turn") {
			t.Errorf("budget %d: the latest messages are missing", tc.budget)
		}
		if got := client.sawUserText("question-00"); got != tc.wantOld {
			t.Errorf("budget %d: oldest message sent = %v, want %v", tc.budget, got, tc.wantOld)
		}
	}
}

func TestSessionsCommandRejectsUnauthorized(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	b, store := newHubTestBot(t, tg, &policyAIClient{}, &blockingTool{name: "noop"})
	b.authManager.config = config.AuthConfig{Mode: "allowlist"}
	b.registerExtraHandlers()

	for i, text := range []string{
		"/sessions", "/sessions pin", "/sessions unpin", "/sessions pin " + sessionsKey,
		"/sessions rename Mine", "/sessions budget 5000",
	} {
		for _, chat := range []*telebot.Chat{
			{ID: sessionsChatID, Type: telebot.ChatPrivate}, {ID: -5, Type: telebot.ChatSuperGroup},
		} {
			before := len(tg.snapshotRequests())
			b.api.ProcessUpdate(telebot.Update{Message: &telebot.Message{
				ID: i + 1, Text: text, Chat: chat, Sender: &telebot.User{ID: 9001},
			}})
			replies := tg.snapshotRequests()[before:]
			if len(replies) != 1 || !strings.Contains(replies[0].Text, "Not authorized") {
				t.Errorf("%s in %s: replies = %+v, want one denial", text, chat.Type, replies)
			}
		}
	}
	assertTableCount(t, store, "session_meta", 0)
}

func TestSessionsCommandIsListed(t *testing.T) {
	c := dmContext(1, "/commands")
	b := newSessionsTestBot(t)
	if err := b.handleCommandsCommand(c); err != nil {
		t.Fatal(err)
	}
	wantText(t, c.sent[0], "/sessions — ")
	for _, cmd := range b.builtinCommands() {
		if cmd.Text == "sessions" {
			return
		}
	}
	t.Error("/sessions is missing from the command menu")
}

func TestMigrationMovesSessionMeta(t *testing.T) {
	b := newSessionsTestBot(t)
	name, pinned, budget := "Team", true, 9000
	if err := b.store.UpdateSessionMeta("group:-5", storage.SessionMetaPatch{Name: &name, Pinned: &pinned, ContextBudget: &budget}); err != nil {
		t.Fatal(err)
	}
	if err := b.migrateSessionData(-5, -1005); err != nil {
		t.Fatal(err)
	}
	if meta := sessionMeta(t, b, "group:-1005"); meta.Name != name || !meta.Pinned || meta.ContextBudget != budget {
		t.Errorf("new chat = %+v", meta)
	}
	if meta := sessionMeta(t, b, "group:-5"); meta.Name != "" || meta.Pinned || meta.ContextBudget != 0 {
		t.Errorf("old chat keeps the metadata: %+v", meta)
	}
}
