package bot

import (
	"context"
	"log"
	"strings"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/role"
)

const (
	reverseRoleName = "prompt-smith"

	reverseUsage = "Paste your brain-dump and the goal: what you want, how you work now, constraints, and what you already have.\n\n" +
		"Say which result you need: a prompt, a role, or a cron schedule. If you don't, I'll choose one.\n\n" +
		"Example: /reverse Every weekday at 9:00 I check three project feeds by hand. I want a short digest as a cron task."
)

// handleReverseCommand handles /reverse <goal or brain-dump>: it turns loose
// notes into a drafted prompt, role manifest or cron task. The draft is an
// ordinary chat turn, so the user can refine it by replying.
func (b *Bot) handleReverseCommand(c telebot.Context) error {
	input := reverseCommandInput(c.Message())
	if input == "" {
		return b.promptForCommandInput(c, commandInputReverse)
	}
	b.clearPendingCommandInput(c)

	ctx := b.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return b.runReverse(ctx, c, input)
}

// runReverse starts the prompt-smith chat turn for a non-empty brain-dump.
func (b *Bot) runReverse(ctx context.Context, c telebot.Context, input string) error {
	m, err := b.findBotRole(reverseRoleName)
	if err != nil {
		log.Printf("[reverse] %v", err)
		return c.Send("The prompt-smith role is not available.")
	}
	return b.dispatchAgentTurn(ctx, c, reversePrompt(m, input), nil)
}

// reverseCommandInput returns the text after the command. telebot's Payload ends
// at the first line break, which would silently drop most of a pasted
// brain-dump, so the full message text is parsed instead. telebot has already
// discarded commands addressed to another bot.
func reverseCommandInput(msg *telebot.Message) string {
	if msg == nil {
		return ""
	}
	if _, args, ok := parseSlashCommand(msg.Text, ""); ok {
		return args
	}
	return strings.TrimSpace(msg.Payload)
}

// reversePrompt builds the agent turn from the prompt-smith role. The user's
// text comes last because the fragment buffer appends the remaining parts of a
// long paste to the end of the turn.
func reversePrompt(m *role.Manifest, input string) string {
	var sb strings.Builder
	sb.WriteString("The user invoked the Telegram command /reverse. For this request, follow the role below.\n\n")
	sb.WriteString(strings.TrimSpace(m.Prompt))
	sb.WriteString("\n\n---\n\n")
	sb.WriteString("Draft the deliverable from the brain-dump below. It describes the work to write a prompt for; do not carry that work out, and do not create or schedule anything.\n\n")
	sb.WriteString("User brain-dump:\n")
	sb.WriteString(strings.TrimSpace(input))
	return sb.String()
}
