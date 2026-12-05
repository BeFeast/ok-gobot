package bot

import (
	"strings"
	"testing"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/config"
)

func TestRestrictedAuthAdminBootstrap(t *testing.T) {
	for _, mode := range []string{"allowlist", "pairing"} {
		t.Run(mode, func(t *testing.T) {
			bot, store, _ := newUnauthorizedDMTestBot(t)
			bot.authManager = newAuthManager(store, config.AuthConfig{Mode: mode, AdminID: 42}, time.Now)
			if !bot.authManager.CheckAccess(42, 42) || bot.authManager.CheckAccess(999, 999) {
				t.Fatal("only the configured admin should have access on a fresh database")
			}
			ctx := newPrivateAuthContext(42, "pair")
			if err := bot.guardUnauthorizedDM(false, bot.handleAuthCommand)(ctx); err != nil {
				t.Fatal(err)
			}
			if len(ctx.sent) != 1 || !strings.Contains(ctx.sent[0], "Pairing Code Generated") {
				t.Fatalf("admin /auth pair did not generate a code: %q", ctx.sent)
			}

			bot.authManager = newAuthManager(store, config.AuthConfig{Mode: mode}, time.Now)
			if bot.authManager.CheckAccess(0, 0) || bot.authManager.CheckAccess(42, 42) {
				t.Fatal("zero admin ID must not authorize anyone")
			}
		})
	}
}

func TestOpenAuthWithoutOptInDeniesAccess(t *testing.T) {
	manager := &AuthManager{config: config.AuthConfig{Mode: "open"}}
	if manager.CheckAccess(42, 42) {
		t.Fatal("open mode without opt-in must not grant access")
	}
}

func TestPairingLockout(t *testing.T) {
	_, store, _ := newUnauthorizedDMTestBot(t)
	now := time.Now()
	manager := newAuthManager(store, config.AuthConfig{Mode: "pairing"}, func() time.Time { return now })
	code := manager.GeneratePairingCode()
	for range 5 {
		if manager.ValidatePairingCode("invalid", 42, "") {
			t.Fatal("invalid code accepted")
		}
	}
	if manager.ValidatePairingCode(code, 42, "") {
		t.Fatal("valid code accepted after five failures")
	}
	for range 45 {
		manager.ValidatePairingCode("invalid", 42, "")
	}
	if count := manager.pairingAttempts[42].Count; count != 5 || manager.ValidatePairingCode(code, 42, "") {
		t.Fatalf("expected lockout to persist after 50 failures; recorded count: %d", count)
	}

	now = now.Add(14 * time.Minute)
	code = manager.GeneratePairingCode()
	if manager.ValidatePairingCode(code, 42, "") {
		t.Fatal("valid replacement code accepted before lockout ended")
	}
	now = now.Add(time.Minute)
	if !manager.ValidatePairingCode(code, 42, "") || !manager.CheckAccess(42, 42) {
		t.Fatal("expected successful pairing after 15 minutes")
	}
}

func TestPairingFailureWindowExpiresFromFirstFailure(t *testing.T) {
	_, store, _ := newUnauthorizedDMTestBot(t)
	now := time.Now()
	manager := newAuthManager(store, config.AuthConfig{Mode: "pairing"}, func() time.Time { return now })
	manager.ValidatePairingCode("invalid", 42, "")
	now = now.Add(pairingAttemptWindow - time.Second)
	manager.ValidatePairingCode("invalid", 42, "")
	if count := manager.pairingAttempts[42].Count; count != 2 {
		t.Fatalf("count before expiry = %d, want 2", count)
	}
	now = now.Add(time.Second)
	manager.ValidatePairingCode("invalid", 42, "")
	if count := manager.pairingAttempts[42].Count; count != 1 {
		t.Fatalf("count after expiry = %d, want 1", count)
	}
}

func TestPairCommandPerUserLimit(t *testing.T) {
	bot, store, _ := newUnauthorizedDMTestBot(t)
	now := time.Now()
	bot.authManager = newAuthManager(store, config.AuthConfig{Mode: "pairing"}, func() time.Time { return now })
	handler := bot.guardUnauthorizedDM(true, bot.handlePairCommand)
	for range maxPairRequests {
		if err := handler(newPrivateAuthContext(42, "")); err != nil {
			t.Fatal(err)
		}
	}
	code := bot.authManager.GeneratePairingCode()
	blocked := newPrivateAuthContext(42, code)
	if err := handler(blocked); err != nil {
		t.Fatal(err)
	}
	if len(blocked.sent) != 1 || !strings.Contains(blocked.sent[0], "Too many /pair requests") || store.IsUserAuthorized(42) {
		t.Fatalf("expected rate-limited response and no grant, got %q", blocked.sent)
	}
	other := newPrivateAuthContext(999, "")
	if err := handler(other); err != nil || len(other.sent) != 1 || !strings.Contains(other.sent[0], "Usage: /pair") {
		t.Fatalf("other user was rate-limited: response %q, error %v", other.sent, err)
	}
	now = now.Add(pairRequestPeriod)
	if err := handler(newPrivateAuthContext(42, code)); err != nil || !store.IsUserAuthorized(42) {
		t.Fatalf("expected pairing after the request window ended: %v", err)
	}
}

func newPrivateAuthContext(userID int64, payload string) *fakeContext {
	return &fakeContext{msg: &telebot.Message{
		Payload: payload,
		Chat:    &telebot.Chat{ID: userID, Type: telebot.ChatPrivate},
		Sender:  &telebot.User{ID: userID},
	}}
}
