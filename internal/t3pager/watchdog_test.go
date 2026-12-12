package t3pager

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func (h *harness) watchdogService(t *testing.T, complete Completer) {
	t.Helper()
	cfg, err := Config{Enabled: true, URL: "https://t3.test", TokenFile: "/x", ChatID: owner,
		Watchdog: true, WatchAllTopLevel: true, ThreadLink: "https://t3.test/env/{thread}"}.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(cfg, h.store, h.t3, h.tg)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetClock(func() time.Time { return h.now })
	svc.SetCompleter(complete)
	h.svc = svc
	h.t3.runs = map[string][]string{}
}

func strp(s string) *string { return &s }

// idleThread is a top-level thread whose run ended at `at`.
func idleThread(id, title, run string, at time.Time) Thread {
	t := thread(id, title, nil)
	t.Status = "completed"
	t.LatestRunID = run
	t.LatestRunCompletedAt = strp(at.UTC().Format(time.RFC3339Nano))
	return t
}

// verdicts answers the classifier from a list, recording prompts.
type verdicts struct {
	replies []string
	prompts []string
}

func (v *verdicts) complete(_ context.Context, _, user string) (string, error) {
	v.prompts = append(v.prompts, user)
	if len(v.replies) == 0 {
		return "", errors.New("no reply")
	}
	r := v.replies[0]
	v.replies = v.replies[1:]
	return r, nil
}

func TestWatchdogPagesProseAskOnce(t *testing.T) {
	h := newHarness(t)
	v := &verdicts{replies: []string{`{"kind":"ask","blocking":true,"ask_type":"action","ask":"Сыграй на пресетах LAT и напиши три точки, где слышна задержка."}`}}
	h.watchdogService(t, v.complete)
	h.t3.runs["mcp:asgard|run3"] = []string{"Пресеты готовы.", "Что от тебя: играй на LAT +0…+22 и напиши три точки."}
	h.snapshot(idleThread("mcp:asgard", "Тест задержки", "run3", h.now))

	h.advance(2 * time.Minute)
	if len(h.tg.sent) != 0 || len(v.prompts) != 0 {
		t.Fatalf("checked before the delay")
	}
	h.advance(90 * time.Second)
	if len(h.tg.sent) != 1 {
		t.Fatalf("want one ask page, got %d", len(h.tg.sent))
	}
	page := h.tg.sent[0]
	if !strings.Contains(page.Text, "Нужен ты") || !strings.Contains(page.Text, "Сыграй на пресетах") ||
		!strings.Contains(page.Text, "https://t3.test/env/mcp%3Aasgard") || len(page.Rows) != 1 || len(page.Rows[0]) != 1 || page.Rows[0][0].Text != "Готово" {
		t.Fatalf("page: %q rows=%d", page.Text, len(page.Rows))
	}
	if !strings.Contains(v.prompts[0], "Что от тебя: играй") {
		t.Fatalf("prompt lacks the message: %q", v.prompts[0])
	}
	for i := 0; i < 5; i++ {
		h.advance(5 * time.Minute)
	}
	if len(h.tg.sent) != 1 || len(v.prompts) != 1 || len(h.t3.messages) != 0 {
		t.Fatalf("repeated: pages=%d prompts=%d msgs=%d", len(h.tg.sent), len(v.prompts), len(h.t3.messages))
	}

	// A reply to the page goes into the thread as text.
	handled, toast := h.svc.HandleReply(context.Background(), owner, owner, page.ID, "8, 15, 22")
	if !handled || toast != "Отправлено в thread." || len(h.t3.messages) != 1 || !strings.Contains(h.t3.messages[0], "8, 15, 22") {
		t.Fatalf("reply: %v %q %v", handled, toast, h.t3.messages)
	}

	// Same ask again in a later run without the owner writing: not paged again.
	v.replies = []string{`{"kind":"ask","blocking":true,"ask":"Сыграй и напиши точки.","same_as_previous":true}`}
	h.t3.runs["mcp:asgard|run4"] = []string{"Жду три точки от тебя."}
	h.update(idleThread("mcp:asgard", "Тест задержки", "run4", h.now))
	h.advance(4 * time.Minute)
	if len(v.prompts) != 2 || !strings.Contains(v.prompts[1], "previous_ask:") || len(h.tg.sent) != 1 {
		t.Fatalf("dedup: prompts=%d sent=%d", len(v.prompts), len(h.tg.sent))
	}
}

