package t3pager

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

type fakeT3 struct {
	mu         sync.Mutex
	details    map[string]RequestDetail
	responds   []map[string]any
	messages   []string
	respondErr error
}

func (f *fakeT3) SubscribeShell(ctx context.Context, _ func(ShellEvent)) error {
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeT3) Request(_ context.Context, threadID, requestID string) (RequestDetail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.details[requestID]
	if !ok {
		return RequestDetail{}, sql.ErrNoRows
	}
	d.ThreadID, d.RequestID = threadID, requestID
	return d, nil
}

func (f *fakeT3) Respond(_ context.Context, threadID, requestID string, answers map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.respondErr != nil {
		return f.respondErr
	}
	f.responds = append(f.responds, map[string]any{"thread": threadID, "request": requestID, "answers": answers})
	return nil
}

func (f *fakeT3) Message(_ context.Context, threadID, text, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = append(f.messages, threadID+"|"+key+"|"+text)
	return nil
}

type sent struct {
	ID   int
	Text string
	Rows [][]Button
}

type fakeTG struct {
	mu    sync.Mutex
	next  int
	sent  []sent
	edits map[int]sent
}

func (f *fakeTG) Send(_ int64, text string, rows [][]Button) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	f.sent = append(f.sent, sent{ID: f.next, Text: text, Rows: rows})
	return f.next, nil
}

func (f *fakeTG) Edit(_ int64, id int, text string, rows [][]Button) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.edits == nil {
		f.edits = map[int]sent{}
	}
	f.edits[id] = sent{ID: id, Text: text, Rows: rows}
	return nil
}

const owner = int64(4242)

type harness struct {
	svc   *Service
	t3    *fakeT3
	tg    *fakeTG
	store *Store
	now   time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	store, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Config{Enabled: true, URL: "http://t3.test", TokenFile: "/x", ChatID: owner,
		Threads: []string{"assistant"}, TitlePatterns: []string{"(?i)manager"}, DailySummary: "08:00"}.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t3: &fakeT3{details: map[string]RequestDetail{}}, tg: &fakeTG{}, store: store,
		now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	h.svc, err = New(cfg, store, h.t3, h.tg)
	if err != nil {
		t.Fatal(err)
	}
	h.svc.SetClock(func() time.Time { return h.now })
	return h
}

func thread(id, title string, pending *PendingRequest) Thread {
	return Thread{ID: id, ProjectID: "p1", Title: title, Pending: pending, UpdatedAt: "2026-12-03T11:59:00Z"}
}

func (h *harness) snapshot(ts ...Thread) {
	h.svc.HandleEvent(ShellEvent{Kind: "snapshot", Snapshot: &Shell{Threads: ts, Projects: []Project{{ID: "p1", Title: "Proj"}}}})
}

func (h *harness) update(t Thread) { h.svc.HandleEvent(ShellEvent{Kind: "thread.updated", Thread: &t}) }

func (h *harness) advance(d time.Duration) {
	h.now = h.now.Add(d)
	h.svc.Tick(context.Background())
}

func pending(id string, at time.Time) *PendingRequest {
	return &PendingRequest{ID: id, Kind: KindUserInput, CreatedAt: at}
}

func question(id string, multi bool, labels ...string) Question {
	q := Question{ID: id, Header: "H", Question: "Q " + id + "?", Multi: multi}
	for _, l := range labels {
		q.Options = append(q.Options, Option{Label: l, Description: "d " + l})
	}
	return q
}

func cardArgs(t *testing.T, b Button) []string {
	t.Helper()
	return b.Args
}

