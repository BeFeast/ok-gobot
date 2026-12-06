package bot

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/ai"
	"ok-gobot/internal/tools"
	"ok-gobot/internal/untrusted"
)

type approvalTestEmergencyStop struct{}

func (approvalTestEmergencyStop) IsEmergencyStopEnabled() (bool, error) {
	return false, nil
}

func TestInitializeApprovalSystemWiresWrappedLocalCommand(t *testing.T) {
	registry := tools.NewRegistryWithEmergencyStop(approvalTestEmergencyStop{})
	local := &tools.LocalCommand{}
	registry.Register(local)

	b := &Bot{
		toolRegistry:    registry,
		approvalManager: &ApprovalManager{},
	}
	b.InitializeApprovalSystem()

	if local.ApprovalFunc == nil {
		t.Fatal("InitializeApprovalSystem did not wire LocalCommand approval")
	}

	approved, err := local.ApprovalFunc(t.Context(), 0, "echo safe")
	if err != nil || !approved {
		t.Fatalf("safe command approval = %v, err = %v", approved, err)
	}

	approved, err = local.ApprovalFunc(t.Context(), 0, "git add .")
	if err == nil || !strings.Contains(err.Error(), "no chat context") {
		t.Fatalf("dangerous command error = %v, want no-chat-context rejection", err)
	}
	if approved {
		t.Fatal("dangerous command was approved without chat context")
	}
}

func TestLocalApprovalFromAnotherGoroutine(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	local := &tools.LocalCommand{}
	testBot, _ := newHubTestBot(t, tg, &approvalAIClient{}, local)
	testBot.approvalManager = NewApprovalManager(testBot.api)
	testBot.InitializeApprovalSystem()
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), approvalRequesterKey{}, int64(71)))
	defer cancel()
	bound := local.BindChat(nil, 1019)
	done := make(chan error, 1)
	go func() {
		_, err := bound.Execute(ctx, "git add .")
		done <- err
	}()
	if prompt := tg.waitForText(t, "Command Approval Required", botIntegrationWait); prompt.ChatID != 1019 {
		t.Fatalf("prompt chat = %d, want 1019", prompt.ChatID)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("local error = %v, want context cancellation", err)
		}
	case <-time.After(botIntegrationWait):
		t.Fatal("local did not stop on cancellation")
	}
	if pending := testBot.approvalManager.Pending(); len(pending) != 0 {
		t.Fatal("cancelled request remained pending")
	}
}

func TestLocalApprovalSendFailure(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	tg.mu.Lock()
	tg.approvalSendFailure = true
	tg.mu.Unlock()
	testBot, _ := newHubTestBot(t, tg, &approvalAIClient{}, &tools.LocalCommand{})
	manager := NewApprovalManager(testBot.api)
	ctx, cancel := context.WithTimeout(t.Context(), botIntegrationWait)
	defer cancel()
	approved, err := manager.RequestApproval(ctx, 1019, 71, "echo '`'")
	if approved || err == nil || !strings.Contains(err.Error(), "send approval prompt") {
		t.Fatalf("approved = %v, error = %v, want prompt delivery failure", approved, err)
	}
	if pending := manager.Pending(); len(pending) != 0 {
		t.Fatal("failed prompt remained pending")
	}
}

