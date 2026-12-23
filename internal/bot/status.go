package bot

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/ai"
	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/memory"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/tools"
	"ok-gobot/internal/version"
)

var startTime = time.Now()

// handleStatusCommand shows rich bot status
func (b *Bot) handleStatusCommand(c telebot.Context) error {
	text := b.buildStatusStringForScope(c.Chat().ID, senderIDFromMessage(c.Message()), string(c.Chat().Type))
	return sendTelegramMarkdownWithPlainFallback(b.api, c.Chat(), text)
}

func sendTelegramMarkdownWithPlainFallback(api *telebot.Bot, chat *telebot.Chat, text string) error {
	if _, err := api.Send(chat, text, &telebot.SendOptions{ParseMode: telebot.ModeMarkdown}); err != nil {
		log.Printf("[telegram] markdown send failed, retrying as plain text: %v", err)
		if _, plainErr := api.Send(chat, text); plainErr != nil {
			return fmt.Errorf("telegram markdown send failed: %v; plain-text fallback failed: %w", err, plainErr)
		}
	}
	return nil
}

func (b *Bot) handleMemoryStatusCommand(c telebot.Context) error {
	return c.Send(b.buildMemoryStatusString(context.Background()))
}

func (b *Bot) handleQMDCommand(c telebot.Context) error {
	return c.Send(b.buildQMDStatusString(context.Background()))
}

func (b *Bot) buildMemoryStatusString(ctx context.Context) string {
	status, err := b.GetMemoryStatus(ctx)
	if err != nil {
		if status.LastError == "" {
			status.LastError = err.Error()
		}
		status.State = memory.MemoryStateError
		if status.Action == "" {
			status.Action = "Check memory configuration and storage, then run ok-gobot memory index --force."
		}
	}
	return memory.FormatStatusTelegram(status)
}

func (b *Bot) buildQMDStatusString(ctx context.Context) string {
	status, err := b.GetMemoryStatus(ctx)
	if err != nil && status.LastError == "" {
		status.LastError = err.Error()
	}

	qmdStatus := strings.TrimSpace(status.QMDStatus)
	if qmdStatus == "" {
		qmdStatus = "skipped (not configured)"
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("QMD: %s\n", qmdStatus))
	sb.WriteString(fmt.Sprintf("Memory backend: %s\n", valueOrStatus(status.BackendType, "unknown")))
	if status.BackendType == "qmd" || status.BackendType == "auto" {
		sb.WriteString("Fallback: builtin\n")
	} else {
		sb.WriteString("Fallback: not needed\n")
	}
	if status.LastError != "" {
		sb.WriteString(fmt.Sprintf("Last error: %s\n", status.LastError))
	}
	if status.Action != "" {
		sb.WriteString(fmt.Sprintf("Action: %s\n", status.Action))
	}
	return strings.TrimRight(sb.String(), "\n")
}

// buildStatusString builds the full status string for a given chatID.
// Pass chatID=-1 for TUI (no per-chat session data).
func (b *Bot) buildStatusString(chatID int64) string {
	return b.buildStatusStringForScope(chatID, 0, "")
}

