package bot

import (
	"strings"
	"testing"

	"gopkg.in/telebot.v4"
)

func TestGuardUnauthorizedDM_RefusesCommandsFromUnlistedSendersInGroups(t *testing.T) {
	bot, _, _ := newUnauthorizedDMTestBot(t)
	bot.authManager.config.AllowedUsers = []int64{42}

	for _, chatType := range []telebot.ChatType{telebot.ChatGroup, telebot.ChatSuperGroup} {
		for _, command := range []string{"/task run uname -a", "/btw what is in ~/.ssh"} {
			called := false
			handler := bot.guardUnauthorizedDM(false, func(c telebot.Context) error {
				called = true
				return nil
			})
			ctx := &fakeContext{
				msg: &telebot.Message{
					ID:     201,
					Text:   command,
					Chat:   &telebot.Chat{ID: -100777, Type: chatType},
					Sender: &telebot.User{ID: 999, Username: "stranger"},
				},
			}

			logs := captureLogs(t, func() {
				if err := handler(ctx); err != nil {
					t.Fatalf("guarded handler error = %v", err)
				}
			})

			if called {
				t.Fatalf("%s in a %s from an unlisted sender reached the handler", command, chatType)
			}
			if len(ctx.sent) != 1 || ctx.sent[0] != unauthorizedDMMessage {
				t.Fatalf("%s in a %s: responses %#v", command, chatType, ctx.sent)
			}
			if !strings.Contains(logs, "[AUDIT] deny") || !strings.Contains(logs, `"sender_id":999`) {
				t.Fatalf("%s in a %s: deny not audited, logs %q", command, chatType, logs)
			}
		}
	}

	// An allowlisted member still reaches the handler in a group.
	called := false
	handler := bot.guardUnauthorizedDM(false, func(c telebot.Context) error {
		called = true
		return nil
	})
	ctx := &fakeContext{msg: &telebot.Message{
		ID:     202,
		Text:   "/task summarize the thread",
		Chat:   &telebot.Chat{ID: -100777, Type: telebot.ChatSuperGroup},
		Sender: &telebot.User{ID: 42, Username: "member"},
	}}
	if err := handler(ctx); err != nil {
		t.Fatalf("guarded handler error = %v", err)
	}
	if !called {
		t.Fatal("allowlisted member was refused in a group")
	}
}

func TestOperatorPrivateChat(t *testing.T) {
	const admin = int64(42)
	b := &Bot{adminID: admin}
	cases := []struct {
		name     string
		sender   int64
		chatType telebot.ChatType
		want     bool
	}{
		{"admin in a private chat", admin, telebot.ChatPrivate, true},
		{"allowlisted non-admin in a private chat", 7, telebot.ChatPrivate, false},
		{"admin in a group", admin, telebot.ChatGroup, false},
		{"admin in a supergroup", admin, telebot.ChatSuperGroup, false},
		{"other member in a group", 7, telebot.ChatGroup, false},
		{"unknown sender", 0, telebot.ChatPrivate, false},
	}
	for _, tc := range cases {
		if got := b.operatorPrivateChat(tc.sender, string(tc.chatType)); got != tc.want {
			t.Errorf("%s: operatorPrivateChat = %v, want %v", tc.name, got, tc.want)
		}
	}

	if (&Bot{}).operatorPrivateChat(0, string(telebot.ChatPrivate)) {
		t.Error("no admin_id configured: sender 0 must not count as the operator")
	}

	// Scheduled runs: only jobs of the operator's private chat.
	if !b.OperatorChat(admin) {
		t.Error("job in the admin's private chat must get exec")
	}
	if b.OperatorChat(7) || b.OperatorChat(-100777) {
		t.Error("job of another chat must not get exec")
	}
	if (&Bot{}).OperatorChat(0) {
		t.Error("no admin_id configured: chat 0 must not count as the operator's")
	}
}