func TestTelegramLocalApproval(t *testing.T) {
	const genericTimeout = 25 * time.Millisecond
	previousTimeout := agent.DefaultToolTimeout
	agent.DefaultToolTimeout = genericTimeout
	t.Cleanup(func() { agent.DefaultToolTimeout = previousTimeout })

	// Host-command tools such as local exist only for the operator (admin_id)
	// in a private chat, so the requester of a local command is the admin.
	const requesterID, strangerID = 71, 73
	const adminID = requesterID
	const requestText = "run the local tool"
	const command = "printf '%s\\n' 'git add . `_*<>&' >> marker; printf '%s%s' ex ecuted"
	for _, tc := range []struct {
		name    string
		button  int
		sender  int64
		delay   time.Duration
		cancel  bool
		tainted bool
		estop   bool
		queue   QueueMode
		result  string
	}{
		{name: "requester approves after generic timeout", sender: requesterID, delay: 2 * genericTimeout, result: "executed"},
		{name: "admin denies", button: 1, sender: adminID, result: "Command denied by user"},
		{name: "new message cancels approval", sender: requesterID, cancel: true, result: "Second message handled immediately."},
		{name: "tainted run requests confirmation", sender: requesterID, tainted: true, result: "executed"},
		{name: "tainted run reports denial", button: 1, sender: requesterID, tainted: true, result: "operator denied confirmation after untrusted content"},
		{name: "new message cancels tainted confirmation with collect mode", sender: requesterID, tainted: true, cancel: true, queue: QueueCollect, result: "Second message handled immediately."},
		{name: "new message cancels tainted confirmation with steer mode", sender: requesterID, tainted: true, cancel: true, queue: QueueSteer, result: "Second message handled immediately."},
		{name: "estop blocks a confirmation already pending", sender: requesterID, tainted: true, estop: true, result: "estop active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tg := newFakeTelegramAPI(t)
			workDir := t.TempDir()
			commandText, expectedMarker, promptTitle := command, "git add . `_*<>&\n", "Command Approval Required"
			if tc.tainted {
				commandText, expectedMarker, promptTitle = "echo approved >> marker; echo executed", "approved\n", "Tool Approval Required"
			}
			aiClient := &approvalAIClient{request: requestText, command: commandText, tainted: tc.tainted}
			testBot, store := newHubTestBot(t, tg, aiClient, &tools.LocalCommand{WorkDir: workDir})
			testBot.toolRegistry.Register(approvalWebFixture{})
			testBot.adminID = adminID
			testBot.approvalManager = NewApprovalManager(testBot.api)
			testBot.InitializeApprovalSystem()
			testBot.RegisterApprovalHandlers()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			testBot.api.Handle(telebot.OnText, func(c telebot.Context) error { return testBot.handleMessage(ctx, c) })
			chat := &telebot.Chat{ID: 1019, Type: telebot.ChatPrivate}
			if tc.queue != "" {
				if err := store.SetSessionOption(chat.ID, "queue_mode", string(tc.queue)); err != nil {
					t.Fatal(err)
				}
			}
			send := func(id int, text string) {
				testBot.api.ProcessUpdate(telebot.Update{Message: &telebot.Message{
					ID: id, Sender: &telebot.User{ID: requesterID}, Chat: chat, Text: text,
				}})
			}
			send(1, requestText)
			prompt := tg.waitForText(t, promptTitle, botIntegrationWait)
			if prompt.ChatID != chat.ID || prompt.ParseMode != "" || !strings.Contains(prompt.Text, commandText) {
				t.Fatalf("expected plain prompt in originating chat, got %+v", prompt)
			}
			var markup telebot.ReplyMarkup
			rows := 1
			if tc.tainted {
				rows = 2
			}
			if err := json.Unmarshal([]byte(prompt.Markup), &markup); err != nil || len(markup.InlineKeyboard) != rows || len(markup.InlineKeyboard[0]) != 2 {
				t.Fatalf("invalid approval keyboard: %s (%v)", prompt.Markup, err)
			}
			buttons := markup.InlineKeyboard[0]
			id := strings.TrimPrefix(buttons[0].Data, "\fapprove|")
			if !regexp.MustCompile(`^[A-Z2-7]{26}$`).MatchString(id) || buttons[1].Data != "\fdeny|"+id {
				t.Fatalf("unexpected callback data: %q, %q", buttons[0].Data, buttons[1].Data)
			}
			marker := filepath.Join(workDir, "marker")
			press := func(queryID, data string, senderID int64, buttonChat *telebot.Chat, wantToast string) {
				t.Helper()
				testBot.api.ProcessUpdate(telebot.Update{Callback: &telebot.Callback{
					ID: queryID, Sender: &telebot.User{ID: senderID}, Data: data,
					Message: &telebot.Message{ID: prompt.MessageID, Chat: buttonChat},
				}})
				for _, req := range tg.snapshotRequests() {
					if req.Method == "answerCallbackQuery" && req.CallbackID == queryID && req.Text == wantToast {
						return
					}
				}
				t.Fatalf("callback %q was not answered with %q", queryID, wantToast)
			}
			press("stranger", buttons[0].Data, strangerID, chat, errApprovalForbidden.Error())
			press("other-chat", buttons[0].Data, requesterID, &telebot.Chat{ID: 1020}, errApprovalExpired.Error())
			if !tc.tainted {
				press("legacy-run-grant", "\fapprove_run|"+id, requesterID, chat, errApprovalExpired.Error())
			}
			if pending := testBot.approvalManager.Pending(); len(pending) != 1 || pending[0].ID != id {
				t.Fatal("unauthorized callback changed pending approval")
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("marker exists before approval: %v", err)
			}
			time.Sleep(tc.delay)
			if tc.estop {
				if err := store.SetEmergencyStopEnabled(true); err != nil {
					t.Fatal(err)
				}
			}
			if tc.cancel {
				send(2, "interrupt now")
			} else {
				press("decision", buttons[tc.button].Data, tc.sender, chat, "")
			}
			tg.waitForText(t, tc.result, botIntegrationWait)
			waitForInterruptBotIdle(t, testBot, chat.ID, botIntegrationWait)
			// An expired, cancelled, or already-resolved button cannot run the command again.
			press("stale", buttons[0].Data, requesterID, chat, errApprovalExpired.Error())
			if got, err := os.ReadFile(marker); !tc.cancel && !tc.estop && tc.button == 0 {
				if err != nil || string(got) != expectedMarker {
					t.Fatalf("expected command to run once, marker = %q, error = %v", got, err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("unapproved command ran, marker = %q, error = %v", got, err)
			}
			promptCount := 0
			for _, req := range tg.snapshotRequests() {
				if req.Method == "sendMessage" && strings.Contains(req.Text, promptTitle) {
					promptCount++
				}
			}
			if promptCount != 1 || len(testBot.approvalManager.Pending()) != 0 {
				t.Fatalf("expected one delivered and resolved approval, got %d prompts", promptCount)
			}
		})
	}
}

func TestTelegramRunApproval(t *testing.T) {
	for _, toggleEstop := range []bool{false, true} {
		name := "next run needs approval"
		if toggleEstop {
			name = "estop revokes grant even after reset"
		}
		t.Run(name, func(t *testing.T) {
			tg := newFakeTelegramAPI(t)
			client := &runApprovalAIClient{longCommand: "echo first-action # " + strings.Repeat("界", 700) + " audit-tail"}
			testBot, store := newHubTestBot(t, tg, client, &tools.LocalCommand{WorkDir: t.TempDir()})
			if toggleEstop {
				client.onFirst = func() error {
					if err := store.SetEmergencyStopEnabled(true); err != nil {
						return err
					}
					return store.SetEmergencyStopEnabled(false)
				}
			}
			sender := &telebot.User{ID: 71}
			testBot.adminID = sender.ID
			testBot.toolRegistry.Register(approvalWebFixture{})
			testBot.approvalManager = NewApprovalManager(testBot.api)
			testBot.InitializeApprovalSystem()
			testBot.RegisterApprovalHandlers()
			testBot.api.Handle(telebot.OnText, func(c telebot.Context) error { return testBot.handleMessage(t.Context(), c) })
			chat := &telebot.Chat{ID: 1019, Type: telebot.ChatPrivate}
			send := func(id int) {
				testBot.api.ProcessUpdate(telebot.Update{Message: &telebot.Message{
					ID: id, Sender: sender, Chat: chat, Text: "try two actions",
				}})
			}
			awaitPrompt := func(afterID int) telegramRequest {
				t.Helper()
				return tg.waitForRequest(t, "a new tool approval prompt", botIntegrationWait, func(req telegramRequest) bool {
					return req.MessageID > afterID && strings.Contains(req.Text, "Tool Approval Required")
				})
			}
			press := func(prompt telegramRequest, run bool) {
				t.Helper()
				var markup telebot.ReplyMarkup
				if err := json.Unmarshal([]byte(prompt.Markup), &markup); err != nil || len(markup.InlineKeyboard) != 2 || len(markup.InlineKeyboard[0]) != 2 || len(markup.InlineKeyboard[1]) != 1 {
					t.Fatalf("invalid tool keyboard: %s (%v)", prompt.Markup, err)
				}
				button := markup.InlineKeyboard[0][1]
				if run {
					button = markup.InlineKeyboard[1][0]
					if button.Text != "Approve for this run" || !strings.HasPrefix(button.Data, "\fapprove_run|") {
						t.Fatalf("missing run approval button: %+v", button)
					}
				}
				testBot.api.ProcessUpdate(telebot.Update{Callback: &telebot.Callback{
					ID: button.Data, Data: button.Data, Sender: sender, Message: &telebot.Message{ID: prompt.MessageID, Chat: chat},
				}})
			}
			send(1)
			first := awaitPrompt(0)
			if !strings.Contains(first.Text, "…") || strings.Contains(first.Text, "audit-tail") {
				t.Fatal("long action was not truncated in the prompt")
			}
			if pending := testBot.approvalManager.Pending(); len(pending) != 1 || !strings.Contains(pending[0].Command, client.longCommand) {
				t.Fatal("the pending approval lost the full action")
			}
			press(first, true)
			if !toggleEstop {
				notice := tg.waitForText(t, "Allowed for this run: local:", botIntegrationWait)
				if !strings.Contains(notice.Text, "echo second-action") || !strings.Contains(notice.Text, "…") || strings.Contains(notice.Text, "notice-tail") {
					t.Fatalf("expected a truncated notice for the second action, got %q", notice.Text)
				}
				tg.waitForText(t, "finished both actions", botIntegrationWait)
				waitForInterruptBotIdle(t, testBot, chat.ID, botIntegrationWait)
				send(2)
			}
			second := awaitPrompt(first.MessageID)
			if toggleEstop != strings.Contains(second.Text, "echo second-action") {
				t.Fatalf("unexpected next prompt: %q", second.Text)
			}
			press(second, false)
			waitForInterruptBotIdle(t, testBot, chat.ID, botIntegrationWait)
		})
	}
}

type runApprovalAIClient struct {
	longCommand string
	onFirst     func() error
}

func (*runApprovalAIClient) Complete(context.Context, []ai.Message) (string, error) {
	return "", errors.New("unexpected completion without tools")
}

func (client *runApprovalAIClient) CompleteWithTools(_ context.Context, messages []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	last := messages[len(messages)-1]
	if last.Role == ai.RoleUser {
		return aiToolCallResponse("web_fetch", `{"input":"sample page"}`), nil
	}
	command := client.longCommand
	switch {
	case strings.Contains(last.Content, "first-action"):
		if client.onFirst != nil {
			if err := client.onFirst(); err != nil {
				return nil, err
			}
		}
		command = "echo second-action # " + strings.Repeat("界", 200) + " notice-tail"
	case strings.Contains(last.Content, "second-action"):
		return aiTextResponse("finished both actions"), nil
	case !untrusted.Present(last.Content):
		return aiTextResponse("stopped"), nil
	}
	args, err := json.Marshal(map[string]string{"input": command})
	if err != nil {
		return nil, err
	}
	return aiToolCallResponse("local", string(args)), nil
}

type approvalAIClient struct {
	request string
	command string
	tainted bool
}

type approvalWebFixture struct{}

func (approvalWebFixture) Name() string        { return "web_fetch" }
func (approvalWebFixture) Description() string { return "return sample page text" }
func (approvalWebFixture) Execute(context.Context, ...string) (string, error) {
	return "Sample page text", nil
}

func (*approvalAIClient) Complete(context.Context, []ai.Message) (string, error) {
	return "", errors.New("unexpected completion without tools")
}

func (c *approvalAIClient) CompleteWithTools(_ context.Context, messages []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	last := messages[len(messages)-1]
	if c.tainted && last.Role == ai.RoleUser && last.Content == c.request {
		return aiToolCallResponse("web_fetch", `{"input":"sample page"}`), nil
	}
	if last.Content == c.request || (c.tainted && last.Role == ai.RoleTool && untrusted.Present(last.Content)) {
		args, err := json.Marshal(map[string]string{"input": c.command})
		if err != nil {
			return nil, err
		}
		return aiToolCallResponse("local", string(args)), nil
	}
	if last.Role == ai.RoleTool {
		return aiTextResponse(last.Content), nil
	}
	if strings.Contains(last.Content, "Execute tool 'local'") {
		return nil, errors.New("unexpected timeout subagent")
	}
	return aiTextResponse("Second message handled immediately."), nil
}
