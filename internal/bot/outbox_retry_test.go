package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/ai"
	"ok-gobot/internal/storage"

	"gopkg.in/telebot.v4"
)

// The failure being pinned: an answer that was computed, committed, but never
// sent — because the send failed or the process died first. On the next start
// it must actually arrive, and it must not arrive twice.

func newOutboxTestBot(t *testing.T, server *httptest.Server) (*Bot, *storage.Store) {
	t.Helper()
	api, err := telebot.NewBot(telebot.Settings{
		Offline: true,
		Token:   "token",
		URL:     server.URL,
		Client:  server.Client(),
	})
	if err != nil {
		t.Fatalf("telebot.NewBot: %v", err)
	}
	store, err := storage.New(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return &Bot{api: api, store: store}, store
}

func TestOutboxRedeliversAfterRestart(t *testing.T) {
	var sends int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sends++
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":99,"chat":{"id":7,"type":"private"}}}`)
	}))
	defer server.Close()

	b, store := newOutboxTestBot(t, server)

	// A previous process committed the answer and died before sending it.
	if _, err := store.EnqueueOutbox(7, "the answer nobody saw", "task"); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	b.drainOutbox()
	if sends != 1 {
		t.Fatalf("expected exactly 1 send on restart, got %d", sends)
	}

	// A second pass must not send it again.
	b.drainOutbox()
	if sends != 1 {
		t.Fatalf("answer was re-sent: %d sends total", sends)
	}

	pending, err := store.PendingOutbox(10)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected nothing owed after redelivery, got %d", len(pending))
	}
}

func TestOutboxKeepsOwingWhenTelegramRefuses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`)
	}))
	defer server.Close()

	b, store := newOutboxTestBot(t, server)
	if _, err := store.EnqueueOutbox(7, "undeliverable", "task"); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	b.drainOutbox()

	pending, err := store.PendingOutbox(10)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("a failed send must stay owed, got %d pending", len(pending))
	}
	if pending[0].Attempts != 1 {
		t.Fatalf("attempt not counted: %d", pending[0].Attempts)
	}
	if pending[0].LastError == "" {
		t.Fatal("failure reason not recorded")
	}
}

func TestBackgroundToolResultPersistsRedactedHeadAndTailBeforeSending(t *testing.T) {
	const chatID int64 = 7
	key := agent.NewDMSessionKey(chatID)
	var mu sync.Mutex
	var store *storage.Store
	var sent []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var payload map[string]json.RawMessage
		var message string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode Telegram request: %v", err)
		} else if err := json.Unmarshal(payload["text"], &message); err != nil {
			t.Errorf("decode Telegram message: %v", err)
		}
		if len(payload["parse_mode"]) != 0 {
			t.Errorf("tool output must be sent as plain text: %s", payload["parse_mode"])
		}
		sent = append(sent, message)
		if len(sent) == 1 {
			var queued string
			var attempts int
			err := store.DB().QueryRow(`SELECT text, attempts FROM outbox WHERE state = 'sending'`).Scan(&queued, &attempts)
			if err != nil || queued != message || attempts != 1 {
				t.Errorf("outbox before first send = %q, %d attempts, %v", queued, attempts, err)
			}
			history, err := store.GetSessionMessagesV2(string(key), 10)
			if err != nil || len(history) != 1 || history[0].Role != ai.RoleAssistant || history[0].Content != message {
				t.Errorf("transcript before first send = %+v, %v", history, err)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":99,"chat":{"id":7,"type":"private"}}}`)
	}))
	defer server.Close()

	b, testStore := newOutboxTestBot(t, server)
	mu.Lock()
	store = testStore
	mu.Unlock()
	output := "first line\nBearer output/example-credential\n" + strings.Repeat("界", 2000) + "\nlast line"
	b.deliverBackgroundToolResult(&telebot.Chat{ID: chatID}, key, true, "local", output, fmt.Errorf("password=error-credential"))
	pending, err := store.PendingOutbox(10)
	if err != nil || len(pending) != 1 || pending[0].Attempts != 1 || pending[0].Origin != backgroundToolOutboxOrigin {
		t.Fatalf("pending after failed send = %+v, %v", pending, err)
	}
	message := pending[0].Text
	if !utf8.ValidString(message) || len(message) > 3650 || !strings.Contains(message, "output truncated") ||
		!strings.Contains(message, "first line") || !strings.HasSuffix(message, "last line") ||
		strings.Contains(message, "credential") || !strings.Contains(message, "password=***") || !strings.Contains(message, "Bearer ***") {
		t.Fatalf("unexpected formatted result (length %d): %q", len(message), message)
	}

	b.drainOutbox()
	b.drainOutbox()
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2 || sent[0] != message || !strings.HasSuffix(sent[1], message) {
		t.Fatalf("expected original send and one plain-text retry, got %d sends", len(sent))
	}
}

