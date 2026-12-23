package bot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/role"
)

func TestReverseCommandInput(t *testing.T) {
	tests := []struct {
		name string
		msg  *telebot.Message
		want string
	}{
		{"nil message", nil, ""},
		{"bare command", &telebot.Message{Text: "/reverse"}, ""},
		{"bare command with bot name", &telebot.Message{Text: "/reverse@okgobot  "}, ""},
		{"single line", &telebot.Message{Text: "/reverse@okgobot daily digest", Payload: "daily digest"}, "daily digest"},
		{
			// telebot's Payload holds only the first line.
			"multi-line paste",
			&telebot.Message{Text: "/reverse Goal: digest\n\nAssets: three feeds\n", Payload: "Goal: digest"},
			"Goal: digest\n\nAssets: three feeds",
		},
		{"text starts on the next line", &telebot.Message{Text: "/reverse\nGoal: digest"}, "Goal: digest"},
		{"payload only", &telebot.Message{Payload: " digest "}, "digest"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := reverseCommandInput(tc.msg); got != tc.want {
				t.Fatalf("reverseCommandInput() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReversePrompt(t *testing.T) {
	got := reversePrompt(&role.Manifest{Prompt: "\nROLE BODY\n"}, "  my notes\nline two ")
	if !strings.Contains(got, "ROLE BODY") || !strings.Contains(got, "do not create or schedule anything") {
		t.Fatalf("prompt is missing the role or the draft-only rule:\n%s", got)
	}
	// Later fragments of a split paste are appended, so the input must be last.
	if !strings.HasSuffix(got, "User brain-dump:\nmy notes\nline two") {
		t.Fatalf("prompt must end with the brain-dump:\n%s", got)
	}
}

func TestReverseBareCommandAsksThenRuns(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	b, aiClient := newChatPolicyTestBot(t, tg, "standby")

	first := dmContext(100, "/reverse")
	if err := b.handleReverseCommand(first); err != nil {
		t.Fatalf("handleReverseCommand: %v", err)
	}
	assertCommandInputPrompt(t, first, reverseUsage, "Goal, workflow, constraints, assets")
	for _, want := range []string{"brain-dump", "goal", "prompt", "cron"} {
		if !strings.Contains(first.sent[0], want) {
			t.Errorf("usage does not mention %q: %q", want, first.sent[0])
		}
	}
	if aiClient.calls() != 0 {
		t.Fatal("a bare command must not start an agent turn")
	}

	if err := b.handleMessage(context.Background(), dmContext(101, "Goal: weekly digest\nAssets: three feeds")); err != nil {
		t.Fatalf("handleMessage: %v", err)
	}
	tg.waitForText(t, policyAnswer, botIntegrationWait)
	waitForChatIdle(t, b, 5150, botIntegrationWait)
	if !aiClient.sawUserText("User brain-dump:\nGoal: weekly digest\nAssets: three feeds") {
		t.Fatalf("agent did not receive the brain-dump; seen=%q", aiClient.seen)
	}
}

func TestReversePendingInputRepromptsOnCommand(t *testing.T) {
	b := &Bot{}
	ctx := newCommandInputTestContext("/unknown", "")
	key, _ := commandInputKeyForContext(ctx)
	b.pendingCommandInputs = map[commandInputKey]pendingCommandInput{
		key: {kind: commandInputReverse, expiresAt: time.Now().Add(time.Minute)},
	}
	handled, err := b.handlePendingCommandInput(context.Background(), ctx)
	if err != nil || !handled {
		t.Fatalf("handlePendingCommandInput = %v, %v", handled, err)
	}
	assertCommandInputPrompt(t, ctx, reverseUsage, "Goal, workflow, constraints, assets")
}

func TestReverseCommandRunsPromptSmithTurn(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	b, aiClient := newChatPolicyTestBot(t, tg, "standby")

	ctx := dmContext(100, "/reverse Goal: morning digest\nWorkflow: I read three feeds")
	ctx.msg.Payload = "Goal: morning digest"
	if err := b.handleReverseCommand(ctx); err != nil {
		t.Fatalf("handleReverseCommand: %v", err)
	}
	tg.waitForText(t, policyAnswer, botIntegrationWait)
	waitForChatIdle(t, b, 5150, botIntegrationWait)

	for _, want := range []string{"# Prompt Smith", "User brain-dump:\nGoal: morning digest\nWorkflow: I read three feeds"} {
		if !aiClient.sawUserText(want) {
			t.Errorf("agent turn missing %q; seen=%q", want, aiClient.seen)
		}
	}
}

func TestReverseCommandUsesOperatorRoleOverride(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	b, aiClient := newChatPolicyTestBot(t, tg, "standby")
	b.rolesPath = t.TempDir()
	if err := os.WriteFile(filepath.Join(b.rolesPath, "prompt-smith.md"), []byte("CUSTOM SMITH"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := b.handleReverseCommand(dmContext(100, "/reverse digest")); err != nil {
		t.Fatalf("handleReverseCommand: %v", err)
	}
	tg.waitForText(t, policyAnswer, botIntegrationWait)
	waitForChatIdle(t, b, 5150, botIntegrationWait)
	if !aiClient.sawUserText("CUSTOM SMITH") || aiClient.sawUserText("# Prompt Smith") {
		t.Fatalf("operator role was not used; seen=%q", aiClient.seen)
	}
}

func TestReverseIsListedInCommands(t *testing.T) {
	b := &Bot{}
	ctx := dmContext(100, "/commands")
	if err := b.handleCommandsCommand(ctx); err != nil {
		t.Fatal(err)
	}
	if len(ctx.sent) != 1 || !strings.Contains(ctx.sent[0], "/reverse — ") {
		t.Fatalf("/commands does not list /reverse: %#v", ctx.sent)
	}
}
