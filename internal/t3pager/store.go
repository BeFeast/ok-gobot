package t3pager

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Request statuses.
const (
	ReqWaiting  = "waiting"  // seen, delay not over yet
	ReqPaged    = "paged"    // sent to Telegram
	ReqAnswered = "answered" // answered from Telegram
	ReqClosed   = "closed"   // resolved elsewhere (or gone) before an answer from Telegram
)

// Page statuses.
const (
	PageQueued = "queued" // waiting for the per-thread interval
	PageSent   = "sent"
	PageHeld   = "held" // over the hourly cap; shown in the daily summary
)

// Page levels.
const (
	LevelShowstopper = "showstopper"
	LevelMilestone   = "milestone"
	LevelArtifact    = "artifact"
)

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
}

// QuestionCard is one question of a request as shown in Telegram.
type QuestionCard struct {
	ID         int64
	RequestID  string
	Index      int
	Question   Question
	Selected   []int
	Answer     string
	Answered   bool
	ChatID     int64
	MessageID  int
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
	ChatID      int64
	MessageID   int
	CreatedAt   time.Time
	SentAt      time.Time
}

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
			updated_at INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE INDEX IF NOT EXISTS idx_t3pager_requests_status ON t3pager_requests(status);`,
		`CREATE TABLE IF NOT EXISTS t3pager_questions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id TEXT NOT NULL,
			idx INTEGER NOT NULL,
			question_json TEXT NOT NULL,
			selected_json TEXT NOT NULL DEFAULT '[]',
			answer TEXT NOT NULL DEFAULT '',
			answered INTEGER NOT NULL DEFAULT 0,
			chat_id INTEGER NOT NULL DEFAULT 0,
			message_id INTEGER NOT NULL DEFAULT 0,
			capability TEXT NOT NULL DEFAULT '',
			UNIQUE(request_id, idx)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_t3pager_questions_msg ON t3pager_questions(chat_id, message_id);`,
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
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return nil, err
		}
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
	_, err := s.db.Exec(`INSERT OR IGNORE INTO t3pager_requests(request_id, thread_id, kind, user_only, created_at, status, updated_at)
		VALUES(?,?,?,?,?,?,?)`, r.RequestID, r.ThreadID, r.Kind, boolInt(r.UserOnly), unix(r.CreatedAt), ReqWaiting, unix(now))
	if err != nil {
		return Request{}, err
	}
	return s.Request(r.RequestID)
}

// Request loads one request.
func (s *Store) Request(id string) (Request, error) {
	row := s.db.QueryRow(`SELECT request_id, thread_id, kind, user_only, created_at, status, paged_at, attempts FROM t3pager_requests WHERE request_id = ?`, id)
	return scanRequest(row)
}

type scanner interface{ Scan(...any) error }

func scanRequest(row scanner) (Request, error) {
	var r Request
	var userOnly int
	var created, paged int64
	if err := row.Scan(&r.RequestID, &r.ThreadID, &r.Kind, &userOnly, &created, &r.Status, &paged, &r.Attempts); err != nil {
		return Request{}, err
	}
	r.UserOnly, r.CreatedAt, r.PagedAt = userOnly == 1, fromUnix(created), fromUnix(paged)
	return r, nil
}

// RequestsByStatus lists requests in the given statuses.
func (s *Store) RequestsByStatus(statuses ...string) ([]Request, error) {
	var out []Request
	for _, st := range statuses {
		rows, err := s.db.Query(`SELECT request_id, thread_id, kind, user_only, created_at, status, paged_at, attempts FROM t3pager_requests WHERE status = ? ORDER BY created_at`, st)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			r, err := scanRequest(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SetRequestStatus moves a request to a new status.
func (s *Store) SetRequestStatus(id, status string, now time.Time) error {
	q := `UPDATE t3pager_requests SET status = ?, updated_at = ? WHERE request_id = ?`
	args := []any{status, unix(now), id}
	if status == ReqPaged {
		q = `UPDATE t3pager_requests SET status = ?, updated_at = ?, paged_at = ? WHERE request_id = ?`
		args = []any{status, unix(now), unix(now), id}
	}
	_, err := s.db.Exec(q, args...)
	return err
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

// Cards loads the question cards of a request in order.
func (s *Store) Cards(requestID string) ([]QuestionCard, error) {
	rows, err := s.db.Query(`SELECT id, request_id, idx, question_json, selected_json, answer, answered, chat_id, message_id, capability FROM t3pager_questions WHERE request_id = ? ORDER BY idx`, requestID)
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
	row := s.db.QueryRow(`SELECT id, request_id, idx, question_json, selected_json, answer, answered, chat_id, message_id, capability FROM t3pager_questions WHERE id = ?`, id)
	return scanCard(row)
}

// CardByMessage finds the card shown in a Telegram message.
func (s *Store) CardByMessage(chatID int64, messageID int) (QuestionCard, error) {
	row := s.db.QueryRow(`SELECT id, request_id, idx, question_json, selected_json, answer, answered, chat_id, message_id, capability FROM t3pager_questions WHERE chat_id = ? AND message_id = ?`, chatID, messageID)
	return scanCard(row)
}

func scanCard(row scanner) (QuestionCard, error) {
	var c QuestionCard
	var qj, sj string
	var answered int
	if err := row.Scan(&c.ID, &c.RequestID, &c.Index, &qj, &sj, &c.Answer, &answered, &c.ChatID, &c.MessageID, &c.Capability); err != nil {
		return QuestionCard{}, err
	}
	if err := json.Unmarshal([]byte(qj), &c.Question); err != nil {
		return QuestionCard{}, err
	}
	_ = json.Unmarshal([]byte(sj), &c.Selected)
	c.Answered = answered == 1
	return c, nil
}

// SetCardMessage records the Telegram message that shows a card.
func (s *Store) SetCardMessage(id int64, messageID int) error {
	_, err := s.db.Exec(`UPDATE t3pager_questions SET message_id = ? WHERE id = ?`, messageID, id)
	return err
}

// SetCardSelection stores multi-select toggles.
func (s *Store) SetCardSelection(id int64, selected []int) error {
	data, _ := json.Marshal(selected)
	_, err := s.db.Exec(`UPDATE t3pager_questions SET selected_json = ? WHERE id = ?`, string(data), id)
	return err
}

// SetCardAnswer stores the answer of one card.
func (s *Store) SetCardAnswer(id int64, answer string) error {
	_, err := s.db.Exec(`UPDATE t3pager_questions SET answer = ?, answered = 1 WHERE id = ?`, answer, id)
	return err
}

// ClearCardAnswers undoes answers after a failed respond, so a retry is possible.
func (s *Store) ClearCardAnswers(requestID string) error {
	_, err := s.db.Exec(`UPDATE t3pager_questions SET answered = 0 WHERE request_id = ?`, requestID)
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
		return Page{}, false, err
	}
	p.ID, _ = res.LastInsertId()
	return p, false, nil
}

// Page loads one page.
func (s *Store) Page(id int64) (Page, error) {
	return s.pageWhere(`id = ?`, id)
}

func (s *Store) pageWhere(where string, args ...any) (Page, error) {
	row := s.db.QueryRow(`SELECT id, thread_id, thread_title, level, text, link, actions_json, idem_key, status, chosen, chat_id, message_id, created_at, sent_at FROM t3pager_pages WHERE `+where, args...)
	return scanPage(row)
}

func scanPage(row scanner) (Page, error) {
	var p Page
	var aj string
	var created, sent int64
	if err := row.Scan(&p.ID, &p.ThreadID, &p.ThreadTitle, &p.Level, &p.Text, &p.Link, &aj, &p.Key, &p.Status, &p.Chosen, &p.ChatID, &p.MessageID, &created, &sent); err != nil {
		return Page{}, err
	}
	_ = json.Unmarshal([]byte(aj), &p.Actions)
	p.CreatedAt, p.SentAt = fromUnix(created), fromUnix(sent)
	return p, nil
}

// Pages lists pages created at or after since, oldest first, optionally by status.
func (s *Store) Pages(since time.Time, status string) ([]Page, error) {
	q := `SELECT id, thread_id, thread_title, level, text, link, actions_json, idem_key, status, chosen, chat_id, message_id, created_at, sent_at FROM t3pager_pages WHERE created_at >= ?`
	args := []any{unix(since)}
	if status != "" {
		q += ` AND status = ?`
		args = append(args, status)
	}
	rows, err := s.db.Query(q+` ORDER BY created_at, id`, args...)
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

// LastSent returns the time of the latest sent milestone/artifact page of a thread.
func (s *Store) LastSent(threadID string) (time.Time, error) {
	var v sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(sent_at) FROM t3pager_pages WHERE thread_id = ? AND status = ? AND level != ?`, threadID, PageSent, LevelShowstopper).Scan(&v)
	if err != nil || !v.Valid {
		return time.Time{}, err
	}
	return fromUnix(v.Int64), nil
}

