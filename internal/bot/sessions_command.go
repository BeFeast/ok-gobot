package bot

import (
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/storage"
)

const (
	maxListedSessions = 30
	// sessionsChunkRunes keeps a chunk under Telegram's 4096 UTF-16 units even
	// when every character takes two.
	sessionsChunkRunes = 2000
	sessionsUsage      = `Usage:
/sessions - list sessions
/sessions pin [name|key] - pin this or another session
/sessions unpin [name|key] - unpin this or another session
/sessions rename <title> - name this session
/sessions budget <tokens|default> - set this session's context budget`
)

// SessionInfo describes one session for /sessions and Mission Control.
type SessionInfo struct {
	SessionKey     string    `json:"session_key"`
	Name           string    `json:"name"`
	Pinned         bool      `json:"pinned"`
	ContextBudget  int       `json:"context_budget"` // 0 = model default
	ContextLimit   int       `json:"context_limit"`  // effective budget
	ContextUsed    int       `json:"context_used"`
	ContextPercent float64   `json:"context_percent"`
	Agent          string    `json:"agent"`
	Model          string    `json:"model"`
	LastActivity   time.Time `json:"last_activity,omitzero"`
}

// SessionDirectory lists sessions with their effective context budgets.
type SessionDirectory struct {
	Store        *storage.Store
	DefaultModel string
}

// SessionDirectory returns the bot's session directory, or nil without a store.
func (b *Bot) SessionDirectory() *SessionDirectory {
	if b.store == nil {
		return nil
	}
	return &SessionDirectory{Store: b.store, DefaultModel: b.aiConfig.Model}
}

// List returns all sessions, pinned first, then by most recent activity.
func (d *SessionDirectory) List() ([]SessionInfo, error) {
	sessions, err := d.Store.ListSessionMetas()
	if err != nil {
		return nil, err
	}
	infos := make([]SessionInfo, 0, len(sessions))
	for _, s := range sessions {
		model := s.ModelOverride
		if model == "" {
			model = d.DefaultModel
		}
		limit := agent.EffectiveContextLimit(model, s.ContextBudget)
		infos = append(infos, SessionInfo{
			SessionKey:     s.SessionKey,
			Name:           s.Name,
			Pinned:         s.Pinned,
			ContextBudget:  s.ContextBudget,
			ContextLimit:   limit,
			ContextUsed:    s.ContextUsed,
			ContextPercent: float64(s.ContextUsed) / float64(limit) * 100,
			Agent:          s.AgentID,
			Model:          model,
			LastActivity:   s.LastActivity,
		})
	}
	return infos, nil
}

// Find returns the session with the given key, or nil when there is none.
func (d *SessionDirectory) Find(key string) (*SessionInfo, error) {
	infos, err := d.List()
	if err != nil {
		return nil, err
	}
	return findSession(infos, key), nil
}

func findSession(infos []SessionInfo, key string) *SessionInfo {
	key = storage.CanonicalSessionKey(key)
	for i := range infos {
		if infos[i].SessionKey == key {
			return &infos[i]
		}
	}
	return nil
}

// chatContextLimit returns a chat's effective context limit and its budget
// override (0 = none).
func (b *Bot) chatContextLimit(key agent.SessionKey, chatID int64) (limit, budget int) {
	meta, err := b.store.GetSessionMeta(string(key))
	if err != nil {
		log.Printf("Failed to load the context budget of %s, using the model default: %v", key, err)
	}
	return agent.EffectiveContextLimit(b.getEffectiveModel(chatID), meta.ContextBudget), meta.ContextBudget
}

// handleSessionsCommand lists sessions and edits their metadata. Like the
// other session settings, a chat's own session is open to everyone who may use
// the bot there. Other sessions are visible only to the operator in the
// private chat, so a group cannot browse them.
func (b *Bot) handleSessionsCommand(c telebot.Context) error {
	sub, arg, _ := strings.Cut(strings.TrimSpace(c.Message().Payload), " ")
	arg = strings.TrimSpace(arg)
	key := string(sessionKeyForChat(c.Chat()))

	switch strings.ToLower(sub) {
	case "", "list":
		return b.sendSessionList(c, key)
	case "pin", "unpin":
		return b.pinSession(c, key, arg, strings.EqualFold(sub, "pin"))
	case "rename":
		name, err := storage.NormalizeSessionName(arg)
		if err != nil {
			return c.Send(fmt.Sprintf("❌ The title is longer than %d characters.", storage.MaxSessionNameLen))
		}
		if name == "" {
			return c.Send("Usage: /sessions rename <title>")
		}
		if err := b.store.SetSessionName(key, name); err != nil {
			log.Printf("Failed to rename session %s: %v", key, err)
			return c.Send("❌ Failed to rename the session")
		}
		return c.Send("✅ Session renamed to: " + name)
	case "budget":
		return b.setSessionBudget(c, key, arg)
	default:
		return c.Send(sessionsUsage)
	}
}

// visibleSessions returns the sessions the sender may see. The current
// session is always included, even before its first message.
func (b *Bot) visibleSessions(c telebot.Context, key string) ([]SessionInfo, error) {
	infos, err := b.SessionDirectory().List()
	if err != nil {
		return nil, err
	}
	current := findSession(infos, key)
	if current == nil {
		model := b.getEffectiveModel(c.Chat().ID)
		infos = append(infos, SessionInfo{SessionKey: key, Model: model, ContextLimit: agent.ModelLimits(model)})
		current = &infos[len(infos)-1]
	}
	if !b.operatorPrivateChat(senderIDFromMessage(c.Message()), string(c.Chat().Type)) {
		return []SessionInfo{*current}, nil
	}
	return infos, nil
}

