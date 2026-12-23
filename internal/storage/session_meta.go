package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxSessionNameLen is the longest session name, in characters.
	MaxSessionNameLen = 64
	// MaxSessionContextBudget is the largest accepted per-session budget, in tokens.
	MaxSessionContextBudget = 10_000_000
)

// ErrInvalidSessionMeta marks a rejected session metadata value.
var ErrInvalidSessionMeta = errors.New("invalid session metadata")

// sessionMetaSchema keeps user-set metadata apart from sessions and
// sessions_v2: startup backfill and agent switches rewrite sessions_v2 rows.
const sessionMetaSchema = `CREATE TABLE IF NOT EXISTS session_meta (
	session_key TEXT PRIMARY KEY,
	name TEXT NOT NULL DEFAULT '',
	pinned INTEGER NOT NULL DEFAULT 0,
	context_budget INTEGER NOT NULL DEFAULT 0,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);`

// SessionMeta is the user-set metadata of one session.
type SessionMeta struct {
	SessionKey    string
	Name          string
	Pinned        bool
	ContextBudget int    // tokens; 0 = the model's context window
	UpdatedAt     string // empty when no metadata was ever set
}

// SessionMetaPatch lists the metadata fields to change; nil keeps a field.
type SessionMetaPatch struct {
	Name          *string
	Pinned        *bool
	ContextBudget *int
}

// SessionSummary is a session's metadata with its activity.
type SessionSummary struct {
	SessionMeta
	ChatID        int64 // 0 for sessions without a chat
	AgentID       string
	ModelOverride string
	ContextUsed   int       // tokens of the latest model call
	LastActivity  time.Time // zero when unknown
}

// ChatSessionKey returns the session key of a Telegram chat. Telegram gives
// private chats positive IDs and groups negative ones.
func ChatSessionKey(chatID int64) string {
	if chatID > 0 {
		return fmt.Sprintf("dm:%d", chatID)
	}
	return fmt.Sprintf("group:%d", chatID)
}

// CanonicalSessionKey maps the sessions_v2 key of a chat
// (agent:<agent>:telegram:group:<chat>) to the chat's own key, so metadata
// survives an agent switch. Other keys are returned trimmed.
func CanonicalSessionKey(key string) string {
	key = strings.TrimSpace(key)
	const marker = ":telegram:group:"
	if i := strings.LastIndex(key, marker); i > 0 && strings.HasPrefix(key, "agent:") {
		if chatID, err := strconv.ParseInt(key[i+len(marker):], 10, 64); err == nil {
			return ChatSessionKey(chatID)
		}
	}
	return key
}

// NormalizeSessionName collapses whitespace, drops control and invisible
// format characters, and rejects names over MaxSessionNameLen.
func NormalizeSessionName(name string) (string, error) {
	name = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case r == utf8.RuneError || unicode.In(r, unicode.Cc, unicode.Cf):
			return -1
		}
		return r
	}, name)
	name = strings.Join(strings.Fields(name), " ")
	if utf8.RuneCountInString(name) > MaxSessionNameLen {
		return "", fmt.Errorf("%w: name is longer than %d characters", ErrInvalidSessionMeta, MaxSessionNameLen)
	}
	return name, nil
}

// SetSessionName names a session; an empty name clears it.
func (s *Store) SetSessionName(key, name string) error {
	return s.UpdateSessionMeta(key, SessionMetaPatch{Name: &name})
}

// SetSessionPinned pins or unpins a session.
func (s *Store) SetSessionPinned(key string, pinned bool) error {
	return s.UpdateSessionMeta(key, SessionMetaPatch{Pinned: &pinned})
}

// SetSessionContextBudget overrides a session's context budget; 0 restores
// the model default.
func (s *Store) SetSessionContextBudget(key string, tokens int) error {
	return s.UpdateSessionMeta(key, SessionMetaPatch{ContextBudget: &tokens})
}

// UpdateSessionMeta applies all changes of patch in one write, or none when a
// value is invalid.
func (s *Store) UpdateSessionMeta(key string, patch SessionMetaPatch) error {
	key = CanonicalSessionKey(key)
	if key == "" {
		return fmt.Errorf("%w: session key is required", ErrInvalidSessionMeta)
	}
	if patch.Name != nil {
		name, err := NormalizeSessionName(*patch.Name)
		if err != nil {
			return err
		}
		patch.Name = &name
	}
	if b := patch.ContextBudget; b != nil && (*b < 0 || *b > MaxSessionContextBudget) {
		return fmt.Errorf("%w: context budget must be between 0 and %d tokens", ErrInvalidSessionMeta, MaxSessionContextBudget)
	}
	// A nil pointer binds as NULL.
	_, err := s.db.Exec(`
		INSERT INTO session_meta (session_key, name, pinned, context_budget)
		VALUES (?, COALESCE(?, ''), COALESCE(?, 0), COALESCE(?, 0))
		ON CONFLICT(session_key) DO UPDATE SET
			name = COALESCE(?, name),
			pinned = COALESCE(?, pinned),
			context_budget = COALESCE(?, context_budget),
			updated_at = CURRENT_TIMESTAMP
	`, key, patch.Name, patch.Pinned, patch.ContextBudget, patch.Name, patch.Pinned, patch.ContextBudget)
	return err
}

