package storage

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

var cronRunBase = time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)

func mustRecordCronRun(t *testing.T, store *Store, run CronRun) int64 {
	t.Helper()
	id, err := store.RecordCronRun(run)
	if err != nil {
		t.Fatalf("RecordCronRun(%+v): %v", run, err)
	}
	return id
}

func TestCronRunRoundTrip(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	zone := time.FixedZone("test", 2*60*60)
	want := CronRun{
		JobID: 7, ChatID: -100, Status: CronRunTimeout, Delivered: true, Summary: "partial", Error: "deadline",
		StartedAt: cronRunBase.In(zone), FinishedAt: cronRunBase.Add(1500 * time.Millisecond).In(zone),
	}
	want.ID = mustRecordCronRun(t, store, want)
	runs, err := store.GetCronRuns(7, 5)
	if err != nil || len(runs) != 1 {
		t.Fatalf("GetCronRuns = %+v, %v; want one run", runs, err)
	}
	got := runs[0]
	if !got.StartedAt.Equal(want.StartedAt) || !got.FinishedAt.Equal(want.FinishedAt) {
		t.Fatalf("times = %v, %v; want %v, %v", got.StartedAt, got.FinishedAt, want.StartedAt, want.FinishedAt)
	}
	got.StartedAt, got.FinishedAt = want.StartedAt, want.FinishedAt
	if got != want {
		t.Fatalf("run = %+v, want %+v", got, want)
	}
}

func TestCronRunsOrderLimitAndLatest(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	// Inserted out of order, with sub-second offsets and one tie on start time.
	for _, r := range []struct {
		job     int64
		offset  time.Duration
		summary string
	}{
		{1, 500 * time.Millisecond, "second"},
		{1, 2 * time.Second, "tie-old"},
		{1, 0, "first"},
		{1, 2 * time.Second, "tie-new"},
		{2, time.Hour, "other job"},
	} {
		mustRecordCronRun(t, store, CronRun{JobID: r.job, Status: CronRunOK, StartedAt: cronRunBase.Add(r.offset), Summary: r.summary})
	}
	summaries := func(limit int) string {
		t.Helper()
		runs, err := store.GetCronRuns(1, limit)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, run := range runs {
			out = append(out, run.Summary)
		}
		return strings.Join(out, ",")
	}
	if got := summaries(0); got != "tie-new,tie-old,second,first" {
		t.Fatalf("default limit order = %s", got)
	}
	if got := summaries(2); got != "tie-new,tie-old" {
		t.Fatalf("limit 2 = %s", got)
	}
	latest, err := store.GetLatestCronRunsByJob()
	if err != nil || len(latest) != 2 || latest[1].Summary != "tie-new" || latest[2].Summary != "other job" {
		t.Fatalf("latest = %+v, %v", latest, err)
	}
	if runs, err := store.GetCronRuns(99, 5); err != nil || len(runs) != 0 {
		t.Fatalf("unknown job = %+v, %v; want no runs", runs, err)
	}
}

func TestCronRunRedactsAndBoundsText(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	const secret = "s3cr3tvalue"
	mustRecordCronRun(t, store, CronRun{
		JobID: 1, Status: CronRunError, StartedAt: cronRunBase,
		Summary: "API_TOKEN=" + secret + " " + strings.Repeat("я", 2*MaxCronRunTextRunes),
		Error:   "password=" + secret,
	})
	runs, err := store.GetCronRuns(1, 1)
	if err != nil || len(runs) != 1 {
		t.Fatalf("GetCronRuns = %+v, %v", runs, err)
	}
	run := runs[0]
	if strings.Contains(run.Summary+run.Error, secret) {
		t.Fatalf("receipt leaks the secret: %+v", run)
	}
	if n := utf8.RuneCountInString(run.Summary); n != MaxCronRunTextRunes || !strings.HasSuffix(run.Summary, "…") {
		t.Fatalf("summary has %d runes, want %d with an ellipsis", n, MaxCronRunTextRunes)
	}
}

