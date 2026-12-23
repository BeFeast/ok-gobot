package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"

	"ok-gobot/internal/redact"
)

// Kinds of items the artifact inbox can hold.
const (
	InboxKindLink  = "link"
	InboxKindImage = "image"
	InboxKindFile  = "file"
	InboxKindNote  = "note" // text saved explicitly, with no URI
)

const (
	inboxMaxURIBytes   = 2048
	inboxMaxTitleRunes = 160
	inboxMaxNoteRunes  = 280
	inboxMaxTags       = 16
	inboxMaxTagRunes   = 48
	inboxMaxTerms      = 8
	inboxDefaultLimit  = 50
	inboxMaxLimit      = 200

	// inboxTimeLayout has a fixed width, so text order is time order.
	inboxTimeLayout = "2006-01-02T15:04:05.000000000Z"

	// InboxTelegramURIPrefix marks media that only Telegram stores.
	InboxTelegramURIPrefix = "telegram:"
	inboxSourceTelegram    = "telegram"
)

// ErrInvalidInboxArtifact wraps every rejection caused by the caller's input.
var ErrInvalidInboxArtifact = errors.New("invalid inbox artifact")

// InboxArtifact is one saved link, image, file or note. Inbox rows belong to a
// chat; job artifacts (JobArtifact) are a separate concept.
type InboxArtifact struct {
	ID        int64    `json:"id"`
	ChatID    int64    `json:"chat_id"`
	Kind      string   `json:"kind"`
	Title     string   `json:"title"`
	URI       string   `json:"uri"`
	Source    string   `json:"source"`
	Tags      []string `json:"tags"`
	Note      string   `json:"note,omitempty"`
	CreatedAt string   `json:"created_at"`
}

// IsInboxKind reports whether kind is one the inbox stores.
func IsInboxKind(kind string) bool {
	switch kind {
	case InboxKindLink, InboxKindImage, InboxKindFile, InboxKindNote:
		return true
	}
	return false
}

