package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"ok-gobot/internal/evidence"
	"ok-gobot/internal/privfs"
)

// Store provides data persistence
type Store struct {
	db *sql.DB
}

const (
	defaultAgentID        = "default"
	defaultUsageMode      = "off"
	defaultQueueMode      = "interrupt"
	defaultQueueDebounce  = 1500
	defaultRouteTransport = "telegram"
	emergencyStopStateKey = "estop_enabled"
	evolutionPausedKey    = "evolution_paused"
)

// dbSidecarSuffixes are the files SQLite creates next to the main database.
// SQLite gives them the main file's mode.
var dbSidecarSuffixes = []string{"-wal", "-shm", "-journal"}

// ensurePrivateDBFiles creates the database file with mode 0600 before
// sql.Open (which would otherwise create it under the process umask) and
// best-effort tightens owned database files and sidecars to 0600 at startup. In-memory and URI paths are left alone.
func ensurePrivateDBFiles(dbPath string) error {
	if dbPath == "" || dbPath == ":memory:" || strings.HasPrefix(dbPath, "file:") || strings.Contains(dbPath, "?") {
		return nil
	}
	// Leave an existing database to SQLite. Opening it here just for mode
	// migration would impose additional access requirements on shared installs.
	if _, err := os.Lstat(dbPath); os.IsNotExist(err) {
		f, err := os.OpenFile(dbPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, privfs.FileMode)
		if err != nil && !os.IsExist(err) {
			return fmt.Errorf("failed to create database file: %w", err)
		}
		if err == nil {
			if err := f.Close(); err != nil {
				return fmt.Errorf("failed to create database file: %w", err)
			}
		}
	}

	tighten := func(path string) {
		if err := privfs.TightenFile(path); err != nil {
			log.Printf("[storage] warning: could not restrict database file mode: %v", err)
		}
	}
	tighten(dbPath)
	for _, suffix := range dbSidecarSuffixes {
		tighten(dbPath + suffix)
	}
	return nil
}

// New creates a new storage instance
func New(dbPath string) (*Store, error) {
	// Ensure directory exists. It is created owner-only: the database holds
	// transcripts, cron tasks and exec job events.
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create storage directory: %w", err)
	}
	if err := ensurePrivateDBFiles(dbPath); err != nil {
		return nil, err
	}

	dsn, singleConn, err := sqliteWriteDSN(dbPath)
	if err != nil {
		return nil, fmt.Errorf("invalid database options: %w", err)
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}
	// Keep concurrent readers available under WAL without letting bursts of
	// writes create an unbounded number of connections waiting on one writer.
	db.SetMaxOpenConns(8)
	if singleConn {
		db.SetMaxOpenConns(1)
	}

	// Test connection
	if err := db.Ping(); err != nil {
		db.Close() //nolint:errcheck
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	store := &Store{db: db}

	// Run migrations
	if err := store.migrate(); err != nil {
		db.Close() //nolint:errcheck
		return nil, fmt.Errorf("failed to migrate database: %w", err)
	}

	return store, nil
}

func sqliteWriteDSN(dbPath string) (dsn string, singleConn bool, err error) {
	if dbPath == "" {
		return dbPath, true, nil
	}
	path, options, _ := strings.Cut(dbPath, "?")
	q, err := url.ParseQuery(options)
	if err != nil {
		return "", false, err
	}
	singleConn = path == ":memory:" || path == "file::memory:" || q.Get("mode") == "memory"
	// Driver DSN options apply to every connection opened by database/sql.
	if !q.Has("_busy_timeout") && !q.Has("_timeout") {
		q.Set("_busy_timeout", "10000")
	}
	// Take the write lock before reading in a transaction. SQLite cannot
	// wait on a read-to-write upgrade after another writer commits.
	if !q.Has("_txlock") {
		q.Set("_txlock", "immediate")
	}
	if !singleConn && !q.Has("_journal_mode") && !q.Has("_journal") {
		q.Set("_journal_mode", "WAL")
		// Keep acknowledged durable writes across an OS crash under WAL.
		if !q.Has("_synchronous") && !q.Has("_sync") {
			q.Set("_synchronous", "FULL")
		}
	}
	return path + "?" + q.Encode(), singleConn, nil
}

// OpenReadOnly opens an existing SQLite database without creating directories,
// creating the database, or running migrations.
func OpenReadOnly(dbPath string) (*Store, error) {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" {
		return nil, fmt.Errorf("storage path is required")
	}
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("session storage %s is not readable: %w", dbPath, err)
	}
	db, err := sql.Open("sqlite3", sqliteReadOnlyDSN(dbPath))
	if err != nil {
		return nil, fmt.Errorf("failed to open read-only database: %w", err)
	}
	if err := db.Ping(); err != nil {
		db.Close() //nolint:errcheck
		return nil, fmt.Errorf("failed to ping read-only database: %w", err)
	}
	return &Store{db: db}, nil
}

func sqliteReadOnlyDSN(dbPath string) string {
	u := url.URL{Scheme: "file", Path: dbPath}
	q := u.Query()
	q.Set("mode", "ro")
	u.RawQuery = q.Encode()
	return u.String()
}

// Close closes the database connection
func (s *Store) Close() error {
	return s.db.Close()
}

// DB returns the underlying database connection
func (s *Store) DB() *sql.DB {
	return s.db
}