func TestQuestionPagedAfterDelayAndAnsweredByButton(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = RequestDetail{Kind: KindUserInput, Status: "pending", Capability: CapabilityLive,
		Questions: []Question{question("Which?", false, "Merge", "Later")}}
	h.snapshot(thread("m1", "Okilum manager", pending("r1", h.now)))

	h.advance(2 * time.Minute)
	if len(h.tg.sent) != 0 {
		t.Fatalf("paged before the delay: %+v", h.tg.sent)
	}
	h.advance(90 * time.Second)
	if len(h.tg.sent) != 1 {
		t.Fatalf("want one card, got %d", len(h.tg.sent))
	}
	card := h.tg.sent[0]
	if !strings.Contains(card.Text, "Proj · Okilum manager") || !strings.Contains(card.Text, "Q Which??") || len(card.Rows) != 2 {
		t.Fatalf("card: %q rows=%d", card.Text, len(card.Rows))
	}
	h.advance(time.Minute)
	if len(h.tg.sent) != 1 {
		t.Fatalf("card sent twice")
	}
	toast := h.svc.HandleCallback(context.Background(), owner, owner, cardArgs(t, card.Rows[0][0]))
	if toast != "Ответ отправлен." {
		t.Fatalf("toast %q", toast)
	}
	if len(h.t3.responds) != 1 {
		t.Fatalf("responds: %+v", h.t3.responds)
	}
	got := h.t3.responds[0]["answers"].(map[string]any)
	if got["Which?"] != "Merge" || h.t3.responds[0]["request"] != "r1" || h.t3.responds[0]["thread"] != "m1" {
		t.Fatalf("answers %+v", h.t3.responds[0])
	}
	if e := h.tg.edits[card.ID]; !strings.Contains(e.Text, "✅ Ответ: Merge") || len(e.Rows) != 0 {
		t.Fatalf("edit %+v", e)
	}
	// T3 then reports the request resolved: no "closed" edit over the answer.
	h.update(thread("m1", "Okilum manager", nil))
	if e := h.tg.edits[card.ID]; strings.Contains(e.Text, "Закрыт") {
		t.Fatalf("answered card overwritten: %q", e.Text)
	}
	if again := h.svc.HandleCallback(context.Background(), owner, owner, cardArgs(t, card.Rows[1][0])); again != "Вопрос уже закрыт." {
		t.Fatalf("second press: %q", again)
	}
}

func TestAnsweredInT3BeforeDelayIsNeverPaged(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = RequestDetail{Status: "pending", Questions: []Question{question("q", false, "A")}}
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.advance(time.Minute)
	h.update(thread("assistant", "Ассистент", nil))
	h.advance(5 * time.Minute)
	if len(h.tg.sent) != 0 {
		t.Fatalf("paged an answered question: %+v", h.tg.sent)
	}
	r, _ := h.store.Request("r1")
	if r.Status != ReqClosed {
		t.Fatalf("status %s", r.Status)
	}
}