func TestWatchdogNudgesThenEscalates(t *testing.T) {
	h := newHarness(t)
	v := &verdicts{replies: []string{
		`{"kind":"promise","waiting_for":"агент добивает тесты"}`,
		`{"kind":"promise","waiting_for":"дождусь агента"}`,
	}}
	h.watchdogService(t, v.complete)
	h.t3.runs["mcp:katana|r81"] = []string{"Что дальше, от тебя ничего не нужно: 1. Агент добивает…"}
	th := idleThread("mcp:katana", "Katana", "r81", h.now)
	h.snapshot(th)

	h.advance(4 * time.Minute) // classified: promise
	h.advance(5 * time.Minute)
	if len(h.t3.messages) != 0 {
		t.Fatalf("nudged too early")
	}
	h.advance(7 * time.Minute) // 16 min idle
	if len(h.t3.messages) != 1 || !strings.Contains(h.t3.messages[0], "mcp:katana|nudge:r81|") || !strings.Contains(h.t3.messages[0], "агент добивает тесты") {
		t.Fatalf("nudge: %v", h.t3.messages)
	}
	if len(h.tg.sent) != 0 {
		t.Fatalf("owner paged before the nudge had a chance")
	}
	h.advance(time.Minute)
	if len(h.t3.messages) != 1 {
		t.Fatalf("nudged twice")
	}

	// The nudge starts a run; it ends with another promise and stays idle.
	run := th
	run.Status, run.ActiveRunID, run.LatestRunID, run.LatestRunCompletedAt = "running", strp("r82"), "r82", nil
	h.update(run)
	h.advance(time.Minute)
	h.t3.runs["mcp:katana|r82"] = []string{"Продолжаю, дождусь агента."}
	h.update(idleThread("mcp:katana", "Katana", "r82", h.now))
	h.advance(4 * time.Minute)
	h.advance(12 * time.Minute)
	if len(h.t3.messages) != 1 {
		t.Fatalf("second nudge instead of a page: %v", h.t3.messages)
	}
	if len(h.tg.sent) != 1 || !strings.Contains(h.tg.sent[0].Text, "Стоит") || !strings.Contains(h.tg.sent[0].Text, "дождусь агента") {
		t.Fatalf("escalation page: %+v", h.tg.sent)
	}
	h.advance(30 * time.Minute)
	if len(h.tg.sent) != 1 {
		t.Fatalf("escalated twice")
	}
	// "Пнуть ещё раз" relays into the thread.
	if toast := h.press(h.tg.sent[0].Rows[0][0].Args); toast != "Отправлено в thread." || len(h.t3.messages) != 2 {
		t.Fatalf("press: %q %v", toast, h.t3.messages)
	}
}

func TestWatchdogEscalatesWhenNudgeIgnored(t *testing.T) {
	h := newHarness(t)
	v := &verdicts{replies: []string{`{"kind":"promise","waiting_for":"merge"}`}}
	h.watchdogService(t, v.complete)
	h.t3.runs["mcp:r|r1"] = []string{"Сейчас идёт merge…"}
	h.snapshot(idleThread("mcp:r", "Research", "r1", h.now))
	h.advance(4 * time.Minute)
	h.advance(12 * time.Minute)
	if len(h.t3.messages) != 1 {
		t.Fatalf("no nudge")
	}
	h.advance(10 * time.Minute)
	if len(h.tg.sent) != 0 {
		t.Fatalf("paged too early")
	}
	h.advance(6 * time.Minute)
	if len(h.tg.sent) != 1 || !strings.Contains(h.tg.sent[0].Text, "не начал работу") {
		t.Fatalf("want an ignored-nudge page: %+v", h.tg.sent)
	}
}

