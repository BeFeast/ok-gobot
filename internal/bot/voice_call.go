package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/config"
	"ok-gobot/internal/tools"
)

// SetVoiceCall registers the native voice_call tool and /call handler when enabled.
func (b *Bot) SetVoiceCall(cfg config.VoiceCallConfig) {
	if !cfg.Enabled || b.toolRegistry == nil {
		return
	}
	tool := tools.NewVoiceCallTool(
		cfg.BaseURL,
		cfg.APIToken,
		cfg.SourceBot,
		cfg.TelegramUserID,
	)
	b.voiceCall = tool
	b.toolRegistry.Register(tool)
}

func (b *Bot) handleCallCommand(c telebot.Context) error {
	if b.voiceCall == nil {
		return c.Send("⚠️ Voice call is not enabled in config.")
	}
	to, text, noConfirm, ok := parseCallCommandArgs(c.Message().Payload)
	if !ok {
		return c.Send("Usage: `/call [--no-confirm] <target> <text>`\nExample: `/call redmi Wake up and press 1`", telebot.ModeMarkdown)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	params := map[string]string{
		"to":   to,
		"text": text,
	}
	if noConfirm {
		params["require_confirm"] = "false"
	}

	raw, err := b.voiceCall.ExecuteJSON(ctx, params)
	if err != nil {
		return c.Send(fmt.Sprintf("❌ Voice call failed: %v", err))
	}

	var resp struct {
		ID     string `json:"id"`
		Target string `json:"target_label"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(raw), &resp); err == nil && resp.ID != "" {
		return c.Send(fmt.Sprintf("📞 Call queued for %s (id: `%s`, status: %s).", resp.Target, resp.ID, resp.Status), telebot.ModeMarkdown)
	}
	return c.Send(fmt.Sprintf("📞 Call queued: %s", raw))
}

func parseCallCommandArgs(payload string) (to, text string, noConfirm, ok bool) {
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" {
		return "", "", false, false
	}
	if strings.HasPrefix(trimmed, "--no-confirm ") || trimmed == "--no-confirm" {
		noConfirm = true
		trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "--no-confirm"))
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return "", "", false, false
	}
	to = fields[0]
	idx := strings.Index(trimmed, to)
	rest := strings.TrimSpace(trimmed[idx+len(to):])
	if !noConfirm && (strings.HasPrefix(rest, "--no-confirm ") || rest == "--no-confirm") {
		noConfirm = true
		rest = strings.TrimSpace(strings.TrimPrefix(rest, "--no-confirm"))
	}
	if rest == "" {
		return "", "", false, false
	}
	return to, rest, noConfirm, true
}
