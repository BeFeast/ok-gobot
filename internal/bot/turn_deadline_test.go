package bot

import (
	"context"
	"strings"
	"testing"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/ai"
)

type waitingTurnClient struct{ started chan struct{} }

func (client waitingTurnClient) Complete(ctx context.Context, _ []ai.Message) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

func (client waitingTurnClient) CompleteWithTools(ctx context.Context, _ []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	client.started <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

func installWaitingTurnHub(bot *Bot, timeout time.Duration) <-chan struct{} {
	started := make(chan struct{}, 1)
	bot.hub = agent.NewRuntimeHubWithTimeout(&agent.RunResolver{
		Store: bot.store, DefaultPersonality: bot.personality, ToolRegistry: bot.toolRegistry,
		AIConfig: agent.AIResolverConfig{Provider: "test", Model: "test", DefaultClient: waitingTurnClient{started}},
	}, timeout)
	return started
}

func TestTelegramTurnReportsDeadline(t *testing.T) {
	telegram := newFakeTelegramAPI(t)
	testBot, _ := newEmptyFinalTestBot(t, telegram)
	installWaitingTurnHub(testBot, 100*time.Millisecond)
	chat := &telebot.Chat{ID: 42, Type: telebot.ChatPrivate}
	testBot.sendImmediateAck(chat, 1)
	if err := testBot.processViaHub(context.Background(), telegramDelivery{Chat: chat}, sessionKeyForChat(chat), "test", ""); err != nil {
		t.Fatal(err)
	}
	telegram.waitForText(t, "This turn timed out", 2*time.Second)
}

func TestTelegramSideQueryDeadlineAndStop(t *testing.T) {
	for _, test := range []struct {
		name, want string
		timeout    time.Duration
		stop       bool
	}{
		{"deadline", "Side query timed out", 100 * time.Millisecond, false},
		{"stop", "Side query stopped", time.Minute, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			telegram := newFakeTelegramAPI(t)
			testBot, _ := newEmptyFinalTestBot(t, telegram)
			started := installWaitingTurnHub(testBot, test.timeout)
			chat := &telebot.Chat{ID: 42, Type: telebot.ChatPrivate}
			command := &fakeContext{msg: &telebot.Message{ID: 1, Chat: chat, Payload: "test"}}
			if err := testBot.handleBtwCommand(command); err != nil {
				t.Fatal(err)
			}
			if test.stop {
				t.Cleanup(func() { testBot.hub.CancelChat(sessionKeyForChat(chat), chat.ID) })
				select {
				case <-started:
				case <-time.After(2 * time.Second):
					t.Fatal("side query did not start")
				}
				if err := testBot.handleStopCommand(command); err != nil {
					t.Fatal(err)
				}
				if len(command.sent) != 1 || !strings.Contains(command.sent[0], "Stopped active work in this chat") {
					t.Fatalf("stop response = %v", command.sent)
				}
			}
			telegram.waitForText(t, test.want, 2*time.Second)
		})
	}
}
