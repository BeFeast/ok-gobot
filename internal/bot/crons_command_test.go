package bot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"ok-gobot/internal/cron"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/tools"
)

// cronsStubScheduler implements the read side of tools.CronScheduler; the
// embedded nil interface panics on any other call.
type cronsStubScheduler struct {
	tools.CronScheduler
	jobs      []storage.CronJob
	next      map[int64]time.Time
	runs      map[int64][]storage.CronRun
	latestErr error
	limit     int
}

func (s *cronsStubScheduler) ListAllJobs() ([]storage.CronJob, error) { return s.jobs, nil }

func (s *cronsStubScheduler) GetNextRun(id int64) (time.Time, error) {
	if next, ok := s.next[id]; ok {
		return next, nil
	}
	return time.Time{}, errors.New("job not found")
}

func (s *cronsStubScheduler) GetCronRuns(id int64, limit int) ([]storage.CronRun, error) {
	s.limit = limit
	runs := s.runs[id]
	return runs[:min(limit, len(runs))], nil
}

func (s *cronsStubScheduler) GetLatestCronRunsByJob() (map[int64]storage.CronRun, error) {
	latest := map[int64]storage.CronRun{}
	for id, runs := range s.runs {
		latest[id] = runs[0]
	}
	return latest, s.latestErr
}

const cronsChat = int64(5150) // the chat of dmContext

var cronsTime = time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)

func runCrons(t *testing.T, b *Bot, payload string) []string {
	t.Helper()
	c := dmContext(1, "/crons "+payload)
	c.msg.Payload = payload
	if err := b.handleCronsCommand(c); err != nil {
		t.Fatalf("/crons %s: %v", payload, err)
	}
	for _, text := range c.sent {
		if n := len(utf16.Encode([]rune(text))); n == 0 || n > 4096 {
			t.Fatalf("message size %d is outside Telegram's limits", n)
		}
	}
	return c.sent
}

