package migrate

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type transcriptDeliveryContext struct {
	Channel string
	To      string
}

type transcriptOrigin struct {
	Provider           string
	From               string
	NativeDirectUserID string
}

type transcriptIndexEntry struct {
	SessionID       string
	Origin          transcriptOrigin
	DeliveryContext transcriptDeliveryContext
	LastChannel     string
	LastTo          string
	Delivery        struct {
		Kind    string
		Context transcriptDeliveryContext
		Origin  transcriptOrigin
	}
}

type transcriptRecord struct {
	Type      string
	ID        string
	Timestamp time.Time
	Message   json.RawMessage
}

type transcriptMessage struct {
	ID        string
	Role      string
	Content   json.RawMessage
	Timestamp int64 // Unix milliseconds
}

func readJSONLSessions(dir string) ([]sourceSession, []sourceMessage, []string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("migrate: list JSONL session directory: %w", err)
	}
	chatIDs, warnings, err := readTranscriptIndex(dir)
	if err != nil {
		return nil, nil, nil, err
	}

	byChat := make(map[int64]*sourceSession)
	seen := make(map[string]struct{})
	var messages []sourceMessage
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".trajectory.jsonl") {
			continue
		}
		session, transcript, warning, err := readTranscript(filepath.Join(dir, name), chatIDs)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("migrate: read transcript %q: %w", name, err)
		}
		if warning != "" {
			warnings = append(warnings, fmt.Sprintf("%s: %s", name, warning))
		}
		if session.ChatID == 0 {
			continue
		}

		current := byChat[session.ChatID]
		if current == nil {
			current = &session
			byChat[session.ChatID] = current
		} else if session.UpdatedAt > current.UpdatedAt {
			current.UpdatedAt = session.UpdatedAt
		}
		for _, message := range transcript {
			if _, duplicate := seen[message.JSONLKey]; duplicate {
				continue
			}
			seen[message.JSONLKey] = struct{}{}
			messages = append(messages, message)
			current.MessageCount++
		}
	}
	sessions := make([]sourceSession, 0, len(byChat))
	for _, session := range byChat {
		sessions = append(sessions, *session)
	}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].ChatID < sessions[j].ChatID })
	sort.SliceStable(messages, func(i, j int) bool { return messages[i].CreatedAt < messages[j].CreatedAt })
	return sessions, messages, warnings, nil
}

// The transcript header contains a session ID. sessions.json links it to the
// Telegram chat. An unindexed or ambiguously indexed transcript cannot be routed.
func readTranscriptIndex(dir string) (map[string]int64, []string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "sessions.json"))
	if os.IsNotExist(err) {
		return nil, []string{"sessions.json is missing; transcript chat IDs cannot be resolved"}, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("migrate: read sessions.json: %w", err)
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, nil, fmt.Errorf("migrate: decode sessions.json: %w", err)
	}

	chatIDs := make(map[string]int64)
	var malformed int
	for key, raw := range entries {
		var entry transcriptIndexEntry
		if json.Unmarshal(raw, &entry) != nil || entry.SessionID == "" {
			malformed++
			continue
		}
		chatID := transcriptChatID(key, entry)
		if chatID == 0 {
			continue
		}
		if previous, exists := chatIDs[entry.SessionID]; exists && previous != chatID {
			chatID = 0
		}
		chatIDs[entry.SessionID] = chatID
	}
	var warnings []string
	if malformed > 0 {
		warnings = append(warnings, fmt.Sprintf("sessions.json: skipped %d malformed index entries", malformed))
	}
	return chatIDs, warnings, nil
}

func transcriptChatID(key string, entry transcriptIndexEntry) int64 {
	parts := strings.Split(strings.ToLower(key), ":")
	if len(parts) >= 3 && parts[0] == "agent" {
		parts = parts[2:]
	}
	if len(parts) >= 3 && parts[0] == "telegram" {
		// Remove a Telegram topic suffix. The target stores one session per chat.
		if len(parts) >= 5 && parts[len(parts)-2] == "topic" && telegramID(parts[len(parts)-1]) > 0 {
			parts = parts[:len(parts)-2]
		}
		// Account-scoped DMs place the account between the channel and "direct".
		kind, id := parts[len(parts)-2], telegramID(parts[len(parts)-1])
		switch {
		case len(parts) == 3 && (kind == "group" || kind == "channel") && id < 0:
			return id
		case (len(parts) == 3 || len(parts) == 4) && (kind == "direct" || kind == "dm") && id > 0:
			return id
		}
		return 0
	}

	// The default DM scope uses the shared "main" key. Use explicitly Telegram
	// metadata for that key and for per-peer DM keys that omit the channel.
	if len(parts) != 1 || parts[0] != "main" {
		if len(parts) != 2 || parts[0] != "direct" {
			return 0
		}
	}
	if entry.Delivery.Kind != "" {
		if entry.Delivery.Kind != "external" {
			return 0
		}
		entry.Origin = entry.Delivery.Origin
		entry.DeliveryContext = entry.Delivery.Context
		entry.LastChannel, entry.LastTo = "", ""
	}
	context := entry.DeliveryContext
	if context.Channel == "" {
		context = transcriptDeliveryContext{Channel: entry.LastChannel, To: entry.LastTo}
	}
	origin := entry.Origin
	if context.Channel != "" && context.Channel != "telegram" || origin.Provider != "" && origin.Provider != "telegram" {
		return 0
	}
	if context.Channel != "telegram" && origin.Provider != "telegram" {
		return 0
	}
	var chatID int64
	for _, address := range []string{context.To, origin.NativeDirectUserID, origin.From} {
		if address == "" {
			continue
		}
		id := telegramID(strings.TrimPrefix(address, "telegram:"))
		if id <= 0 || (chatID != 0 && chatID != id) {
			return 0
		}
		chatID = id
	}
	if len(parts) == 2 && chatID != telegramID(parts[1]) {
		return 0
	}
	return chatID
}