func TestClosedInT3AfterPageEditsCard(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = RequestDetail{Status: "pending", Capability: CapabilityLive, Questions: []Question{question("q", false, "A")}}
	h.snapshot(thread("m1", "X manager", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 1 {
		t.Fatalf("not paged")
	}
	h.update(thread("m1", "X manager", nil))
	e := h.tg.edits[h.tg.sent[0].ID]
	if !strings.Contains(e.Text, "Закрыт в T3") || len(e.Rows) != 0 {
		t.Fatalf("edit %+v", e)
	}
}

func TestUnwatchedAndChildThreadsAreIgnored(t *testing.T) {
	h := newHarness(t)
	parent := "m1"
	child := thread("c1", "Worker manager helper", pending("r2", h.now))
	child.Lineage.ParentThreadID = &parent
	h.snapshot(thread("w1", "Okilum #12 worker", pending("r1", h.now)), child,
		thread("thread:delegated-task:x", "delegated manager", pending("r3", h.now)))
	h.advance(10 * time.Minute)
	if len(h.tg.sent) != 0 {
		t.Fatalf("paged unwatched threads: %+v", h.tg.sent)
	}
}

func TestShowstopperPageWatchesThread(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = RequestDetail{Status: "pending", Capability: CapabilityLive, Questions: []Question{question("q", false, "A")}}
	h.snapshot(thread("w1", "Okilum #12 worker", pending("r1", h.now)))
	res, err := h.svc.Notify(NotifyRequest{ThreadID: "w1", Level: "showstopper", Text: "cause found"})
	if err != nil || res.Status != PageSent {
		t.Fatalf("notify %+v %v", res, err)
	}
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 2 || !strings.Contains(h.tg.sent[0].Text, "Showstopper") || !strings.Contains(h.tg.sent[1].Text, "❓") {
		t.Fatalf("sent %+v", h.tg.sent)
	}
}

func TestMultiSelectAndMultiQuestion(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = RequestDetail{Status: "pending", Capability: CapabilityLive,
		Questions: []Question{question("first", true, "A", "B", "C"), question("second", false, "X", "Y")}}
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 2 {
		t.Fatalf("want two cards, got %d", len(h.tg.sent))
	}
	first, second := h.tg.sent[0], h.tg.sent[1]
	if len(first.Rows) != 4 || first.Rows[3][0].Text != "Готово" {
		t.Fatalf("multi rows %+v", first.Rows)
	}
	ctx := context.Background()
	if msg := h.svc.HandleCallback(ctx, owner, owner, first.Rows[3][0].Args); !strings.Contains(msg, "хотя бы") {
		t.Fatalf("empty done: %q", msg)
	}
	h.svc.HandleCallback(ctx, owner, owner, first.Rows[2][0].Args)
	h.svc.HandleCallback(ctx, owner, owner, first.Rows[0][0].Args)
	if e := h.tg.edits[first.ID]; !strings.HasPrefix(e.Rows[0][0].Text, "☑️") || !strings.HasPrefix(e.Rows[1][0].Text, "⬜") {
		t.Fatalf("toggle view %+v", e.Rows)
	}
	if msg := h.svc.HandleCallback(ctx, owner, owner, first.Rows[3][0].Args); !strings.Contains(msg, "Осталось вопросов: 1") {
		t.Fatalf("partial: %q", msg)
	}
	if len(h.t3.responds) != 0 {
		t.Fatalf("responded before all answers")
	}
	handled, msg := h.svc.HandleReply(ctx, owner, owner, second.ID, "  своё  ")
	if !handled || msg != "Ответ отправлен." {
		t.Fatalf("reply %v %q", handled, msg)
	}
	got := h.t3.responds[0]["answers"].(map[string]any)
	if got["first"] != "A, C" || got["second"] != "своё" {
		t.Fatalf("answers %+v", got)
	}
}

func TestRejectedRespondClosesAndFailedRespondAllowsRetry(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = RequestDetail{Status: "pending", Capability: CapabilityLive, Questions: []Question{question("q", false, "A")}}
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	args := h.tg.sent[0].Rows[0][0].Args
	h.t3.respondErr = context.DeadlineExceeded
	if msg := h.svc.HandleCallback(context.Background(), owner, owner, args); !strings.Contains(msg, "ещё раз") {
		t.Fatalf("failure toast %q", msg)
	}
	h.t3.respondErr = ErrRejected
	if msg := h.svc.HandleCallback(context.Background(), owner, owner, args); msg != "Вопрос уже закрыт в T3." {
		t.Fatalf("rejected toast %q", msg)
	}
}

func TestMessageCapabilityAndUserOnly(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = RequestDetail{Status: "pending", Capability: CapabilityMessage, Questions: []Question{question("q", false, "A")}}
	uo := pending("r2", h.now)
	uo.UserOnly = true
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)), thread("m2", "Y manager", uo))
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 2 {
		t.Fatalf("sent %d", len(h.tg.sent))
	}
	var notice, card sent
	for _, s := range h.tg.sent {
		if len(s.Rows) == 0 {
			notice = s
		} else {
			card = s
		}
	}
	if !strings.Contains(notice.Text, "только для тебя") {
		t.Fatalf("user-only notice %q", notice.Text)
	}
	if handled, msg := h.svc.HandleReply(context.Background(), owner, owner, notice.ID, "x"); !handled || !strings.Contains(msg, "только в T3") {
		t.Fatalf("reply to notice %v %q", handled, msg)
	}
	h.svc.HandleCallback(context.Background(), owner, owner, card.Rows[0][0].Args)
	if len(h.t3.responds) != 0 || len(h.t3.messages) != 1 || !strings.Contains(h.t3.messages[0], "→ A") {
		t.Fatalf("message capability: responds=%v messages=%v", h.t3.responds, h.t3.messages)
	}
}

func TestStrangersCannotPressOrReply(t *testing.T) {
	h := newHarness(t)
	if msg := h.svc.HandleCallback(context.Background(), 1, owner, []string{"a", "1", "0"}); msg != "Недоступно." {
		t.Fatalf("stranger: %q", msg)
	}
	if handled, _ := h.svc.HandleReply(context.Background(), 1, 1, 5, "x"); handled {
		t.Fatalf("stranger reply handled")
	}
}

