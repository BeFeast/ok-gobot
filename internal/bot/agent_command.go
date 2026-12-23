package bot

import (
	"errors"
	"fmt"
	"html"
	"log"
	"strings"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/agent"
)

const (
	agentSwitchPrefix = "agent:switch:"
	// maxCallbackData is the Telegram limit for callback_data, in bytes.
	maxCallbackData = 64
)

// registerAgentHandlers installs /agent and its profile buttons. The button
// data is plain "agent:switch:<name>", which telebot routes to OnCallback
// because it carries no endpoint of its own.
func (b *Bot) registerAgentHandlers() {
	b.api.Handle("/agent", b.guardUnauthorizedDM(false, b.handleAgentCommand))
	b.api.Handle(telebot.OnCallback, b.handleAgentCallback)
}

// handleAgentCommand handles the /agent command
func (b *Bot) handleAgentCommand(c telebot.Context) error {
	// Skip if no agent registry configured
	if b.agentRegistry == nil {
		return c.Send("⚠️ Multi-agent system not configured")
	}

	args := strings.TrimSpace(c.Message().Payload)
	chatID := c.Chat().ID

	// No arguments - show the profiles with one-tap buttons
	if args == "" {
		text, markup, err := b.agentMenu(chatID)
		if err != nil {
			log.Printf("Failed to get active agent: %v", err)
			return c.Send("❌ Failed to get current agent")
		}
		return c.Send(text, &telebot.SendOptions{ParseMode: telebot.ModeHTML, ReplyMarkup: markup})
	}

	// Handle "list" command
	if args == "list" {
		agents := b.agentRegistry.List()

		var response strings.Builder
		response.WriteString("🤖 *Available Agents:*\n\n")

		for _, name := range agents {
			profile := b.agentRegistry.Get(name)
			if profile == nil {
				continue
			}

			response.WriteString(fmt.Sprintf("• `%s`", name))
			if profile.Model != "" {
				response.WriteString(fmt.Sprintf(" (model: `%s`)", profile.Model))
			}
			response.WriteString("\n")
		}

		response.WriteString("\nUsage: `/agent <name>` to switch agent")

		return c.Send(response.String(), &telebot.SendOptions{ParseMode: telebot.ModeMarkdown})
	}

	// Switch to specified agent
	profile, err := b.ProfileSwitcher().Select(chatID, args)
	if errors.Is(err, agent.ErrUnknownProfile) {
		return c.Send(fmt.Sprintf("❌ Agent '%s' not found. Use `/agent list` to see available agents.", args))
	}
	if err != nil {
		log.Printf("Failed to set active agent: %v", err)
		return c.Send("❌ Failed to switch agent")
	}

	text := fmt.Sprintf("✅ Switched to agent: `%s`\n\nModel: `%s`", profile.Name, profile.Model)
	if profile.Think != "" {
		text += fmt.Sprintf("\nThink: `%s`", profile.Think)
	}
	return c.Send(text, &telebot.SendOptions{ParseMode: telebot.ModeMarkdown})
}

// handleAgentCallback handles the profile buttons of /agent. Callbacks that no
// other endpoint claimed also end up here; they are only acknowledged.
func (b *Bot) handleAgentCallback(c telebot.Context) error {
	cb := c.Callback()
	if cb == nil {
		return nil
	}
	name, ok := strings.CutPrefix(cb.Data, agentSwitchPrefix)
	if !ok || cb.Message == nil || cb.Message.Chat == nil || cb.Sender == nil {
		return c.Respond()
	}
	chat := cb.Message.Chat
	if b.authManager == nil || !b.authManager.CheckAccess(cb.Sender.ID, chat.ID) {
		logDeniedAccess(cb.Sender.ID, cb.Sender.Username, chat.ID, string(chat.Type))
		return c.Respond(&telebot.CallbackResponse{Text: "🔒 Not authorized."})
	}
	switcher := b.ProfileSwitcher()
	if switcher == nil {
		return c.Respond(&telebot.CallbackResponse{Text: "Agent profiles are not configured."})
	}

	profile, err := switcher.Select(chat.ID, name)
	if errors.Is(err, agent.ErrUnknownProfile) {
		return c.Respond(&telebot.CallbackResponse{Text: "This profile is no longer available. Send /agent for the current list."})
	}
	if err != nil {
		log.Printf("Failed to set active agent: %v", err)
		return c.Respond(&telebot.CallbackResponse{Text: "Failed to switch the profile."})
	}
	respondErr := c.Respond(&telebot.CallbackResponse{Text: "Switched to " + profile.Name})

	text, markup, err := b.agentMenu(chat.ID)
	if err != nil {
		return errors.Join(respondErr, err)
	}
	err = c.Edit(text, &telebot.SendOptions{ParseMode: telebot.ModeHTML, ReplyMarkup: markup})
	if err != nil && strings.Contains(err.Error(), "message is not modified") {
		err = nil // the active profile was tapped again
	}
	return errors.Join(respondErr, err)
}

// agentMenu renders the profiles available to a chat and one button for each.
func (b *Bot) agentMenu(chatID int64) (string, *telebot.ReplyMarkup, error) {
	active, err := b.ProfileSwitcher().Active(chatID)
	if err != nil {
		return "", nil, err
	}

	var text strings.Builder
	text.WriteString("🤖 <b>Agent profiles</b>\n")
	markup := &telebot.ReplyMarkup{}
	for _, name := range b.agentRegistry.List() {
		profile := b.agentRegistry.Get(name)
		isActive := profile == active

		model, think := profile.Model, profile.Think
		if think == "" {
			think = "default"
		}
		marker, label := "▫️", profile.Name
		if isActive {
			marker, label = "✅", "✅ "+profile.Name
			// Session overrides win over the profile in the next run.
			if override, _ := b.store.GetModelOverride(chatID); override != "" {
				model = override + " (session)"
			}
			if override, _ := b.store.GetSessionOption(chatID, "think_level"); override != "" {
				think = override + " (session)"
			}
		}

		fmt.Fprintf(&text, "\n%s <b>%s</b>", marker, html.EscapeString(profile.Name))
		if isActive {
			text.WriteString(" (active)")
		}
		fmt.Fprintf(&text, "\nModel: <code>%s</code> · Think: <code>%s</code>\n", html.EscapeString(model), html.EscapeString(think))
		if profile.Description != "" {
			text.WriteString(html.EscapeString(profile.Description) + "\n")
		}
		if isActive {
			text.WriteString("Tools: " + html.EscapeString(profile.ToolsetSummary()) + "\n")
		}

		if data := agentSwitchPrefix + name; len(data) <= maxCallbackData {
			markup.InlineKeyboard = append(markup.InlineKeyboard, []telebot.InlineButton{{Text: label, Data: data}})
		}
	}
	text.WriteString("\nTap a profile, or send <code>/agent &lt;name&gt;</code>.")
	return text.String(), markup, nil
}

// profileThinkLevel returns the think level set by the chat's active profile,
// or "" when it uses the global default.
func (b *Bot) profileThinkLevel(chatID int64) string {
	switcher := b.ProfileSwitcher()
	if switcher == nil {
		return ""
	}
	profile, err := switcher.Active(chatID)
	if err != nil || profile == nil {
		return ""
	}
	return profile.Think
}