func assertContains(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

func TestCronsCommandEmptyAndUnconfigured(t *testing.T) {
	if got := runCrons(t, &Bot{}, ""); !strings.Contains(got[0], "not configured") {
		t.Fatalf("no scheduler: %q", got)
	}
	// Another chat's job is not listed and does not count.
	b := &Bot{scheduler: &cronsStubScheduler{jobs: []storage.CronJob{{ID: 1, ChatID: 7, Task: "private"}}}}
	if got := runCrons(t, b, ""); len(got) != 1 || !strings.Contains(got[0], "No scheduled jobs") {
		t.Fatalf("empty list: %q", got)
	}
}

func TestCronsCommandListsJobsWithReceipts(t *testing.T) {
	next := cronsTime.Add(24 * time.Hour)
	b := &Bot{scheduler: &cronsStubScheduler{
		jobs: []storage.CronJob{
			{ID: 1, ChatID: cronsChat, Enabled: true, Expression: "0 0 9 * * *", Task: "morning\nreport " + strings.Repeat("x", 200)},
			{ID: 2, ChatID: cronsChat, Enabled: false, Expression: "0 0 10 * * *", Task: "paused task"},
			{ID: 3, ChatID: cronsChat, Enabled: true, Expression: "0 0 11 * * *", Type: "exec", Task: "API_TOKEN=s3cr3tvalue ./sync.sh"},
			{ID: 4, ChatID: 7, Enabled: true, Task: "other chat"},
			{ID: 5, ChatID: 0, Enabled: true, Task: "console job"},
		},
		next: map[int64]time.Time{1: next},
		runs: map[int64][]storage.CronRun{
			1: {{Status: storage.CronRunOK, Delivered: true, StartedAt: cronsTime}},
			2: {{Status: storage.CronRunError, StartedAt: cronsTime}},
		},
	}}
	got := runCrons(t, b, "")
	if len(got) != 1 {
		t.Fatalf("sent %d messages, want 1", len(got))
	}
	at := cronsTime.Local().Format(cronsTimeLayout)
	blocks := strings.Split(got[0], "\n\n")
	if len(blocks) != 5 {
		t.Fatalf("got %d blocks, want a header, 3 jobs and a hint:\n%s", len(blocks), got[0])
	}
	assertContains(t, blocks[1], "#1 ✅ enabled", "morning report xx", "…", "schedule: 0 0 9 * * *",
		"next run: "+next.Local().Format(cronsTimeLayout), "last run: ok at "+at+", delivered: yes")
	assertContains(t, blocks[2], "#2 ⏸️ disabled", "paused task", "last run: error at "+at+", delivered: no")
	// Enabled in the database but absent from the live schedule.
	assertContains(t, blocks[3], "#3 ⚠️ enabled [exec]", "./sync.sh", "next run: not scheduled", "last run: never")
	if strings.Contains(got[0], "s3cr3tvalue") {
		t.Fatal("task preview leaks a secret")
	}

	// The operator's private chat also sees the console jobs of chat 0.
	b.adminID = cronsChat
	text := strings.Join(runCrons(t, b, ""), "\n")
	assertContains(t, text, "console job")
	if strings.Contains(text, "other chat") {
		t.Fatal("list shows another chat's job")
	}
}

func TestCronsCommandReportsUnavailableReceipts(t *testing.T) {
	b := &Bot{scheduler: &cronsStubScheduler{
		jobs:      []storage.CronJob{{ID: 1, ChatID: cronsChat, Task: "report"}},
		latestErr: errors.New("disk error"),
	}}
	text := runCrons(t, b, "")[0]
	assertContains(t, text, "#1", "receipts unavailable")
	if strings.Contains(text, "never") {
		t.Fatal("a failed lookup is shown as a job that never ran")
	}
}

func TestCronsCommandSplitsLongList(t *testing.T) {
	stub := &cronsStubScheduler{}
	for id := int64(1); id <= 60; id++ {
		stub.jobs = append(stub.jobs, storage.CronJob{ID: id, ChatID: cronsChat, Expression: "0 0 9 * * *", Task: strings.Repeat("🦞", 100)})
	}
	got := runCrons(t, &Bot{scheduler: stub}, "")
	if len(got) < 2 {
		t.Fatalf("sent %d message(s), want the list split", len(got))
	}
	text := strings.Join(got, "\n")
	for id := 1; id <= 60; id++ {
		assertContains(t, text, fmt.Sprintf("#%d ", id))
	}
}

func TestCronsCommandHistory(t *testing.T) {
	stub := &cronsStubScheduler{
		jobs: []storage.CronJob{
			{ID: 1, ChatID: cronsChat, Task: "report"}, {ID: 2, ChatID: cronsChat, Task: "new job"}, {ID: 3, ChatID: 7, Task: "other chat"},
		},
		runs: map[int64][]storage.CronRun{1: {
			{Status: storage.CronRunOK, Delivered: true, StartedAt: cronsTime, FinishedAt: cronsTime.Add(1500 * time.Millisecond), Summary: "all good"},
			{Status: storage.CronRunOK, StartedAt: cronsTime, Error: "not delivered: chat blocked"},
			{Status: storage.CronRunTimeout, StartedAt: cronsTime},
			{Status: storage.CronRunSkipped, StartedAt: cronsTime},
			{Status: storage.CronRunError, StartedAt: cronsTime, Error: "model down"},
			{Status: storage.CronRunOK, StartedAt: cronsTime, Summary: "sixth run"},
		}},
	}
	b := &Bot{scheduler: stub}
	for _, payload := range []string{"1", "#1", "history 1"} {
		text := runCrons(t, b, payload)[0]
		assertContains(t, text, "#1 ", "Last 5 run(s)", "✅ ok at", "delivered: yes, took 1.5s", "all good",
			"⚠️ ok at", "chat blocked", "⏰ timeout at", "⏭️ skipped at", "❌ error at", "model down")
		if strings.Contains(text, "sixth run") || stub.limit != 5 {
			t.Fatalf("history is not limited to 5 runs (limit=%d):\n%s", stub.limit, text)
		}
	}
	assertContains(t, runCrons(t, b, "2")[0], "new job", "No runs recorded yet")
	for _, payload := range []string{"3", "99"} {
		if got := runCrons(t, b, payload)[0]; got != "Job #"+payload+" not found in this chat." {
			t.Fatalf("/crons %s = %q", payload, got)
		}
	}
	for _, payload := range []string{"abc", "-1", "history", "1 2"} {
		assertContains(t, runCrons(t, b, payload)[0], "Usage: /crons")
	}
}

func TestCronsCommandIsListed(t *testing.T) {
	c := dmContext(1, "/commands")
	if err := (&Bot{}).handleCommandsCommand(c); err != nil {
		t.Fatal(err)
	}
	assertContains(t, c.sent[0], "/crons")
}

func TestRunCronTaskReportsLostOutput(t *testing.T) {
	tg := newFakeTelegramAPI(t)
	tg.rejectRequest = func(req telegramRequest) (int, string) {
		if req.Method == "sendMessage" {
			return http.StatusForbidden, "Forbidden: bot was blocked by the user"
		}
		return 0, ""
	}
	b, _ := newChatPolicyTestBot(t, tg, "standby")
	err := b.RunCronTask(context.Background(), 99, "scheduled question", nil)
	var lost *cron.OutputDeliveryError
	if !errors.As(err, &lost) || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("RunCronTask = %v, want an OutputDeliveryError with Telegram's reason", err)
	}
}
