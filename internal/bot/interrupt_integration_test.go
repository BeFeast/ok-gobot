package bot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/ai"
	"ok-gobot/internal/config"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/tools"
)

func TestHandleMessage_InterruptDefaultRespondsDuringLongToolCall(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	testBot, store, slow := newInterruptTestBot(t, tg)

	const chatID int64 = 4242
	if err := store.SaveSession(chatID, "existing session state"); err != nil {
		t.Fatalf("SaveSession() error = %v", err)
	}

	first := &fakeContext{
		msg: &telebot.Message{
			ID:   100,
			Text: "start slow tool",
			Chat: &telebot.Chat{ID: chatID, Type: telebot.ChatPrivate},
			Sender: &telebot.User{
				ID:       7,
				Username: "tester",
			},
		},
	}
	second := &fakeContext{
		msg: &telebot.Message{
			ID:   101,
			Text: "interrupt now",
			Chat: &telebot.Chat{ID: chatID, Type: telebot.ChatPrivate},
			Sender: &telebot.User{
				ID:       7,
				Username: "tester",
			},
		},
	}

	if err := testBot.handleMessage(context.Background(), first); err != nil {
		t.Fatalf("first handleMessage() error = %v", err)
	}

	select {
	case <-slow.started:
	case <-time.After(3 * time.Second):
		t.Fatal("slow tool did not start")
	}
	firstAck := tg.waitForText(t, telegramStatusPhrase(jobStatusAccepted), 2*time.Second)

	start := time.Now()
	if err := testBot.handleMessage(context.Background(), second); err != nil {
		t.Fatalf("second handleMessage() error = %v", err)
	}

	req := tg.waitForText(t, "Second message handled immediately.", 3*time.Second)
	if req.Method != "sendRichMessage" {
		t.Fatalf("unexpected telegram method for final response: %+v", req)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("second response arrived too slowly: %s", elapsed)
	}
	if tg.hasText("queued — previous run in progress") {
		t.Fatal("interrupt-mode scenario should not send queued placeholder")
	}

	// The timing requirement is the immediate second answer above. The waits
	// below only observe cleanup, so they use the shared integration bound
	// rather than a wall-clock window that a loaded runner can miss.
	select {
	case <-slow.canceled:
	case <-time.After(botIntegrationWait):
		t.Fatal("slow tool was not cancelled after interrupt")
	}
	waitForInterruptBotIdle(t, testBot, chatID, botIntegrationWait)
	tg.waitForRequest(t, "first turn stopped", botIntegrationWait, func(req telegramRequest) bool {
		return req.Method == "editMessageText" && req.MessageID == firstAck.MessageID &&
			strings.HasPrefix(req.Text, telegramStatusPhrase(jobStatusCancelled))
	})
	secondAck := tg.waitForRequest(t, "second turn placeholder", botIntegrationWait, func(req telegramRequest) bool {
		return req.Method == "sendMessage" && req.MessageID != firstAck.MessageID &&
			req.Text == telegramStatusPhrase(jobStatusAccepted)
	})
	tg.waitForRequest(t, "second turn placeholder deleted", botIntegrationWait, func(req telegramRequest) bool {
		return req.Method == "deleteMessage" && req.MessageID == secondAck.MessageID
	})
}