func TestWatchdogSkipsBusyChildrenSettledAndOld(t *testing.T) {
	h := newHarness(t)
	v := &verdicts{}
	h.watchdogService(t, v.complete)
	busy := idleThread("mcp:busy", "Busy", "b1", h.now)
	busy.BackgroundTasks = nil
	child := idleThread("thread:delegated-task:x", "Child", "c1", h.now)
	child.Lineage.ParentThreadID = strp("mcp:busy")
	settled := idleThread("mcp:settled", "Settled", "s1", h.now)
	settled.SettledAt = strp("2026-12-03T12:00:00Z")
	old := idleThread("mcp:old", "Old", "o1", h.now.Add(-5*time.Hour))
	h.t3.runs["mcp:busy|b1"] = []string{"Жду агента, вернусь."}
	h.snapshot(busy, child, settled, old)
	v.replies = []string{`{"kind":"promise","waiting_for":"агент"}`}
	h.advance(4 * time.Minute)
	if len(v.prompts) != 1 || !strings.Contains(v.prompts[0], "Жду агента") {
		t.Fatalf("only the eligible thread is read: %v", v.prompts)
	}
	// A delegated agent keeps it busy: no nudge however long it takes.
	busy.BackgroundTasks = []json.RawMessage{json.RawMessage(`{"kind":"subagent"}`)}
	h.update(busy)
	for i := 0; i < 6; i++ {
		h.advance(10 * time.Minute)
	}
	if len(h.t3.messages) != 0 {
		t.Fatalf("nudged a busy thread: %v", h.t3.messages)
	}
	// Tasks done, thread idle again: the stall clock starts from then.
	busy.BackgroundTasks = nil
	h.update(busy)
	h.advance(10 * time.Minute)
	if len(h.t3.messages) != 0 {
		t.Fatalf("nudged before stall_after from the last busy moment")
	}
	h.advance(10 * time.Minute)
	if len(h.t3.messages) != 1 {
		t.Fatalf("want a nudge after the tasks ended: %v", h.t3.messages)
	}
}

func TestWatchdogKeywordFallback(t *testing.T) {
	h := newHarness(t)
	h.watchdogService(t, nil)
	h.t3.runs["mcp:a|r1"] = []string{"Готово.\n\nЧто от тебя: нажми кнопку питания на Beam."}
	h.snapshot(idleThread("mcp:a", "A", "r1", h.now))
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 0 || len(h.t3.messages) != 0 {
		t.Fatalf("keyword mode must not page or nudge asks: %+v %v", h.tg.sent, h.t3.messages)
	}
	if v := keywordVerdict("Что дальше, от тебя ничего не нужно: агент добивает."); v.Kind != "promise" {
		t.Fatalf("no-ask promise: %+v", v)
	}
	if v := keywordVerdict("Готово, PR смержен."); v.Kind != "done" {
		t.Fatalf("done: %+v", v)
	}
	if v := keywordVerdict("Не всё готово, продолжаю — сборка в работе."); v.Kind != "promise" {
		t.Fatalf("negated finish: %+v", v)
	}
}

func TestParseVerdict(t *testing.T) {
	v, err := parseVerdict("```json\n{\"kind\":\"Ask\",\"ask\":\"x\"}\n```")
	if err != nil || v.Kind != "ask" || v.Ask != "x" {
		t.Fatalf("%+v %v", v, err)
	}
	if _, err := parseVerdict(`{"kind":"maybe"}`); err == nil {
		t.Fatal("unknown kind accepted")
	}
	if _, err := parseVerdict("no json"); err == nil {
		t.Fatal("no JSON accepted")
	}
}

