package bot

import (
	"ok-gobot/internal/config"
	"ok-gobot/internal/tools"
)

// SetVoiceCall registers the native voice_call tool when enabled in configuration.
func (b *Bot) SetVoiceCall(cfg config.VoiceCallConfig) {
	if !cfg.Enabled || b.toolRegistry == nil {
		return
	}
	b.toolRegistry.Register(tools.NewVoiceCallTool(
		cfg.BaseURL,
		cfg.APIToken,
		cfg.SourceBot,
		cfg.TelegramUserID,
	))
}