func TestMilestoneIntervalMergesAndActionRelays(t *testing.T) {
	h := newHarness(t)
	h.snapshot(thread("m1", "Okilum manager", nil))
	r1, _ := h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: "milestone", Text: "build 1 ready"})
	r2, _ := h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: "milestone", Text: "tests green"})
	r3, _ := h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: "artifact", Text: "page"})
	if r1.Status != PageSent || r2.Status != PageQueued || r3.Status != PageQueued {
		t.Fatalf("statuses %v %v %v", r1, r2, r3)
	}
	dup, _ := h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: "milestone", Text: "x", Key: "k"})
	again, _ := h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: "milestone", Text: "x", Key: "k"})
	if again.Status != "duplicate" || again.ID != dup.ID {
		t.Fatalf("dup %+v %+v", dup, again)
	}
	h.advance(11 * time.Minute)
	if len(h.tg.sent) != 2 || !strings.Contains(h.tg.sent[1].Text, "• tests green") || !strings.Contains(h.tg.sent[1].Text, "• page") {
		t.Fatalf("merged %+v", h.tg.sent)
	}
	act, err := h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: "milestone", Text: "PR ready", Actions: []string{"Merge", "Позже"}})
	if err != nil || act.Status != PageSent {
		t.Fatalf("action page %+v %v", act, err)
	}
	last := h.tg.sent[len(h.tg.sent)-1]
	if len(last.Rows) != 1 || len(last.Rows[0]) != 2 {
		t.Fatalf("action rows %+v", last.Rows)
	}
	if msg := h.svc.HandleCallback(context.Background(), owner, owner, last.Rows[0][0].Args); msg != "Отправлено в thread." {
		t.Fatalf("press %q", msg)
	}
	if msg := h.svc.HandleCallback(context.Background(), owner, owner, last.Rows[0][1].Args); msg != "Уже отправлено." {
		t.Fatalf("second press %q", msg)
	}
	if len(h.t3.messages) != 1 || !strings.HasPrefix(h.t3.messages[0], "m1|page:") || !strings.Contains(h.t3.messages[0], "«Merge»") {
		t.Fatalf("relay %v", h.t3.messages)
	}
}

func TestHourlyCapHoldsMilestonesButNotShowstoppers(t *testing.T) {
	h := newHarness(t)
	h.svc.cfg.MaxPerHour = 2
	for i := 0; i < 4; i++ {
		h.svc.Notify(NotifyRequest{ThreadID: "t" + strconv.Itoa(i), Level: "milestone", Text: "m"})
	}
	ss, _ := h.svc.Notify(NotifyRequest{ThreadID: "t9", Level: "showstopper", Text: "fix pushed"})
	if ss.Status != PageSent {
		t.Fatalf("showstopper %v", ss)
	}
	overflow := 0
	for _, s := range h.tg.sent {
		if strings.Contains(s.Text, "Слишком много") {
			overflow++
		}
	}
	if overflow != 1 || len(h.tg.sent) != 4 {
		t.Fatalf("sent %d overflow %d: %+v", len(h.tg.sent), overflow, h.tg.sent)
	}
}

func TestDailySummary(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = RequestDetail{Status: "pending", Capability: CapabilityLive, Questions: []Question{question("q", false, "A")}}
	reset := h.now.Add(2 * time.Hour).Format(time.RFC3339)
	limited := thread("l1", "Toroid #1", nil)
	limited.UsageLimitResetAt = &reset
	limited.ModelSelection.Model = "model-a"
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)), limited)
	h.advance(4 * time.Minute)
	h.svc.Notify(NotifyRequest{ThreadID: "assistant", Level: "milestone", Text: "deployed v1\nmore"})
	before := len(h.tg.sent)
	if err := h.svc.SendSummary(context.Background()); err != nil {
		t.Fatal(err)
	}
	summary := h.tg.sent[before]
	for _, want := range []string{"Сводка", "Proj · Ассистент", "deployed v1", "usage_limit: model-a — threads: 1"} {
		if !strings.Contains(summary.Text, want) {
			t.Fatalf("summary lacks %q: %s", want, summary.Text)
		}
	}
	if strings.Contains(summary.Text, "more") {
		t.Fatalf("summary should show first lines only")
	}
	resent := h.tg.sent[before+1]
	if len(resent.Rows) != 1 {
		t.Fatalf("open question not re-sent with buttons: %+v", resent)
	}
	if msg := h.svc.HandleCallback(context.Background(), owner, owner, h.tg.sent[0].Rows[0][0].Args); msg != "Ответ отправлен." {
		t.Fatalf("old card button: %q", msg)
	}
}