func TestThreadLinkConfig(t *testing.T) {
	base := Config{Enabled: true, URL: "https://t3.test", TokenFile: "/x", ChatID: 1}
	for _, bad := range []string{"http://x/{thread}", "https://x/", "nope"} {
		c := base
		c.ThreadLink = bad
		if _, err := c.Resolve(); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	c := base
	c.StallAfter = "10s"
	if _, err := c.Resolve(); err == nil {
		t.Fatal("accepted a tiny stall_after")
	}
}

func TestWatchdogSelfAskNudgesThreadNotOwner(t *testing.T) {
	h := newHarness(t)
	v := &verdicts{replies: []string{
		`{"kind":"self","ask":"Закрой Katana Air Studio (⌘Q)."}`,
		`{"kind":"self","ask":"Закрой Katana Air Studio (⌘Q)."}`,
	}}
	h.watchdogService(t, v.complete)
	h.t3.runs["mcp:k|r1"] = []string{"Что от тебя: закрой Katana Air Studio (⌘Q)."}
	h.snapshot(idleThread("mcp:k", "Katana", "r1", h.now))
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 0 || len(h.t3.messages) != 1 || !strings.Contains(h.t3.messages[0], "сделай сам") {
		t.Fatalf("self ask: sent=%d msgs=%v", len(h.tg.sent), h.t3.messages)
	}
	// The agent insists after the nudge: now the owner hears about it.
	h.t3.runs["mcp:k|r2"] = []string{"Не могу закрыть, закрой сам."}
	h.update(idleThread("mcp:k", "Katana", "r2", h.now))
	h.advance(4 * time.Minute)
	if len(h.t3.messages) != 1 || len(h.tg.sent) != 1 || !strings.Contains(h.tg.sent[0].Text, "Нужен ты") {
		t.Fatalf("insisting self ask: msgs=%d sent=%+v", len(h.t3.messages), h.tg.sent)
	}
	// A third time, owner still silent: no new nudge, and the same ask is not paged again.
	v.replies = []string{`{"kind":"self","ask":"Закрой Katana Air Studio (⌘Q).","same_as_previous":true}`}
	h.t3.runs["mcp:k|r3"] = []string{"Всё ещё жду, закрой приложение."}
	h.update(idleThread("mcp:k", "Katana", "r3", h.now))
	h.advance(4 * time.Minute)
	if len(h.t3.messages) != 1 || len(h.tg.sent) != 1 {
		t.Fatalf("third self ask: msgs=%d sent=%d", len(h.t3.messages), len(h.tg.sent))
	}
}

func TestWatchdogStoppedWithoutBlockerNudgesAtOnce(t *testing.T) {
	h := newHarness(t)
	v := &verdicts{replies: []string{
		`{"kind":"stopped","waiting_for":"на ночь больше ничего не запущено"}`,
		`{"kind":"stopped","waiting_for":"жду утра"}`,
	}}
	h.watchdogService(t, v.complete)
	h.t3.runs["mcp:k|r1"] = []string{"На ночь больше ничего не запущено."}
	h.snapshot(idleThread("mcp:k", "Katana", "r1", h.now))
	h.advance(4 * time.Minute)
	if len(h.t3.messages) != 1 || !strings.Contains(h.t3.messages[0], "не настоящий блокер") {
		t.Fatalf("stopped: %v", h.t3.messages)
	}
	h.t3.runs["mcp:k|r2"] = []string{"Жду утра."}
	h.update(idleThread("mcp:k", "Katana", "r2", h.now))
	h.advance(4 * time.Minute)
	if len(h.t3.messages) != 1 || len(h.tg.sent) != 1 || !strings.Contains(h.tg.sent[0].Text, "Стоит") {
		t.Fatalf("stopped again: msgs=%d sent=%+v", len(h.t3.messages), h.tg.sent)
	}
	if v := keywordVerdict("Все задачи выполнены, ничего не запущено."); v.Kind != "done" {
		t.Fatalf("finished report taken as a stop: %+v", v)
	}
	if v := keywordVerdict("На ночь больше ничего не запущено, продолжу утром."); v.Kind != "stopped" {
		t.Fatalf("keyword stopped: %+v", v)
	}
}

func TestWatchdogDecisionAskGetsYesNoButtons(t *testing.T) {
	h := newHarness(t)
	v := &verdicts{replies: []string{`{"kind":"ask","blocking":true,"ask_type":"decision","options":["Влить","Не вливать"],"ask":"Влить PR #3500 — DoH-фолбэк для updater? Review пройден."}`}}
	h.watchdogService(t, v.complete)
	h.t3.runs["mcp:o|r1"] = []string{"PR #3500 готов. Поставь OLEG-OK a667a854, чтобы влить."}
	h.snapshot(idleThread("mcp:o", "Okilum manager", "r1", h.now))
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 1 {
		t.Fatalf("want one page, got %d", len(h.tg.sent))
	}
	row := h.tg.sent[0].Rows[0]
	if len(row) != 2 || row[0].Text != "Влить" || row[1].Text != "Не вливать" {
		t.Fatalf("buttons: %+v", row)
	}
	if toast := h.press(row[0].Args); toast != "Отправлено в thread." || len(h.t3.messages) != 1 ||
		!strings.Contains(h.t3.messages[0], "«Влить»") || !strings.Contains(h.t3.messages[0], "Влить PR #3500") {
		t.Fatalf("press: %q %v", toast, h.t3.messages)
	}
	if !strings.Contains(v.prompts[0], "OLEG-OK") {
		t.Fatalf("prompt lacks the message")
	}
}

func TestWatchdogNeverPagesConditionalOrNonBlocking(t *testing.T) {
	h := newHarness(t)
	v := &verdicts{replies: []string{
		`{"kind":"ask","blocking":true,"ask_type":"action","ask":"Если телефон не видит Beam, выключи его, выдерни USB и подключи снова."}`,
		`{"kind":"ask","blocking":false,"ask_type":"action","ask":"Проверь при случае звук."}`,
	}}
	h.watchdogService(t, v.complete)
	h.t3.runs["mcp:k|r1"] = []string{"Если телефон не видит Beam, выключи его, выдерни USB, подожди 10 секунд и подключи снова."}
	h.t3.runs["mcp:j|r1"] = []string{"Можешь при случае проверить звук."}
	h.snapshot(idleThread("mcp:k", "Katana", "r1", h.now), idleThread("mcp:j", "J", "r1", h.now))
	h.advance(4 * time.Minute)
	if len(v.prompts) != 2 || len(h.tg.sent) != 0 || len(h.t3.messages) != 0 {
		t.Fatalf("conditional or non-blocking text paged: prompts=%d sent=%+v msgs=%v", len(v.prompts), h.tg.sent, h.t3.messages)
	}
}

func TestWatchdogNoiseBudget(t *testing.T) {
	h := newHarness(t)
	ask := `{"kind":"ask","blocking":true,"ask_type":"action","ask":"Сыграй тест %d."}`
	v := &verdicts{}
	for i := 0; i < 10; i++ {
		v.replies = append(v.replies, strings.ReplaceAll(ask, "%d", string(rune('0'+i))))
	}
	h.watchdogService(t, v.complete)
	// Two asks from one thread within an hour: the second is held.
	h.t3.runs["mcp:a|r1"] = []string{"Сыграй тест 0."}
	h.snapshot(idleThread("mcp:a", "A", "r1", h.now))
	h.advance(4 * time.Minute)
	h.t3.runs["mcp:a|r2"] = []string{"Сыграй тест 1."}
	h.update(idleThread("mcp:a", "A", "r2", h.now))
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 1 {
		t.Fatalf("per-thread hour cap: %d", len(h.tg.sent))
	}
	// Seven more threads: only the day cap (6) gets through overall.
	for i := 0; i < 7; i++ {
		id := "mcp:t" + string(rune('a'+i))
		h.t3.runs[id+"|r1"] = []string{"Сыграй тест."}
		h.update(idleThread(id, "T", "r1", h.now))
	}
	for i := 0; i < 3; i++ {
		h.advance(4 * time.Minute)
	}
	if len(h.tg.sent) != 6 {
		t.Fatalf("day cap: %d", len(h.tg.sent))
	}
	held, _ := h.store.Pages(h.now.Add(-time.Hour), PageHeld)
	if len(held) != 3 {
		t.Fatalf("held for the summary: %d", len(held))
	}
}

func TestWatchdogOnlyLimitsToListedThreads(t *testing.T) {
	h := newHarness(t)
	cfg, err := Config{Enabled: true, URL: "https://t3.test", TokenFile: "/x", ChatID: owner, Watchdog: true,
		WatchdogOnly: []string{"mcp:drill"}}.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	svc, _ := New(cfg, h.store, h.t3, h.tg)
	svc.SetClock(func() time.Time { return h.now })
	v := &verdicts{replies: []string{`{"kind":"done"}`}}
	svc.SetCompleter(v.complete)
	h.svc = svc
	h.t3.runs = map[string][]string{"mcp:drill|r1": {"x"}, "mcp:other|r1": {"y"}}
	h.snapshot(idleThread("mcp:drill", "Drill", "r1", h.now), idleThread("mcp:other", "Other", "r1", h.now))
	h.advance(4 * time.Minute)
	if len(v.prompts) != 1 || !strings.Contains(v.prompts[0], "Drill") {
		t.Fatalf("watchdog_only: %v", v.prompts)
	}
}

func TestWatchdogRetryRespectsBudget(t *testing.T) {
	h := newHarness(t)
	v := &verdicts{replies: []string{
		`{"kind":"ask","blocking":true,"ask_type":"action","ask":"Сыграй тест A."}`,
		`{"kind":"ask","blocking":true,"ask_type":"action","ask":"Сыграй тест B."}`,
	}}
	h.watchdogService(t, v.complete)
	h.tg.failOn[1] = true // the first send fails and stays queued
	h.t3.runs["mcp:a|r1"] = []string{"Сыграй тест A."}
	h.snapshot(idleThread("mcp:a", "A", "r1", h.now))
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 0 {
		t.Fatalf("first send should have failed")
	}
	h.t3.runs["mcp:a|r2"] = []string{"Сыграй тест B."}
	h.update(idleThread("mcp:a", "A", "r2", h.now))
	h.advance(4 * time.Minute) // B is sent; A's retry must now be held
	h.advance(time.Minute)
	if len(h.tg.sent) != 1 {
		t.Fatalf("retry bypassed the per-thread budget: %d sent", len(h.tg.sent))
	}
}
