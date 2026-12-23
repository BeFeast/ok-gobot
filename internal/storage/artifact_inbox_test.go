package storage

import (
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func saveInbox(t *testing.T, s *Store, a InboxArtifact) InboxArtifact {
	t.Helper()
	saved, err := s.SaveInboxArtifact(a)
	if err != nil {
		t.Fatalf("SaveInboxArtifact(%+v): %v", a, err)
	}
	return saved
}

func inboxIDs(t *testing.T, items []InboxArtifact, err error) []int64 {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	ids := []int64{}
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

func TestArtifactInboxMigratesExistingDatabase(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "old.db")
	store, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Return the database to its state before the inbox existed.
	for _, q := range []string{
		`DROP TABLE artifact_inbox`,
		`DROP TABLE IF EXISTS artifact_inbox_fts`,
		`INSERT INTO messages (chat_id, message_id, content) VALUES (1, 1, 'kept')`,
	} {
		if _, err := store.DB().Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	for range 2 { // the second open proves the migration is repeatable
		store, err = New(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		saveInbox(t, store, InboxArtifact{ChatID: 1, Kind: InboxKindLink, URI: "https://example.com/migrated"})
		items, err := store.SearchInboxArtifacts(1, "migrated", "", "", "", 10)
		if got := inboxIDs(t, items, err); len(got) != 1 {
			t.Fatalf("items after migration = %v", got)
		}
		var content string
		if err := store.DB().QueryRow(`SELECT content FROM messages`).Scan(&content); err != nil || content != "kept" {
			t.Fatalf("existing row = %q, %v", content, err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A binary without FTS5 drops the triggers, so rows it writes are missing from
// the index. The next tagged start must rebuild it.
func TestArtifactInboxIndexRebuildsWhenTriggersWereMissing(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "bot.db")
	store, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, trigger := range inboxFTSTriggers {
		if _, err := store.DB().Exec(`DROP TRIGGER IF EXISTS ` + trigger.name); err != nil {
			t.Fatal(err)
		}
	}
	saveInbox(t, store, InboxArtifact{ChatID: 1, Kind: InboxKindNote, Note: "unindexed walrus"})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close() //nolint:errcheck
	items, err := store.SearchInboxArtifacts(1, "walrus", "", "", "", 10)
	if got := inboxIDs(t, items, err); len(got) != 1 {
		t.Fatalf("items after rebuild = %v", got)
	}
}

func TestArtifactInboxSearch(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	reddit := saveInbox(t, store, InboxArtifact{ChatID: 1, Kind: InboxKindLink, URI: "https://old.reddit.com/r/golang/comments/1", Note: "Generics thread", Tags: []string{"Go", "reading"}})
	github := saveInbox(t, store, InboxArtifact{ChatID: 1, Kind: InboxKindLink, URI: "https://github.com/example/tool", Title: "Example tool"})
	gist := saveInbox(t, store, InboxArtifact{ChatID: 1, Kind: InboxKindLink, URI: "https://gist.github.com/example/1"})
	image := saveInbox(t, store, InboxArtifact{ChatID: 1, Kind: InboxKindImage, URI: "telegram:file/abc", Note: "Схема сети"})
	file := saveInbox(t, store, InboxArtifact{ChatID: 1, Kind: InboxKindFile, URI: "inbox/7-report.pdf", Title: "report.pdf", Tags: []string{"golang"}})

	if reddit.Source != "reddit.com" || !slices.Equal(reddit.Tags, []string{"link", "reddit.com", "go", "reading"}) {
		t.Fatalf("reddit = %+v", reddit)
	}
	if image.Source != "telegram" || !slices.Contains(image.Tags, "image") {
		t.Fatalf("image = %+v", image)
	}

	cases := []struct {
		name                     string
		query, kind, source, tag string
		want                     []int64
	}{
		{name: "all, newest first", want: []int64{file.ID, image.ID, gist.ID, github.ID, reddit.ID}},
		{name: "note word, any case", query: "generics", want: []int64{reddit.ID}},
		{name: "prefix", query: "gener", want: []int64{reddit.ID}},
		{name: "every word must match", query: "generics tool"},
		{name: "cyrillic", query: "Схема", want: []int64{image.ID}},
		{name: "url text", query: "github.com/example", want: []int64{gist.ID, github.ID}},
		{name: "kind", kind: "image", want: []int64{image.ID}},
		{name: "source includes subdomains", source: "github.com", want: []int64{gist.ID, github.ID}},
		{name: "bare source name", source: "reddit", want: []int64{reddit.ID}},
		{name: "source is not a substring", source: "hub.com"},
		{name: "exact tag, not golang", tag: "#GO", want: []int64{reddit.ID}},
		{name: "combined", query: "example", kind: "link", source: "github.com", want: []int64{gist.ID, github.ID}},
		{name: "query syntax is literal", query: `" OR title:* NEAR(`},
		{name: "punctuation only", query: "%"},
	}
	for _, fts := range []bool{store.inboxFTS, false} {
		store.inboxFTS = fts
		for _, tc := range cases {
			items, err := store.SearchInboxArtifacts(1, tc.query, tc.kind, tc.source, tc.tag, 0)
			if got := inboxIDs(t, items, err); !slices.Equal(got, tc.want) {
				t.Errorf("%s (fts=%v) = %v, want %v", tc.name, fts, got, tc.want)
			}
		}
	}

	items, err := store.SearchInboxArtifacts(1, "", "", "", "", 2)
	if got := inboxIDs(t, items, err); !slices.Equal(got, []int64{file.ID, image.ID}) {
		t.Errorf("limit 2 = %v", got)
	}
}

func TestArtifactInboxDeduplicatesURIPerChat(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	first := saveInbox(t, store, InboxArtifact{ChatID: 1, Kind: InboxKindLink, URI: "https://example.com/a", Title: "Title", Note: "first", Tags: []string{"one"}})
	saveInbox(t, store, InboxArtifact{ChatID: 1, Kind: InboxKindLink, URI: "https://example.com/b"})
	again := saveInbox(t, store, InboxArtifact{ChatID: 1, Kind: InboxKindLink, URI: "https://example.com/a", Note: "second", Tags: []string{"two"}})
	other := saveInbox(t, store, InboxArtifact{ChatID: 2, Kind: InboxKindLink, URI: "https://example.com/a"})

	if again.ID != first.ID || other.ID == first.ID {
		t.Fatalf("ids: first=%d again=%d other chat=%d", first.ID, again.ID, other.ID)
	}
	items, err := store.SearchInboxArtifacts(1, "", "", "", "", 10)
	if err != nil || len(items) != 2 || items[0].ID != first.ID {
		t.Fatalf("items = %+v, %v; want the re-saved item on top", items, err)
	}
	if got := items[0]; got.Title != "Title" || got.Note != "second" || !slices.Equal(got.Tags, []string{"link", "example.com", "one", "two"}) {
		t.Fatalf("merged item = %+v", got)
	}
	// The index must follow the update.
	for query, want := range map[string]int{"second": 1, "first": 0, "two": 1} {
		items, err := store.SearchInboxArtifacts(1, query, "", "", "", 10)
		if got := inboxIDs(t, items, err); len(got) != want {
			t.Errorf("search %q = %v, want %d items", query, got, want)
		}
	}

	// Notes have no URI and are never merged.
	a := saveInbox(t, store, InboxArtifact{ChatID: 1, Kind: InboxKindNote, Note: "same"})
	b := saveInbox(t, store, InboxArtifact{ChatID: 1, Kind: InboxKindNote, Note: "same"})
	if a.ID == b.ID {
		t.Fatal("two notes were merged")
	}
}

func TestArtifactInboxChatIsolation(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	private := saveInbox(t, store, InboxArtifact{ChatID: 10, Kind: InboxKindLink, URI: "https://example.com/private", Tags: []string{"secretplan"}})
	group := saveInbox(t, store, InboxArtifact{ChatID: -20, Kind: InboxKindLink, URI: "https://example.com/group"})

	for _, filter := range [][3]string{{"", "", ""}, {"private", "", ""}, {"", "example.com", ""}, {"", "", "secretplan"}} {
		items, err := store.SearchInboxArtifacts(-20, filter[0], "", filter[1], filter[2], 10)
		if slices.Contains(inboxIDs(t, items, err), private.ID) {
			t.Errorf("group search %v returned a private item", filter)
		}
	}
	if _, err := store.SearchInboxArtifacts(0, "", "", "", "", 10); !errors.Is(err, ErrInvalidInboxArtifact) {
		t.Errorf("chat 0 search error = %v; an unset chat must not mean every chat", err)
	}
	if err := store.DeleteInboxArtifact(-20, private.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("cross-chat delete error = %v", err)
	}
	items, err := store.SearchAllInboxArtifacts("", "", "", "", 10)
	if got := inboxIDs(t, items, err); !slices.Equal(got, []int64{group.ID, private.ID}) {
		t.Errorf("all chats = %v", got)
	}

	if err := store.DeleteInboxArtifact(10, private.ID); err != nil {
		t.Fatal(err)
	}
	items, err = store.SearchInboxArtifacts(10, "private", "", "", "", 10)
	if got := inboxIDs(t, items, err); len(got) != 0 {
		t.Errorf("deleted item still found: %v", got)
	}

	if err := store.MigrateInboxArtifacts(-20, -100); err != nil {
		t.Fatal(err)
	}
	items, err = store.SearchInboxArtifacts(-100, "", "", "", "", 10)
	if got := inboxIDs(t, items, err); !slices.Equal(got, []int64{group.ID}) {
		t.Errorf("after chat migration = %v", got)
	}
}

func TestSanitizeInboxURL(t *testing.T) {
	t.Parallel()
	hash := strings.Repeat("ab12", 10)
	for raw, want := range map[string]string{
		"https://user:pw@Example.com/a?b=1":                                 "https://example.com/a?b=1",
		"https://example.com/a?z=1&token=aaaa&b=%20x":                       "https://example.com/a?z=1&b=%20x",
		"https://example.com/cb#access_token=aaaa&x=1":                      "https://example.com/cb",
		"https://example.com/docs#tokenization":                             "https://example.com/docs#tokenization",
		"https://example.com/commit/" + hash:                                "https://example.com/commit/" + hash,
		"https://example.com/some/very/long/path/without/any/dots/in/it/at": "https://example.com/some/very/long/path/without/any/dots/in/it/at",
		"https://example.com/file/bot1234567:" + strings.Repeat("a", 24):    "https://example.com/file/botredacted",
		"https://example.com/a%2Fb":                                         "https://example.com/a%2Fb",
	} {
		if got, _, ok := sanitizeInboxURL(raw); !ok || got != want {
			t.Errorf("sanitizeInboxURL(%q) = %q, %v; want %q", raw, got, ok, want)
		}
	}
}

func TestSaveInboxArtifactRejectsAndBounds(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	for _, a := range []InboxArtifact{
		{Kind: InboxKindLink, URI: "https://example.com"},
		{ChatID: 1, Kind: "other", URI: "https://example.com"},
		{ChatID: 1, Kind: InboxKindLink, URI: "javascript:alert(1)"},
		{ChatID: 1, Kind: InboxKindLink, URI: "file:///etc/hosts"},
		{ChatID: 1, Kind: InboxKindLink, URI: "https://example.com/" + strings.Repeat("a", inboxMaxURIBytes)},
		{ChatID: 1, Kind: InboxKindFile, URI: "/srv/data/report.pdf"},
		{ChatID: 1, Kind: InboxKindFile, URI: "inbox/../../report.pdf"},
		{ChatID: 1, Kind: InboxKindFile, URI: "file:report.pdf"},
		{ChatID: 1, Kind: InboxKindFile},
		{ChatID: 1, Kind: InboxKindNote},
	} {
		if _, err := store.SaveInboxArtifact(a); !errors.Is(err, ErrInvalidInboxArtifact) {
			t.Errorf("SaveInboxArtifact(kind=%q uri=%.40q) error = %v", a.Kind, a.URI, err)
		}
	}

	saved := saveInbox(t, store, InboxArtifact{
		ChatID: 1, Kind: InboxKindNote,
		Note: "password=aaaa " + strings.Repeat("слово ", 100),
		Tags: []string{"a,b", "a b", "", "#Ok"},
	})
	if strings.Contains(saved.Note, "aaaa") || len([]rune(saved.Note)) > inboxMaxNoteRunes {
		t.Errorf("note not redacted or bounded: %q", saved.Note)
	}
	if !slices.Equal(saved.Tags, []string{"note", "ab", "ok"}) {
		t.Errorf("tags = %v", saved.Tags)
	}
}