func waitForReplyDeliveries(t *testing.T, b *Bot) {
	t.Helper()
	deadline := time.Now().Add(botIntegrationWait)
	for b.replyDeliveries.Load() > 0 {
		if time.Now().After(deadline) {
			t.Error("interactive reply delivery did not finish before cleanup")
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForInterruptBotIdle(t *testing.T, b *Bot, chatID int64, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !b.queueManager.IsRunning(chatID) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("bot did not finish interrupted follow-up run")
}

type fakeTelegramAPI struct {
	server               *httptest.Server
	mu                   sync.Mutex
	requests             []telegramRequest
	nextMessageID        int
	markdownSendFailures int
	approvalSendFailure  bool
	rejectRequest        func(telegramRequest) (int, string)
	beforeResponse       func(telegramRequest)
	updates              chan struct{}
}

type telegramRequest struct {
	Method     string
	Text       string
	ParseMode  string
	Action     string
	ChatID     int64
	MessageID  int
	ReplyToID  int
	Commands   string // raw JSON for setMyCommands
	Markup     string
	CallbackID string
}

func newFakeTelegramAPI(t *testing.T) *fakeTelegramAPI {
	t.Helper()

	f := &fakeTelegramAPI{
		nextMessageID: 1000,
		updates:       make(chan struct{}, 128),
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeTelegramAPI) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/file/botTEST/") {
		_, _ = w.Write(testPhoto(path.Base(r.URL.Path)))
		return
	}
	var rawPayload map[string]any
	if err := json.NewDecoder(r.Body).Decode(&rawPayload); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// telebot sends most fields as strings; structured fields (setMyCommands)
	// arrive as JSON values and are kept as their JSON text.
	payload := make(map[string]string, len(rawPayload))
	for k, v := range rawPayload {
		if str, ok := v.(string); ok {
			payload[k] = str
			continue
		}
		encoded, _ := json.Marshal(v)
		payload[k] = string(encoded)
	}

	method := path.Base(r.URL.Path)
	text := payload["text"]
	if method == "sendRichMessage" {
		var rich struct {
			Markdown string `json:"markdown"`
		}
		if err := json.Unmarshal([]byte(payload["rich_message"]), &rich); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		text = rich.Markdown
	}
	req := telegramRequest{
		Method:     method,
		Text:       text,
		ParseMode:  payload["parse_mode"],
		Action:     payload["action"],
		ChatID:     parseInt64(payload["chat_id"]),
		ReplyToID:  int(parseInt64(payload["reply_to_message_id"])),
		Commands:   payload["commands"],
		Markup:     payload["reply_markup"],
		CallbackID: payload["callback_query_id"],
	}
	if payload["message_id"] != "" {
		req.MessageID, _ = strconv.Atoi(payload["message_id"])
	}

	f.mu.Lock()
	shouldFail := req.Method == "sendMessage" && req.ParseMode == telebot.ModeMarkdown && f.markdownSendFailures > 0
	if shouldFail {
		f.markdownSendFailures--
	}
	shouldFailApproval := f.approvalSendFailure && req.Method == "sendMessage" && strings.Contains(req.Text, "Command Approval Required")
	switch req.Method {
	case "sendMessage", "sendRichMessage":
		f.nextMessageID++
		req.MessageID = f.nextMessageID
	case "editMessageText":
		if req.MessageID == 0 {
			f.nextMessageID++
			req.MessageID = f.nextMessageID
		}
	}
	f.requests = append(f.requests, req)
	var rejectCode int
	var rejectDescription string
	if f.rejectRequest != nil {
		rejectCode, rejectDescription = f.rejectRequest(req)
	}
	f.mu.Unlock()

	if f.beforeResponse != nil {
		f.beforeResponse(req)
	}
	select {
	case f.updates <- struct{}{}:
	default:
	}
	if rejectCode != 0 {
		writeTelegramError(w, rejectCode, rejectDescription)
		return
	}
	if shouldFail {
		writeTelegramError(w, http.StatusBadRequest, "Bad Request: can't parse entities")
		return
	}
	if shouldFailApproval {
		writeTelegramError(w, http.StatusBadRequest, "Bad Request: could not send prompt")
		return
	}

	switch req.Method {
	case "getFile":
		writeTelegramOK(w, map[string]string{"file_path": payload["file_id"]})
	case "sendMessage", "sendRichMessage", "editMessageText":
		writeTelegramOK(w, map[string]any{
			"message_id": req.MessageID,
			"date":       0,
			"chat": map[string]any{
				"id":   req.ChatID,
				"type": "private",
			},
			"text": req.Text,
		})
	case "sendChatAction", "deleteMessage":
		writeTelegramOK(w, true)
	default:
		writeTelegramOK(w, true)
	}
}

func (f *fakeTelegramAPI) failNextMarkdownSend() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.markdownSendFailures++
}

func (f *fakeTelegramAPI) snapshotRequests() []telegramRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]telegramRequest(nil), f.requests...)
}

