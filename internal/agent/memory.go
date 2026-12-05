package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Memory manages daily notes and long-term memory
type Memory struct {
	BasePath string
}

// NewMemory creates a new memory manager
func NewMemory(basePath string) *Memory {
	if basePath == "" {
		homeDir, _ := os.UserHomeDir()
		basePath = filepath.Join(homeDir, "ok-gobot-soul")
	}
	return &Memory{BasePath: basePath}
}

// DailyNote represents a single day's memory
type DailyNote struct {
	Date    string
	Content string
	Path    string
}

// GetTodayNote returns today's daily note (creates if doesn't exist)
func (m *Memory) GetTodayNote() (*DailyNote, error) {
	date := time.Now().Format("2006-01-02")
	return m.GetNote(date)
}

// GetScopedTodayNote returns today's note for a relative memory scope such as
// "users/123" or "chats/-100".
func (m *Memory) GetScopedTodayNote(scopeDir string) (*DailyNote, error) {
	date := time.Now().Format("2006-01-02")
	return m.getNote(date, scopeDir)
}

// GetNote returns a specific day's note
func (m *Memory) GetNote(date string) (*DailyNote, error) {
	return m.getNote(date, "")
}

func (m *Memory) getNote(date, scopeDir string) (*DailyNote, error) {
	scopeDir, err := cleanMemoryScopeDir(scopeDir)
	if err != nil {
		return nil, err
	}
	memoryDir := filepath.Join(m.BasePath, "memory")
	if scopeDir != "" {
		memoryDir = filepath.Join(memoryDir, filepath.FromSlash(scopeDir))
	}
	if err := os.MkdirAll(memoryDir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create memory directory: %w", err)
	}

	path := filepath.Join(memoryDir, date+".md")
	content := ""

	// Read if exists
	if data, err := os.ReadFile(path); err == nil {
		content = string(data)
	}

	return &DailyNote{
		Date:    date,
		Content: content,
		Path:    path,
	}, nil
}

// EnsureTodayNote creates today's memory file with a header if it doesn't exist yet.
// Safe to call multiple times.
func (m *Memory) EnsureTodayNote() error {
	note, err := m.GetTodayNote()
	if err != nil {
		return err
	}
	if note.Content != "" {
		return nil // already exists
	}
	header := fmt.Sprintf("# Memory: %s\n\n", note.Date)
	return os.WriteFile(note.Path, []byte(header), 0o600)
}

// AppendToToday appends content to today's note
func (m *Memory) AppendToToday(content string) error {
	timestamp := time.Now().Format("15:04")
	entry := fmt.Sprintf("\n## %s\n\n%s\n", timestamp, content)

	return m.appendToTodayRaw("", entry)
}

// AppendToScopedToday appends content to today's note under a scoped memory
// directory such as "users/123" or "chats/-100".
func (m *Memory) AppendToScopedToday(scopeDir, content string) error {
	timestamp := time.Now().Format("15:04")
	entry := fmt.Sprintf("\n## %s\n\n%s\n", timestamp, content)

	return m.appendToTodayRaw(scopeDir, entry)
}

// AppendQuickNoteToToday appends a quick-capture note to today's note.
// Format: "\n\n## Quick Note (HH:MM)\n<text>"
func (m *Memory) AppendQuickNoteToToday(content string) error {
	timestamp := time.Now().Format("15:04")
	entry := fmt.Sprintf("\n\n## Quick Note (%s)\n%s", timestamp, content)

	return m.appendToTodayRaw("", entry)
}

// AppendScopedQuickNoteToToday appends a quick note under a scoped memory directory.
func (m *Memory) AppendScopedQuickNoteToToday(scopeDir, content string) error {
	timestamp := time.Now().Format("15:04")
	entry := fmt.Sprintf("\n\n## Quick Note (%s)\n%s", timestamp, content)

	return m.appendToTodayRaw(scopeDir, entry)
}

func (m *Memory) appendToTodayRaw(scopeDir, entry string) error {
	note, err := m.getNote(time.Now().Format("2006-01-02"), scopeDir)
	if err != nil {
		return err
	}

	// Append to file
	f, err := os.OpenFile(note.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("failed to open note: %w", err)
	}
	defer f.Close()

	// Add header if new file
	if note.Content == "" {
		header := fmt.Sprintf("# Memory: %s\n\n", note.Date)
		if _, err := f.WriteString(header); err != nil {
			return err
		}
	}

	_, err = f.WriteString(entry)
	return err
}

func cleanMemoryScopeDir(scopeDir string) (string, error) {
	scopeDir = strings.TrimSpace(scopeDir)
	if scopeDir == "" {
		return "", nil
	}
	scopeDir = filepath.ToSlash(filepath.Clean(scopeDir))
	if scopeDir == "." {
		return "", nil
	}
	if filepath.IsAbs(scopeDir) || strings.HasPrefix(scopeDir, "../") || scopeDir == ".." {
		return "", fmt.Errorf("memory scope %q escapes memory directory", scopeDir)
	}
	return scopeDir, nil
}

// LoadLongTermMemory reads MEMORY.md
func (m *Memory) LoadLongTermMemory() (string, error) {
	path := filepath.Join(m.BasePath, "MEMORY.md")
	content, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return string(content), nil
}

// UpdateLongTermMemory updates MEMORY.md with new content
func (m *Memory) UpdateLongTermMemory(content string) error {
	path := filepath.Join(m.BasePath, "MEMORY.md")
	return os.WriteFile(path, []byte(content), 0o600)
}

// GetRecentContext loads the last N days of memory for context
func (m *Memory) GetRecentContext(days int) (string, error) {
	var context strings.Builder

	for i := 0; i < days; i++ {
		date := time.Now().AddDate(0, 0, -i).Format("2006-01-02")
		note, err := m.GetNote(date)
		if err != nil {
			continue
		}
		if note.Content != "" {
			context.WriteString(fmt.Sprintf("\n--- %s ---\n%s\n", date, note.Content))
		}
	}

	return context.String(), nil
}

// IsMainSession returns true if this is a direct chat with the user
// (not a group chat or shared context)
func (m *Memory) IsMainSession(chatType string) bool {
	return chatType == "private" || chatType == "direct"
}

// ShouldLoadLongTermMemory determines if long-term memory should be loaded
func (m *Memory) ShouldLoadLongTermMemory(isMainSession bool) bool {
	// Only load MEMORY.md in main sessions for security
	// AGENTS.md: "DO NOT load in shared contexts (Discord, group chats, sessions with other people)"
	return isMainSession
}