func (b *Bot) sendSessionList(c telebot.Context, key string) error {
	infos, err := b.visibleSessions(c, key)
	if err != nil {
		log.Printf("Failed to list sessions: %v", err)
		return c.Send("❌ Failed to list sessions")
	}
	// Plain text: names are user input.
	for _, chunk := range splitMessage(formatSessionList(infos, key), sessionsChunkRunes) {
		if err := c.Send(chunk); err != nil {
			return err
		}
	}
	return nil
}

func formatSessionList(infos []SessionInfo, currentKey string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "🗂 Sessions (%d)\n", len(infos))
	hidden := 0
	for i, info := range infos {
		current := info.SessionKey == currentKey
		if i >= maxListedSessions && !current {
			hidden++
			continue
		}
		sb.WriteString("\n")
		if info.Pinned {
			sb.WriteString("📌 ")
		}
		sb.WriteString(sessionLabel(info))
		if current {
			sb.WriteString(" ◀ active")
		}
		sb.WriteString("\n   " + contextMeter(info) + "\n")
	}
	if hidden > 0 {
		fmt.Fprintf(&sb, "\n… and %d more\n", hidden)
	}
	sb.WriteString("\n/sessions pin | unpin | rename <title> | budget <tokens|default>")
	return sb.String()
}

func sessionLabel(info SessionInfo) string {
	if info.Name == "" {
		return info.SessionKey
	}
	return fmt.Sprintf("%s (%s)", info.Name, info.SessionKey)
}

// contextMeter renders usage against the effective budget, e.g.
// "▰▰▱▱▱▱▱▱▱▱ 20% · 10.0k/50.0k (custom budget)".
func contextMeter(info SessionInfo) string {
	const width = 10
	filled := min(width, max(0, int(info.ContextPercent/100*width)))
	meter := fmt.Sprintf("%s%s %.0f%% · %s/%s",
		strings.Repeat("▰", filled), strings.Repeat("▱", width-filled), info.ContextPercent,
		formatTokenCount(info.ContextUsed), formatTokenCount(info.ContextLimit))
	if info.ContextBudget > 0 {
		meter += " (custom budget)"
	}
	return meter
}

func (b *Bot) pinSession(c telebot.Context, key, target string, pinned bool) error {
	infos, err := b.visibleSessions(c, key)
	if err != nil {
		log.Printf("Failed to list sessions: %v", err)
		return c.Send("❌ Failed to list sessions")
	}
	info := findSession(infos, key)
	if target != "" {
		var ambiguous bool
		if info, ambiguous = matchSession(infos, target); ambiguous {
			return c.Send("❌ Several sessions have this name. Use the session key from /sessions.")
		}
		if info == nil {
			return c.Send("❌ Session not found. Other chats' sessions are available only to the bot admin in a private chat.")
		}
	}
	if err := b.store.SetSessionPinned(info.SessionKey, pinned); err != nil {
		log.Printf("Failed to update the pin of session %s: %v", info.SessionKey, err)
		return c.Send("❌ Failed to update the session")
	}
	if pinned {
		return c.Send("📌 Pinned: " + sessionLabel(*info))
	}
	return c.Send("✅ Unpinned: " + sessionLabel(*info))
}

// matchSession finds a session by key, then by case-insensitive name.
func matchSession(infos []SessionInfo, target string) (match *SessionInfo, ambiguous bool) {
	if info := findSession(infos, target); info != nil {
		return info, false
	}
	name, err := storage.NormalizeSessionName(target)
	if err != nil || name == "" {
		return nil, false
	}
	for i := range infos {
		if !strings.EqualFold(infos[i].Name, name) {
			continue
		}
		if match != nil {
			return nil, true
		}
		match = &infos[i]
	}
	return match, false
}

func (b *Bot) setSessionBudget(c telebot.Context, key, arg string) error {
	tokens := 0
	if !strings.EqualFold(arg, "default") {
		var err error
		if tokens, err = strconv.Atoi(arg); err != nil {
			return c.Send("Usage: /sessions budget <tokens|default>")
		}
	}
	if err := b.store.SetSessionContextBudget(key, tokens); err != nil {
		if errors.Is(err, storage.ErrInvalidSessionMeta) {
			return c.Send(fmt.Sprintf("❌ The budget must be between 1 and %d tokens, or default.", storage.MaxSessionContextBudget))
		}
		log.Printf("Failed to set the context budget of session %s: %v", key, err)
		return c.Send("❌ Failed to set the context budget")
	}
	modelLimit := agent.ModelLimits(b.getEffectiveModel(c.Chat().ID))
	if tokens == 0 {
		return c.Send(fmt.Sprintf("✅ Context budget cleared. Using the model default: %d tokens", modelLimit))
	}
	return c.Send(fmt.Sprintf("✅ Context budget set to %d tokens (model default: %d)", tokens, modelLimit))
}

// formatContextSessionMeta renders the name and pin lines of /context (Markdown).
func formatContextSessionMeta(meta storage.SessionMeta) string {
	name := "(unnamed)"
	if meta.Name != "" {
		name = escapeMarkdown(meta.Name)
	}
	if meta.Pinned {
		return fmt.Sprintf("• Name: %s 📌 pinned\n", name)
	}
	return fmt.Sprintf("• Name: %s\n", name)
}