func writeTelegramOK(w http.ResponseWriter, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":     true,
		"result": result,
	})
}

func writeTelegramError(w http.ResponseWriter, code int, description string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":          false,
		"error_code":  code,
		"description": description,
	})
}

func (f *fakeTelegramAPI) waitForText(t *testing.T, needle string, timeout time.Duration) telegramRequest {
	t.Helper()
	return f.waitForRequest(t, needle, timeout, func(req telegramRequest) bool {
		return strings.Contains(req.Text, needle)
	})
}

func (f *fakeTelegramAPI) waitForRequest(t *testing.T, description string, timeout time.Duration, match func(telegramRequest) bool) telegramRequest {
	t.Helper()

	deadline := time.After(timeout)
	for {
		for _, req := range f.snapshotRequests() {
			if match(req) {
				return req
			}
		}

		select {
		case <-f.updates:
		case <-deadline:
			f.mu.Lock()
			defer f.mu.Unlock()
			t.Fatalf("timed out waiting for %q; requests=%+v", description, f.requests)
		}
	}
}

func (f *fakeTelegramAPI) hasText(needle string) bool {
	_, ok := f.findText(needle)
	return ok
}

func (f *fakeTelegramAPI) findText(needle string) (telegramRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, req := range f.requests {
		if strings.Contains(req.Text, needle) {
			return req, true
		}
	}
	return telegramRequest{}, false
}

func parseInt64(raw string) int64 {
	if raw == "" {
		return 0
	}
	val, _ := strconv.ParseInt(raw, 10, 64)
	return val
}

func newInterruptTestBot(t *testing.T, tg *fakeTelegramAPI) (*Bot, *storage.Store, *blockingTool) {
	slow := &blockingTool{
		name:     "slow_tool",
		started:  make(chan struct{}),
		canceled: make(chan struct{}),
	}
	testBot, store := newHubTestBot(t, tg, &interruptAIClient{toolName: slow.name}, slow)
	return testBot, store, slow
}

const botIntegrationWait = 45 * time.Second

// Keep a separate file per test and normal SQLite locking, but skip disk
// flushes for each migration and job write in these disposable databases.
const botTestDSNOptions = "?_busy_timeout=30000&_synchronous=OFF"