// GetSessionMeta returns a session's metadata, or defaults when none is set.
func (s *Store) GetSessionMeta(key string) (SessionMeta, error) {
	meta := SessionMeta{SessionKey: CanonicalSessionKey(key)}
	err := s.db.QueryRow(`
		SELECT name, pinned, context_budget, COALESCE(datetime(updated_at), '')
		FROM session_meta WHERE session_key = ?
	`, meta.SessionKey).Scan(&meta.Name, &meta.Pinned, &meta.ContextBudget, &meta.UpdatedAt)
	if err == sql.ErrNoRows {
		return meta, nil
	}
	return meta, err
}

// ListSessionMetas returns every chat and other top-level session, with or
// without metadata: pinned sessions first, then by most recent activity.
// Sub-agent sessions are omitted.
func (s *Store) ListSessionMetas() ([]SessionSummary, error) {
	byKey := map[string]*SessionSummary{}

	// Chats (source 0) come first, so their live rows win over the copies in
	// sessions_v2.
	rows, err := s.db.Query(`
		SELECT 0 AS source, '' AS session_key, chat_id, COALESCE(active_agent, ''), COALESCE(model_override, ''),
		       COALESCE(total_tokens, 0), COALESCE(datetime(updated_at), '')
		FROM sessions
		UNION ALL
		SELECT 1, session_key, 0, agent_id, COALESCE(model_override, ''),
		       COALESCE(total_tokens, 0), COALESCE(datetime(updated_at), '')
		FROM sessions_v2
		WHERE parent_session_key = ''
		ORDER BY source
	`)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close() //nolint:errcheck
	for rows.Next() {
		var (
			source       int
			sess         SessionSummary
			lastActivity string
		)
		if err := rows.Scan(&source, &sess.SessionKey, &sess.ChatID, &sess.AgentID, &sess.ModelOverride, &sess.ContextUsed, &lastActivity); err != nil {
			return nil, fmt.Errorf("list sessions: %w", err)
		}
		if source == 0 {
			sess.SessionKey = ChatSessionKey(sess.ChatID)
		} else {
			sess.SessionKey = CanonicalSessionKey(sess.SessionKey)
		}
		if byKey[sess.SessionKey] != nil {
			continue
		}
		sess.AgentID = normalizeAgentID(sess.AgentID)
		sess.LastActivity = parseSQLiteTime(lastActivity)
		byKey[sess.SessionKey] = &sess
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}

	metaRows, err := s.db.Query(`
		SELECT session_key, name, pinned, context_budget, COALESCE(datetime(updated_at), '')
		FROM session_meta
	`)
	if err != nil {
		return nil, fmt.Errorf("list session metadata: %w", err)
	}
	defer metaRows.Close() //nolint:errcheck
	for metaRows.Next() {
		var meta SessionMeta
		if err := metaRows.Scan(&meta.SessionKey, &meta.Name, &meta.Pinned, &meta.ContextBudget, &meta.UpdatedAt); err != nil {
			return nil, fmt.Errorf("list session metadata: %w", err)
		}
		sess := byKey[meta.SessionKey]
		if sess == nil {
			sess = &SessionSummary{AgentID: defaultAgentID}
			byKey[meta.SessionKey] = sess
		}
		sess.SessionMeta = meta
	}
	if err := metaRows.Err(); err != nil {
		return nil, fmt.Errorf("list session metadata: %w", err)
	}

	out := make([]SessionSummary, 0, len(byKey))
	for _, sess := range byKey {
		out = append(out, *sess)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Pinned != b.Pinned {
			return a.Pinned
		}
		if !a.LastActivity.Equal(b.LastActivity) {
			return a.LastActivity.After(b.LastActivity)
		}
		return a.SessionKey < b.SessionKey
	})
	return out, nil
}

// parseSQLiteTime parses the output of SQLite's datetime(), which is UTC.
func parseSQLiteTime(value string) time.Time {
	t, err := time.Parse(time.DateTime, value)
	if err != nil {
		return time.Time{}
	}
	return t
}
