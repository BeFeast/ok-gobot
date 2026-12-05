package bot

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/ai"
	"ok-gobot/internal/tools"

	"gopkg.in/telebot.v4"
)

func TestBackgroundToolResultFollowsForegroundTurnInNextHistory(t *testing.T) {
	previousTimeout := agent.DefaultToolTimeout
	agent.DefaultToolTimeout = 25 * time.Millisecond
	t.Cleanup(func() { agent.DefaultToolTimeout = previousTimeout })

	tg := newFakeTelegramAPI(t)
	bot, store := newOutboxTestBot(t, tg.server)
	bot.ackManager = NewAckHandleManager()
	bot.aiConfig = AIConfig{Provider: "test", Model: "gpt-4o"}
	tool := &historyTestTool{started: make(chan context.Context, 1), release: make(chan struct{})}
	client := &backgroundHistoryClient{composing: make(chan struct{}), releaseReply: make(chan struct{})}
	registry := tools.NewRegistry()
	registry.Register(tool)
	bot.hub = agent.NewRuntimeHub(&agent.RunResolver{
		Store:              store,
		DefaultPersonality: &agent.Personality{Files: map[string]string{"IDENTITY.md": "Test Bot"}},
		AIConfig:           agent.AIResolverConfig{Provider: "test", Model: "gpt-4o", DefaultClient: client},
		ToolRegistry:       registry,
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	delivery := telegramDelivery{Chat: &telebot.Chat{ID: 7, Type: telebot.ChatPrivate}}
	ack := bot.sendImmediateAck(delivery.Chat, 1)
	if ack == nil {
		t.Fatal("missing foreground progress message")
	}
	const key = "dm:7"
	done := make(chan error, 1)
	go func() { done <- bot.processViaHub(ctx, delivery, key, backgroundHistoryQuestion, "") }()
	select {
	case <-client.composing:
	case <-ctx.Done():
		t.Fatal("model did not start composing the foreground reply")
	}
	toolCtx := <-tool.started
	close(tool.release)
	select {
	case <-toolCtx.Done():
		t.Fatal("background delivery completed before the foreground reply")
	case <-time.After(150 * time.Millisecond):
	}
	close(client.releaseReply)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("foreground reply did not finish")
	}
	select {
	case <-toolCtx.Done():
	case <-ctx.Done():
		t.Fatal("background delivery did not finish")
	}
	removed := false
	for _, req := range tg.snapshotRequests() {
		if req.Method == "deleteMessage" && req.MessageID == ack.Message.ID {
			removed = true
		}
		if strings.HasPrefix(req.Text, "Background tool probe finished.") && !removed {
			t.Fatal("background result was sent before foreground progress was removed")
		}
	}
	if !removed {
		t.Fatal("foreground turn retained its progress message")
	}
	if err := bot.processViaHub(ctx, delivery, key, "What is the result?", ""); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"user:" + backgroundHistoryQuestion,
		"assistant:" + backgroundHistoryReply,
		"assistant:Background tool probe finished.\n\nprobe result",
		"user:What is the result?",
	}
	if !slices.Equal(client.nextHistory, want) {
		t.Fatalf("next request history = %q, want %q", client.nextHistory, want)
	}
}

const (
	backgroundHistoryQuestion = "Run the probe."
	backgroundHistoryReply    = "The probe is still running."
)

type historyTestTool struct {
	started chan context.Context
	release chan struct{}
}

func (*historyTestTool) Name() string        { return "probe" }
func (*historyTestTool) Description() string { return "Returns a result when released." }
func (tool *historyTestTool) Execute(ctx context.Context, _ ...string) (string, error) {
	tool.started <- ctx
	select {
	case <-tool.release:
		return "probe result", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

type backgroundHistoryClient struct {
	composing    chan struct{}
	releaseReply chan struct{}
	nextHistory  []string
}

func (*backgroundHistoryClient) Complete(context.Context, []ai.Message) (string, error) {
	return "", nil
}

func (client *backgroundHistoryClient) CompleteWithTools(ctx context.Context, messages []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	last := messages[len(messages)-1]
	switch {
	case last.Content == backgroundHistoryQuestion:
		return aiToolCallResponse("probe", `{}`), nil
	case last.Role == ai.RoleTool && strings.Contains(last.Content, "still running in the background"):
		close(client.composing)
		select {
		case <-client.releaseReply:
			return aiTextResponse(backgroundHistoryReply), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	default:
		for _, msg := range messages {
			if msg.Role == ai.RoleUser || msg.Role == ai.RoleAssistant {
				client.nextHistory = append(client.nextHistory, msg.Role+":"+msg.Content)
			}
		}
		return aiTextResponse("Done."), nil
	}
}