func newHubTestBot(t *testing.T, tg *fakeTelegramAPI, aiClient ai.Client, tool tools.Tool) (*Bot, *storage.Store) {
	t.Helper()

	root := t.TempDir()
	store, err := storage.New(path.Join(root, "bot.db") + botTestDSNOptions)
	if err != nil {
		t.Fatalf("storage.New() error = %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Fatalf("store.Close() error = %v", err)
		}
	})

	api, err := telebot.NewBot(telebot.Settings{
		Token:       "TEST",
		URL:         tg.server.URL,
		Client:      tg.server.Client(),
		Offline:     true,
		Synchronous: true,
	})
	if err != nil {
		t.Fatalf("telebot.NewBot() error = %v", err)
	}
	api.Me = &telebot.User{ID: 1, Username: "okgobot", IsBot: true}

	personality := &agent.Personality{
		BasePath: root,
		Files: map[string]string{
			"IDENTITY.md": "Test Bot 🤖",
			"SOUL.md":     "Stay responsive.",
			"AGENTS.md":   "Interrupt long work when the user sends a new message.",
		},
	}

	registry := tools.NewRegistry()
	registry.Register(tool)

	resolver := &agent.RunResolver{
		Store:              store,
		DefaultPersonality: personality,
		AIConfig: agent.AIResolverConfig{
			Provider:      "test",
			Model:         "gpt-4o",
			DefaultClient: aiClient,
			ModelAliases:  map[string]string{},
		},
		ToolRegistry: registry,
	}

	testBot := &Bot{
		api:          api,
		store:        store,
		ai:           aiClient,
		aiConfig:     AIConfig{Provider: "test", Model: "gpt-4o"},
		personality:  personality,
		toolRegistry: registry,
		safety:       agent.NewSafety(),
		memory:       agent.NewMemory(root),
		authManager: &AuthManager{
			store:        store,
			config:       config.AuthConfig{Mode: "open", AllowOpen: true},
			pairingCodes: make(map[string]*PairingCode),
		},
		groupManager:   NewGroupManager(store, "active", "okgobot"),
		hub:            agent.NewRuntimeHub(resolver),
		debouncer:      NewDebouncer(1 * time.Millisecond),
		rateLimiter:    NewRateLimiter(100, time.Second),
		fragmentBuffer: NewFragmentBuffer(),
		mediaGroupBuf:  NewMediaGroupBuffer(),
		queueManager:   NewQueueManager(),
		ackManager:     NewAckHandleManager(),
	}
	resolver.MediaSender = testBot
	// Registered after the store cleanup, so it runs first: an interactive
	// reply may still be written to the outbox after the run released the
	// queue, and closing the store under it fails the test's TempDir cleanup.
	t.Cleanup(func() { waitForReplyDeliveries(t, testBot) })
	resolver.NewUntrustedApproval = testBot.newUntrustedApproval
	return testBot, store
}

type blockingTool struct {
	name     string
	started  chan struct{}
	canceled chan struct{}
	once     sync.Once
}

func (t *blockingTool) Name() string        { return t.name }
func (t *blockingTool) Description() string { return "blocks until the context is canceled" }
func (t *blockingTool) GetSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"input": map[string]interface{}{"type": "string"},
		},
	}
}

func (t *blockingTool) Execute(ctx context.Context, args ...string) (string, error) {
	t.once.Do(func() { close(t.started) })
	<-ctx.Done()
	close(t.canceled)
	return "", ctx.Err()
}

type interruptAIClient struct {
	toolName string
}

func (c *interruptAIClient) Complete(_ context.Context, _ []ai.Message) (string, error) {
	return "", nil
}

func (c *interruptAIClient) CompleteWithTools(_ context.Context, messages []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	last := messages[len(messages)-1]

	if last.Role == ai.RoleUser {
		switch last.Content {
		case "start slow tool":
			return aiToolCallResponse(c.toolName, `{"input":"hold"}`), nil
		case "interrupt now":
			return aiTextResponse("Second message handled immediately."), nil
		}
	}

	return aiTextResponse("ok"), nil
}

func aiToolCallResponse(name, args string) *ai.ChatCompletionResponse {
	return &ai.ChatCompletionResponse{
		Choices: []struct {
			Index        int            `json:"index"`
			Message      ai.ChatMessage `json:"message"`
			FinishReason string         `json:"finish_reason"`
		}{
			{
				Index: 0,
				Message: ai.ChatMessage{
					Role: ai.RoleAssistant,
					ToolCalls: []ai.ToolCall{
						{
							ID:   "call_1",
							Type: "function",
							Function: ai.FunctionCall{
								Name:      name,
								Arguments: args,
							},
						},
					},
				},
				FinishReason: "tool_calls",
			},
		},
	}
}

func aiTextResponse(text string) *ai.ChatCompletionResponse {
	return &ai.ChatCompletionResponse{
		Choices: []struct {
			Index        int            `json:"index"`
			Message      ai.ChatMessage `json:"message"`
			FinishReason string         `json:"finish_reason"`
		}{
			{
				Index:        0,
				Message:      ai.ChatMessage{Role: ai.RoleAssistant, Content: text},
				FinishReason: "stop",
			},
		},
	}
}