func (s *Store) migrateArtifactInbox() error {
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS artifact_inbox (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			chat_id    INTEGER NOT NULL,
			kind       TEXT NOT NULL,
			title      TEXT NOT NULL DEFAULT '',
			uri        TEXT NOT NULL DEFAULT '',
			source     TEXT NOT NULL DEFAULT '',
			tags       TEXT NOT NULL DEFAULT '',
			note       TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_artifact_inbox_chat_uri ON artifact_inbox(chat_id, uri) WHERE uri <> '';`,
		`CREATE INDEX IF NOT EXISTS idx_artifact_inbox_chat_created ON artifact_inbox(chat_id, created_at DESC, id DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_artifact_inbox_created ON artifact_inbox(created_at DESC, id DESC);`,
	} {
		if _, err := s.db.Exec(statement); err != nil {
			return fmt.Errorf("artifact inbox migration failed: %w", err)
		}
	}
	return s.ensureInboxFTS()
}

var inboxFTSTriggers = []struct{ name, body string }{
	{"artifact_inbox_fts_ai", `AFTER INSERT ON artifact_inbox BEGIN
		INSERT INTO artifact_inbox_fts(rowid, title, uri, source, tags, note)
		VALUES (new.id, new.title, new.uri, new.source, new.tags, new.note);
	END`},
	{"artifact_inbox_fts_ad", `AFTER DELETE ON artifact_inbox BEGIN
		INSERT INTO artifact_inbox_fts(artifact_inbox_fts, rowid, title, uri, source, tags, note)
		VALUES ('delete', old.id, old.title, old.uri, old.source, old.tags, old.note);
	END`},
	{"artifact_inbox_fts_au", `AFTER UPDATE OF title, uri, source, tags, note ON artifact_inbox BEGIN
		INSERT INTO artifact_inbox_fts(artifact_inbox_fts, rowid, title, uri, source, tags, note)
		VALUES ('delete', old.id, old.title, old.uri, old.source, old.tags, old.note);
		INSERT INTO artifact_inbox_fts(rowid, title, uri, source, tags, note)
		VALUES (new.id, new.title, new.uri, new.source, new.tags, new.note);
	END`},
}

// ensureInboxFTS sets up the FTS5 index. A binary built without the
// sqlite_fts5 tag must also drop the triggers a tagged binary left behind,
// otherwise every insert would fail; search then uses LIKE. The index is
// rebuilt only when triggers were missing, i.e. when it may have gone stale.
func (s *Store) ensureInboxFTS() error {
	s.inboxFTS = false
	_, err := s.db.Exec(`CREATE VIRTUAL TABLE IF NOT EXISTS artifact_inbox_fts USING fts5(
		title, uri, source, tags, note,
		content='artifact_inbox', content_rowid='id', tokenize='unicode61'
	);`)
	if err == nil {
		// CREATE ... IF NOT EXISTS succeeds on an existing table even when the
		// module is missing, so touch the table as well.
		var n int
		err = s.db.QueryRow(`SELECT COUNT(*) FROM (SELECT rowid FROM artifact_inbox_fts LIMIT 1)`).Scan(&n)
	}
	if err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "no such module") {
			return fmt.Errorf("artifact inbox index: %w", err)
		}
		for _, trigger := range inboxFTSTriggers {
			if _, err := s.db.Exec(`DROP TRIGGER IF EXISTS ` + trigger.name); err != nil {
				return fmt.Errorf("artifact inbox index: %w", err)
			}
		}
		return nil
	}

	var existing int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'artifact\_inbox\_fts\_%' ESCAPE '\'`).Scan(&existing); err != nil {
		return fmt.Errorf("artifact inbox index: %w", err)
	}
	if existing < len(inboxFTSTriggers) {
		for _, trigger := range inboxFTSTriggers {
			if _, err := s.db.Exec(`CREATE TRIGGER IF NOT EXISTS ` + trigger.name + ` ` + trigger.body); err != nil {
				return fmt.Errorf("artifact inbox index: %w", err)
			}
		}
		if _, err := s.db.Exec(`INSERT INTO artifact_inbox_fts(artifact_inbox_fts) VALUES ('rebuild')`); err != nil {
			return fmt.Errorf("artifact inbox index: %w", err)
		}
	}
	s.inboxFTS = true
	return nil
}

// SaveInboxArtifact stores an item and returns the stored row. Saving a URI the
// chat already has moves it to the top, merges tags, and replaces title and
// note only when the new ones are non-empty. Secrets are removed before the
// write.
func (s *Store) SaveInboxArtifact(artifact InboxArtifact) (InboxArtifact, error) {
	a, err := normalizeInboxArtifact(artifact)
	if err != nil {
		return InboxArtifact{}, err
	}
	a.CreatedAt = time.Now().UTC().Format(inboxTimeLayout)

	tx, err := s.db.Begin()
	if err != nil {
		return InboxArtifact{}, fmt.Errorf("save inbox artifact: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// The upsert runs first so the transaction holds the write lock before it
	// reads the old tags.
	var oldTags string
	err = tx.QueryRow(`
		INSERT INTO artifact_inbox (chat_id, kind, title, uri, source, tags, note, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(chat_id, uri) WHERE uri <> '' DO UPDATE SET
			title = CASE WHEN excluded.title <> '' THEN excluded.title ELSE title END,
			note = CASE WHEN excluded.note <> '' THEN excluded.note ELSE note END,
			created_at = excluded.created_at
		RETURNING id, kind, title, source, tags, note`,
		a.ChatID, a.Kind, a.Title, a.URI, a.Source, strings.Join(a.Tags, ","), a.Note, a.CreatedAt,
	).Scan(&a.ID, &a.Kind, &a.Title, &a.Source, &oldTags, &a.Note)
	if err != nil {
		return InboxArtifact{}, fmt.Errorf("save inbox artifact: %w", err)
	}
	a.Tags = normalizeInboxTags(append(splitInboxTags(oldTags), a.Tags...))
	if merged := strings.Join(a.Tags, ","); merged != oldTags {
		if _, err := tx.Exec(`UPDATE artifact_inbox SET tags = ? WHERE id = ?`, merged, a.ID); err != nil {
			return InboxArtifact{}, fmt.Errorf("save inbox artifact tags: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return InboxArtifact{}, fmt.Errorf("save inbox artifact: %w", err)
	}
	return a, nil
}

// SearchInboxArtifacts returns one chat's items, newest first. Empty filters
// match everything; every word of query must match.
func (s *Store) SearchInboxArtifacts(chatID int64, query, kind, source, tag string, limit int) ([]InboxArtifact, error) {
	if chatID == 0 {
		return nil, fmt.Errorf("%w: chat_id is required", ErrInvalidInboxArtifact)
	}
	return s.searchInbox(&chatID, query, kind, source, tag, limit)
}

// SearchAllInboxArtifacts searches across every chat. It is for the
// authenticated operator API only; Telegram commands must use the chat-scoped
// SearchInboxArtifacts.
func (s *Store) SearchAllInboxArtifacts(query, kind, source, tag string, limit int) ([]InboxArtifact, error) {
	return s.searchInbox(nil, query, kind, source, tag, limit)
}

func (s *Store) searchInbox(chatID *int64, query, kind, source, tag string, limit int) ([]InboxArtifact, error) {
	if limit <= 0 {
		limit = inboxDefaultLimit
	}
	limit = min(limit, inboxMaxLimit)

	var where []string
	var args []any
	if chatID != nil {
		where = append(where, "a.chat_id = ?")
		args = append(args, *chatID)
	}
	if kind = strings.ToLower(strings.TrimSpace(kind)); kind != "" {
		where = append(where, "a.kind = ?")
		args = append(args, kind)
	}
	if source = canonicalInboxSource(source); source != "" {
		if strings.Contains(source, ".") {
			// A domain also covers its subdomains.
			where = append(where, `('.' || a.source) LIKE ? ESCAPE '\'`)
			args = append(args, "%."+escapeInboxLike(source))
		} else {
			// A bare name ("reddit") matches one label of the domain.
			where = append(where, `('.' || a.source || '.') LIKE ? ESCAPE '\'`)
			args = append(args, "%."+escapeInboxLike(source)+".%")
		}
	}
	if strings.TrimSpace(tag) != "" {
		tags := normalizeInboxTags([]string{tag})
		if len(tags) == 0 {
			return []InboxArtifact{}, nil
		}
		where = append(where, "instr(',' || a.tags || ',', ?) > 0")
		args = append(args, ","+tags[0]+",")
	}

	terms := inboxQueryTerms(query)
	if len(terms) == 0 {
		if strings.TrimSpace(query) != "" {
			return []InboxArtifact{}, nil // punctuation only: nothing to match
		}
		return s.queryInbox(where, args, limit)
	}

	if s.inboxFTS {
		quoted := make([]string, len(terms))
		for i, term := range terms {
			quoted[i] = `"` + strings.ReplaceAll(term, `"`, `""`) + `"*`
		}
		items, err := s.queryInbox(
			append(where[:len(where):len(where)], "a.id IN (SELECT rowid FROM artifact_inbox_fts WHERE artifact_inbox_fts MATCH ?)"),
			append(args[:len(args):len(args)], strings.Join(quoted, " ")), limit)
		if err == nil {
			return items, nil
		}
		log.Printf("[storage] artifact inbox index query failed, using a scan: %v", err)
	}

	for _, term := range terms {
		where = append(where, `(a.title || ' ' || a.uri || ' ' || a.source || ' ' || a.tags || ' ' || a.note) LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeInboxLike(term)+"%")
	}
	return s.queryInbox(where, args, limit)
}

func (s *Store) queryInbox(where []string, args []any, limit int) ([]InboxArtifact, error) {
	statement := `SELECT a.id, a.chat_id, a.kind, a.title, a.uri, a.source, a.tags, a.note, a.created_at FROM artifact_inbox AS a`
	if len(where) > 0 {
		statement += " WHERE " + strings.Join(where, " AND ")
	}
	statement += " ORDER BY a.created_at DESC, a.id DESC LIMIT ?"
	rows, err := s.db.Query(statement, append(args[:len(args):len(args)], limit)...)
	if err != nil {
		return nil, fmt.Errorf("search inbox artifacts: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	items := []InboxArtifact{}
	for rows.Next() {
		var a InboxArtifact
		var tags string
		if err := rows.Scan(&a.ID, &a.ChatID, &a.Kind, &a.Title, &a.URI, &a.Source, &tags, &a.Note, &a.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan inbox artifact: %w", err)
		}
		a.Tags = splitInboxTags(tags)
		items = append(items, a)
	}
	return items, rows.Err()
}

// DeleteInboxArtifact removes an item from a chat. It returns sql.ErrNoRows
// when that chat has no such item, including when another chat owns the id.
func (s *Store) DeleteInboxArtifact(chatID, id int64) error {
	result, err := s.db.Exec(`DELETE FROM artifact_inbox WHERE chat_id = ? AND id = ?`, chatID, id)
	if err != nil {
		return fmt.Errorf("delete inbox artifact: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete inbox artifact: %w", err)
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func normalizeInboxArtifact(a InboxArtifact) (InboxArtifact, error) {
	invalid := func(reason string) (InboxArtifact, error) {
		return InboxArtifact{}, fmt.Errorf("%w: %s", ErrInvalidInboxArtifact, reason)
	}
	if a.ChatID == 0 {
		return invalid("chat_id is required")
	}
	a.Kind = strings.ToLower(strings.TrimSpace(a.Kind))
	a.URI = strings.TrimSpace(a.URI)
	a.Title = cleanInboxText(a.Title, inboxMaxTitleRunes)
	a.Note = cleanInboxText(a.Note, inboxMaxNoteRunes)
	a.Source = canonicalInboxSource(a.Source)
	if len(a.URI) > inboxMaxURIBytes {
		return invalid("uri is too long")
	}

	auto := []string{a.Kind}
	switch a.Kind {
	case InboxKindLink:
		uri, host, ok := sanitizeInboxURL(a.URI)
		if !ok {
			return invalid("a link needs an http(s) URL")
		}
		a.URI = uri
		a.Source = canonicalInboxSource(host)
		auto = append(auto, a.Source)
	case InboxKindImage, InboxKindFile:
		if uri, host, ok := sanitizeInboxURL(a.URI); ok {
			a.URI = uri
			if a.Source == "" {
				a.Source = canonicalInboxSource(host)
			}
		} else if !safeInboxReference(a.URI) {
			return invalid("uri must be an http(s) URL, a telegram: reference or a relative path")
		}
	case InboxKindNote:
		if a.URI != "" {
			return invalid("a note has no uri")
		}
		if a.Note == "" {
			a.Note = a.Title
		}
		if a.Note == "" {
			return invalid("note text is required")
		}
	default:
		return invalid("kind must be link, image, file or note")
	}
	if a.Source == "" {
		a.Source = inboxSourceTelegram
	}
	a.Tags = normalizeInboxTags(append(auto, a.Tags...))
	return a, nil
}

// safeInboxReference accepts opaque Telegram references and workspace-relative
// paths. Absolute paths, parent traversal and other schemes are refused.
func safeInboxReference(uri string) bool {
	if uri == "" || strings.ContainsFunc(uri, unicode.IsControl) {
		return false
	}
	if rest, ok := strings.CutPrefix(uri, InboxTelegramURIPrefix); ok {
		return rest != ""
	}
	first, _, _ := strings.Cut(uri, "/")
	if strings.Contains(first, ":") || strings.Contains(uri, `\`) || path.IsAbs(uri) || strings.HasPrefix(uri, "~") {
		return false
	}
	return path.Clean(uri) == uri && uri != "." && uri != ".." && !strings.HasPrefix(uri, "../")
}

var (
	inboxBotTokenPattern = regexp.MustCompile(`\d{6,}(?::|%3[Aa])[A-Za-z0-9_-]{20,}`)
	inboxHexPattern      = regexp.MustCompile(`^[0-9a-fA-F]+$`)
)

// sanitizeInboxURL validates an http(s) URL and removes credentials from it:
// userinfo, secret-bearing parameters, and key-shaped path segments. Everything
// else stays byte-for-byte so the saved link still opens. redact.Redact is not
// applied to the whole URL because it would break commit hashes and long paths.
func sanitizeInboxURL(raw string) (clean, host string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || strings.ContainsFunc(raw, unicode.IsSpace) {
		return "", "", false
	}
	if scheme := strings.ToLower(u.Scheme); scheme != "http" && scheme != "https" {
		return "", "", false
	}
	u.User = nil
	u.Host = strings.ToLower(u.Host)
	u.RawQuery = stripInboxSecretParams(u.RawQuery)

	escaped := u.EscapedPath()
	segments := strings.Split(escaped, "/")
	for i, segment := range segments {
		segments[i] = redactInboxURLPart(segment)
	}
	if redacted := strings.Join(segments, "/"); redacted != escaped {
		u.Path, u.RawPath = redacted, ""
		if p, err := url.PathUnescape(redacted); err == nil {
			u.Path, u.RawPath = p, redacted
		}
	}
	if fragment := u.EscapedFragment(); stripInboxSecretParams(fragment) != fragment {
		u.Fragment, u.RawFragment = "", ""
	}
	return u.String(), u.Hostname(), true
}

// stripInboxSecretParams drops secret parameters from a raw query, keeping the
// order and encoding of the rest.
func stripInboxSecretParams(raw string) string {
	if raw == "" {
		return raw
	}
	pairs := strings.Split(raw, "&")
	kept := pairs[:0]
	for _, pair := range pairs {
		name, _, hasValue := strings.Cut(pair, "=")
		if decoded, err := url.QueryUnescape(name); err == nil {
			name = decoded
		}
		if (hasValue && isInboxSecretParam(name)) || redactInboxURLPart(pair) != pair {
			continue
		}
		kept = append(kept, pair)
	}
	return strings.Join(kept, "&")
}

func isInboxSecretParam(name string) bool {
	name = strings.ToLower(name)
	switch name {
	case "key", "sig", "auth", "code", "pwd", "pass", "session", "sessionid", "sid", "jwt":
		return true
	}
	for _, marker := range []string{"token", "secret", "passw", "signature", "credential", "apikey", "api_key", "api-key", "access_key", "accesskey"} {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

func redactInboxURLPart(part string) string {
	part = inboxBotTokenPattern.ReplaceAllString(part, "redacted")
	if inboxHexPattern.MatchString(part) {
		return part // commit and object ids
	}
	return redact.Redact(part)
}

// cleanInboxText redacts secrets, collapses whitespace and bounds the length.
// Redaction runs before truncation so a cut-off secret cannot slip through.
func cleanInboxText(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return ""
	}
	runes := []rune(redact.Redact(redact.Assignments(text)))
	if len(runes) > limit {
		return strings.TrimSpace(string(runes[:limit-1])) + "…"
	}
	return string(runes)
}

// canonicalInboxSource lower-cases a host and folds short-link and www hosts
// into the site people search for.
func canonicalInboxSource(source string) string {
	source = strings.ToLower(strings.TrimSpace(source))
	source = strings.TrimSuffix(strings.TrimPrefix(source, "www."), ".")
	switch source {
	case "youtu.be", "m.youtube.com", "music.youtube.com":
		return "youtube.com"
	case "redd.it", "old.reddit.com", "m.reddit.com":
		return "reddit.com"
	case "twitter.com", "mobile.twitter.com":
		return "x.com"
	}
	return source
}

func splitInboxTags(tags string) []string {
	if tags == "" {
		return []string{}
	}
	return strings.Split(tags, ",")
}

// normalizeInboxTags lower-cases, de-duplicates and bounds tags. Only letters,
// digits and "._-" survive, so a tag can never contain the "," separator.
func normalizeInboxTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	seen := make(map[string]bool, len(tags))
	for _, tag := range tags {
		tag = strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r == '.' || r == '_' || r == '-' {
				return unicode.ToLower(r)
			}
			return -1
		}, redact.Redact(strings.TrimSpace(tag)))
		tag = strings.Trim(tag, ".-")
		if runes := []rune(tag); len(runes) > inboxMaxTagRunes {
			tag = string(runes[:inboxMaxTagRunes])
		}
		if tag == "" || seen[tag] {
			continue
		}
		seen[tag] = true
		if out = append(out, tag); len(out) == inboxMaxTags {
			break
		}
	}
	return out
}

func inboxQueryTerms(query string) []string {
	var terms []string
	for _, field := range strings.Fields(query) {
		if !strings.ContainsFunc(field, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
			continue
		}
		terms = append(terms, strings.ReplaceAll(field, "\x00", ""))
		if len(terms) == inboxMaxTerms {
			break
		}
	}
	return terms
}

func escapeInboxLike(term string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(term)
}

// MigrateInboxArtifacts moves a chat's items to a new chat id (a Telegram
// group that became a supergroup). URIs the new chat already has stay behind.
func (s *Store) MigrateInboxArtifacts(oldChatID, newChatID int64) error {
	if _, err := s.db.Exec(`UPDATE OR IGNORE artifact_inbox SET chat_id = ? WHERE chat_id = ?`, newChatID, oldChatID); err != nil {
		return fmt.Errorf("migrate inbox artifacts: %w", err)
	}
	return nil
}