func (b *Bot) buildStatusStringForScope(chatID, userID int64, chatType string) string {
	name := b.personality.GetName()
	emoji := b.personality.GetEmoji()

	var sb strings.Builder

	// Header with version
	sb.WriteString(fmt.Sprintf("🦞 *%s* %s %s\n", name, version.String(), emoji))

	// Model and provider
	if b.aiConfig.APIKey != "" {
		maskedKey := strings.ReplaceAll(maskAPIKey(b.aiConfig.APIKey), "_", "\\_")
		sb.WriteString(fmt.Sprintf("🧠 Model: `%s` · 🔑 %s (%s)\n", b.aiConfig.Model, maskedKey, b.aiConfig.Provider))
		if line := b.backendStatusLine(); line != "" {
			sb.WriteString(line + "\n")
		}
	} else if authLabel, ok := b.nonAPIKeyAuthLabel(); ok {
		sb.WriteString(fmt.Sprintf("🧠 Model: `%s` · %s (%s)\n", b.aiConfig.Model, authLabel, b.aiConfig.Provider))
		if line := b.backendStatusLine(); line != "" {
			sb.WriteString(line + "\n")
		}
	} else {
		sb.WriteString("⚠️ AI not configured\n")
	}

	// Context window
	contextLimit := agent.ModelLimits(b.aiConfig.Model)
	if chatID != -1 {
		contextLimit, _ = b.chatContextLimit(agent.SessionKey(storage.ChatSessionKey(chatID)), chatID)
	}
	if chatID >= 0 {
		usage, err := b.store.GetTokenUsage(chatID)
		if err != nil {
			log.Printf("Failed to get token usage: %v", err)
		}
		if usage != nil && (usage.InputTokens > 0 || usage.OutputTokens > 0) {
			sb.WriteString(fmt.Sprintf("🧮 Tokens: %s in / %s out\n",
				formatTokenCount(usage.InputTokens), formatTokenCount(usage.OutputTokens)))
		}
		if usage != nil && usage.TotalTokens > 0 {
			pct := float64(usage.TotalTokens) / float64(contextLimit) * 100
			sb.WriteString(fmt.Sprintf("📚 Context: %s/%s (%.0f%%) · 🧹 Compactions: %d\n",
				formatTokenCount(usage.TotalTokens), formatTokenCount(contextLimit), pct, usage.CompactionCount))
		} else {
			sb.WriteString(fmt.Sprintf("📚 Context: 0/%s (0%%) · 🧹 Compactions: 0\n", formatTokenCount(contextLimit)))
		}
		if usage != nil && usage.UpdatedAt != "" {
			ago := formatTimeAgo(usage.UpdatedAt)
			activeAgent, _ := b.store.GetActiveAgent(chatID)
			sb.WriteString(fmt.Sprintf("🧵 Session: `%s` · updated %s\n", activeAgent, ago))
		}
	} else {
		// TUI: show global context limit, no per-session data
		sb.WriteString(fmt.Sprintf("📚 Context limit: %s · 🧵 Session: tui\n", formatTokenCount(contextLimit)))
	}

	// Runtime options
	thinkLevel := "off (default)"
	queueMode := "interrupt"
	if chatID >= 0 {
		if v, _ := b.store.GetSessionOption(chatID, "think_level"); v != "" {
			thinkLevel = v
		}
		if v, _ := b.store.GetSessionOption(chatID, "queue_mode"); v != "" {
			queueMode = v
		}
	}
	queueDepth := b.debouncer.GetPendingCount()
	sb.WriteString(fmt.Sprintf("⚙️ Think: %s · 🪢 Queue: %s (depth %d)\n", thinkLevel, queueMode, queueDepth))
	if chatID >= 0 {
		policy := memory.NewRecallPolicy(b.memoryRecallContext(chatID, userID, chatType, sessionKeyForStatus(chatID, chatType)))
		sb.WriteString(fmt.Sprintf("🧠 Memory: `%s`\n", strings.ReplaceAll(policy.Summary(), "`", "'")))
	}

	memoryMode := bootstrap.NormalizeMemoryMode(b.aiConfig.MemoryMode)
	memoryToolStatus := "off"
	if _, ok := b.toolRegistry.Get("memory_search"); ok {
		memoryToolStatus = "on"
	}
	sb.WriteString(fmt.Sprintf("🧠 Memory: mode=`%s` · tools=%s\n", memoryMode, memoryToolStatus))
	if line := skillCompatibilityStatusLine(b.personality.Loader()); line != "" {
		sb.WriteString(line + "\n")
	}

	// Estop state
	estopEnabled, err := b.store.IsEmergencyStopEnabled()
	if err != nil {
		log.Printf("Failed to load estop state: %v", err)
		sb.WriteString("⚠️ estop: unknown (error)\n")
	} else if estopEnabled {
		families := strings.Join(tools.DangerousToolFamilies(), ", ")
		sb.WriteString(fmt.Sprintf("🛑 estop: ON — blocked: %s\n", families))
	} else {
		sb.WriteString("✅ estop: off\n")
	}

	// Uptime
	uptime := time.Since(startTime)
	sb.WriteString(fmt.Sprintf("\n🟢 Running for %s", formatDuration(uptime)))

	return sb.String()
}

func (b *Bot) nonAPIKeyAuthLabel() (string, bool) {
	switch strings.ToLower(strings.TrimSpace(b.aiConfig.Provider)) {
	case "droid":
		return "CLI backend", true
	case "chatgpt", "openai-codex":
		return "Codex auth", true
	default:
		return "", false
	}
}

func (b *Bot) backendStatusLine() string {
	tier := valueOrStatus(b.aiConfig.ModelTier, "default")
	effort := valueOrStatus(b.aiConfig.DefaultThinking, "off")
	health := b.currentBackendHealth()
	backend := valueOrStatus(health.Identity.Backend, b.aiConfig.Provider)
	if health.Status == "" {
		return fmt.Sprintf("🧭 Backend: `%s` · tier=%s · effort=%s", backend, tier, effort)
	}
	decision := string(health.Fallback.Action)
	if decision == "" {
		decision = "primary"
	}
	return fmt.Sprintf("🧭 Backend: `%s` · health=%s · tier=%s · effort=%s · fallback=%s", backend, health.Status, tier, effort, decision)
}

func (b *Bot) currentBackendHealth() ai.BackendHealth {
	if b != nil && b.aiConfig.BackendHealthSnapshot != nil {
		if health := b.aiConfig.BackendHealthSnapshot(); health.Status != "" || health.Identity.Model != "" {
			return health
		}
	}
	if b == nil {
		return ai.BackendHealth{}
	}
	return b.aiConfig.BackendHealth
}

func sessionKeyForStatus(chatID int64, chatType string) agent.SessionKey {
	if chatType == string(telebot.ChatPrivate) {
		return agent.NewDMSessionKey(chatID)
	}
	return agent.NewGroupSessionKey(chatID)
}

func maskAPIKey(key string) string {
	if len(key) <= 8 {
		return "***"
	}
	return key[:6] + "..." + key[len(key)-4:]
}

func formatTimeAgo(timestamp string) string {
	t, err := time.Parse("2006-01-02 15:04:05", timestamp)
	if err != nil {
		return timestamp
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	return fmt.Sprintf("%dd %dh", days, hours)
}

func valueOrStatus(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func skillCompatibilityStatusLine(loader *bootstrap.Loader) string {
	if loader == nil || len(loader.Skills) == 0 {
		return ""
	}
	counts := map[bootstrap.SkillCompatibility]int{
		bootstrap.SkillCompatibilityNative:           0,
		bootstrap.SkillCompatibilityTrustedWorkspace: 0,
		bootstrap.SkillCompatibilityBlocked:          0,
	}
	for _, skill := range loader.Skills {
		status := skill.Compatibility
		if status == "" {
			status = bootstrap.SkillCompatibilityNative
		}
		counts[status]++
	}
	return fmt.Sprintf("🧩 Skills: native=%d · trusted-workspace=%d · blocked=%d", counts[bootstrap.SkillCompatibilityNative], counts[bootstrap.SkillCompatibilityTrustedWorkspace], counts[bootstrap.SkillCompatibilityBlocked])
}