// migrate runs database migrations
func (s *Store) migrate() error {
	migrations := []string{
		`CREATE TABLE IF NOT EXISTS messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			chat_id INTEGER NOT NULL,
			message_id INTEGER NOT NULL,
			user_id INTEGER,
			username TEXT,
			content TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE INDEX IF NOT EXISTS idx_messages_chat_id ON messages(chat_id);`,
		`CREATE TABLE IF NOT EXISTS sessions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			chat_id INTEGER UNIQUE NOT NULL,
			state TEXT,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_chat_id ON sessions(chat_id);`,
		// Session messages table for full conversation history
		`CREATE TABLE IF NOT EXISTS session_messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id INTEGER NOT NULL,
			chat_id INTEGER NOT NULL,
			role TEXT NOT NULL,
			content TEXT NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (session_id) REFERENCES sessions(id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_session_messages_session ON session_messages(session_id);`,
		`CREATE INDEX IF NOT EXISTS idx_session_messages_chat ON session_messages(chat_id);`,
		// Session metadata
		`ALTER TABLE sessions ADD COLUMN message_count INTEGER DEFAULT 0;`,
		`ALTER TABLE sessions ADD COLUMN last_summary TEXT;`,
		`ALTER TABLE sessions ADD COLUMN compaction_count INTEGER DEFAULT 0;`,
		`ALTER TABLE sessions ADD COLUMN model_override TEXT DEFAULT '';`,
		`ALTER TABLE sessions ADD COLUMN group_mode TEXT DEFAULT '';`,
		`ALTER TABLE sessions ADD COLUMN active_agent TEXT DEFAULT 'default';`,
		// Token usage tracking
		`ALTER TABLE sessions ADD COLUMN input_tokens INTEGER DEFAULT 0;`,
		`ALTER TABLE sessions ADD COLUMN output_tokens INTEGER DEFAULT 0;`,
		`ALTER TABLE sessions ADD COLUMN total_tokens INTEGER DEFAULT 0;`,
		`ALTER TABLE sessions ADD COLUMN context_tokens INTEGER DEFAULT 0;`,
		`ALTER TABLE sessions ADD COLUMN usage_mode TEXT DEFAULT 'off';`,
		`ALTER TABLE sessions ADD COLUMN think_level TEXT DEFAULT '';`,
		`ALTER TABLE sessions ADD COLUMN verbose INTEGER DEFAULT 0;`,
		`ALTER TABLE sessions ADD COLUMN queue_mode TEXT DEFAULT 'interrupt';`,
		`ALTER TABLE sessions ADD COLUMN queue_debounce_ms INTEGER DEFAULT 1500;`,
		`ALTER TABLE sessions ADD COLUMN active_memory TEXT DEFAULT '';`,
		// Cron jobs table
		`CREATE TABLE IF NOT EXISTS cron_jobs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			expression TEXT NOT NULL,
			task TEXT NOT NULL,
			chat_id INTEGER NOT NULL,
			next_run DATETIME,
			enabled INTEGER DEFAULT 1,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE INDEX IF NOT EXISTS idx_cron_jobs_next_run ON cron_jobs(next_run);`,
		// Authorized users table
		`CREATE TABLE IF NOT EXISTS authorized_users (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER UNIQUE NOT NULL,
			username TEXT,
			authorized_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			paired_by TEXT
		);`,
		`CREATE INDEX IF NOT EXISTS idx_authorized_users_user_id ON authorized_users(user_id);`,
		// Global app state table for operator/runtime flags.
		`CREATE TABLE IF NOT EXISTS app_state (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL DEFAULT '',
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		// Outbox: a finished background result is committed here BEFORE any send is
		// attempted, so a failed send or a process restart cannot lose it.
		`CREATE TABLE IF NOT EXISTS outbox (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			chat_id INTEGER NOT NULL,
			text TEXT NOT NULL,
			origin TEXT NOT NULL DEFAULT '',
			state TEXT NOT NULL DEFAULT 'pending',
			attempts INTEGER NOT NULL DEFAULT 0,
			last_error TEXT NOT NULL DEFAULT '',
			sent_message_id INTEGER NOT NULL DEFAULT 0,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE INDEX IF NOT EXISTS idx_outbox_state ON outbox(state, id);`,
		// Sub-agent runs table
		`CREATE TABLE IF NOT EXISTS subagent_runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			run_id TEXT NOT NULL DEFAULT '',
			run_slug TEXT UNIQUE NOT NULL,
			session_key TEXT NOT NULL,
			child_session_key TEXT NOT NULL DEFAULT '',
			parent_session_key TEXT NOT NULL,
			agent_id TEXT NOT NULL,
			task TEXT NOT NULL,
			model TEXT DEFAULT '',
			thinking TEXT DEFAULT '',
			tool_allowlist TEXT DEFAULT '',
			workspace_root TEXT DEFAULT '',
			deliver_back INTEGER DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'pending',
			result TEXT DEFAULT '',
			error TEXT DEFAULT '',
			spawned_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			completed_at DATETIME
		);`,
		`CREATE INDEX IF NOT EXISTS idx_subagent_runs_parent ON subagent_runs(parent_session_key);`,
		`CREATE INDEX IF NOT EXISTS idx_subagent_runs_status ON subagent_runs(status);`,
		// ── v2 session tables ────────────────────────────────────────────────
		// sessions_v2: canonical session keyed by session_key string instead of chat_id integer.
		`CREATE TABLE IF NOT EXISTS sessions_v2 (
			session_key          TEXT PRIMARY KEY,
			agent_id             TEXT NOT NULL DEFAULT '',
			parent_session_key   TEXT DEFAULT '',
			state                TEXT DEFAULT '',
			model_override       TEXT DEFAULT '',
			think_level          TEXT DEFAULT '',
			active_agent         TEXT DEFAULT 'default',
			usage_mode           TEXT DEFAULT 'off',
			verbose              INTEGER DEFAULT 0,
			deliver              INTEGER DEFAULT 0,
			queue_depth          INTEGER DEFAULT 0,
			queue_mode           TEXT DEFAULT 'interrupt',
			queue_debounce_ms    INTEGER DEFAULT 1500,
			message_count        INTEGER DEFAULT 0,
			input_tokens         INTEGER DEFAULT 0,
			output_tokens        INTEGER DEFAULT 0,
			total_tokens         INTEGER DEFAULT 0,
			context_tokens       INTEGER DEFAULT 0,
			compaction_count     INTEGER DEFAULT 0,
			last_summary         TEXT DEFAULT '',
			promoted_from_chat_id INTEGER DEFAULT 0,
			created_at           DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at           DATETIME DEFAULT CURRENT_TIMESTAMP
		);`,
		`ALTER TABLE sessions_v2 ADD COLUMN state TEXT DEFAULT '';`,
		`ALTER TABLE sessions_v2 ADD COLUMN deliver INTEGER DEFAULT 0;`,
		`ALTER TABLE sessions_v2 ADD COLUMN queue_depth INTEGER DEFAULT 0;`,
		// session_messages_v2: full transcript history, keyed by session_key.
		`CREATE TABLE IF NOT EXISTS session_messages_v2 (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			session_key TEXT NOT NULL,
			role        TEXT NOT NULL,
			content     TEXT NOT NULL,
			run_id      TEXT DEFAULT '',
			created_at  DATETIME DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE INDEX IF NOT EXISTS idx_session_messages_v2_key ON session_messages_v2(session_key);`,
		// session_routes: maps canonical session_key → delivery channel details.
		`CREATE TABLE IF NOT EXISTS session_routes (
				session_key TEXT PRIMARY KEY,
				channel     TEXT NOT NULL,
				chat_id     INTEGER NOT NULL,
				thread_id   INTEGER NOT NULL DEFAULT 0,
				reply_to_message_id INTEGER NOT NULL DEFAULT 0,
				user_id     INTEGER NOT NULL DEFAULT 0,
				username    TEXT NOT NULL DEFAULT '',
				updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
			);`,
		`ALTER TABLE session_routes ADD COLUMN channel TEXT NOT NULL DEFAULT 'telegram';`,
		`ALTER TABLE session_routes ADD COLUMN chat_id INTEGER NOT NULL DEFAULT 0;`,
		`ALTER TABLE session_routes ADD COLUMN thread_id INTEGER NOT NULL DEFAULT 0;`,
		`ALTER TABLE session_routes ADD COLUMN reply_to_message_id INTEGER NOT NULL DEFAULT 0;`,
		`ALTER TABLE session_routes ADD COLUMN user_id INTEGER NOT NULL DEFAULT 0;`,
		`ALTER TABLE session_routes ADD COLUMN username TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE session_routes ADD COLUMN updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP;`,
		// Cron job type: "llm" (default, goes through AI agent) or "exec" (direct shell execution)
		`ALTER TABLE cron_jobs ADD COLUMN type TEXT NOT NULL DEFAULT 'llm';`,
		// Cron job timeout in seconds (0 = use default)
		`ALTER TABLE cron_jobs ADD COLUMN timeout_seconds INTEGER NOT NULL DEFAULT 0;`,
		// Skill utility scores table — tracks per-skill success/failure counters.
		`CREATE TABLE IF NOT EXISTS skill_scores (
			name       TEXT PRIMARY KEY,
			score      INTEGER NOT NULL DEFAULT 0,
			uses       INTEGER NOT NULL DEFAULT 0,
			successes  INTEGER NOT NULL DEFAULT 0,
			failures   INTEGER NOT NULL DEFAULT 0,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
	}

	for _, migration := range migrations {
		if _, err := s.db.Exec(migration); err != nil {
			// Ignore "duplicate column" errors from ALTER TABLE on re-runs
			if strings.Contains(err.Error(), "duplicate column") {
				continue
			}
			return fmt.Errorf("migration failed: %w", err)
		}
	}

	if err := s.migrateCanonicalSchema(); err != nil {
		return err
	}
	if err := s.migrateTessera(); err != nil {
		return err
	}

	return nil
}

// migrateCanonicalSchema creates and backfills the Phase-B canonical schema.
// Legacy tables remain in place for backward compatibility.
func (s *Store) migrateCanonicalSchema() error {
	migrations := []string{
		`CREATE TABLE IF NOT EXISTS sessions_v2 (
			session_key TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL DEFAULT 'default',
			parent_session_key TEXT NOT NULL DEFAULT '',
			state TEXT NOT NULL DEFAULT '',
			model_override TEXT NOT NULL DEFAULT '',
			think_level TEXT NOT NULL DEFAULT '',
			usage_mode TEXT NOT NULL DEFAULT 'off',
			verbose INTEGER NOT NULL DEFAULT 0,
			deliver INTEGER NOT NULL DEFAULT 0,
			queue_depth INTEGER NOT NULL DEFAULT 0,
			queue_mode TEXT NOT NULL DEFAULT 'interrupt',
			queue_debounce_ms INTEGER NOT NULL DEFAULT 1500,
			input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens INTEGER NOT NULL DEFAULT 0,
			total_tokens INTEGER NOT NULL DEFAULT 0,
			context_tokens INTEGER NOT NULL DEFAULT 0,
			message_count INTEGER NOT NULL DEFAULT 0,
			compaction_count INTEGER NOT NULL DEFAULT 0,
			last_summary TEXT NOT NULL DEFAULT '',
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		`ALTER TABLE sessions_v2 ADD COLUMN state TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE sessions_v2 ADD COLUMN deliver INTEGER NOT NULL DEFAULT 0;`,
		`ALTER TABLE sessions_v2 ADD COLUMN queue_depth INTEGER NOT NULL DEFAULT 0;`,
		`ALTER TABLE sessions_v2 ADD COLUMN active_agent TEXT NOT NULL DEFAULT 'default';`,
		`ALTER TABLE sessions_v2 ADD COLUMN promoted_from_chat_id INTEGER NOT NULL DEFAULT 0;`,
		`ALTER TABLE sessions_v2 ADD COLUMN created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP;`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_v2_agent_id ON sessions_v2(agent_id);`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_v2_parent ON sessions_v2(parent_session_key);`,
		`CREATE TABLE IF NOT EXISTS session_routes (
			session_key TEXT PRIMARY KEY,
			channel TEXT NOT NULL,
			chat_id INTEGER NOT NULL,
			thread_id INTEGER NOT NULL DEFAULT 0,
			reply_to_message_id INTEGER NOT NULL DEFAULT 0,
			user_id INTEGER NOT NULL DEFAULT 0,
			username TEXT NOT NULL DEFAULT '',
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE INDEX IF NOT EXISTS idx_session_routes_chat_id ON session_routes(chat_id);`,
		`CREATE TABLE IF NOT EXISTS session_messages_v2 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_key TEXT NOT NULL,
			role TEXT NOT NULL,
			content TEXT NOT NULL,
			run_id TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE INDEX IF NOT EXISTS idx_session_messages_v2_session ON session_messages_v2(session_key);`,
		`CREATE INDEX IF NOT EXISTS idx_session_messages_v2_created ON session_messages_v2(created_at);`,
		`CREATE TABLE IF NOT EXISTS run_queue_state (
			session_key TEXT PRIMARY KEY,
			depth INTEGER NOT NULL DEFAULT 0,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE TABLE IF NOT EXISTS jobs (
			job_id TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			worker TEXT NOT NULL DEFAULT '',
			session_key TEXT NOT NULL DEFAULT '',
			delivery_session_key TEXT NOT NULL DEFAULT '',
			retry_of_job_id TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'pending',
			cancel_requested INTEGER NOT NULL DEFAULT 0,
			attempt INTEGER NOT NULL DEFAULT 1,
			max_attempts INTEGER NOT NULL DEFAULT 1,
			timeout_seconds INTEGER NOT NULL DEFAULT 0,
			summary TEXT NOT NULL DEFAULT '',
			error TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			started_at DATETIME,
			completed_at DATETIME,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_status ON jobs(status);`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_delivery_session_key ON jobs(delivery_session_key);`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_retry_of_job_id ON jobs(retry_of_job_id);`,
		`CREATE TABLE IF NOT EXISTS job_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			job_id TEXT NOT NULL,
			event_type TEXT NOT NULL,
			message TEXT NOT NULL DEFAULT '',
			payload TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE INDEX IF NOT EXISTS idx_job_events_job_id ON job_events(job_id, created_at);`,
		`CREATE TABLE IF NOT EXISTS evidence_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_key TEXT NOT NULL DEFAULT '',
			job_id TEXT NOT NULL DEFAULT '',
			event_type TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL DEFAULT '',
			payload TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE INDEX IF NOT EXISTS idx_evidence_events_session ON evidence_events(session_key, created_at);`,
		`CREATE INDEX IF NOT EXISTS idx_evidence_events_job ON evidence_events(job_id, created_at);`,
		`CREATE TABLE IF NOT EXISTS job_artifacts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			job_id TEXT NOT NULL,
			name TEXT NOT NULL,
			artifact_type TEXT NOT NULL,
			mime_type TEXT NOT NULL DEFAULT '',
			content TEXT NOT NULL DEFAULT '',
			uri TEXT NOT NULL DEFAULT '',
			metadata TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE INDEX IF NOT EXISTS idx_job_artifacts_job_id ON job_artifacts(job_id, created_at);`,
		`ALTER TABLE subagent_runs ADD COLUMN run_id TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE subagent_runs ADD COLUMN child_session_key TEXT NOT NULL DEFAULT '';`,
		`CREATE INDEX IF NOT EXISTS idx_subagent_runs_run_id ON subagent_runs(run_id);`,
		`CREATE INDEX IF NOT EXISTS idx_subagent_runs_child ON subagent_runs(child_session_key);`,
		// context_nodes: D0/D1/D2 summary tree for compacted transcript history.
		`CREATE TABLE IF NOT EXISTS context_nodes (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			session_key TEXT NOT NULL,
			density     INTEGER NOT NULL DEFAULT 0,
			summary     TEXT NOT NULL DEFAULT '',
			span_start  INTEGER NOT NULL,
			span_end    INTEGER NOT NULL,
			parent_id   INTEGER NOT NULL DEFAULT 0,
			token_count INTEGER NOT NULL DEFAULT 0,
			created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE INDEX IF NOT EXISTS idx_context_nodes_session ON context_nodes(session_key, density);`,
		`CREATE INDEX IF NOT EXISTS idx_context_nodes_parent ON context_nodes(parent_id);`,
		// Session fork tracking: forked_from points to the source session key.
		`ALTER TABLE sessions_v2 ADD COLUMN forked_from TEXT NOT NULL DEFAULT '';`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_v2_forked_from ON sessions_v2(forked_from);`,
		// Job observability: role name, model tier, tool call count.
		`ALTER TABLE jobs ADD COLUMN role_name TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE jobs ADD COLUMN model_tier TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE jobs ADD COLUMN tool_call_count INTEGER NOT NULL DEFAULT 0;`,
	}

	for _, migration := range migrations {
		if _, err := s.db.Exec(migration); err != nil {
			if strings.Contains(err.Error(), "duplicate column") {
				continue
			}
			return fmt.Errorf("canonical schema migration failed: %w", err)
		}
	}

	if _, err := s.db.Exec(`
		UPDATE subagent_runs
		SET run_id = run_slug
		WHERE run_id = ''
	`); err != nil {
		return fmt.Errorf("canonical schema migration failed: %w", err)
	}
	if _, err := s.db.Exec(`
		UPDATE subagent_runs
		SET child_session_key = session_key
		WHERE child_session_key = ''
	`); err != nil {
		return fmt.Errorf("canonical schema migration failed: %w", err)
	}

	// Migrate queue_mode default: collect → interrupt.
	// Sessions created before the default change have 'collect' stored explicitly.
	s.db.Exec(`UPDATE sessions SET queue_mode = 'interrupt' WHERE queue_mode = 'collect'`)
	s.db.Exec(`UPDATE sessions_v2 SET queue_mode = 'interrupt' WHERE queue_mode = 'collect'`)

	// Evolution tables.
	for _, stmt := range append(append(evolutionMigrations(), toolInvocationMigrations()...), patternMigrations()...) {
		if _, err := s.db.Exec(stmt); err != nil {
			if strings.Contains(err.Error(), "duplicate column") || strings.Contains(err.Error(), "already exists") {
				continue
			}
			return fmt.Errorf("evolution schema migration failed: %w", err)
		}
	}

	// Job budget columns.
	for _, stmt := range []string{
		`ALTER TABLE jobs ADD COLUMN max_tool_calls INTEGER NOT NULL DEFAULT 0;`,
		`ALTER TABLE jobs ADD COLUMN limit_reason TEXT NOT NULL DEFAULT '';`,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			if strings.Contains(err.Error(), "duplicate column") {
				continue
			}
			return fmt.Errorf("job budget migration failed: %w", err)
		}
	}

	if err := s.backfillCanonicalSessionData(); err != nil {
		return err
	}

	return nil
}

func (s *Store) backfillCanonicalSessionData() error {
	if _, err := s.db.Exec(`
		INSERT OR REPLACE INTO sessions_v2 (
			session_key,
			agent_id,
			parent_session_key,
			state,
			model_override,
			think_level,
			usage_mode,
			verbose,
			deliver,
			queue_depth,
			queue_mode,
			queue_debounce_ms,
			input_tokens,
			output_tokens,
			total_tokens,
			context_tokens,
			message_count,
			compaction_count,
			last_summary,
			updated_at
		)
		SELECT
			'agent:' || COALESCE(NULLIF(TRIM(active_agent), ''), 'default') || ':telegram:group:' || CAST(chat_id AS TEXT),
			COALESCE(NULLIF(TRIM(active_agent), ''), 'default'),
			'',
			COALESCE(state, ''),
			COALESCE(model_override, ''),
			COALESCE(think_level, ''),
			COALESCE(NULLIF(usage_mode, ''), 'off'),
			COALESCE(verbose, 0),
			0,
			0,
			COALESCE(NULLIF(queue_mode, ''), 'interrupt'),
			COALESCE(NULLIF(queue_debounce_ms, 0), 1500),
			COALESCE(input_tokens, 0),
			COALESCE(output_tokens, 0),
			COALESCE(total_tokens, 0),
			COALESCE(context_tokens, 0),
			COALESCE(message_count, 0),
			COALESCE(compaction_count, 0),
			COALESCE(last_summary, ''),
			COALESCE(updated_at, CURRENT_TIMESTAMP)
		FROM sessions
	`); err != nil {
		return fmt.Errorf("canonical session backfill failed: %w", err)
	}

	if _, err := s.db.Exec(`
		INSERT INTO session_messages_v2 (session_key, role, content, created_at)
		SELECT
			'agent:' || COALESCE(NULLIF(TRIM(COALESCE(s.active_agent, '')), ''), 'default') || ':telegram:group:' || CAST(sm.chat_id AS TEXT),
			sm.role,
			sm.content,
			COALESCE(sm.created_at, CURRENT_TIMESTAMP)
		FROM session_messages sm
		LEFT JOIN sessions s ON s.chat_id = sm.chat_id
		WHERE NOT EXISTS (
			SELECT 1
			FROM session_messages_v2 v2
			WHERE v2.session_key = ('agent:' || COALESCE(NULLIF(TRIM(COALESCE(s.active_agent, '')), ''), 'default') || ':telegram:group:' || CAST(sm.chat_id AS TEXT))
			  AND v2.role = sm.role
			  AND v2.content = sm.content
			  AND v2.created_at = COALESCE(sm.created_at, CURRENT_TIMESTAMP)
		)
	`); err != nil {
		return fmt.Errorf("canonical message backfill failed: %w", err)
	}

	if _, err := s.db.Exec(`
		INSERT OR REPLACE INTO run_queue_state (session_key, depth, updated_at)
		SELECT session_key, queue_depth, updated_at
		FROM sessions_v2
		WHERE queue_depth > 0
	`); err != nil {
		return fmt.Errorf("canonical queue-state backfill failed: %w", err)
	}

	return nil
}

func normalizeAgentID(agentID string) string {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return defaultAgentID
	}
	return agentID
}

func normalizeUsageMode(mode string) string {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		return defaultUsageMode
	}
	return mode
}

func normalizeQueueMode(mode string) string {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		return defaultQueueMode
	}
	return mode
}

func canonicalTelegramSessionKey(chatID int64, agentID string) string {
	return fmt.Sprintf("agent:%s:telegram:group:%d", normalizeAgentID(agentID), chatID)
}

func (s *Store) ensureSessionV2(sessionKey, agentID, parentSessionKey string) error {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" {
		return nil
	}
	agentID = normalizeAgentID(agentID)
	_, err := s.db.Exec(`
		INSERT INTO sessions_v2 (
			session_key, agent_id, parent_session_key, usage_mode, queue_mode, queue_debounce_ms
		) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_key) DO UPDATE SET
			agent_id = excluded.agent_id,
			parent_session_key = excluded.parent_session_key,
			updated_at = CURRENT_TIMESTAMP
	`, sessionKey, agentID, parentSessionKey, defaultUsageMode, defaultQueueMode, defaultQueueDebounce)
	return err
}

func (s *Store) syncSessionV2ByChatID(chatID int64) (string, error) {
	var (
		state         sql.NullString
		modelOverride sql.NullString
		thinkLevel    sql.NullString
		usageMode     sql.NullString
		activeAgent   sql.NullString
		queueMode     sql.NullString
		lastSummary   sql.NullString
		verboseInt    int
		queueDebounce int
		inputTokens   int
		outputTokens  int
		totalTokens   int
		contextTokens int
		messageCount  int
		compactionCnt int
	)

	err := s.db.QueryRow(`
		SELECT
			state,
			model_override,
			think_level,
			usage_mode,
			active_agent,
			queue_mode,
			last_summary,
			COALESCE(verbose, 0),
			COALESCE(queue_debounce_ms, 0),
			COALESCE(input_tokens, 0),
			COALESCE(output_tokens, 0),
			COALESCE(total_tokens, 0),
			COALESCE(context_tokens, 0),
			COALESCE(message_count, 0),
			COALESCE(compaction_count, 0)
		FROM sessions
		WHERE chat_id = ?
	`, chatID).Scan(
		&state,
		&modelOverride,
		&thinkLevel,
		&usageMode,
		&activeAgent,
		&queueMode,
		&lastSummary,
		&verboseInt,
		&queueDebounce,
		&inputTokens,
		&outputTokens,
		&totalTokens,
		&contextTokens,
		&messageCount,
		&compactionCnt,
	)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}

	agentID := normalizeAgentID(activeAgent.String)
	sessionKey := canonicalTelegramSessionKey(chatID, agentID)
	pattern := fmt.Sprintf("agent:*:telegram:group:%d", chatID)
	if _, err := s.db.Exec(`
		DELETE FROM sessions_v2
		WHERE session_key GLOB ? AND session_key <> ?
	`, pattern, sessionKey); err != nil {
		return "", err
	}

	queueDepth := 0
	switch err := s.db.QueryRow("SELECT depth FROM run_queue_state WHERE session_key = ?", sessionKey).Scan(&queueDepth); err {
	case nil:
	case sql.ErrNoRows:
	default:
		return "", err
	}

	queueDebounceValue := queueDebounce
	if queueDebounceValue <= 0 {
		queueDebounceValue = defaultQueueDebounce
	}

	_, err = s.db.Exec(`
		INSERT INTO sessions_v2 (
			session_key,
			agent_id,
			parent_session_key,
			state,
			model_override,
			think_level,
			usage_mode,
			verbose,
			deliver,
			queue_depth,
			queue_mode,
			queue_debounce_ms,
			input_tokens,
			output_tokens,
			total_tokens,
			context_tokens,
			message_count,
			compaction_count,
			last_summary
		) VALUES (?, ?, '', ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_key) DO UPDATE SET
			agent_id = excluded.agent_id,
			state = excluded.state,
			model_override = excluded.model_override,
			think_level = excluded.think_level,
			usage_mode = excluded.usage_mode,
			verbose = excluded.verbose,
			queue_depth = excluded.queue_depth,
			queue_mode = excluded.queue_mode,
			queue_debounce_ms = excluded.queue_debounce_ms,
			input_tokens = excluded.input_tokens,
			output_tokens = excluded.output_tokens,
			total_tokens = excluded.total_tokens,
			context_tokens = excluded.context_tokens,
			message_count = excluded.message_count,
			compaction_count = excluded.compaction_count,
			last_summary = excluded.last_summary,
			updated_at = CURRENT_TIMESTAMP
	`, sessionKey, agentID, state.String, modelOverride.String, thinkLevel.String, normalizeUsageMode(usageMode.String), verboseInt,
		queueDepth, normalizeQueueMode(queueMode.String), queueDebounceValue, inputTokens, outputTokens, totalTokens, contextTokens,
		messageCount, compactionCnt, lastSummary.String)
	if err != nil {
		return "", err
	}
	return sessionKey, nil
}