// SentSince counts pages sent at or after since, showstoppers excluded.
func (s *Store) SentSince(since time.Time) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM t3pager_pages WHERE status = ? AND sent_at >= ? AND level != ?`, PageSent, unix(since), LevelShowstopper).Scan(&n)
	return n, err
}

// MarkPagesSent records the Telegram message of one or more pages.
func (s *Store) MarkPagesSent(ids []int64, messageID int, now time.Time) error {
	for _, id := range ids {
		if _, err := s.db.Exec(`UPDATE t3pager_pages SET status = ?, message_id = ?, sent_at = ? WHERE id = ?`, PageSent, messageID, unix(now), id); err != nil {
			return err
		}
	}
	return nil
}

// SetPageStatus changes a page's status.
func (s *Store) SetPageStatus(id int64, status string) error {
	_, err := s.db.Exec(`UPDATE t3pager_pages SET status = ? WHERE id = ?`, status, id)
	return err
}

// ChooseAction records the pressed action once; false if one was already chosen.
func (s *Store) ChooseAction(id int64, action string) (bool, error) {
	res, err := s.db.Exec(`UPDATE t3pager_pages SET chosen = ? WHERE id = ? AND chosen = ''`, action, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ResetAction clears a chosen action after a failed delivery.
func (s *Store) ResetAction(id int64) error {
	_, err := s.db.Exec(`UPDATE t3pager_pages SET chosen = '' WHERE id = ?`, id)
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

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
