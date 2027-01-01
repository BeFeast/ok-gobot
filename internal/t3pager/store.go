package t3pager

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Request statuses.
const (
	ReqWaiting    = "waiting"    // seen; not every card delivered yet
	ReqPaged      = "paged"      // every card delivered to Telegram
	ReqAnswered   = "answered"   // answered from Telegram
	ReqClosed     = "closed"     // resolved elsewhere (or gone) before an answer from Telegram
	ReqSuppressed = "suppressed" // deferrable/silent request suppressed during incident escalation
)

// Page statuses.
const (
	PageQueued  = "queued"  // waiting for the per-thread interval or a retry
	PageSending = "sending" // claimed by one sender
	PageSent    = "sent"
	PageHeld    = "held" // over the hourly cap; shown in the daily summary
)

// Action delivery states of a page.
const (
	ActionPending   = "pending"   // chosen, outcome unknown: retried with the same command
	ActionDelivered = "delivered" // T3 confirmed the relay message
	ActionRejected  = "rejected"  // T3 refused it: a new press retries with a new command
)

// Page levels.
const (
	LevelShowstopper = "showstopper"
	LevelMilestone   = "milestone"
	LevelArtifact    = "artifact"
	// LevelAsk and LevelStall come from the stall watchdog, not from agents.
	LevelAsk   = "ask"   // a turn ended with a prose request to the owner
	LevelStall = "stall" // a thread stays idle after promising work and a nudge
)

// uncapped levels are sent at once, never merged and never held.
func uncapped(level string) bool {
	return level == LevelShowstopper || level == LevelAsk || level == LevelStall
}

// Stop states of the watchdog.
const (
	StopNew       = "new"       // turn ended; not yet read
	StopOld       = "old"       // ended before the backfill window at startup: ignored
	StopAsked     = "asked"     // the turn asks the owner for something; paged
	StopPromised  = "promised"  // the turn promised more work; watched for a stall
	StopNudged    = "nudged"    // stalled; the thread was nudged
	StopEscalated = "escalated" // still stalled after a nudge; the owner was paged
	StopDone      = "done"      // nothing to do
	StopStale     = "stale"     // the thread moved on before the check
)

// Stop is one turn ending of a top-level thread.
type Stop struct {
	ThreadID    string
	RunID       string
	CompletedAt time.Time
	State       string
	Ask         string
	Note        string
	Attempts    int
	NudgedAt    time.Time
	PageID      int64
}

// Request is one paged (or about to be paged) runtime request.
type Request struct {
	RequestID string
	ThreadID  string
	Kind      string
	UserOnly  bool
	CreatedAt time.Time
	Status    string
	PagedAt   time.Time
	Attempts  int
	// nil means the request predates admission tracking.
	incidentAdmission *bool
}

// Open reports whether the request still waits for an answer.
func (r Request) Open() bool { return r.Status == ReqWaiting || r.Status == ReqPaged }

// QuestionCard is one question of a request as shown in Telegram.
type QuestionCard struct {
	ID         int64
	RequestID  string
	Index      int
	Question   Question
	Selected   []int
	Answer     any    // value sent to T3: string or []string
	Display    string // what the owner sees as the answer
	Answered   bool
	ChatID     int64
	Delivered  bool
	Capability string
}

// Page is one milestone, artifact or showstopper message.
type Page struct {
	ID          int64
	ThreadID    string
	ThreadTitle string
	Level       string
	Text        string
	Link        string
	Actions     []string
	Key         string
	Status      string
	Chosen      string
	ActionState string
	Attempt     int
	ChatID      int64
	MessageID   int
	CreatedAt   time.Time
	SentAt      time.Time
}

// Plain reports pages that may be merged with others of the same thread.
func (p Page) Plain() bool { return !uncapped(p.Level) && len(p.Actions) == 0 }

// Store keeps pager state in the bot database.
type Store struct {
	db *sql.DB
}