// SaveMessage stores a message
func (s *Store) SaveMessage(chatID, messageID, userID int64, username, content string) error {
	_, err := s.db.Exec(
		"INSERT INTO messages (chat_id, message_id, user_id, username, content) VALUES (?, ?, ?, ?, ?)",
		chatID, messageID, userID, username, content,
	)
	return err
}

// GetSession retrieves session state for a chat
func (s *Store) GetSession(chatID int64) (string, error) {
	var state string
	err := s.db.QueryRow("SELECT state FROM sessions WHERE chat_id = ?", chatID).Scan(&state)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return state, err
}

// SaveSession stores session state for a chat
func (s *Store) SaveSession(chatID int64, state string) error {
	_, err := s.db.Exec(
		"INSERT INTO sessions (chat_id, state, queue_mode) VALUES (?, ?, ?) ON CONFLICT(chat_id) DO UPDATE SET state = excluded.state, updated_at = CURRENT_TIMESTAMP",
		chatID, state, defaultQueueMode,
	)
	if err != nil {
		return err
	}
	_, err = s.syncSessionV2ByChatID(chatID)
	return err
}

// SessionMessage represents a message in a session
type SessionMessage struct {
	ID        int64
	SessionID int64
	ChatID    int64
	Role      string
	Content   string
	CreatedAt string
}

// SaveSessionMessage stores a message in the session history
func (s *Store) SaveSessionMessage(chatID int64, role, content string) error {
	// Get or create session
	var sessionID int64
	err := s.db.QueryRow("SELECT id FROM sessions WHERE chat_id = ?", chatID).Scan(&sessionID)
	if err == sql.ErrNoRows {
		result, err := s.db.Exec("INSERT INTO sessions (chat_id, state, queue_mode) VALUES (?, '', ?)", chatID, defaultQueueMode)
		if err != nil {
			return err
		}
		sessionID, _ = result.LastInsertId()
	} else if err != nil {
		return err
	}

	_, err = s.db.Exec(
		"INSERT INTO session_messages (session_id, chat_id, role, content) VALUES (?, ?, ?, ?)",
		sessionID, chatID, role, content,
	)
	if err != nil {
		return err
	}

	// Update message count
	_, err = s.db.Exec(
		"UPDATE sessions SET message_count = message_count + 1 WHERE id = ?",
		sessionID,
	)
	if err != nil {
		return err
	}

	sessionKey, err := s.syncSessionV2ByChatID(chatID)
	if err != nil {
		return err
	}
	if sessionKey != "" {
		if _, err := s.db.Exec(
			"INSERT INTO session_messages_v2 (session_key, role, content) VALUES (?, ?, ?)",
			sessionKey, role, content,
		); err != nil {
			return err
		}
	}

	return nil
}

