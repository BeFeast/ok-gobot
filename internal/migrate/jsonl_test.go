package migrate_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ok-gobot/internal/migrate"
)

const groupTranscript = `{"type":"session","version":3,"id":"group-session","timestamp":"2026-01-01T12:00:00.000Z"}
{"type":"message","id":"a","parentId":null,"timestamp":"2026-01-01T12:00:01.000Z","message":{"role":"user","content":"hello"}}
{"type":"message","id":"b","parentId":"a","timestamp":"2026-01-01T12:00:02.000Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"internal reasoning"},{"type":"text","text":"first paragraph"},{"type":"text","text":"second paragraph"},{"type":"toolCall","name":"lookup"}]}}
{"type":"message","id":"c","parentId":"b","timestamp":"2026-01-01T12:00:03.000Z","message":{"role":"toolResult","content":[{"type":"text","text":"tool output"}]}}
{"type":"compaction","id":"d","parentId":"c","timestamp":"2026-01-01T12:00:04.000Z","summary":"summary"}
{"type":"message","id":"e","parentId":"d","timestamp":"2026-01-01T12:00:05.000Z","message":{"role":"assistant","content":[{"type":"toolCall","name":"lookup"}]}}
{broken
{"type":"message","message":{"role":"user","content":42}}
{"type":"message","id":"f","parentId":"e","timestamp":"2026-01-01T12:00:06.000Z","message":{"role":"user","content":"after malformed records"}}`

func jsonlFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFixture(t, dir, "sessions.json", `{
		"agent:main:telegram:group:-410:topic:7":{"sessionId":"group-session"},
		"agent:main:main":{"sessionId":"direct-session","delivery":{"kind":"external","context":{"channel":"telegram","to":"telegram:510"},"origin":{"provider":"telegram","from":"telegram:510","nativeDirectUserId":"510"}}},
		"agent:main:telegram:primary:direct:520":{"sessionId":"account-session"},
		"agent:main:telegram:direct:530":{"sessionId":"ambiguous-session"},
		"agent:main:telegram:direct:540":{"sessionId":"ambiguous-session"},
		"agent:main:telegram:direct:550":{"sessionId":"auxiliary-session"},
		"agent:main:telegram:direct:560":"invalid entry",
		"agent:main:discord:direct:570":{"sessionId":"other-channel"},
		"agent:main:telegram:direct:99999999999999999999":{"sessionId":"invalid-id"}
	}`)
	writeFixture(t, dir, "group-session-topic-7.jsonl", groupTranscript)
	writeFixture(t, dir, "duplicate.jsonl", groupTranscript[:strings.Index(groupTranscript, "\n{\"type\":\"compaction\"")])
	writeFixture(t, dir, "direct-session.jsonl", `{"type":"session","version":3,"id":"direct-session","timestamp":"2026-01-01T12:00:00.000Z"}
{"type":"message","message":{"role":"user","timestamp":1767268807000,"content":[{"type":"text","text":"direct message"},{"type":"image","data":"`+strings.Repeat("A", 80*1024)+`"}]}}`)
	writeFixture(t, dir, "account-session.jsonl", `{"type":"session","version":3,"id":"account-session","timestamp":"2026-01-01T12:00:08.000Z"}`)
	writeFixture(t, dir, "auxiliary-session.trajectory.jsonl", `{"type":"session","id":"auxiliary-session"}`)
	writeFixture(t, dir, "other.jsonl", `{"type":"event","id":"auxiliary-session"}`)
	for _, id := range []string{"ambiguous-session", "other-channel", "invalid-id", "unindexed"} {
		writeFixture(t, dir, id+".jsonl", `{"type":"session","id":"`+id+`"}`)
	}
	return dir
}