// NewStore creates the pager tables.
func NewStore(db *sql.DB) (*Store, error) {
	if db == nil {
		return nil, errors.New("t3_pager: nil database")
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS t3pager_requests (
			request_id TEXT PRIMARY KEY,
			thread_id TEXT NOT NULL,
			kind TEXT NOT NULL DEFAULT '',
			user_only INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'waiting',
			paged_at INTEGER NOT NULL DEFAULT 0,
			attempts INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL DEFAULT 0,
			incident_admission INTEGER
		);`,
		`CREATE INDEX IF NOT EXISTS idx_t3pager_requests_status ON t3pager_requests(status);`,
		`CREATE TABLE IF NOT EXISTS t3pager_questions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id TEXT NOT NULL,
			idx INTEGER NOT NULL,
			question_json TEXT NOT NULL,
			selected_json TEXT NOT NULL DEFAULT '[]',
			answer_json TEXT NOT NULL DEFAULT '',
			answer_display TEXT NOT NULL DEFAULT '',
			answered INTEGER NOT NULL DEFAULT 0,
			chat_id INTEGER NOT NULL DEFAULT 0,
			delivered INTEGER NOT NULL DEFAULT 0,
			capability TEXT NOT NULL DEFAULT '',
			UNIQUE(request_id, idx)
		);`,
		`CREATE TABLE IF NOT EXISTS t3pager_card_messages (
			card_id INTEGER NOT NULL,
			chat_id INTEGER NOT NULL,
			message_id INTEGER NOT NULL,
			PRIMARY KEY(chat_id, message_id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_t3pager_card_messages_card ON t3pager_card_messages(card_id);`,
		`CREATE TABLE IF NOT EXISTS t3pager_pages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			thread_id TEXT NOT NULL,
			thread_title TEXT NOT NULL DEFAULT '',
			level TEXT NOT NULL,
			text TEXT NOT NULL,
			link TEXT NOT NULL DEFAULT '',
			actions_json TEXT NOT NULL DEFAULT '[]',
			idem_key TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'queued',
			chosen TEXT NOT NULL DEFAULT '',
			action_state TEXT NOT NULL DEFAULT '',
			action_attempt INTEGER NOT NULL DEFAULT 0,
			chat_id INTEGER NOT NULL DEFAULT 0,
			message_id INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0,
			sent_at INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_t3pager_pages_key ON t3pager_pages(thread_id, idem_key) WHERE idem_key != '';`,
		`CREATE INDEX IF NOT EXISTS idx_t3pager_pages_created ON t3pager_pages(created_at);`,
		`CREATE TABLE IF NOT EXISTS t3pager_watch (
			thread_id TEXT PRIMARY KEY,
			until INTEGER NOT NULL,
			reason TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE TABLE IF NOT EXISTS t3pager_stops (
			thread_id TEXT NOT NULL,
			run_id TEXT NOT NULL,
			completed_at INTEGER NOT NULL DEFAULT 0,
			state TEXT NOT NULL DEFAULT 'new',
			ask TEXT NOT NULL DEFAULT '',
			note TEXT NOT NULL DEFAULT '',
			attempts INTEGER NOT NULL DEFAULT 0,
			nudged_at INTEGER NOT NULL DEFAULT 0,
			page_id INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY(thread_id, run_id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_t3pager_stops_thread ON t3pager_stops(thread_id, completed_at);`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return nil, err
		}
	}
	// Existing rows have no recorded admission reason.
	if _, err := db.Exec(`ALTER TABLE t3pager_requests ADD COLUMN incident_admission INTEGER`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column name: incident_admission") {
		return nil, err
	}
	// A crash between claiming and recording leaves pages in "sending".
	if _, err := db.Exec(`UPDATE t3pager_pages SET status = ? WHERE status = ?`, PageQueued, PageSending); err != nil {
		return nil, err
	}
	return &Store{db: db}, nil
}

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromUnix(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v)
}

// SeeRequest records a pending request once; it returns the stored row.
func (s *Store) SeeRequest(r Request, now time.Time) (Request, error) {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO t3pager_requests(request_id, thread_id, kind, user_only, created_at, status, updated_at, incident_admission)
		VALUES(?,?,?,?,?,?,?,?)`, r.RequestID, r.ThreadID, r.Kind, boolInt(r.UserOnly), unix(r.CreatedAt), ReqWaiting, unix(now), r.incidentAdmission)
	if err != nil {
		return Request{}, err
	}
	return s.Request(r.RequestID)
}

const requestCols = `request_id, thread_id, kind, user_only, created_at, status, paged_at, attempts, incident_admission`

// Request loads one request.
func (s *Store) Request(id string) (Request, error) {
	return scanRequest(s.db.QueryRow(`SELECT `+requestCols+` FROM t3pager_requests WHERE request_id = ?`, id))
}

type scanner interface{ Scan(...any) error }

func scanRequest(row scanner) (Request, error) {
	var r Request
	var userOnly int
	var created, paged int64
	if err := row.Scan(&r.RequestID, &r.ThreadID, &r.Kind, &userOnly, &created, &r.Status, &paged, &r.Attempts, &r.incidentAdmission); err != nil {
		return Request{}, err
	}
	r.UserOnly, r.CreatedAt, r.PagedAt = userOnly == 1, fromUnix(created), fromUnix(paged)
	return r, nil
}

// OpenRequests lists requests that still wait for an answer.
func (s *Store) OpenRequests() ([]Request, error) {
	rows, err := s.db.Query(`SELECT `+requestCols+` FROM t3pager_requests WHERE status IN (?, ?) ORDER BY created_at`, ReqWaiting, ReqPaged)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Request
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Transition moves a request to status `to` only from one of `from`; it
// reports whether the row changed.
func (s *Store) Transition(id, to string, now time.Time, from ...string) (bool, error) {
	if len(from) == 0 {
		return false, errors.New("t3_pager: transition needs source statuses")
	}
	q := `UPDATE t3pager_requests SET status = ?, updated_at = ?`
	args := []any{to, unix(now)}
	if to == ReqPaged {
		q += `, paged_at = ?`
		args = append(args, unix(now))
	}
	q += ` WHERE request_id = ? AND status IN (?` + strings.Repeat(",?", len(from)-1) + `)`
	args = append(args, id)
	for _, f := range from {
		args = append(args, f)
	}
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// BumpAttempts counts a failed paging attempt.
func (s *Store) BumpAttempts(id string) (int, error) {
	if _, err := s.db.Exec(`UPDATE t3pager_requests SET attempts = attempts + 1 WHERE request_id = ?`, id); err != nil {
		return 0, err
	}
	var n int
	err := s.db.QueryRow(`SELECT attempts FROM t3pager_requests WHERE request_id = ?`, id).Scan(&n)
	return n, err
}

// SaveCards stores the question cards of a request (idempotent per index).
func (s *Store) SaveCards(requestID, capability string, chatID int64, qs []Question) ([]QuestionCard, error) {
	for i, q := range qs {
		data, err := json.Marshal(q)
		if err != nil {
			return nil, err
		}
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO t3pager_questions(request_id, idx, question_json, chat_id, capability) VALUES(?,?,?,?,?)`,
			requestID, i, string(data), chatID, capability); err != nil {
			return nil, err
		}
	}
	return s.Cards(requestID)
}

const cardCols = `id, request_id, idx, question_json, selected_json, answer_json, answer_display, answered, chat_id, delivered, capability`

// Cards loads the question cards of a request in order.
func (s *Store) Cards(requestID string) ([]QuestionCard, error) {
	rows, err := s.db.Query(`SELECT `+cardCols+` FROM t3pager_questions WHERE request_id = ? ORDER BY idx`, requestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuestionCard
	for rows.Next() {
		c, err := scanCard(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Card loads one card by id.
func (s *Store) Card(id int64) (QuestionCard, error) {
	return scanCard(s.db.QueryRow(`SELECT `+cardCols+` FROM t3pager_questions WHERE id = ?`, id))
}

// CardByMessage finds the card shown in any of its Telegram messages.
func (s *Store) CardByMessage(chatID int64, messageID int) (QuestionCard, error) {
	return scanCard(s.db.QueryRow(`SELECT `+prefixed("q.", cardCols)+` FROM t3pager_questions q
		JOIN t3pager_card_messages m ON m.card_id = q.id WHERE m.chat_id = ? AND m.message_id = ?`, chatID, messageID))
}

func prefixed(p, cols string) string {
	parts := strings.Split(cols, ", ")
	for i := range parts {
		parts[i] = p + parts[i]
	}
	return strings.Join(parts, ", ")
}

func scanCard(row scanner) (QuestionCard, error) {
	var c QuestionCard
	var qj, sj, aj string
	var answered, delivered int
	if err := row.Scan(&c.ID, &c.RequestID, &c.Index, &qj, &sj, &aj, &c.Display, &answered, &c.ChatID, &delivered, &c.Capability); err != nil {
		return QuestionCard{}, err
	}
	if err := json.Unmarshal([]byte(qj), &c.Question); err != nil {
		return QuestionCard{}, err
	}
	_ = json.Unmarshal([]byte(sj), &c.Selected)
	if aj != "" {
		var v any
		if json.Unmarshal([]byte(aj), &v) == nil {
			if list, ok := v.([]any); ok {
				strs := make([]string, 0, len(list))
				for _, x := range list {
					if s, ok := x.(string); ok {
						strs = append(strs, s)
					}
				}
				v = strs
			}
			c.Answer = v
		}
	}
	c.Answered, c.Delivered = answered == 1, delivered == 1
	return c, nil
}

// AddCardMessage records one more Telegram message that shows a card.
func (s *Store) AddCardMessage(cardID, chatID int64, messageID int) error {
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO t3pager_card_messages(card_id, chat_id, message_id) VALUES(?,?,?)`, cardID, chatID, messageID); err != nil {
		return err
	}
	_, err := s.db.Exec(`UPDATE t3pager_questions SET delivered = 1 WHERE id = ?`, cardID)
	return err
}

// CardMessages lists every Telegram message showing a card.
func (s *Store) CardMessages(cardID int64) ([][2]int64, error) {
	rows, err := s.db.Query(`SELECT chat_id, message_id FROM t3pager_card_messages WHERE card_id = ? ORDER BY message_id`, cardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]int64
	for rows.Next() {
		var chat, msg int64
		if err := rows.Scan(&chat, &msg); err != nil {
			return nil, err
		}
		out = append(out, [2]int64{chat, msg})
	}
	return out, rows.Err()
}

// SetCardSelection stores multi-select toggles.
func (s *Store) SetCardSelection(id int64, selected []int) error {
	data, _ := json.Marshal(selected)
	_, err := s.db.Exec(`UPDATE t3pager_questions SET selected_json = ? WHERE id = ?`, string(data), id)
	return err
}

// SetCardAnswer stores the answer of one card.
func (s *Store) SetCardAnswer(id int64, value any, display string) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE t3pager_questions SET answer_json = ?, answer_display = ?, answered = 1 WHERE id = ?`, string(data), display, id)
	return err
}

// ReopenCard clears the answered flag of one card so it can be pressed again.
func (s *Store) ReopenCard(id int64) error {
	_, err := s.db.Exec(`UPDATE t3pager_questions SET answered = 0 WHERE id = ?`, id)
	return err
}

// AddPage stores a page. A page with a key already stored for the thread is
// returned with dup=true and not stored again.
func (s *Store) AddPage(p Page) (Page, bool, error) {
	if p.Key != "" {
		existing, err := s.pageWhere(`thread_id = ? AND idem_key = ?`, p.ThreadID, p.Key)
		if err == nil {
			return existing, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Page{}, false, err
		}
	}
	actions, _ := json.Marshal(p.Actions)
	res, err := s.db.Exec(`INSERT INTO t3pager_pages(thread_id, thread_title, level, text, link, actions_json, idem_key, status, chat_id, created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		p.ThreadID, p.ThreadTitle, p.Level, p.Text, p.Link, string(actions), p.Key, p.Status, p.ChatID, unix(p.CreatedAt))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") && p.Key != "" {
			existing, gerr := s.pageWhere(`thread_id = ? AND idem_key = ?`, p.ThreadID, p.Key)
			return existing, gerr == nil, gerr
		}
		return Page{}, false, err
	}
	p.ID, _ = res.LastInsertId()
	return p, false, nil
}

// Page loads one page.
func (s *Store) Page(id int64) (Page, error) {
	return s.pageWhere(`id = ?`, id)
}

const pageCols = `id, thread_id, thread_title, level, text, link, actions_json, idem_key, status, chosen, action_state, action_attempt, chat_id, message_id, created_at, sent_at`

func (s *Store) pageWhere(where string, args ...any) (Page, error) {
	return scanPage(s.db.QueryRow(`SELECT `+pageCols+` FROM t3pager_pages WHERE `+where, args...))
}

func scanPage(row scanner) (Page, error) {
	var p Page
	var aj string
	var created, sent int64
	if err := row.Scan(&p.ID, &p.ThreadID, &p.ThreadTitle, &p.Level, &p.Text, &p.Link, &aj, &p.Key, &p.Status, &p.Chosen, &p.ActionState, &p.Attempt, &p.ChatID, &p.MessageID, &created, &sent); err != nil {
		return Page{}, err
	}
	_ = json.Unmarshal([]byte(aj), &p.Actions)
	p.CreatedAt, p.SentAt = fromUnix(created), fromUnix(sent)
	return p, nil
}

func (s *Store) pages(q string, args ...any) ([]Page, error) {
	rows, err := s.db.Query(`SELECT `+pageCols+` FROM t3pager_pages WHERE `+q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Page
	for rows.Next() {
		p, err := scanPage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Pages lists pages created at or after since, oldest first, optionally by status.
func (s *Store) Pages(since time.Time, status string) ([]Page, error) {
	if status != "" {
		return s.pages(`created_at >= ? AND status = ? ORDER BY created_at, id`, unix(since), status)
	}
	return s.pages(`created_at >= ? ORDER BY created_at, id`, unix(since))
}

// PendingActions lists pages whose chosen action is not yet confirmed.
func (s *Store) PendingActions() ([]Page, error) {
	return s.pages(`action_state = ? ORDER BY id`, ActionPending)
}

// LastSent returns the time of the latest sent mergeable page of a thread.
func (s *Store) LastSent(threadID string) (time.Time, error) {
	var v sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(sent_at) FROM t3pager_pages WHERE thread_id = ? AND status = ? AND level NOT IN (?, ?, ?)`,
		threadID, PageSent, LevelShowstopper, LevelAsk, LevelStall).Scan(&v)
	if err != nil || !v.Valid {
		return time.Time{}, err
	}
	return fromUnix(v.Int64), nil
}

// MessagesSince counts capped Telegram messages (uncapped levels excluded) sent at or after since.
func (s *Store) MessagesSince(since time.Time) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(DISTINCT message_id) FROM t3pager_pages WHERE status = ? AND sent_at >= ? AND level NOT IN (?, ?, ?)`,
		PageSent, unix(since), LevelShowstopper, LevelAsk, LevelStall).Scan(&n)
	return n, err
}

// ClaimPages atomically moves queued pages to sending and returns the
// claimed ones, so two senders never send the same page.
func (s *Store) ClaimPages(ids []int64, now time.Time) ([]Page, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var claimed []int64
	for _, id := range ids {
		res, err := tx.Exec(`UPDATE t3pager_pages SET status = ?, sent_at = ? WHERE id = ? AND status = ?`, PageSending, unix(now), id, PageQueued)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			claimed = append(claimed, id)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	out := make([]Page, 0, len(claimed))
	for _, id := range claimed {
		p, err := s.Page(id)
		if err != nil {
			return out, err
		}
		out = append(out, p)
	}
	return out, nil
}

// setPages moves claimed pages to a final status atomically.
func (s *Store) setPages(ids []int64, status string, messageID int, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE t3pager_pages SET status = ?, message_id = ?, sent_at = ? WHERE id = ? AND status = ?`,
			status, messageID, unix(now), id, PageSending); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ReleasePages returns claimed pages to the queue after a failed send.
func (s *Store) ReleasePages(ids []int64) error { return s.setPages(ids, PageQueued, 0, time.Time{}) }

// HoldPages moves claimed pages to held (over the hourly cap).
func (s *Store) HoldPages(ids []int64) error { return s.setPages(ids, PageHeld, 0, time.Time{}) }

// MarkPagesSent records the Telegram message of sent pages. It also covers
// pages that RequeueStale returned to the queue while the send was still
// running, so they are not sent a second time.
func (s *Store) MarkPagesSent(ids []int64, messageID int, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE t3pager_pages SET status = ?, message_id = ?, sent_at = ? WHERE id = ? AND status IN (?, ?)`,
			PageSent, messageID, unix(now), id, PageSending, PageQueued); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RequeueStale returns pages stuck in "sending" since before cutoff (a
// failed status write) to the queue.
func (s *Store) RequeueStale(cutoff time.Time) error {
	_, err := s.db.Exec(`UPDATE t3pager_pages SET status = ? WHERE status = ? AND sent_at < ?`, PageQueued, PageSending, unix(cutoff))
	return err
}

// ChooseAction records the pressed action (state pending) when nothing is
// chosen yet or the previous choice was rejected by T3; a retry after a
// rejection gets a new attempt number and so a new command ID.
func (s *Store) ChooseAction(id int64, action string) (bool, error) {
	res, err := s.db.Exec(`UPDATE t3pager_pages SET chosen = ?, action_state = ?, action_attempt = action_attempt + 1
		WHERE id = ? AND (chosen = '' OR action_state = ?)`, action, ActionPending, id, ActionRejected)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// SetActionState records the outcome of a relay.
func (s *Store) SetActionState(id int64, state string) error {
	_, err := s.db.Exec(`UPDATE t3pager_pages SET action_state = ? WHERE id = ?`, state, id)
	return err
}

// Watch keeps a thread watched until the given time (never shortening it).
func (s *Store) Watch(threadID string, until time.Time, reason string) error {
	_, err := s.db.Exec(`INSERT INTO t3pager_watch(thread_id, until, reason) VALUES(?,?,?)
		ON CONFLICT(thread_id) DO UPDATE SET until = MAX(until, excluded.until), reason = excluded.reason`, threadID, unix(until), reason)
	return err
}

// Watched lists threads watched at now.
func (s *Store) Watched(now time.Time) (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT thread_id FROM t3pager_watch WHERE until > ?`, unix(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// WatchdogSent counts ask and stall pages sent (or being sent) for a thread
// since threadSince, and overall since daySince.
func (s *Store) WatchdogSent(threadID string, threadSince, daySince time.Time) (int, int, error) {
	var thread, day int
	err := s.db.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN thread_id = ? AND sent_at >= ? THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN sent_at >= ? THEN 1 ELSE 0 END), 0)
		FROM t3pager_pages WHERE level IN (?, ?) AND status IN (?, ?)`,
		threadID, unix(threadSince), unix(daySince), LevelAsk, LevelStall, PageSent, PageSending).Scan(&thread, &day)
	return thread, day, err
}

// PageByMessage finds the page shown in a Telegram message.
func (s *Store) PageByMessage(chatID int64, messageID int) (Page, error) {
	return s.pageWhere(`chat_id = ? AND message_id = ? ORDER BY id LIMIT 1`, chatID, messageID)
}

const stopCols = `thread_id, run_id, completed_at, state, ask, note, attempts, nudged_at, page_id`

func scanStop(row scanner) (Stop, error) {
	var st Stop
	var completed, nudged int64
	if err := row.Scan(&st.ThreadID, &st.RunID, &completed, &st.State, &st.Ask, &st.Note, &st.Attempts, &nudged, &st.PageID); err != nil {
		return Stop{}, err
	}
	st.CompletedAt, st.NudgedAt = fromUnix(completed), fromUnix(nudged)
	return st, nil
}

// SeeStop records a turn ending once (with the given initial state) and
// returns the stored row.
func (s *Store) SeeStop(threadID, runID string, completedAt time.Time, state string, now time.Time) (Stop, error) {
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO t3pager_stops(thread_id, run_id, completed_at, state, updated_at) VALUES(?,?,?,?,?)`,
		threadID, runID, unix(completedAt), state, unix(now)); err != nil {
		return Stop{}, err
	}
	return scanStop(s.db.QueryRow(`SELECT `+stopCols+` FROM t3pager_stops WHERE thread_id = ? AND run_id = ?`, threadID, runID))
}

// SetStop moves a stop from state `from` to st.State and stores its fields;
// it reports whether the row changed.
func (s *Store) SetStop(st Stop, from string, now time.Time) (bool, error) {
	res, err := s.db.Exec(`UPDATE t3pager_stops SET state = ?, ask = ?, note = ?, nudged_at = ?, page_id = ?, updated_at = ?
		WHERE thread_id = ? AND run_id = ? AND state = ?`,
		st.State, st.Ask, st.Note, unix(st.NudgedAt), st.PageID, unix(now), st.ThreadID, st.RunID, from)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// BumpStopAttempts counts a failed check of a stop.
func (s *Store) BumpStopAttempts(threadID, runID string) (int, error) {
	if _, err := s.db.Exec(`UPDATE t3pager_stops SET attempts = attempts + 1 WHERE thread_id = ? AND run_id = ?`, threadID, runID); err != nil {
		return 0, err
	}
	var n int
	err := s.db.QueryRow(`SELECT attempts FROM t3pager_stops WHERE thread_id = ? AND run_id = ?`, threadID, runID).Scan(&n)
	return n, err
}

// PrevStop returns the latest stop of a thread that ended before the given
// one (sql.ErrNoRows when there is none).
func (s *Store) PrevStop(threadID, runID string, completedAt time.Time) (Stop, error) {
	return scanStop(s.db.QueryRow(`SELECT `+stopCols+` FROM t3pager_stops
		WHERE thread_id = ? AND run_id != ? AND completed_at <= ? AND state NOT IN (?, ?)
		ORDER BY completed_at DESC LIMIT 1`, threadID, runID, unix(completedAt), StopOld, StopStale))
}

// LastAsk returns the latest paged ask of a thread since the given time.
func (s *Store) LastAsk(threadID string, since time.Time) (string, error) {
	var ask string
	err := s.db.QueryRow(`SELECT ask FROM t3pager_stops WHERE thread_id = ? AND state = ? AND completed_at >= ? AND ask != ''
		ORDER BY completed_at DESC LIMIT 1`, threadID, StopAsked, unix(since)).Scan(&ask)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return ask, err
}

// PruneStops forgets stops that ended before cutoff.
func (s *Store) PruneStops(cutoff time.Time) error {
	_, err := s.db.Exec(`DELETE FROM t3pager_stops WHERE completed_at < ?`, unix(cutoff))
	return err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
