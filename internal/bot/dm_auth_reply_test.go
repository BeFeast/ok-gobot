package bot

import (
	"testing"

	"gopkg.in/telebot.v4"
)

func TestUnauthorizedReplyShowsIDOnlyInPrivateChats(t *testing.T) {
	private := &telebot.Chat{ID: 9001, Type: telebot.ChatPrivate}
	if got, want := unauthorizedReply(private, 9001), unauthorizedDMReply(9001); got != want {
		t.Fatalf("private reply = %q, want %q", got, want)
	}
	for _, chatType := range []telebot.ChatType{telebot.ChatGroup, telebot.ChatSuperGroup} {
		if got := unauthorizedReply(&telebot.Chat{ID: -100777, Type: chatType}, 9001); got != unauthorizedDMMessage {
			t.Fatalf("%s reply = %q, want the plain message without an ID", chatType, got)
		}
	}
}

func TestIsPairCommandMatchesOnlyThePairCommand(t *testing.T) {
	for _, text := range []string{"/pair", "/pair 123456", "/pair@okbot 123456", "  /pair 1"} {
		if !isPairCommand(text) {
			t.Errorf("isPairCommand(%q) = false, want true", text)
		}
	}
	for _, text := range []string{"/pairx hello", "/pairing", "/pair_me", "hello /pair", "/pai"} {
		if isPairCommand(text) {
			t.Errorf("isPairCommand(%q) = true: it would skip the auth gate", text)
		}
	}
}