func TestRestartKeepsStateAndReconciles(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = RequestDetail{Status: "pending", Capability: CapabilityLive, Questions: []Question{question("q", false, "A")}}
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	svc2, err := New(h.svc.cfg, h.store, h.t3, h.tg)
	if err != nil {
		t.Fatal(err)
	}
	svc2.SetClock(func() time.Time { return h.now })
	svc2.HandleEvent(ShellEvent{Kind: "snapshot", Snapshot: &Shell{Threads: []Thread{thread("assistant", "Ассистент", pending("r1", h.now.Add(-4*time.Minute)))}}})
	svc2.Tick(context.Background())
	if len(h.tg.sent) != 1 {
		t.Fatalf("re-paged after restart: %d", len(h.tg.sent))
	}
	svc2.HandleEvent(ShellEvent{Kind: "snapshot", Snapshot: &Shell{Threads: []Thread{thread("other", "o", nil)}}})
	if e := h.tg.edits[h.tg.sent[0].ID]; !strings.Contains(e.Text, "Закрыт в T3") {
		t.Fatalf("thread missing from snapshot not closed: %+v", e)
	}
}

func TestNotifyHTTP(t *testing.T) {
	h := newHarness(t)
	srv := httptest.NewServer(h.svc.Handler("secret"))
	defer srv.Close()
	post := func(token, body string) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+NotifyPath, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	if code, _ := post("wrong", `{}`); code != http.StatusUnauthorized {
		t.Fatalf("auth: %d", code)
	}
	if code, out := post("secret", `{"thread_id":"m1","level":"nope","text":"x"}`); code != http.StatusBadRequest || !strings.Contains(out["error"].(string), "level") {
		t.Fatalf("validation: %d %v", code, out)
	}
	code, out := post("secret", `{"thread_id":"m1","level":"artifact","text":"page <b>x</b>","link":"https://example.test/p"}`)
	if code != http.StatusOK || out["status"] != PageSent {
		t.Fatalf("ok: %d %v", code, out)
	}
	if !strings.Contains(h.tg.sent[0].Text, "page &lt;b&gt;x&lt;/b&gt;") {
		t.Fatalf("html not escaped: %q", h.tg.sent[0].Text)
	}
}

func TestConfigResolve(t *testing.T) {
	if s, err := (Config{}).Resolve(); s != nil || err != nil {
		t.Fatalf("disabled: %v %v", s, err)
	}
	for _, c := range []Config{
		{Enabled: true, URL: "ftp://x", TokenFile: "t", ChatID: 1},
		{Enabled: true, URL: "http://x", ChatID: 1},
		{Enabled: true, URL: "http://x", TokenFile: "t"},
		{Enabled: true, URL: "http://x", TokenFile: "t", ChatID: 1, Delay: "soon"},
		{Enabled: true, URL: "http://x", TokenFile: "t", ChatID: 1, DailySummary: "8am"},
		{Enabled: true, URL: "http://x", TokenFile: "t", ChatID: 1, TitlePatterns: []string{"("}},
		{Enabled: true, URL: "http://x", TokenFile: "t", ChatID: 1, NotifyListen: ":1"},
	} {
		if _, err := c.Resolve(); err == nil {
			t.Fatalf("want error for %+v", c)
		}
	}
	s, err := Config{Enabled: true, URL: "http://x/", TokenFile: "t", ChatID: 1, DailySummary: "08:00"}.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if s.Delay != DefaultDelay || s.URL != "http://x" || s.SummarySpec() != "CRON_TZ=Asia/Jerusalem 0 0 8 * * *" {
		t.Fatalf("defaults %+v %s", s, s.SummarySpec())
	}
	if !regexp.MustCompile(`^CRON_TZ=`).MatchString(s.SummarySpec()) {
		t.Fatal("spec")
	}
}