func TestBackgroundToolCancellationSendsShortNotice(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	b, store := newOutboxTestBot(t, tg.server)
	const chatID int64 = 7
	key := agent.NewDMSessionKey(chatID)
	b.deliverBackgroundToolResult(&telebot.Chat{ID: chatID}, key, true, "local", "discarded partial output", context.Canceled)
	const want = "Background tool local cancelled."
	if req, ok := tg.findText(want); !ok || req.Text != want {
		t.Fatalf("cancellation notification = %+v", req)
	}
	history, err := store.GetSessionMessagesV2(string(key), 10)
	if err != nil || len(history) != 1 || history[0].Content != want {
		t.Fatalf("cancellation transcript = %+v, %v", history, err)
	}
}

func TestBackgroundToolDeliveryReclaimsClaimAfterItAges(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	b, store := newOutboxTestBot(t, tg.server)
	const message = "Background tool local finished."
	id, err := store.EnqueueSessionReplySending("dm:7", 7, message, backgroundToolOutboxOrigin)
	if err != nil {
		t.Fatal(err)
	}
	b.drainOutbox()
	if tg.hasText(message) {
		t.Fatal("the outbox retried a fresh claim")
	}
	if _, err := store.DB().Exec(`UPDATE outbox SET updated_at = datetime('now', '-6 minutes') WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	b.drainOutbox()
	if !tg.hasText(message) {
		t.Fatal("the outbox did not retry an abandoned claim")
	}
}

func TestBackgroundToolDeliveryDoesNotReclaimActiveDirectSend(t *testing.T) {
	started := make(chan struct{})
	releaseSend := make(chan struct{})
	var sends atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if sends.Add(1) == 1 {
			close(started)
			<-releaseSend
		}
		writeTelegramOK(w, &telebot.Message{ID: 99, Chat: &telebot.Chat{ID: 7, Type: telebot.ChatPrivate}})
	}))
	defer server.Close()
	b, store := newOutboxTestBot(t, server)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.deliverBackgroundToolResult(&telebot.Chat{ID: 7}, "dm:7", true, "local", "result", nil)
	}()
	release := sync.OnceFunc(func() { close(releaseSend) })
	defer func() { release(); <-done }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("direct send did not start")
	}
	if _, err := store.DB().Exec(`UPDATE outbox SET updated_at = datetime('now', '-6 minutes') WHERE state = 'sending'`); err != nil {
		t.Fatal(err)
	}
	b.drainOutbox()
	var state string
	if err := store.DB().QueryRow(`SELECT state FROM outbox`).Scan(&state); err != nil || state != "sending" || sends.Load() != 1 {
		t.Fatalf("direct claim changed while send was active: state=%q, sends=%d, err=%v", state, sends.Load(), err)
	}
	release()
	<-done
	b.drainOutbox()
	if got := sends.Load(); got != 1 {
		t.Fatalf("direct send was duplicated: %d sends", got)
	}
}

func TestBackgroundToolDeliveryWarnsAfterFailedAcknowledgement(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	b, store := newOutboxTestBot(t, tg.server)
	if _, err := store.DB().Exec(`CREATE TRIGGER reject_delivery BEFORE UPDATE OF state ON outbox
		WHEN NEW.state = 'delivered' BEGIN SELECT RAISE(ABORT, 'acknowledgement failed'); END`); err != nil {
		t.Fatal(err)
	}
	b.deliverBackgroundToolResult(&telebot.Chat{ID: 7}, "dm:7", true, "local", "result", nil)
	const original = "Background tool local finished.\n\nresult"
	if got, ok := tg.findText(original); !ok || got.Text != original {
		t.Fatalf("original delivery = %+v", got)
	}
	var state string
	var attempts int
	if err := store.DB().QueryRow(`SELECT state, attempts FROM outbox`).Scan(&state, &attempts); err != nil || state != "sending" || attempts != 1 {
		t.Fatalf("unacknowledged claim = %q, %d attempts, %v", state, attempts, err)
	}
	if _, err := store.DB().Exec(`DROP TRIGGER reject_delivery;
		UPDATE outbox SET updated_at = datetime('now', '-6 minutes') WHERE state = 'sending'`); err != nil {
		t.Fatal(err)
	}
	b.drainOutbox()
	if !tg.hasText("🔁 Redelivered (this may be a duplicate)\n\n" + original) {
		t.Fatal("retry did not warn that it might duplicate a successful send")
	}
}