func writeFixture(t *testing.T, dir, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestJSONLDryRun(t *testing.T) {
	dir := jsonlFixture(t)
	targetDir := t.TempDir()
	report, err := migrate.Run(migrate.Options{
		SourceDB:  dir,
		TargetDB:  filepath.Join(targetDir, "target.db"),
		BackupDir: filepath.Join(targetDir, "backups"),
		AgentID:   "import",
		DryRun:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.SessionsTotal != 3 || report.MessagesTotal != 4 || len(report.Actions) != 7 {
		t.Fatalf("unexpected plan: %+v", report)
	}
	wantKeys := []migrate.KeyMapping{
		{ChatID: -410, ChatType: "group", CanonicalKey: "agent:import:telegram:group:-410"},
		{ChatID: 510, ChatType: "private", CanonicalKey: "agent:import:telegram:dm:510"},
		{ChatID: 520, ChatType: "private", CanonicalKey: "agent:import:telegram:dm:520"},
	}
	if !slices.Equal(report.KeyMapping, wantKeys) {
		t.Fatalf("key mapping = %+v, want %+v", report.KeyMapping, wantKeys)
	}
	warnings := strings.Join(report.Warnings, "\n")
	for _, want := range []string{"1 malformed index entries", "2 malformed JSONL records", "ambiguous-session.jsonl", "unindexed.jsonl", "other-channel.jsonl", "invalid-id.jsonl", "other.jsonl: skipped transcript without a valid session header"} {
		if !strings.Contains(warnings, want) {
			t.Errorf("missing warning %q in %q", want, warnings)
		}
	}
	if strings.Contains(warnings, ".trajectory.jsonl") {
		t.Errorf("unexpected auxiliary file warning in %q", warnings)
	}
	entries, err := os.ReadDir(targetDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("dry run wrote to target directory: %v (err: %v)", entries, err)
	}
}

func TestJSONLImportAndRerun(t *testing.T) {
	dir := t.TempDir()
	opts := migrate.Options{SourceDB: jsonlFixture(t), TargetDB: createSourceDB(t, dir)}
	first, err := migrate.Run(opts)
	if err != nil {
		t.Fatal(err)
	}
	if first.SessionsMigrated != 3 || first.MessagesMigrated != 4 || len(first.Errors) != 0 || first.BackupPath == "" {
		t.Fatalf("unexpected import: %+v", first)
	}
	repeated, err := migrate.Run(opts)
	if err != nil {
		t.Fatal(err)
	}
	if repeated.SessionsMigrated != 0 || repeated.MessagesMigrated != 0 ||
		repeated.SessionsSkipped != 3 || repeated.MessagesSkipped != 4 || len(repeated.Errors) != 0 {
		t.Fatalf("unexpected repeated import: %+v", repeated)
	}
	db, err := sql.Open("sqlite3", opts.TargetDB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT s.chat_id, m.role, m.content, m.created_at
		FROM session_messages m JOIN sessions s ON m.session_id = s.id AND m.chat_id = s.chat_id
		WHERE s.chat_id IN (-410, 510, 520) ORDER BY m.id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type imported struct {
		chatID                   int64
		role, content, createdAt string
	}
	var got []imported
	for rows.Next() {
		var m imported
		if err := rows.Scan(&m.chatID, &m.role, &m.content, &m.createdAt); err != nil {
			t.Fatal(err)
		}
		got = append(got, m)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []imported{
		{-410, "user", "hello", "2026-01-01T12:00:01Z"},
		{-410, "assistant", "first paragraph\nsecond paragraph", "2026-01-01T12:00:02Z"},
		{-410, "user", "after malformed records", "2026-01-01T12:00:06Z"},
		{510, "user", "direct message", "2026-01-01T12:00:07Z"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("messages = %+v, want %+v", got, want)
	}
	var count int
	if err := db.QueryRow("SELECT message_count FROM sessions WHERE chat_id = -410").Scan(&count); err != nil || count != 3 {
		t.Fatalf("group message count = %d, err = %v", count, err)
	}
}

func TestJSONLWithoutIndex(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, dir, "session.jsonl", groupTranscript)
	report, err := migrate.Run(migrate.Options{SourceDB: dir, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.SessionsTotal != 0 || report.MessagesTotal != 0 || len(report.Warnings) != 2 {
		t.Fatalf("unexpected report for unindexed transcript: %+v", report)
	}
}

func TestJSONLPreservesIdenticalMessages(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, dir, "sessions.json", `{
		"agent:main:telegram:direct:31":{"sessionId":"first"},
		"agent:main:telegram:default:direct:31":{"sessionId":"second"}
	}`)
	const records = `{"type":"session","id":"first","timestamp":"2026-01-01T00:00:00Z"}
{"type":"message","id":"a","message":{"role":"user","content":"ok"}}
{"type":"message","id":"b","message":{"role":"user","content":"ok"}}
{"type":"message","message":{"id":"c","role":"user","content":"ok"}}
{"type":"message","message":{"role":"user","content":"ok"}}
{"type":"message","message":{"role":"user","content":"ok"}}
`
	writeFixture(t, dir, "first.jsonl", records)
	writeFixture(t, dir, "first-copy.jsonl", records)
	writeFixture(t, dir, "second.jsonl", `{"type":"session","id":"second","timestamp":"2026-01-01T00:00:00Z"}
{"type":"message","id":"a","message":{"role":"user","content":"ok"}}
`)

	opts := migrate.Options{SourceDB: dir, TargetDB: createSourceDB(t, t.TempDir()), DryRun: true}
	plan, err := migrate.Run(opts)
	if err != nil {
		t.Fatal(err)
	}
	if plan.SessionsTotal != 1 || plan.MessagesTotal != 6 {
		t.Fatalf("unexpected dry-run counts: %+v", plan)
	}
	opts.DryRun = false
	run := func(wantMigrated, wantSkipped int) {
		t.Helper()
		report, err := migrate.Run(opts)
		if err != nil {
			t.Fatal(err)
		}
		if report.MessagesMigrated != wantMigrated || report.MessagesSkipped != wantSkipped || len(report.Errors) != 0 {
			t.Fatalf("unexpected apply counts: %+v", report)
		}
	}
	run(6, 0)
	run(0, 6)
	writeFixture(t, dir, "first.jsonl", records+`{"type":"message","message":{"role":"user","content":"ok"}}`)
	run(1, 6)
	run(0, 7)

	db, err := sql.Open("sqlite3", opts.TargetDB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	err = db.QueryRow(`SELECT COUNT(*) FROM session_messages WHERE chat_id = 31
		AND role = 'user' AND content = 'ok' AND created_at = '2026-01-01T00:00:00.000000000Z'`).Scan(&count)
	if err != nil || count != 7 {
		t.Fatalf("identical messages stored = %d, err = %v", count, err)
	}
}

func TestJSONLWarnsWhenHeaderIsMalformed(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, dir, "sessions.json", `{"agent:main:telegram:direct:31":{"sessionId":"session-id"}}`)
	writeFixture(t, dir, "broken-header.jsonl", `{"type":"session","id":
{"type":"message","id":"a","message":{"role":"user","content":"hello"}}
`)
	writeFixture(t, dir, "only-malformed.jsonl", `{broken`)
	report, err := migrate.Run(migrate.Options{SourceDB: dir, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"broken-header.jsonl: skipped transcript without a valid session header; skipped 1 malformed JSONL records",
		"only-malformed.jsonl: skipped transcript without a valid session header; skipped 1 malformed JSONL records",
	}
	if report.SessionsTotal != 0 || report.MessagesTotal != 0 || !slices.Equal(report.Warnings, want) {
		t.Fatalf("unexpected malformed-header report: %+v", report)
	}
}