func TestRecordCronRunRejectsInvalidInput(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	for name, run := range map[string]CronRun{
		"no job":     {Status: CronRunOK, StartedAt: cronRunBase},
		"bad status": {JobID: 1, Status: "succeeded", StartedAt: cronRunBase},
		"no start":   {JobID: 1, Status: CronRunOK},
	} {
		if _, err := store.RecordCronRun(run); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := store.GetCronRuns(0, 5); err == nil {
		t.Error("GetCronRuns accepted job 0")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordCronRun(CronRun{JobID: 1, Status: CronRunOK, StartedAt: cronRunBase}); err == nil {
		t.Error("RecordCronRun on a closed store succeeded")
	}
	if _, err := store.GetLatestCronRunsByJob(); err == nil {
		t.Error("GetLatestCronRunsByJob on a closed store succeeded")
	}
}

func TestCronRunsArePrunedPerJob(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	mustRecordCronRun(t, store, CronRun{JobID: 2, Status: CronRunOK, StartedAt: cronRunBase})
	// Seed a full history in one statement; only the last insert goes through the API.
	if _, err := store.DB().Exec(`
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO cron_runs (job_id, started_at, finished_at, status, summary)
		SELECT 1, printf('2025-01-01T00:%02d:%02d.000000000Z', i / 60, i % 60), '2025-01-01T01:00:00.000000000Z', 'ok', 'seed ' || i FROM n
	`, MaxCronRunsPerJob); err != nil {
		t.Fatal(err)
	}
	mustRecordCronRun(t, store, CronRun{JobID: 1, Status: CronRunOK, StartedAt: cronRunBase, Summary: "newest"})

	runs, err := store.GetCronRuns(1, MaxCronRunsPerJob+50)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != MaxCronRunsPerJob || runs[0].Summary != "newest" || runs[len(runs)-1].Summary != "seed 2" {
		t.Fatalf("got %d runs, first %q, last %q", len(runs), runs[0].Summary, runs[len(runs)-1].Summary)
	}
	if runs, err := store.GetCronRuns(2, 5); err != nil || len(runs) != 1 {
		t.Fatalf("pruning touched another job: %+v, %v", runs, err)
	}
}

func TestDeleteCronJobRemovesItsReceipts(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	var ids [2]int64
	for i := range ids {
		id, err := store.SaveCronJob("0 0 9 * * *", "report", 42)
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
		mustRecordCronRun(t, store, CronRun{JobID: id, Status: CronRunOK, StartedAt: cronRunBase})
	}
	if err := store.DeleteCronJob(ids[0]); err != nil {
		t.Fatal(err)
	}
	latest, err := store.GetLatestCronRunsByJob()
	if _, kept := latest[ids[1]]; err != nil || len(latest) != 1 || !kept {
		t.Fatalf("latest after delete = %+v, %v; want only job %d", latest, err, ids[1])
	}
}

func TestCronRunsMigrationOnExistingDatabase(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "existing.db")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE cron_jobs (
			id INTEGER PRIMARY KEY AUTOINCREMENT, expression TEXT NOT NULL, task TEXT NOT NULL,
			chat_id INTEGER NOT NULL, next_run DATETIME, enabled INTEGER DEFAULT 1,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);
		INSERT INTO cron_jobs (expression, task, chat_id) VALUES ('0 0 9 * * *', 'old job', 42);
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// The second open re-runs the migrations over a table that has data.
	for i := 1; i <= 2; i++ {
		store, err := New(path)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		jobs, err := store.GetAllCronJobs()
		if err != nil || len(jobs) != 1 || jobs[0].Task != "old job" {
			t.Fatalf("open %d: jobs = %+v, %v", i, jobs, err)
		}
		mustRecordCronRun(t, store, CronRun{JobID: jobs[0].ID, Status: CronRunOK, StartedAt: cronRunBase})
		if runs, err := store.GetCronRuns(jobs[0].ID, 5); err != nil || len(runs) != i {
			t.Fatalf("open %d: %d runs, %v", i, len(runs), err)
		}
		var indexes int
		if err := store.DB().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_cron_runs_job_started'`).Scan(&indexes); err != nil || indexes != 1 {
			t.Fatalf("open %d: index count = %d, %v", i, indexes, err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