func telegramID(value string) int64 {
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0
	}
	return id
}

func readTranscript(path string, chatIDs map[string]int64) (sourceSession, []sourceMessage, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return sourceSession{}, nil, "", err
	}
	defer f.Close()

	var session sourceSession
	var messages []sourceMessage
	var malformed, messagePosition int
	var sessionID, warning string
	var startedAt time.Time
	// Read one line at a time without Scanner's size limit. A single message
	// can contain a large attachment even though only text is imported.
	reader := bufio.NewReader(f)
transcript:
	for {
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return sourceSession{}, nil, "", readErr
		}
		if line = bytes.TrimSpace(line); len(line) > 0 {
			var record transcriptRecord
			switch {
			case json.Unmarshal(line, &record) != nil:
				malformed++
			case session.ChatID == 0:
				if record.Type != "session" || record.ID == "" {
					break transcript
				}
				sessionID = record.ID
				session.ChatID = chatIDs[record.ID]
				if session.ChatID == 0 {
					warning = "skipped transcript without a unique Telegram chat in sessions.json"
					break transcript
				}
				startedAt = record.Timestamp
				if !startedAt.IsZero() {
					session.UpdatedAt = formatTranscriptTime(startedAt)
				}
			case record.Type == "message":
				messagePosition++
				message, invalid := readTranscriptMessage(record, session.ChatID, startedAt, sessionID, messagePosition)
				if invalid {
					malformed++
				} else if message.Content != "" {
					messages = append(messages, message)
					if message.CreatedAt > session.UpdatedAt {
						session.UpdatedAt = message.CreatedAt
					}
				}
			}
		}
		if readErr == io.EOF {
			break
		}
	}
	if session.ChatID == 0 && warning == "" {
		warning = "skipped transcript without a valid session header"
	}
	if malformed > 0 {
		if warning != "" {
			warning += "; "
		}
		warning += fmt.Sprintf("skipped %d malformed JSONL records", malformed)
	}
	return session, messages, warning, nil
}

func readTranscriptMessage(record transcriptRecord, chatID int64, startedAt time.Time, sessionID string, position int) (sourceMessage, bool) {
	var message transcriptMessage
	if json.Unmarshal(record.Message, &message) != nil || message.Role == "" {
		return sourceMessage{}, true
	}
	if message.Role != "user" && message.Role != "assistant" {
		return sourceMessage{}, false
	}

	var content string
	if json.Unmarshal(message.Content, &content) != nil {
		var blocks []struct {
			Type string
			Text string
		}
		if json.Unmarshal(message.Content, &blocks) != nil {
			return sourceMessage{}, true
		}
		var texts []string
		for _, block := range blocks {
			if block.Type == "text" && block.Text != "" {
				texts = append(texts, block.Text)
			}
		}
		content = strings.Join(texts, "\n")
	}
	if strings.TrimSpace(content) == "" {
		return sourceMessage{}, false
	}
	timestamp := record.Timestamp
	if timestamp.IsZero() && message.Timestamp > 0 {
		timestamp = time.UnixMilli(message.Timestamp)
	}
	if timestamp.IsZero() {
		timestamp = startedAt
	}
	if timestamp.IsZero() {
		return sourceMessage{}, true
	}
	id := record.ID
	if id == "" {
		id = message.ID
	}
	key := "id:" + id
	if id == "" {
		// A transcript's message positions are stable when new records are appended.
		key = "position:" + strconv.Itoa(position)
	}
	return sourceMessage{
		ChatID:    chatID,
		Role:      message.Role,
		Content:   content,
		CreatedAt: formatTranscriptTime(timestamp),
		JSONLKey:  strconv.Quote(sessionID) + ":" + key,
	}, false
}

func formatTranscriptTime(timestamp time.Time) string {
	return timestamp.UTC().Format("2006-01-02T15:04:05.000000000Z")
}