// GetSessionMessages retrieves messages for a chat session
func (s *Store) GetSessionMessages(chatID int64, limit int) ([]SessionMessage, error) {
	if limit <= 0 {
		limit = 50
	}

	rows, err := s.db.Query(`
		SELECT id, session_id, chat_id, role, content, created_at 
		FROM session_messages 
		WHERE chat_id = ? 
		ORDER BY created_at DESC 
		LIMIT ?
	`, chatID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []SessionMessage
	for rows.Next() {
		var msg SessionMessage
		if err := rows.Scan(&msg.ID, &msg.SessionID, &msg.ChatID, &msg.Role, &msg.Content, &msg.CreatedAt); err != nil {
			return nil, err
		}
		messages = append(messages, msg)
	}

	// Reverse to get chronological order
	for i, j := 0, len(messages)-1; i < j; i, j = i+1, j-1 {
		messages[i], messages[j] = messages[j], messages[i]
	}

	return messages, nil
}

// ListSessions returns all active sessions with metadata
func (s *Store) ListSessions(limit int) ([]map[string]interface{}, error) {
	if limit <= 0 {
		limit = 20
	}

	rows, err := s.db.Query(`
		SELECT id, chat_id, message_count, updated_at 
		FROM sessions 
		ORDER BY updated_at DESC 
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var sessions []map[string]interface{}
	for rows.Next() {
		var id, chatID int64
		var messageCount int
		var updatedAt string
		if err := rows.Scan(&id, &chatID, &messageCount, &updatedAt); err != nil {
			continue
		}
		sessions = append(sessions, map[string]interface{}{
			"id":            id,
			"chat_id":       chatID,
			"message_count": messageCount,
			"updated_at":    updatedAt,
		})
	}

	return sessions, nil
}

// SaveSessionSummary stores a compaction summary
func (s *Store) SaveSessionSummary(chatID int64, summary string) error {
	_, err := s.db.Exec(`
		UPDATE sessions 
		SET last_summary = ?, compaction_count = compaction_count + 1 
		WHERE chat_id = ?
	`, summary, chatID)
	if err != nil {
		return err
	}
	_, err = s.syncSessionV2ByChatID(chatID)
	return err
}

// CronJob represents a scheduled task
type CronJob struct {
	ID             int64
	Expression     string
	Task           string
	ChatID         int64
	NextRun        string
	Enabled        bool
	CreatedAt      string
	Type           string // "llm" (AI agent) or "exec" (direct shell)
	TimeoutSeconds int    // 0 = use default
}

// SaveCronJob creates or updates a cron job
func (s *Store) SaveCronJob(expression, task string, chatID int64) (int64, error) {
	return s.SaveCronJobFull(expression, task, chatID, "llm", 0)
}

// SaveCronJobFull creates a cron job with all parameters
func (s *Store) SaveCronJobFull(expression, task string, chatID int64, jobType string, timeoutSeconds int) (int64, error) {
	if jobType == "" {
		jobType = "llm"
	}
	result, err := s.db.Exec(
		"INSERT INTO cron_jobs (expression, task, chat_id, type, timeout_seconds) VALUES (?, ?, ?, ?, ?)",
		expression, task, chatID, jobType, timeoutSeconds,
	)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

// GetCronJobs returns all enabled cron jobs
func (s *Store) GetCronJobs() ([]CronJob, error) {
	rows, err := s.db.Query(`
		SELECT id, expression, task, chat_id, next_run, enabled, created_at,
		       COALESCE(type, 'llm'), COALESCE(timeout_seconds, 0)
		FROM cron_jobs 
		WHERE enabled = 1
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []CronJob
	for rows.Next() {
		var job CronJob
		var nextRun sql.NullString
		if err := rows.Scan(&job.ID, &job.Expression, &job.Task, &job.ChatID, &nextRun, &job.Enabled, &job.CreatedAt, &job.Type, &job.TimeoutSeconds); err != nil {
			continue
		}
		if nextRun.Valid {
			job.NextRun = nextRun.String
		}
		jobs = append(jobs, job)
	}

	return jobs, nil
}

// GetAllCronJobs returns all cron jobs regardless of enabled state.
func (s *Store) GetAllCronJobs() ([]CronJob, error) {
	rows, err := s.db.Query(`
		SELECT id, expression, task, chat_id, next_run, enabled, created_at,
		       COALESCE(type, 'llm'), COALESCE(timeout_seconds, 0)
		FROM cron_jobs
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []CronJob
	for rows.Next() {
		var job CronJob
		var nextRun sql.NullString
		if err := rows.Scan(&job.ID, &job.Expression, &job.Task, &job.ChatID, &nextRun, &job.Enabled, &job.CreatedAt, &job.Type, &job.TimeoutSeconds); err != nil {
			continue
		}
		if nextRun.Valid {
			job.NextRun = nextRun.String
		}
		jobs = append(jobs, job)
	}

	return jobs, nil
}

// DeleteCronJob removes a cron job
func (s *Store) DeleteCronJob(id int64) error {
	_, err := s.db.Exec("DELETE FROM cron_jobs WHERE id = ?", id)
	return err
}

// ToggleCronJob enables or disables a cron job. Disabling clears next_run so
// paused or expired rows do not retain a stale scheduled timestamp.
func (s *Store) ToggleCronJob(id int64, enabled bool) error {
	if !enabled {
		_, err := s.db.Exec("UPDATE cron_jobs SET enabled = 0, next_run = NULL WHERE id = ?", id)
		return err
	}
	_, err := s.db.Exec("UPDATE cron_jobs SET enabled = 1 WHERE id = ?", id)
	return err
}

// UpdateCronJobNextRun updates the persisted next_run timestamp for a cron job.
// An empty string clears next_run to NULL.
func (s *Store) UpdateCronJobNextRun(id int64, nextRun string) error {
	if strings.TrimSpace(nextRun) == "" {
		_, err := s.db.Exec("UPDATE cron_jobs SET next_run = NULL WHERE id = ?", id)
		return err
	}
	_, err := s.db.Exec("UPDATE cron_jobs SET next_run = ? WHERE id = ?", nextRun, id)
	return err
}

// GetModelOverride retrieves the model override for a chat session
func (s *Store) GetModelOverride(chatID int64) (string, error) {
	var modelOverride string
	err := s.db.QueryRow("SELECT model_override FROM sessions WHERE chat_id = ?", chatID).Scan(&modelOverride)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return modelOverride, err
}

// SetModelOverride sets the model override for a chat session
func (s *Store) SetModelOverride(chatID int64, model string) error {
	// Ensure session exists first
	var sessionID int64
	err := s.db.QueryRow("SELECT id FROM sessions WHERE chat_id = ?", chatID).Scan(&sessionID)
	if err == sql.ErrNoRows {
		// Create session if it doesn't exist
		_, err := s.db.Exec("INSERT INTO sessions (chat_id, state, model_override, queue_mode) VALUES (?, '', ?, ?)", chatID, model, defaultQueueMode)
		if err != nil {
			return err
		}
		_, err = s.syncSessionV2ByChatID(chatID)
		return err
	} else if err != nil {
		return err
	}

	// Update existing session
	_, err = s.db.Exec("UPDATE sessions SET model_override = ? WHERE chat_id = ?", model, chatID)
	if err != nil {
		return err
	}
	_, err = s.syncSessionV2ByChatID(chatID)
	return err
}

// AuthorizedUser represents an authorized user
type AuthorizedUser struct {
	ID           int64
	UserID       int64
	Username     string
	AuthorizedAt string
	PairedBy     string
}

// IsUserAuthorized checks if a user is authorized
func (s *Store) IsUserAuthorized(userID int64) bool {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM authorized_users WHERE user_id = ?", userID).Scan(&count)
	if err != nil {
		return false
	}
	return count > 0
}

// AuthorizeUser adds a user to the authorized users list
func (s *Store) AuthorizeUser(userID int64, username, method string) error {
	_, err := s.db.Exec(
		"INSERT INTO authorized_users (user_id, username, paired_by) VALUES (?, ?, ?) ON CONFLICT(user_id) DO UPDATE SET username = excluded.username, paired_by = excluded.paired_by, authorized_at = CURRENT_TIMESTAMP",
		userID, username, method,
	)
	return err
}

// DeauthorizeUser removes a user from the authorized users list
func (s *Store) DeauthorizeUser(userID int64) error {
	_, err := s.db.Exec("DELETE FROM authorized_users WHERE user_id = ?", userID)
	return err
}

// ListAuthorizedUsers returns all authorized users
func (s *Store) ListAuthorizedUsers() ([]AuthorizedUser, error) {
	rows, err := s.db.Query(`
		SELECT id, user_id, username, authorized_at, paired_by
		FROM authorized_users
		ORDER BY authorized_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []AuthorizedUser
	for rows.Next() {
		var user AuthorizedUser
		var username, pairedBy sql.NullString
		if err := rows.Scan(&user.ID, &user.UserID, &username, &user.AuthorizedAt, &pairedBy); err != nil {
			continue
		}
		if username.Valid {
			user.Username = username.String
		}
		if pairedBy.Valid {
			user.PairedBy = pairedBy.String
		}
		users = append(users, user)
	}

	return users, nil
}

// GetGroupMode retrieves the activation mode for a group
func (s *Store) GetGroupMode(chatID int64) (string, error) {
	var groupMode string
	err := s.db.QueryRow("SELECT group_mode FROM sessions WHERE chat_id = ?", chatID).Scan(&groupMode)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return groupMode, err
}

// SetGroupMode sets the activation mode for a group
func (s *Store) SetGroupMode(chatID int64, mode string) error {
	// Ensure session exists first
	var sessionID int64
	err := s.db.QueryRow("SELECT id FROM sessions WHERE chat_id = ?", chatID).Scan(&sessionID)
	if err == sql.ErrNoRows {
		// Create session if it doesn't exist
		_, err := s.db.Exec("INSERT INTO sessions (chat_id, state, group_mode, queue_mode) VALUES (?, '', ?, ?)", chatID, mode, defaultQueueMode)
		if err != nil {
			return err
		}
		_, err = s.syncSessionV2ByChatID(chatID)
		return err
	} else if err != nil {
		return err
	}

	// Update existing session
	_, err = s.db.Exec("UPDATE sessions SET group_mode = ? WHERE chat_id = ?", mode, chatID)
	if err != nil {
		return err
	}
	_, err = s.syncSessionV2ByChatID(chatID)
	return err
}

// GetActiveAgent retrieves the active agent name for a chat session
func (s *Store) GetActiveAgent(chatID int64) (string, error) {
	var activeAgent string
	err := s.db.QueryRow("SELECT active_agent FROM sessions WHERE chat_id = ?", chatID).Scan(&activeAgent)
	if err == sql.ErrNoRows {
		return "default", nil // Return default if no session exists
	}
	if err != nil {
		return "", err
	}
	if activeAgent == "" {
		return "default", nil
	}
	return activeAgent, nil
}

// TokenUsage holds token usage data for a session
type TokenUsage struct {
	InputTokens     int
	OutputTokens    int
	TotalTokens     int
	ContextTokens   int
	CompactionCount int
	MessageCount    int
	UpdatedAt       string
}

// UpdateTokenUsage adds token usage from an AI response to the session
func (s *Store) UpdateTokenUsage(chatID int64, promptTokens, completionTokens, totalTokens int) error {
	_, err := s.db.Exec(`
		INSERT INTO sessions (chat_id, state, input_tokens, output_tokens, total_tokens, queue_mode)
		VALUES (?, '', ?, ?, ?, ?)
		ON CONFLICT(chat_id) DO UPDATE SET
			input_tokens = input_tokens + excluded.input_tokens,
			output_tokens = output_tokens + excluded.output_tokens,
			total_tokens = excluded.total_tokens,
			updated_at = CURRENT_TIMESTAMP
	`, chatID, promptTokens, completionTokens, totalTokens, defaultQueueMode)
	if err != nil {
		return err
	}
	_, err = s.syncSessionV2ByChatID(chatID)
	return err
}

// SetContextTokens sets the context window limit for a session
func (s *Store) SetContextTokens(chatID int64, contextTokens int) error {
	_, err := s.db.Exec(`
		UPDATE sessions SET context_tokens = ? WHERE chat_id = ?
	`, contextTokens, chatID)
	if err != nil {
		return err
	}
	_, err = s.syncSessionV2ByChatID(chatID)
	return err
}

// GetTokenUsage retrieves token usage for a session
func (s *Store) GetTokenUsage(chatID int64) (*TokenUsage, error) {
	var u TokenUsage
	var updatedAt sql.NullString
	err := s.db.QueryRow(`
		SELECT input_tokens, output_tokens, total_tokens, context_tokens, compaction_count, message_count, updated_at
		FROM sessions WHERE chat_id = ?
	`, chatID).Scan(&u.InputTokens, &u.OutputTokens, &u.TotalTokens, &u.ContextTokens, &u.CompactionCount, &u.MessageCount, &updatedAt)
	if err == sql.ErrNoRows {
		return &TokenUsage{}, nil
	}
	if err != nil {
		return nil, err
	}
	if updatedAt.Valid {
		u.UpdatedAt = updatedAt.String
	}
	return &u, nil
}

// ResetSession clears session state and token counters for a new session
func (s *Store) ResetSession(chatID int64) error {
	_, err := s.db.Exec(`
		UPDATE sessions SET state = '', input_tokens = 0, output_tokens = 0, total_tokens = 0,
		message_count = 0, compaction_count = 0, last_summary = '', updated_at = CURRENT_TIMESTAMP
		WHERE chat_id = ?
	`, chatID)
	if err != nil {
		return err
	}

	// Clear session messages from both v1 and v2 tables.
	// Use both dm: and group: keys to cover all session key formats.
	if _, err := s.db.Exec(`DELETE FROM session_messages WHERE chat_id = ?`, chatID); err != nil {
		return err
	}
	dmKey := fmt.Sprintf("dm:%d", chatID)
	groupKey := fmt.Sprintf("group:%d", chatID)
	if _, err := s.db.Exec(`DELETE FROM session_messages_v2 WHERE session_key IN (?, ?)`, dmKey, groupKey); err != nil {
		return err
	}
	// Also try the v2 session key from sessions_v2 table.
	if sessionKey, err := s.syncSessionV2ByChatID(chatID); err == nil && sessionKey != "" && sessionKey != dmKey && sessionKey != groupKey {
		if _, err := s.db.Exec(`DELETE FROM session_messages_v2 WHERE session_key = ?`, sessionKey); err != nil {
			return err
		}
	}
	return nil
}

// IsEmergencyStopEnabled reports whether dangerous tool families are disabled.
// Missing state defaults to false so the bot starts in the trusted default mode.
func (s *Store) IsEmergencyStopEnabled() (bool, error) {
	enabled, _, err := s.EmergencyStopState()
	return enabled, err
}

// EmergencyStopState also returns a revision that changes on each estop write.
func (s *Store) EmergencyStopState() (bool, string, error) {
	return flagState(s.db, emergencyStopStateKey)
}

func (s *Store) IsEvolutionPaused() (bool, error) {
	paused, _, err := flagState(s.db, evolutionPausedKey)
	return paused, err
}

func (s *Store) SetEvolutionPaused(paused bool) error {
	return s.setFlag(evolutionPausedKey, paused)
}

func flagState(db interface{ QueryRow(string, ...any) *sql.Row }, key string) (bool, string, error) {
	var raw, revision string
	err := db.QueryRow(`SELECT value, updated_at FROM app_state WHERE key = ?`, key).Scan(&raw, &revision)
	if err == sql.ErrNoRows {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}

	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "0", "false", "off":
		return false, revision, nil
	case "1", "true", "on":
		return true, revision, nil
	default:
		return false, "", fmt.Errorf("invalid %s state %q", key, raw)
	}
}

// SetEmergencyStopEnabled persists the global estop flag.
func (s *Store) SetEmergencyStopEnabled(enabled bool) error {
	return s.setFlag(emergencyStopStateKey, enabled)
}

func (s *Store) setFlag(key string, enabled bool) error {
	value := "0"
	if enabled {
		value = "1"
	}

	_, err := s.db.Exec(`
		INSERT INTO app_state (key, value, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = excluded.updated_at
	`, key, value, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// GetSessionOption retrieves a string option from session
func (s *Store) GetSessionOption(chatID int64, column string) (string, error) {
	// Validate column name to prevent SQL injection
	validColumns := map[string]bool{
		"usage_mode": true, "think_level": true, "queue_mode": true,
		"active_memory": true,
	}
	if !validColumns[column] {
		return "", fmt.Errorf("invalid column: %s", column)
	}
	var val string
	err := s.db.QueryRow("SELECT "+column+" FROM sessions WHERE chat_id = ?", chatID).Scan(&val)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return val, err
}

// SetSessionOption sets a string option on a session
func (s *Store) SetSessionOption(chatID int64, column, value string) error {
	validColumns := map[string]bool{
		"usage_mode": true, "think_level": true, "queue_mode": true,
		"active_memory": true,
	}
	if !validColumns[column] {
		return fmt.Errorf("invalid column: %s", column)
	}
	// Ensure session exists
	_, err := s.db.Exec(`
		INSERT INTO sessions (chat_id, state, queue_mode) VALUES (?, '', ?)
		ON CONFLICT(chat_id) DO NOTHING
	`, chatID, defaultQueueMode)
	if err != nil {
		return err
	}
	_, err = s.db.Exec("UPDATE sessions SET "+column+" = ? WHERE chat_id = ?", value, chatID)
	if err != nil {
		return err
	}
	_, err = s.syncSessionV2ByChatID(chatID)
	return err
}

// GetVerbose retrieves verbose flag for a session
func (s *Store) GetVerbose(chatID int64) (bool, error) {
	var v int
	err := s.db.QueryRow("SELECT verbose FROM sessions WHERE chat_id = ?", chatID).Scan(&v)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return v != 0, err
}

// SetVerbose sets verbose flag on a session
func (s *Store) SetVerbose(chatID int64, verbose bool) error {
	v := 0
	if verbose {
		v = 1
	}
	_, err := s.db.Exec(`
		INSERT INTO sessions (chat_id, state, verbose, queue_mode) VALUES (?, '', ?, ?)
		ON CONFLICT(chat_id) DO UPDATE SET verbose = excluded.verbose
	`, chatID, v, defaultQueueMode)
	if err != nil {
		return err
	}
	_, err = s.syncSessionV2ByChatID(chatID)
	return err
}

// SetActiveAgent sets the active agent for a chat session
func (s *Store) SetActiveAgent(chatID int64, agentName string) error {
	// Ensure session exists first
	var sessionID int64
	err := s.db.QueryRow("SELECT id FROM sessions WHERE chat_id = ?", chatID).Scan(&sessionID)
	if err == sql.ErrNoRows {
		// Create session if it doesn't exist
		_, err := s.db.Exec("INSERT INTO sessions (chat_id, state, active_agent, queue_mode) VALUES (?, '', ?, ?)", chatID, agentName, defaultQueueMode)
		if err != nil {
			return err
		}
		_, err = s.syncSessionV2ByChatID(chatID)
		return err
	} else if err != nil {
		return err
	}

	// Update existing session
	_, err = s.db.Exec("UPDATE sessions SET active_agent = ? WHERE chat_id = ?", agentName, chatID)
	if err != nil {
		return err
	}
	_, err = s.syncSessionV2ByChatID(chatID)
	return err
}

// SessionRoute stores the latest outbound delivery metadata for a session key.
type SessionRoute struct {
	SessionKey       string
	Channel          string
	ChatID           int64
	ThreadID         int
	ReplyToMessageID int
	UserID           int64
	Username         string
	UpdatedAt        string
}

// SaveSessionRoute upserts the latest delivery route for a canonical session key.
func (s *Store) SaveSessionRoute(route SessionRoute) error {
	key := strings.TrimSpace(route.SessionKey)
	if key == "" {
		return fmt.Errorf("session key is required")
	}
	channel := strings.TrimSpace(route.Channel)
	if channel == "" {
		channel = defaultRouteTransport
	}

	_, err := s.db.Exec(`
		INSERT INTO session_routes (
			session_key, channel, chat_id, thread_id, reply_to_message_id, user_id, username
		) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_key) DO UPDATE SET
			channel = excluded.channel,
			chat_id = excluded.chat_id,
			thread_id = excluded.thread_id,
			reply_to_message_id = excluded.reply_to_message_id,
			user_id = excluded.user_id,
			username = excluded.username,
			updated_at = CURRENT_TIMESTAMP
	`, key, channel, route.ChatID, route.ThreadID, route.ReplyToMessageID, route.UserID, route.Username)
	return err
}

// GetSessionRoute loads the delivery route for the session key.
// It returns (nil, nil) when no route exists.
func (s *Store) GetSessionRoute(sessionKey string) (*SessionRoute, error) {
	key := strings.TrimSpace(sessionKey)
	if key == "" {
		return nil, nil
	}

	var route SessionRoute
	err := s.db.QueryRow(`
		SELECT session_key, channel, chat_id, thread_id, reply_to_message_id, user_id, username, updated_at
		FROM session_routes
		WHERE session_key = ?
	`, key).Scan(
		&route.SessionKey,
		&route.Channel,
		&route.ChatID,
		&route.ThreadID,
		&route.ReplyToMessageID,
		&route.UserID,
		&route.Username,
		&route.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &route, nil
}

// DeleteSessionRoute removes persisted delivery metadata for the session key.
func (s *Store) DeleteSessionRoute(sessionKey string) error {
	_, err := s.db.Exec("DELETE FROM session_routes WHERE session_key = ?", strings.TrimSpace(sessionKey))
	return err
}

// Job holds one durable background-work record.
type Job struct {
	JobID              string
	Kind               string
	Worker             string
	SessionKey         string
	DeliverySessionKey string
	RetryOfJobID       string
	Description        string
	Status             string
	CancelRequested    bool
	Attempt            int
	MaxAttempts        int
	TimeoutSeconds     int
	MaxToolCalls       int
	LimitReason        string
	Summary            string
	Error              string
	RoleName           string
	ModelTier          string
	ToolCallCount      int
	CreatedAt          string
	StartedAt          string
	CompletedAt        string
	UpdatedAt          string
}

// JobEvent holds one persisted lifecycle event for a job.
type JobEvent struct {
	ID        int64
	JobID     string
	EventType string
	Message   string
	Payload   string
	CreatedAt string
}

// JobArtifact holds a durable output artifact emitted by a job.
type JobArtifact struct {
	ID           int64
	JobID        string
	Name         string
	ArtifactType string
	MimeType     string
	Content      string
	URI          string
	Metadata     string
	CreatedAt    string
}

// CreateJob inserts a new durable job row.
func (s *Store) CreateJob(job Job) error {
	jobID := strings.TrimSpace(job.JobID)
	if jobID == "" {
		return fmt.Errorf("job ID is required")
	}
	kind := strings.TrimSpace(job.Kind)
	if kind == "" {
		return fmt.Errorf("job kind is required")
	}
	status := strings.TrimSpace(job.Status)
	if status == "" {
		status = "pending"
	}
	attempt := job.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	maxAttempts := job.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	cancelRequested := 0
	if job.CancelRequested {
		cancelRequested = 1
	}

	_, err := s.db.Exec(`
		INSERT INTO jobs (
			job_id, kind, worker, session_key, delivery_session_key, retry_of_job_id,
			description, status, cancel_requested, attempt, max_attempts, timeout_seconds,
			max_tool_calls, limit_reason, summary, error, role_name, model_tier, tool_call_count
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		jobID,
		kind,
		strings.TrimSpace(job.Worker),
		strings.TrimSpace(job.SessionKey),
		strings.TrimSpace(job.DeliverySessionKey),
		strings.TrimSpace(job.RetryOfJobID),
		job.Description,
		status,
		cancelRequested,
		attempt,
		maxAttempts,
		job.TimeoutSeconds,
		job.MaxToolCalls,
		job.LimitReason,
		job.Summary,
		job.Error,
		strings.TrimSpace(job.RoleName),
		strings.TrimSpace(job.ModelTier),
		job.ToolCallCount,
	)
	return err
}

// GetJob loads one durable job by ID.
// It returns (nil, nil) when the row does not exist.
func (s *Store) GetJob(jobID string) (*Job, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil, nil
	}

	var (
		job                Job
		cancelRequestedInt int
	)
	err := s.db.QueryRow(`
		SELECT job_id, kind, worker, session_key, delivery_session_key, retry_of_job_id,
		       description, status, cancel_requested, attempt, max_attempts, timeout_seconds,
		       max_tool_calls, limit_reason,
		       summary, error, role_name, model_tier, tool_call_count,
		       created_at, COALESCE(started_at, ''), COALESCE(completed_at, ''), updated_at
		FROM jobs
		WHERE job_id = ?
	`, jobID).Scan(
		&job.JobID,
		&job.Kind,
		&job.Worker,
		&job.SessionKey,
		&job.DeliverySessionKey,
		&job.RetryOfJobID,
		&job.Description,
		&job.Status,
		&cancelRequestedInt,
		&job.Attempt,
		&job.MaxAttempts,
		&job.TimeoutSeconds,
		&job.MaxToolCalls,
		&job.LimitReason,
		&job.Summary,
		&job.Error,
		&job.RoleName,
		&job.ModelTier,
		&job.ToolCallCount,
		&job.CreatedAt,
		&job.StartedAt,
		&job.CompletedAt,
		&job.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	job.CancelRequested = cancelRequestedInt != 0
	return &job, nil
}

// ListJobs returns the newest durable jobs first.
func (s *Store) ListJobs(limit int) ([]Job, error) {
	return s.ListJobsByStatus("", limit)
}

// ListJobsByStatus returns the newest durable jobs first, optionally filtered by status.
// An empty status returns all jobs.
func (s *Store) ListJobsByStatus(status string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 50
	}

	status = strings.TrimSpace(status)
	var (
		rows *sql.Rows
		err  error
	)
	if status == "" {
		rows, err = s.db.Query(`
			SELECT job_id, kind, worker, session_key, delivery_session_key, retry_of_job_id,
			       description, status, cancel_requested, attempt, max_attempts, timeout_seconds,
			       max_tool_calls, limit_reason,
			       summary, error, role_name, model_tier, tool_call_count,
			       created_at, COALESCE(started_at, ''), COALESCE(completed_at, ''), updated_at
			FROM jobs
			ORDER BY created_at DESC, job_id DESC
			LIMIT ?
		`, limit)
	} else {
		rows, err = s.db.Query(`
			SELECT job_id, kind, worker, session_key, delivery_session_key, retry_of_job_id,
			       description, status, cancel_requested, attempt, max_attempts, timeout_seconds,
			       max_tool_calls, limit_reason,
			       summary, error, role_name, model_tier, tool_call_count,
			       created_at, COALESCE(started_at, ''), COALESCE(completed_at, ''), updated_at
			FROM jobs
			WHERE status = ?
			ORDER BY created_at DESC, job_id DESC
			LIMIT ?
		`, status, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []Job
	for rows.Next() {
		var (
			job                Job
			cancelRequestedInt int
		)
		if err := rows.Scan(
			&job.JobID,
			&job.Kind,
			&job.Worker,
			&job.SessionKey,
			&job.DeliverySessionKey,
			&job.RetryOfJobID,
			&job.Description,
			&job.Status,
			&cancelRequestedInt,
			&job.Attempt,
			&job.MaxAttempts,
			&job.TimeoutSeconds,
			&job.MaxToolCalls,
			&job.LimitReason,
			&job.Summary,
			&job.Error,
			&job.RoleName,
			&job.ModelTier,
			&job.ToolCallCount,
			&job.CreatedAt,
			&job.StartedAt,
			&job.CompletedAt,
			&job.UpdatedAt,
		); err != nil {
			return nil, err
		}
		job.CancelRequested = cancelRequestedInt != 0
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// UpdateJobCancelRequested flips the cancel_requested flag for the job.
func (s *Store) UpdateJobCancelRequested(jobID string, requested bool) error {
	cancelRequested := 0
	if requested {
		cancelRequested = 1
	}
	_, err := s.db.Exec(`
		UPDATE jobs
		SET cancel_requested = ?, updated_at = CURRENT_TIMESTAMP
		WHERE job_id = ?
	`, cancelRequested, strings.TrimSpace(jobID))
	return err
}

// MarkJobRunning transitions the job into the running state.
func (s *Store) MarkJobRunning(jobID string) error {
	_, err := s.db.Exec(`
		UPDATE jobs
		SET status = 'running',
		    started_at = COALESCE(started_at, CURRENT_TIMESTAMP),
		    updated_at = CURRENT_TIMESTAMP
		WHERE job_id = ?
	`, strings.TrimSpace(jobID))
	return err
}

func (s *Store) markJobTerminal(jobID, status, summary, errMsg string) error {
	_, err := s.db.Exec(`
		UPDATE jobs
		SET status = ?,
		    summary = ?,
		    error = ?,
		    completed_at = CURRENT_TIMESTAMP,
		    updated_at = CURRENT_TIMESTAMP
		WHERE job_id = ?
	`, status, summary, errMsg, strings.TrimSpace(jobID))
	return err
}

// MarkJobSucceeded marks the job successful and stores the final summary.
func (s *Store) MarkJobSucceeded(jobID, summary string) error {
	return s.markJobTerminal(jobID, "succeeded", summary, "")
}

// MarkJobFailed marks the job failed and stores the error message.
func (s *Store) MarkJobFailed(jobID, errMsg string) error {
	return s.markJobTerminal(jobID, "failed", "", errMsg)
}

// MarkJobPreflightFailed marks the job as refused before a worker code attempt.
func (s *Store) MarkJobPreflightFailed(jobID, errMsg string) error {
	return s.markJobTerminal(jobID, "preflight_failed", "", errMsg)
}

// MarkJobCancelled marks the job cancelled and stores the cancellation reason.
func (s *Store) MarkJobCancelled(jobID, errMsg string) error {
	return s.markJobTerminal(jobID, "cancelled", "", errMsg)
}

// MarkJobTimedOut marks the job timed out and stores the timeout reason.
func (s *Store) MarkJobTimedOut(jobID, errMsg string) error {
	return s.markJobTerminal(jobID, "timed_out", "", errMsg)
}

// UpdateJobRoleMetadata sets the role_name and model_tier for a job.
func (s *Store) UpdateJobRoleMetadata(jobID, roleName, modelTier string) error {
	_, err := s.db.Exec(`
		UPDATE jobs
		SET role_name = ?, model_tier = ?, updated_at = CURRENT_TIMESTAMP
		WHERE job_id = ?
	`, strings.TrimSpace(roleName), strings.TrimSpace(modelTier), strings.TrimSpace(jobID))
	return err
}

// IncrementJobToolCallCount atomically increments the tool_call_count for a job.
func (s *Store) IncrementJobToolCallCount(jobID string) error {
	_, err := s.db.Exec(`
		UPDATE jobs
		SET tool_call_count = tool_call_count + 1, updated_at = CURRENT_TIMESTAMP
		WHERE job_id = ?
	`, strings.TrimSpace(jobID))
	return err
}

// MarkJobBudgetExceeded marks the job as stopped due to a budget limit.
func (s *Store) MarkJobBudgetExceeded(jobID, summary, limitReason string) error {
	_, err := s.db.Exec(`
		UPDATE jobs
		SET status = 'budget_exceeded',
		    summary = ?,
		    limit_reason = ?,
		    completed_at = CURRENT_TIMESTAMP,
		    updated_at = CURRENT_TIMESTAMP
		WHERE job_id = ?
	`, summary, limitReason, strings.TrimSpace(jobID))
	return err
}

// AddJobEvent persists a lifecycle event for the job.
func (s *Store) AddJobEvent(event JobEvent) error {
	jobID := strings.TrimSpace(event.JobID)
	if jobID == "" {
		return fmt.Errorf("job ID is required")
	}
	eventType := strings.TrimSpace(event.EventType)
	if eventType == "" {
		return fmt.Errorf("event type is required")
	}
	_, err := s.db.Exec(`
		INSERT INTO job_events (job_id, event_type, message, payload)
		VALUES (?, ?, ?, ?)
	`, jobID, eventType, event.Message, event.Payload)
	if err != nil {
		return err
	}
	// Evidence mirroring is observability-only. The job_event row above is the
	// durable lifecycle record, so mirror failures are warnings and never make
	// callers retry or roll back core job state.
	if err := s.addEvidenceForJobEvent(JobEvent{
		JobID:     jobID,
		EventType: eventType,
		Message:   event.Message,
		Payload:   event.Payload,
	}); err != nil {
		log.Printf("[evidence] warning: failed to mirror job event evidence for job %s: %v", jobID, err)
	}
	return nil
}

// ListJobEvents returns job lifecycle events in chronological order.
func (s *Store) ListJobEvents(jobID string, limit int) ([]JobEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(`
		SELECT id, job_id, event_type, message, payload, created_at
		FROM (
			SELECT id, job_id, event_type, message, payload, created_at
			FROM job_events
			WHERE job_id = ?
			ORDER BY created_at DESC, id DESC
			LIMIT ?
		)
		ORDER BY created_at ASC, id ASC
	`, strings.TrimSpace(jobID), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []JobEvent
	for rows.Next() {
		var event JobEvent
		if err := rows.Scan(&event.ID, &event.JobID, &event.EventType, &event.Message, &event.Payload, &event.CreatedAt); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// AddEvidenceEvent appends one structured evidence ledger row.
// Evidence must be scoped to either a session_key or a job_id. Sessionless jobs
// are valid: they are persisted with an empty session_key and remain queryable
// through ListEvidenceEventsForJob. Completely unscoped evidence is rejected so
// accidental writes cannot disappear into an ambiguous empty-session bucket.
func (s *Store) AddEvidenceEvent(event evidence.Event) error {
	_, err := insertEvidenceEvent(s.db, event)
	return err
}

func insertEvidenceEvent(db sqlExecutor, event evidence.Event) (int64, error) {
	event = evidence.SanitizeEvent(event)
	if event.Type == "" {
		return 0, fmt.Errorf("evidence event type is required")
	}
	if event.SessionKey == "" && event.JobID == "" {
		return 0, fmt.Errorf("evidence session_key or job_id is required")
	}
	payload, err := evidence.MarshalPayload(event.Payload)
	if err != nil {
		return 0, err
	}
	res, err := db.Exec(`
		INSERT INTO evidence_events (session_key, job_id, event_type, status, summary, payload, created_at)
		VALUES (?, ?, ?, ?, ?, ?, COALESCE(NULLIF(?, ''), CURRENT_TIMESTAMP))
	`, event.SessionKey, event.JobID, event.Type, event.Status, event.Summary, payload, strings.TrimSpace(event.CreatedAt))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListEvidenceEvents returns the newest evidence rows for a session in chronological order.
func (s *Store) ListEvidenceEvents(sessionKey string, limit int) ([]evidence.Event, error) {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" {
		return nil, fmt.Errorf("evidence session_key is required")
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`
		SELECT id, session_key, job_id, event_type, status, summary, payload, created_at
		FROM (
			SELECT id, session_key, job_id, event_type, status, summary, payload, created_at
			FROM evidence_events
			WHERE session_key = ?
			ORDER BY created_at DESC, id DESC
			LIMIT ?
		)
		ORDER BY created_at ASC, id ASC
	`, sessionKey, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEvidenceEvents(rows)
}

// ListEvidenceEventsForJob returns the newest evidence rows for a job in chronological order.
func (s *Store) ListEvidenceEventsForJob(jobID string, limit int) ([]evidence.Event, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil, fmt.Errorf("evidence job_id is required")
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`
		SELECT id, session_key, job_id, event_type, status, summary, payload, created_at
		FROM (
			SELECT id, session_key, job_id, event_type, status, summary, payload, created_at
			FROM evidence_events
			WHERE job_id = ?
			ORDER BY created_at DESC, id DESC
			LIMIT ?
		)
		ORDER BY created_at ASC, id ASC
	`, jobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEvidenceEvents(rows)
}

func scanEvidenceEvents(rows *sql.Rows) ([]evidence.Event, error) {
	var events []evidence.Event
	for rows.Next() {
		var (
			event   evidence.Event
			payload string
		)
		if err := rows.Scan(
			&event.ID,
			&event.SessionKey,
			&event.JobID,
			&event.Type,
			&event.Status,
			&event.Summary,
			&payload,
			&event.CreatedAt,
		); err != nil {
			return nil, err
		}
		event.Payload = evidence.DecodePayload(payload)
		events = append(events, event)
	}
	return events, rows.Err()
}

func (s *Store) addEvidenceForJobEvent(event JobEvent) error {
	job, err := s.GetJob(event.JobID)
	if err != nil {
		return err
	}
	if job == nil {
		return nil
	}

	payload := payloadMapFromJobEvent(event.Payload)
	payload["job_event_type"] = event.EventType
	payload["attempt"] = job.Attempt
	payload["max_attempts"] = job.MaxAttempts
	if job.Worker != "" {
		payload["backend"] = job.Worker
	}
	if job.RoleName != "" {
		payload["role"] = job.RoleName
	}
	if job.ModelTier != "" {
		payload["model_tier"] = job.ModelTier
	}
	if job.LimitReason != "" {
		payload["limit_reason"] = job.LimitReason
	}

	eventType := evidenceTypeForJobEvent(event.EventType)
	status := evidenceStatusForJobEvent(job, event.EventType)
	if eventType == evidence.EventFinalDecision {
		payload["outcome"] = job.Status
		payload["blocker"] = blockerForJob(*job)
	}
	if eventType == evidence.EventRetryDecision && payload["decision"] == nil {
		payload["decision"] = "retry queued"
	}

	sessionKey := strings.TrimSpace(job.SessionKey)
	if sessionKey == "" {
		sessionKey = strings.TrimSpace(job.DeliverySessionKey)
	}
	if sessionKey == "" {
		if value, ok := payload["session_key"].(string); ok {
			sessionKey = strings.TrimSpace(value)
		}
	}
	return s.AddEvidenceEvent(evidence.Event{
		SessionKey: sessionKey,
		JobID:      job.JobID,
		Type:       eventType,
		Status:     status,
		Summary:    event.Message,
		Payload:    payload,
	})
}

func payloadMapFromJobEvent(payload string) map[string]any {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return map[string]any{}
	}
	var decoded any
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		return map[string]any{"raw_payload": payload}
	}
	if m, ok := decoded.(map[string]any); ok {
		return m
	}
	return map[string]any{"payload": decoded}
}

func evidenceTypeForJobEvent(eventType string) string {
	switch strings.TrimSpace(eventType) {
	case evidence.EventPreflight,
		evidence.EventBackendModel,
		evidence.EventWorkspace,
		evidence.EventCommand,
		evidence.EventPullRequest,
		evidence.EventCheckRollup,
		evidence.EventReviewFeedback,
		evidence.EventRetryDecision,
		evidence.EventFinalDecision:
		return eventType
	case "retry_requested":
		return evidence.EventRetryDecision
	case "succeeded", "failed", "cancelled", "timed_out", "budget_exceeded":
		return evidence.EventFinalDecision
	case "artifact_added":
		return evidence.EventArtifact
	default:
		return evidence.EventJob
	}
}

func evidenceStatusForJobEvent(job *Job, eventType string) string {
	switch eventType {
	case "succeeded":
		return "succeeded"
	case "failed":
		return "failed"
	case "cancelled":
		return "cancelled"
	case "timed_out":
		return "timed_out"
	case "budget_exceeded":
		return "blocked"
	case "retry_requested":
		return "retry"
	}
	if job == nil {
		return ""
	}
	return job.Status
}

func blockerForJob(job Job) string {
	switch job.Status {
	case "succeeded":
		return "none"
	case "timed_out":
		return "timeout"
	case "cancelled":
		return "cancelled"
	case "budget_exceeded":
		if job.LimitReason != "" {
			return job.LimitReason
		}
		return "budget"
	case "failed":
		if job.Error != "" {
			return "runtime_error"
		}
		return "failed"
	default:
		return job.Status
	}
}

// AddJobArtifact persists one durable job artifact.
func (s *Store) AddJobArtifact(artifact JobArtifact) error {
	jobID := strings.TrimSpace(artifact.JobID)
	if jobID == "" {
		return fmt.Errorf("job ID is required")
	}
	name := strings.TrimSpace(artifact.Name)
	if name == "" {
		return fmt.Errorf("artifact name is required")
	}
	artifactType := strings.TrimSpace(artifact.ArtifactType)
	if artifactType == "" {
		return fmt.Errorf("artifact type is required")
	}
	_, err := s.db.Exec(`
		INSERT INTO job_artifacts (job_id, name, artifact_type, mime_type, content, uri, metadata)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, jobID, name, artifactType, artifact.MimeType, artifact.Content, artifact.URI, artifact.Metadata)
	return err
}

// ListJobArtifacts returns job artifacts in chronological order.
func (s *Store) ListJobArtifacts(jobID string, limit int) ([]JobArtifact, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(`
		SELECT id, job_id, name, artifact_type, mime_type, content, uri, metadata, created_at
		FROM (
			SELECT id, job_id, name, artifact_type, mime_type, content, uri, metadata, created_at
			FROM job_artifacts
			WHERE job_id = ?
			ORDER BY created_at DESC, id DESC
			LIMIT ?
		)
		ORDER BY created_at ASC, id ASC
	`, strings.TrimSpace(jobID), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var artifacts []JobArtifact
	for rows.Next() {
		var artifact JobArtifact
		if err := rows.Scan(
			&artifact.ID,
			&artifact.JobID,
			&artifact.Name,
			&artifact.ArtifactType,
			&artifact.MimeType,
			&artifact.Content,
			&artifact.URI,
			&artifact.Metadata,
			&artifact.CreatedAt,
		); err != nil {
			return nil, err
		}
		artifacts = append(artifacts, artifact)
	}
	return artifacts, rows.Err()
}

// CountJobArtifacts returns the full artifact count for one job.
func (s *Store) CountJobArtifacts(jobID string) (int, error) {
	var count int
	err := s.db.QueryRow(`
		SELECT COUNT(*)
		FROM job_artifacts
		WHERE job_id = ?
	`, strings.TrimSpace(jobID)).Scan(&count)
	return count, err
}

// CountJobArtifactsByJobIDs returns full artifact counts grouped by job ID.
func (s *Store) CountJobArtifactsByJobIDs(jobIDs []string) (map[string]int, error) {
	counts := make(map[string]int, len(jobIDs))
	unique := make([]string, 0, len(jobIDs))
	seen := make(map[string]struct{}, len(jobIDs))
	for _, jobID := range jobIDs {
		jobID = strings.TrimSpace(jobID)
		if jobID == "" {
			continue
		}
		if _, ok := seen[jobID]; ok {
			continue
		}
		seen[jobID] = struct{}{}
		unique = append(unique, jobID)
		counts[jobID] = 0
	}
	if len(unique) == 0 {
		return counts, nil
	}

	placeholders := strings.TrimRight(strings.Repeat("?,", len(unique)), ",")
	args := make([]interface{}, len(unique))
	for i, jobID := range unique {
		args[i] = jobID
	}

	rows, err := s.db.Query(`
		SELECT job_id, COUNT(*)
		FROM job_artifacts
		WHERE job_id IN (`+placeholders+`)
		GROUP BY job_id
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			jobID string
			count int
		)
		if err := rows.Scan(&jobID, &count); err != nil {
			return nil, err
		}
		counts[jobID] = count
	}
	return counts, rows.Err()
}

// GetJobArtifact loads one artifact by its durable artifact ID.
// It returns (nil, nil) when the row does not exist.
func (s *Store) GetJobArtifact(id int64) (*JobArtifact, error) {
	if id <= 0 {
		return nil, nil
	}

	var artifact JobArtifact
	err := s.db.QueryRow(`
		SELECT id, job_id, name, artifact_type, mime_type, content, uri, metadata, created_at
		FROM job_artifacts
		WHERE id = ?
	`, id).Scan(
		&artifact.ID,
		&artifact.JobID,
		&artifact.Name,
		&artifact.ArtifactType,
		&artifact.MimeType,
		&artifact.Content,
		&artifact.URI,
		&artifact.Metadata,
		&artifact.CreatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &artifact, nil
}

// ─── v2 session helpers ──────────────────────────────────────────────────────

// SessionV2 holds the data stored in sessions_v2.
type SessionV2 struct {
	SessionKey         string
	AgentID            string
	ParentSessionKey   string
	ForkedFrom         string
	ModelOverride      string
	ThinkLevel         string
	ActiveAgent        string
	UsageMode          string
	Verbose            bool
	QueueMode          string
	QueueDebounceMs    int
	MessageCount       int
	InputTokens        int
	OutputTokens       int
	TotalTokens        int
	ContextTokens      int
	CompactionCount    int
	LastSummary        string
	PromotedFromChatID int64
	CreatedAt          string
	UpdatedAt          string
}

// GetSessionV2 retrieves the v2 session for the given session key.
// Returns nil (no error) when the session does not yet exist.
func (s *Store) GetSessionV2(sessionKey string) (*SessionV2, error) {
	var sess SessionV2
	var verbose int
	var lastSummary sql.NullString
	err := s.db.QueryRow(`
		SELECT session_key, agent_id, parent_session_key, forked_from, model_override, think_level,
		       active_agent, usage_mode, verbose, queue_mode, queue_debounce_ms,
		       message_count, input_tokens, output_tokens, total_tokens, context_tokens,
		       compaction_count, last_summary, promoted_from_chat_id, created_at, updated_at
		FROM sessions_v2 WHERE session_key = ?
	`, sessionKey).Scan(
		&sess.SessionKey, &sess.AgentID, &sess.ParentSessionKey, &sess.ForkedFrom, &sess.ModelOverride, &sess.ThinkLevel,
		&sess.ActiveAgent, &sess.UsageMode, &verbose, &sess.QueueMode, &sess.QueueDebounceMs,
		&sess.MessageCount, &sess.InputTokens, &sess.OutputTokens, &sess.TotalTokens, &sess.ContextTokens,
		&sess.CompactionCount, &lastSummary, &sess.PromotedFromChatID, &sess.CreatedAt, &sess.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sess.Verbose = verbose != 0
	if lastSummary.Valid {
		sess.LastSummary = lastSummary.String
	}
	return &sess, nil
}

// UpsertSessionV2 creates or updates a v2 session record.
func (s *Store) UpsertSessionV2(sess *SessionV2) error {
	verbose := 0
	if sess.Verbose {
		verbose = 1
	}
	_, err := s.db.Exec(`
		INSERT INTO sessions_v2
			(session_key, agent_id, parent_session_key, forked_from, model_override, think_level,
			 active_agent, usage_mode, verbose, queue_mode, queue_debounce_ms,
			 message_count, input_tokens, output_tokens, total_tokens, context_tokens,
			 compaction_count, last_summary, promoted_from_chat_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_key) DO UPDATE SET
			agent_id             = excluded.agent_id,
			parent_session_key   = excluded.parent_session_key,
			forked_from          = excluded.forked_from,
			model_override       = excluded.model_override,
			think_level          = excluded.think_level,
			active_agent         = excluded.active_agent,
			usage_mode           = excluded.usage_mode,
			verbose              = excluded.verbose,
			queue_mode           = excluded.queue_mode,
			queue_debounce_ms    = excluded.queue_debounce_ms,
			message_count        = excluded.message_count,
			input_tokens         = excluded.input_tokens,
			output_tokens        = excluded.output_tokens,
			total_tokens         = excluded.total_tokens,
			context_tokens       = excluded.context_tokens,
			compaction_count     = excluded.compaction_count,
			last_summary         = excluded.last_summary,
			promoted_from_chat_id = excluded.promoted_from_chat_id,
			updated_at           = CURRENT_TIMESTAMP
	`,
		sess.SessionKey, sess.AgentID, sess.ParentSessionKey, sess.ForkedFrom, sess.ModelOverride, sess.ThinkLevel,
		sess.ActiveAgent, sess.UsageMode, verbose, sess.QueueMode, sess.QueueDebounceMs,
		sess.MessageCount, sess.InputTokens, sess.OutputTokens, sess.TotalTokens, sess.ContextTokens,
		sess.CompactionCount, sess.LastSummary, sess.PromotedFromChatID,
	)
	return err
}

// SessionMessageV2 holds one row from session_messages_v2.
type SessionMessageV2 struct {
	ID         int64
	SessionKey string
	Role       string
	Content    string
	RunID      string
	CreatedAt  string
}

// SaveSessionMessageV2 appends a message to the v2 transcript for sessionKey.
func (s *Store) SaveSessionMessageV2(sessionKey, role, content, runID string) error {
	return saveSessionMessageV2(s.db, sessionKey, role, content, runID)
}

type sqlExecutor interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func saveSessionMessageV2(db sqlExecutor, sessionKey, role, content, runID string) error {
	_, err := db.Exec(`
		INSERT INTO session_messages_v2 (session_key, role, content, run_id)
		VALUES (?, ?, ?, ?)
	`, sessionKey, role, content, runID)
	if err != nil {
		return err
	}
	_, err = db.Exec(`
		UPDATE sessions_v2 SET message_count = message_count + 1, updated_at = CURRENT_TIMESTAMP
		WHERE session_key = ?
	`, sessionKey)
	return err
}

// SaveSessionMessagePairV2 atomically persists a user+assistant message pair
// to the v2 transcript within a single transaction. This prevents orphaned
// user messages if the assistant write fails.
func (s *Store) SaveSessionMessagePairV2(sessionKey, userContent, assistantContent, runID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	for _, msg := range []struct{ role, content string }{
		{"user", userContent},
		{"assistant", assistantContent},
	} {
		if _, err := tx.Exec(`
			INSERT INTO session_messages_v2 (session_key, role, content, run_id)
			VALUES (?, ?, ?, ?)
		`, sessionKey, msg.role, msg.content, runID); err != nil {
			return fmt.Errorf("insert %s message: %w", msg.role, err)
		}
	}
	if _, err := tx.Exec(`
		UPDATE sessions_v2 SET message_count = message_count + 2, updated_at = CURRENT_TIMESTAMP
		WHERE session_key = ?
	`, sessionKey); err != nil {
		return fmt.Errorf("update session counter: %w", err)
	}
	return tx.Commit()
}

// GetSessionMessagesV2 retrieves up to limit messages for sessionKey in
// chronological order (oldest first).
func (s *Store) GetSessionMessagesV2(sessionKey string, limit int) ([]SessionMessageV2, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`
		SELECT id, session_key, role, content, run_id, created_at
		FROM (
			SELECT id, session_key, role, content, run_id, created_at
			FROM session_messages_v2
			WHERE session_key = ?
			ORDER BY created_at DESC, id DESC
			LIMIT ?
		) ORDER BY created_at ASC, id ASC
	`, sessionKey, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []SessionMessageV2
	for rows.Next() {
		var m SessionMessageV2
		if err := rows.Scan(&m.ID, &m.SessionKey, &m.Role, &m.Content, &m.RunID, &m.CreatedAt); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// ClearSessionMessagesV2 deletes all v2 transcript messages for a session
// and resets the message counter. Used by compaction to replace history with
// a compact summary.
func (s *Store) ClearSessionMessagesV2(sessionKey string) error {
	if _, err := s.db.Exec(`DELETE FROM session_messages_v2 WHERE session_key = ?`, sessionKey); err != nil {
		return err
	}
	_, err := s.db.Exec(`
		UPDATE sessions_v2 SET message_count = 0, updated_at = CURRENT_TIMESTAMP
		WHERE session_key = ?
	`, sessionKey)
	return err
}

// UpsertSessionRoute creates or updates the delivery route for sessionKey.
// Unlike SaveSessionRoute it performs no input validation and is suitable
// for internal callers that build the route inline.
func (s *Store) UpsertSessionRoute(route SessionRoute) error {
	_, err := s.db.Exec(`
		INSERT INTO session_routes (session_key, channel, chat_id, thread_id, reply_to_message_id, user_id, username)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_key) DO UPDATE SET
			channel              = excluded.channel,
			chat_id              = excluded.chat_id,
			thread_id            = excluded.thread_id,
			reply_to_message_id  = excluded.reply_to_message_id,
			user_id              = excluded.user_id,
			username             = excluded.username,
			updated_at           = CURRENT_TIMESTAMP
	`, route.SessionKey, route.Channel, route.ChatID, route.ThreadID, route.ReplyToMessageID, route.UserID, route.Username)
	return err
}

// PromoteLegacySession ensures a v2 session exists for sessionKey.
//
// If a v2 row already exists the call is a no-op (idempotent). Otherwise:
//   - A new sessions_v2 row is created using metadata copied from the legacy
//     sessions row that corresponds to chatID (if one exists).
//   - All legacy session_messages for chatID are copied (not deleted) into
//     session_messages_v2.
//   - A session_routes row is created/updated for the channel + chatID.
//
// Callers should invoke this on the first inbound message for a session_key
// that was previously known only by its raw chat_id.
func (s *Store) PromoteLegacySession(sessionKey, agentID, channel string, chatID int64) error {
	// Fast-path: v2 session already exists.
	existing, err := s.GetSessionV2(sessionKey)
	if err != nil {
		return fmt.Errorf("promote: check existing: %w", err)
	}
	if existing != nil {
		return nil
	}

	// Try to read legacy metadata for this chatID.
	sess := &SessionV2{
		SessionKey:         sessionKey,
		AgentID:            agentID,
		ActiveAgent:        "default",
		QueueMode:          defaultQueueMode,
		QueueDebounceMs:    1500,
		PromotedFromChatID: 0,
	}

	var (
		verbose     int
		lastSummary sql.NullString
	)
	legacyErr := s.db.QueryRow(`
		SELECT model_override, think_level, active_agent, usage_mode, verbose,
		       queue_mode, queue_debounce_ms, message_count,
		       input_tokens, output_tokens, total_tokens, context_tokens,
		       compaction_count, last_summary
		FROM sessions WHERE chat_id = ?
	`, chatID).Scan(
		&sess.ModelOverride, &sess.ThinkLevel, &sess.ActiveAgent, &sess.UsageMode, &verbose,
		&sess.QueueMode, &sess.QueueDebounceMs, &sess.MessageCount,
		&sess.InputTokens, &sess.OutputTokens, &sess.TotalTokens, &sess.ContextTokens,
		&sess.CompactionCount, &lastSummary,
	)
	if legacyErr != nil && legacyErr != sql.ErrNoRows {
		return fmt.Errorf("promote: read legacy session: %w", legacyErr)
	}
	if legacyErr == nil {
		sess.PromotedFromChatID = chatID
		sess.Verbose = verbose != 0
		if lastSummary.Valid {
			sess.LastSummary = lastSummary.String
		}
	}

	// Insert the v2 session row.
	if err := s.UpsertSessionV2(sess); err != nil {
		return fmt.Errorf("promote: upsert sessions_v2: %w", err)
	}

	// Copy legacy messages (if any) into session_messages_v2.
	// We collect all rows first, then insert, to avoid holding an open cursor
	// while performing write operations on the same SQLite connection.
	if sess.PromotedFromChatID != 0 {
		type legacyMsg struct{ role, content, createdAt string }
		var legacyMsgs []legacyMsg

		rows, err := s.db.Query(`
			SELECT sm.role, sm.content, sm.created_at
			FROM session_messages sm
			WHERE sm.chat_id = ?
			ORDER BY sm.created_at ASC, sm.id ASC
		`, chatID)
		if err != nil {
			return fmt.Errorf("promote: query legacy messages: %w", err)
		}
		for rows.Next() {
			var m legacyMsg
			if err := rows.Scan(&m.role, &m.content, &m.createdAt); err != nil {
				rows.Close()
				return fmt.Errorf("promote: scan legacy message: %w", err)
			}
			legacyMsgs = append(legacyMsgs, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("promote: iterate legacy messages: %w", err)
		}

		for _, m := range legacyMsgs {
			if _, err := s.db.Exec(`
				INSERT INTO session_messages_v2 (session_key, role, content, created_at)
				VALUES (?, ?, ?, ?)
			`, sessionKey, m.role, m.content, m.createdAt); err != nil {
				return fmt.Errorf("promote: insert session_messages_v2: %w", err)
			}
		}
	}

	// Record the delivery route.
	if err := s.UpsertSessionRoute(SessionRoute{
		SessionKey: sessionKey,
		Channel:    channel,
		ChatID:     chatID,
	}); err != nil {
		return fmt.Errorf("promote: upsert session_routes: %w", err)
	}

	return nil
}

// SubagentRun holds a persisted record of a sub-agent run.
type SubagentRun struct {
	ID               int64
	RunSlug          string
	SessionKey       string
	ParentSessionKey string
	AgentID          string
	Task             string
	Model            string
	Thinking         string
	ToolAllowlist    string // comma-separated
	WorkspaceRoot    string
	DeliverBack      bool
	Status           string // "pending", "running", "done", "error"
	Result           string
	Error            string
	SpawnedAt        string
	CompletedAt      string
}

// RecordSubagentSpawn inserts a new subagent_runs row with status "pending".
// toolAllowlist should be a comma-separated string of allowed tool names.
func (s *Store) RecordSubagentSpawn(runSlug, sessionKey, parentSessionKey, agentID, task, model, thinking, toolAllowlist, workspaceRoot string, deliverBack bool) error {
	agentID = normalizeAgentID(agentID)
	if err := s.ensureSessionV2(parentSessionKey, agentID, ""); err != nil {
		return err
	}
	if err := s.ensureSessionV2(sessionKey, agentID, parentSessionKey); err != nil {
		return err
	}

	deliverBackInt := 0
	if deliverBack {
		deliverBackInt = 1
	}
	_, err := s.db.Exec(`
		INSERT INTO subagent_runs
			(run_id, run_slug, session_key, child_session_key, parent_session_key, agent_id, task, model, thinking, tool_allowlist, workspace_root, deliver_back, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending')
	`, runSlug, runSlug, sessionKey, sessionKey, parentSessionKey, agentID, task, model, thinking, toolAllowlist, workspaceRoot, deliverBackInt)
	return err
}

// UpdateSubagentStatus updates the status, result, and error of a subagent run.
// Pass status="running" when the run starts; "done" or "error" on completion.
// completedAt is ignored for non-terminal statuses.
func (s *Store) UpdateSubagentStatus(runSlug, status, result, errMsg string) error {
	switch status {
	case "done", "error":
		_, err := s.db.Exec(`
			UPDATE subagent_runs
			SET status = ?, result = ?, error = ?, completed_at = CURRENT_TIMESTAMP
			WHERE run_slug = ?
		`, status, result, errMsg, runSlug)
		return err
	default:
		_, err := s.db.Exec(`
			UPDATE subagent_runs SET status = ? WHERE run_slug = ?
		`, status, runSlug)
		return err
	}
}

// GetSubagentRuns returns subagent runs for a given parent session key, newest first.
func (s *Store) GetSubagentRuns(parentSessionKey string, limit int) ([]SubagentRun, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`
		SELECT id, run_slug, session_key, parent_session_key, agent_id,
		       task, model, thinking, tool_allowlist, workspace_root,
		       deliver_back, status, result, error, spawned_at,
		       COALESCE(completed_at, '') AS completed_at
		FROM subagent_runs
		WHERE parent_session_key = ?
		ORDER BY spawned_at DESC
		LIMIT ?
	`, parentSessionKey, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var runs []SubagentRun
	for rows.Next() {
		var r SubagentRun
		var deliverBackInt int
		if err := rows.Scan(
			&r.ID, &r.RunSlug, &r.SessionKey, &r.ParentSessionKey, &r.AgentID,
			&r.Task, &r.Model, &r.Thinking, &r.ToolAllowlist, &r.WorkspaceRoot,
			&deliverBackInt, &r.Status, &r.Result, &r.Error, &r.SpawnedAt, &r.CompletedAt,
		); err != nil {
			return nil, err
		}
		r.DeliverBack = deliverBackInt != 0
		runs = append(runs, r)
	}
	return runs, rows.Err()
}

// ─── mission control queries ─────────────────────────────────────────────────

// ListSessionsV2 returns all v2 sessions ordered by most recently updated.
func (s *Store) ListSessionsV2(limit int) ([]SessionV2, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(`
		SELECT session_key, agent_id, parent_session_key, forked_from, model_override, think_level,
		       active_agent, usage_mode, verbose, queue_mode, queue_debounce_ms,
		       message_count, input_tokens, output_tokens, total_tokens, context_tokens,
		       compaction_count, last_summary, promoted_from_chat_id, created_at, updated_at
		FROM sessions_v2
		ORDER BY updated_at DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var sessions []SessionV2
	for rows.Next() {
		var sess SessionV2
		var verbose int
		var lastSummary sql.NullString
		if err := rows.Scan(
			&sess.SessionKey, &sess.AgentID, &sess.ParentSessionKey, &sess.ForkedFrom, &sess.ModelOverride, &sess.ThinkLevel,
			&sess.ActiveAgent, &sess.UsageMode, &verbose, &sess.QueueMode, &sess.QueueDebounceMs,
			&sess.MessageCount, &sess.InputTokens, &sess.OutputTokens, &sess.TotalTokens, &sess.ContextTokens,
			&sess.CompactionCount, &lastSummary, &sess.PromotedFromChatID, &sess.CreatedAt, &sess.UpdatedAt,
		); err != nil {
			return nil, err
		}
		sess.Verbose = verbose != 0
		if lastSummary.Valid {
			sess.LastSummary = lastSummary.String
		}
		sessions = append(sessions, sess)
	}
	return sessions, rows.Err()
}

// ForkSessionV2 creates an independent copy of the source session with a new session key.
// The fork copies all session metadata and transcript messages. The forked session is
// independent — changes to either session do not affect the other.
// Returns the new (fork) session key.
func (s *Store) ForkSessionV2(sourceKey string) (string, error) {
	src, err := s.GetSessionV2(sourceKey)
	if err != nil {
		return "", fmt.Errorf("get source session: %w", err)
	}
	if src == nil {
		return "", fmt.Errorf("session %q not found", sourceKey)
	}

	forkKey := fmt.Sprintf("%s:fork:%d", sourceKey, time.Now().UnixNano())

	forked := *src
	forked.SessionKey = forkKey
	forked.ForkedFrom = sourceKey
	forked.CreatedAt = ""
	forked.UpdatedAt = ""
	// Reset token counters — the fork starts fresh but carries the history.
	forked.InputTokens = 0
	forked.OutputTokens = 0
	forked.TotalTokens = 0

	if err := s.UpsertSessionV2(&forked); err != nil {
		return "", fmt.Errorf("create fork session: %w", err)
	}

	// Copy transcript messages.
	if _, err := s.db.Exec(`
		INSERT INTO session_messages_v2 (session_key, role, content, run_id, created_at)
		SELECT ?, role, content, run_id, created_at
		FROM session_messages_v2
		WHERE session_key = ?
		ORDER BY created_at ASC, id ASC
	`, forkKey, sourceKey); err != nil {
		return "", fmt.Errorf("copy session messages: %w", err)
	}

	return forkKey, nil
}

// ListForksV2 returns all sessions that were forked from the given source session key.
func (s *Store) ListForksV2(sourceKey string) ([]SessionV2, error) {
	rows, err := s.db.Query(`
		SELECT session_key, agent_id, parent_session_key, forked_from, model_override, think_level,
		       active_agent, usage_mode, verbose, queue_mode, queue_debounce_ms,
		       message_count, input_tokens, output_tokens, total_tokens, context_tokens,
		       compaction_count, last_summary, promoted_from_chat_id, created_at, updated_at
		FROM sessions_v2
		WHERE forked_from = ?
		ORDER BY created_at ASC
	`, sourceKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var sessions []SessionV2
	for rows.Next() {
		var sess SessionV2
		var verbose int
		var lastSummary sql.NullString
		if err := rows.Scan(
			&sess.SessionKey, &sess.AgentID, &sess.ParentSessionKey, &sess.ForkedFrom, &sess.ModelOverride, &sess.ThinkLevel,
			&sess.ActiveAgent, &sess.UsageMode, &verbose, &sess.QueueMode, &sess.QueueDebounceMs,
			&sess.MessageCount, &sess.InputTokens, &sess.OutputTokens, &sess.TotalTokens, &sess.ContextTokens,
			&sess.CompactionCount, &lastSummary, &sess.PromotedFromChatID, &sess.CreatedAt, &sess.UpdatedAt,
		); err != nil {
			return nil, err
		}
		sess.Verbose = verbose != 0
		if lastSummary.Valid {
			sess.LastSummary = lastSummary.String
		}
		sessions = append(sessions, sess)
	}
	return sessions, rows.Err()
}

// SessionTotals holds aggregate token and message counts across all sessions.
type SessionTotals struct {
	TotalTokens   int
	TotalMessages int
	SessionCount  int
}

// GetSessionTotals returns aggregate token/message counts across all v2 sessions.
func (s *Store) GetSessionTotals() (SessionTotals, error) {
	var t SessionTotals
	err := s.db.QueryRow(`
		SELECT COALESCE(SUM(total_tokens), 0),
		       COALESCE(SUM(message_count), 0),
		       COUNT(*)
		FROM sessions_v2
	`).Scan(&t.TotalTokens, &t.TotalMessages, &t.SessionCount)
	return t, err
}

// DailyStats holds aggregate metrics for a single day.
type DailyStats struct {
	Date          string
	TotalTokens   int
	InputTokens   int
	OutputTokens  int
	MessageCount  int
	JobsSucceeded int
	JobsFailed    int
	JobsTotal     int
}

// GetDailyStats returns per-day aggregate statistics for the last N days.
func (s *Store) GetDailyStats(days int) ([]DailyStats, error) {
	if days <= 0 {
		days = 7
	}
	rows, err := s.db.Query(`
		WITH RECURSIVE dates(d) AS (
			SELECT date('now')
			UNION ALL
			SELECT date(d, '-1 day') FROM dates WHERE d > date('now', ? || ' days')
		),
		job_stats AS (
			SELECT date(created_at) AS d,
			       COUNT(*) AS total,
			       SUM(CASE WHEN status = 'succeeded' THEN 1 ELSE 0 END) AS succeeded,
			       SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END) AS failed
			FROM jobs
			WHERE created_at >= date('now', ? || ' days')
			GROUP BY date(created_at)
		),
		msg_stats AS (
			SELECT date(created_at) AS d,
			       COUNT(*) AS msg_count
			FROM session_messages_v2
			WHERE created_at >= date('now', ? || ' days')
			GROUP BY date(created_at)
		)
		SELECT dates.d,
		       COALESCE(js.total, 0),
		       COALESCE(js.succeeded, 0),
		       COALESCE(js.failed, 0),
		       COALESCE(ms.msg_count, 0)
		FROM dates
		LEFT JOIN job_stats js ON js.d = dates.d
		LEFT JOIN msg_stats ms ON ms.d = dates.d
		ORDER BY dates.d DESC
	`, fmt.Sprintf("-%d", days-1), fmt.Sprintf("-%d", days), fmt.Sprintf("-%d", days))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var stats []DailyStats
	for rows.Next() {
		var ds DailyStats
		if err := rows.Scan(&ds.Date, &ds.JobsTotal, &ds.JobsSucceeded, &ds.JobsFailed, &ds.MessageCount); err != nil {
			return nil, err
		}
		stats = append(stats, ds)
	}
	return stats, rows.Err()
}

// ─── context_nodes helpers ───────────────────────────────────────────────────

// ContextNode holds one row from the context_nodes table.
type ContextNode struct {
	ID         int64
	SessionKey string
	Density    int
	Summary    string
	SpanStart  int64
	SpanEnd    int64
	ParentID   int64
	TokenCount int
	CreatedAt  string
}

// SaveContextNode inserts a new context node and returns its auto-generated ID.
func (s *Store) SaveContextNode(node ContextNode) (int64, error) {
	res, err := s.db.Exec(`
		INSERT INTO context_nodes (session_key, density, summary, span_start, span_end, parent_id, token_count)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, node.SessionKey, node.Density, node.Summary, node.SpanStart, node.SpanEnd, node.ParentID, node.TokenCount)
	if err != nil {
		return 0, fmt.Errorf("insert context_node: %w", err)
	}
	return res.LastInsertId()
}

// GetContextNodes retrieves all context nodes for a session at a given density
// level, ordered by span_start ascending.
func (s *Store) GetContextNodes(sessionKey string, density int) ([]ContextNode, error) {
	rows, err := s.db.Query(`
		SELECT id, session_key, density, summary, span_start, span_end, parent_id, token_count, created_at
		FROM context_nodes
		WHERE session_key = ? AND density = ?
		ORDER BY span_start ASC
	`, sessionKey, density)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var nodes []ContextNode
	for rows.Next() {
		var n ContextNode
		if err := rows.Scan(&n.ID, &n.SessionKey, &n.Density, &n.Summary,
			&n.SpanStart, &n.SpanEnd, &n.ParentID, &n.TokenCount, &n.CreatedAt); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

// GetAllContextNodes retrieves all context nodes for a session across all
// density levels, ordered by density descending then span_start ascending.
func (s *Store) GetAllContextNodes(sessionKey string) ([]ContextNode, error) {
	rows, err := s.db.Query(`
		SELECT id, session_key, density, summary, span_start, span_end, parent_id, token_count, created_at
		FROM context_nodes
		WHERE session_key = ?
		ORDER BY density DESC, span_start ASC
	`, sessionKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var nodes []ContextNode
	for rows.Next() {
		var n ContextNode
		if err := rows.Scan(&n.ID, &n.SessionKey, &n.Density, &n.Summary,
			&n.SpanStart, &n.SpanEnd, &n.ParentID, &n.TokenCount, &n.CreatedAt); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

// SetContextNodeParent updates the parent_id of a context node.
func (s *Store) SetContextNodeParent(nodeID, parentID int64) error {
	_, err := s.db.Exec(`UPDATE context_nodes SET parent_id = ? WHERE id = ?`, parentID, nodeID)
	return err
}

// DeleteContextNodes removes all context nodes for a session.
func (s *Store) DeleteContextNodes(sessionKey string) error {
	_, err := s.db.Exec(`DELETE FROM context_nodes WHERE session_key = ?`, sessionKey)
	return err
}

// GetContextNodeChildren returns all context nodes whose parent_id matches the
// given node ID.
func (s *Store) GetContextNodeChildren(parentID int64) ([]ContextNode, error) {
	rows, err := s.db.Query(`
		SELECT id, session_key, density, summary, span_start, span_end, parent_id, token_count, created_at
		FROM context_nodes
		WHERE parent_id = ?
		ORDER BY span_start ASC
	`, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var nodes []ContextNode
	for rows.Next() {
		var n ContextNode
		if err := rows.Scan(&n.ID, &n.SessionKey, &n.Density, &n.Summary,
			&n.SpanStart, &n.SpanEnd, &n.ParentID, &n.TokenCount, &n.CreatedAt); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

// GetMessagesAfterID returns session_messages_v2 rows with id > afterID
// for the given session, ordered chronologically, up to limit.
// This is useful for loading the D0 tail of messages that follow the
// compacted region of the context tree.
func (s *Store) GetMessagesAfterID(sessionKey string, afterID int64, limit int) ([]SessionMessageV2, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.Query(`
		SELECT id, session_key, role, content, run_id, created_at
		FROM session_messages_v2
		WHERE session_key = ? AND id > ?
		ORDER BY id ASC
		LIMIT ?
	`, sessionKey, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []SessionMessageV2
	for rows.Next() {
		var m SessionMessageV2
		if err := rows.Scan(&m.ID, &m.SessionKey, &m.Role, &m.Content, &m.RunID, &m.CreatedAt); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// GetUnparentedContextNodes returns D1 context nodes that have no parent
// (parent_id = 0) for a session, ordered by span_start ascending.
// These are candidates for D2 roll-up.
func (s *Store) GetUnparentedContextNodes(sessionKey string) ([]ContextNode, error) {
	rows, err := s.db.Query(`
		SELECT id, session_key, density, summary, span_start, span_end, parent_id, token_count, created_at
		FROM context_nodes
		WHERE session_key = ? AND density = 1 AND parent_id = 0
		ORDER BY span_start ASC
	`, sessionKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var nodes []ContextNode
	for rows.Next() {
		var n ContextNode
		if err := rows.Scan(&n.ID, &n.SessionKey, &n.Density, &n.Summary,
			&n.SpanStart, &n.SpanEnd, &n.ParentID, &n.TokenCount, &n.CreatedAt); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

// ExportFilter holds the parameters for filtering sessions during training-data export.
type ExportFilter struct {
	Since      string // ISO date string (inclusive), e.g. "2025-01-01"
	Until      string // ISO date string (inclusive), e.g. "2025-12-31"
	MinMsgs    int    // minimum number of messages in a session
	RequireJob bool   // if true, only sessions where at least one message has a non-empty run_id
}

// ExportSession holds a session and its messages for fine-tuning export.
type ExportSession struct {
	SessionKey string
	Messages   []SessionMessageV2
}

// ListSessionsForExport returns sessions (with their messages) matching the
// given filter. Sessions are ordered by creation time, oldest first.
func (s *Store) ListSessionsForExport(f ExportFilter) ([]ExportSession, error) {
	if f.MinMsgs <= 0 {
		f.MinMsgs = 2
	}

	where := "sv.message_count >= ?"
	args := []interface{}{f.MinMsgs}

	if f.Since != "" {
		where += " AND sv.created_at >= ?"
		args = append(args, f.Since)
	}
	if f.Until != "" {
		where += " AND sv.created_at <= ?"
		args = append(args, f.Until+" 23:59:59")
	}

	query := fmt.Sprintf(`
		SELECT sv.session_key
		FROM sessions_v2 sv
		WHERE %s
		ORDER BY sv.created_at ASC
	`, where)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()

	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			continue
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var out []ExportSession
	for _, key := range keys {
		msgs, err := s.getSessionMessagesForExport(key)
		if err != nil {
			return nil, fmt.Errorf("get messages for %s: %w", key, err)
		}
		if len(msgs) < f.MinMsgs {
			continue
		}
		if f.RequireJob {
			hasJob := false
			for _, m := range msgs {
				if m.RunID != "" {
					hasJob = true
					break
				}
			}
			if !hasJob {
				continue
			}
		}
		out = append(out, ExportSession{SessionKey: key, Messages: msgs})
	}
	return out, nil
}

// getSessionMessagesForExport returns all messages for a session in chronological order.
func (s *Store) getSessionMessagesForExport(sessionKey string) ([]SessionMessageV2, error) {
	rows, err := s.db.Query(`
		SELECT id, session_key, role, content, run_id, created_at
		FROM session_messages_v2
		WHERE session_key = ?
		ORDER BY created_at ASC, id ASC
	`, sessionKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []SessionMessageV2
	for rows.Next() {
		var m SessionMessageV2
		if err := rows.Scan(&m.ID, &m.SessionKey, &m.Role, &m.Content, &m.RunID, &m.CreatedAt); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}
