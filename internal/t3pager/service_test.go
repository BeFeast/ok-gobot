package t3pager

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"reflect"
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
	actions    []string // includes attempts whose outcome is unknown
	respondErr error
	messageErr error
	actionErr  error
	runs       map[string][]string // thread|run -> assistant messages
	runErr     error
}

func (f *fakeT3) RunMessages(_ context.Context, threadID, runID string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.runErr != nil {
		return nil, f.runErr
	}
	return f.runs[threadID+"|"+runID], nil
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
	if detail := f.details[requestID]; detail.Capability == CapabilityMessage {
		for _, q := range detail.Questions {
			if _, answered := answers[q.ID]; !answered && (q.Required == nil || *q.Required) {
				return ErrRejected
			}
		}
	}
	f.responds = append(f.responds, map[string]any{"thread": threadID, "request": requestID, "answers": answers})
	return nil
}

func (f *fakeT3) Message(_ context.Context, threadID, text, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.messageErr != nil {
		return f.messageErr
	}
	f.messages = append(f.messages, threadID+"|"+key+"|"+text)
	return nil
}

func (f *fakeT3) Action(_ context.Context, threadID, text, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.actions = append(f.actions, threadID+"|"+key+"|"+text)
	return f.actionErr
}

type sent struct {
	ID   int
	Text string
	Rows [][]Button
}

type fakeTG struct {
	mu      sync.Mutex
	next    int
	sent    []sent
	edits   map[int]sent
	failOn  map[int]bool // fail the n-th Send (1-based)
	sendNum int
	editNum int
	editErr error
}

func (f *fakeTG) Send(_ int64, text string, rows [][]Button) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sendNum++
	if f.failOn[f.sendNum] {
		return 0, errors.New("telegram down")
	}
	f.next++
	f.sent = append(f.sent, sent{ID: f.next, Text: text, Rows: rows})
	return f.next, nil
}

func (f *fakeTG) Edit(_ int64, id int, text string, rows [][]Button) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.editNum++
	if f.editErr != nil {
		return f.editErr
	}
	if f.edits == nil {
		f.edits = map[int]sent{}
	}
	f.edits[id] = sent{ID: id, Text: text, Rows: rows}
	return nil
}

const owner = int64(4242)

const threadLinkTemplate = "https://app.t3.codes/threads/example/{thread}"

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
	h := &harness{t3: &fakeT3{details: map[string]RequestDetail{}}, tg: &fakeTG{failOn: map[int]bool{}}, store: store,
		now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	h.svc = h.newService(t)
	return h
}

func (h *harness) newService(t *testing.T) *Service {
	t.Helper()
	cfg, _ := Config{Enabled: true, URL: "https://t3.test", TokenFile: "/x", ChatID: owner,
		Threads: []string{"assistant"}, TitlePatterns: []string{"(?i)manager"}, DailySummary: "08:00"}.Resolve()
	svc, err := New(cfg, h.store, h.t3, h.tg)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetClock(func() time.Time { return h.now })
	return svc
}

func thread(id, title string, pending *PendingRequest) Thread {
	return Thread{ID: id, ProjectID: "p1", Title: title, Pending: pending, UpdatedAt: "2026-12-03T11:59:00Z"}
}

func (h *harness) snapshot(ts ...Thread) {
	h.svc.HandleEvent(ShellEvent{Kind: "snapshot", Snapshot: &Shell{Threads: ts, Projects: []Project{{ID: "p1", Title: "Proj"}}}})
}

func (h *harness) update(t Thread) {
	h.svc.HandleEvent(ShellEvent{Kind: "thread.updated", Location: "active", Thread: &t})
}

func (h *harness) advance(d time.Duration) {
	h.now = h.now.Add(d)
	h.svc.Tick(context.Background())
}

func (h *harness) press(args []string) string {
	return h.svc.HandleCallback(context.Background(), owner, owner, args)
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

func live(qs ...Question) RequestDetail {
	return RequestDetail{Kind: KindUserInput, Status: "pending", Capability: CapabilityLive, Questions: qs}
}

func TestQuestionPagedAfterDelayAndAnsweredByButton(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = live(question("Which?", false, "Merge", "Later"))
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
	if !strings.Contains(card.Text, "Proj · Okilum manager") || !strings.Contains(card.Text, "Q Which??") ||
		strings.Contains(card.Text, "<a ") || len(card.Rows) != 2 {
		t.Fatalf("card: %q rows=%d", card.Text, len(card.Rows))
	}
	h.advance(time.Minute)
	if len(h.tg.sent) != 1 {
		t.Fatalf("card sent twice")
	}
	if toast := h.press(card.Rows[0][0].Args); toast != "Ответ отправлен." {
		t.Fatalf("toast %q", toast)
	}
	got := h.t3.responds[0]
	if !reflect.DeepEqual(got["answers"], map[string]any{"Which?": "Merge"}) || got["request"] != "r1" || got["thread"] != "m1" {
		t.Fatalf("respond %+v", got)
	}
	if e := h.tg.edits[card.ID]; !strings.Contains(e.Text, "✅ Ответ: Merge") || len(e.Rows) != 0 {
		t.Fatalf("edit %+v", e)
	}
	h.update(thread("m1", "Okilum manager", nil))
	if e := h.tg.edits[card.ID]; strings.Contains(e.Text, "Закрыт") {
		t.Fatalf("answered card overwritten: %q", e.Text)
	}
	if again := h.press(card.Rows[1][0].Args); again != "Вопрос уже закрыт." {
		t.Fatalf("second press: %q", again)
	}
}

func TestOptionValueIsSentInsteadOfLabel(t *testing.T) {
	h := newHarness(t)
	q := question("q", false)
	merge, empty := "merge", ""
	q.Options = []Option{{Label: "Yes, merge", Value: &merge}, {Label: "Explicit empty", Value: &empty}}
	h.t3.details["r1"] = live(q)
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	h.press(h.tg.sent[0].Rows[0][0].Args)
	if !reflect.DeepEqual(h.t3.responds[0]["answers"], map[string]any{"q": "merge"}) {
		t.Fatalf("answers %+v", h.t3.responds[0]["answers"])
	}
	if e := h.tg.edits[h.tg.sent[0].ID]; !strings.Contains(e.Text, "Ответ: Yes, merge") {
		t.Fatalf("display %q", e.Text)
	}
}

func TestAnsweredInT3BeforeDelayIsNeverPaged(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = live(question("q", false, "A"))
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.advance(time.Minute)
	h.update(thread("assistant", "Ассистент", nil))
	h.advance(5 * time.Minute)
	if len(h.tg.sent) != 0 {
		t.Fatalf("paged an answered question: %+v", h.tg.sent)
	}
	if r, _ := h.store.Request("r1"); r.Status != ReqClosed {
		t.Fatalf("status %s", r.Status)
	}
}

func TestClosedInT3AfterPageEditsCard(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = live(question("q", false, "A"))
	h.snapshot(thread("m1", "X manager", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	h.update(thread("m1", "X manager", nil))
	e := h.tg.edits[h.tg.sent[0].ID]
	if !strings.Contains(e.Text, "Закрыт в T3") || len(e.Rows) != 0 {
		t.Fatalf("edit %+v", e)
	}
}

func TestRemovedAndArchivedThreadsCloseRequests(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = live(question("q", false, "A"))
	h.t3.details["r2"] = live(question("q", false, "A"))
	h.snapshot(thread("m1", "X manager", pending("r1", h.now)), thread("m2", "Y manager", pending("r2", h.now)))
	h.advance(4 * time.Minute)
	h.svc.HandleEvent(ShellEvent{Kind: "thread.removed", ThreadID: "m1", Location: "active"})
	arch := thread("m2", "Y manager", pending("r2", h.now))
	h.svc.HandleEvent(ShellEvent{Kind: "thread.updated", Location: "archive", Thread: &arch})
	for _, id := range []string{"r1", "r2"} {
		if r, _ := h.store.Request(id); r.Status != ReqClosed {
			t.Fatalf("%s status %s", id, r.Status)
		}
	}
	if len(h.tg.edits) != 2 {
		t.Fatalf("edits %+v", h.tg.edits)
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
	h.t3.details["r1"] = live(question("q", false, "A"))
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
	h.svc.cfg.ThreadLink = threadLinkTemplate
	const threadID = "mcp:rot:sample"
	const link = `href="https://app.t3.codes/threads/example/mcp%3Arot%3Asample"`
	h.t3.details["r1"] = live(question("first", true, "A", "B", "C"), question("second", false, "X", "Y"))
	h.snapshot(thread(threadID, "Example manager", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 2 {
		t.Fatalf("want two cards, got %d", len(h.tg.sent))
	}
	first, second := h.tg.sent[0], h.tg.sent[1]
	if !strings.Contains(first.Text, link) || !strings.Contains(second.Text, link) {
		t.Fatalf("open cards lack thread links: %+v", h.tg.sent)
	}
	if len(first.Rows) != 4 || first.Rows[3][0].Text != "Готово" {
		t.Fatalf("multi rows %+v", first.Rows)
	}
	if msg := h.press(first.Rows[3][0].Args); !strings.Contains(msg, "хотя бы") {
		t.Fatalf("empty done: %q", msg)
	}
	h.press(first.Rows[2][0].Args)
	h.press(first.Rows[0][0].Args)
	if e := h.tg.edits[first.ID]; !strings.Contains(e.Text, link) ||
		!strings.HasPrefix(e.Rows[0][0].Text, "☑️") || !strings.HasPrefix(e.Rows[1][0].Text, "⬜") {
		t.Fatalf("toggle view %+v", e.Rows)
	}
	if msg := h.press(first.Rows[3][0].Args); !strings.Contains(msg, "Осталось вопросов: 1") {
		t.Fatalf("partial: %q", msg)
	}
	if len(h.t3.responds) != 0 {
		t.Fatalf("responded before all answers")
	}
	handled, msg := h.svc.HandleReply(context.Background(), owner, owner, second.ID, "  своё  ")
	if !handled || msg != "Ответ отправлен." {
		t.Fatalf("reply %v %q", handled, msg)
	}
	want := map[string]any{"first": []string{"A", "C"}, "second": "своё"}
	if !reflect.DeepEqual(h.t3.responds[0]["answers"], want) {
		t.Fatalf("answers %#v", h.t3.responds[0]["answers"])
	}
	if strings.Contains(h.tg.edits[first.ID].Text, link) || strings.Contains(h.tg.edits[second.ID].Text, link) {
		t.Fatal("closed cards still show open-request links")
	}
}

func TestCustomAnswerForbidden(t *testing.T) {
	h := newHarness(t)
	q := question("q", false, "A")
	no := false
	q.AllowCustom = &no
	h.t3.details["r1"] = live(q)
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	handled, msg := h.svc.HandleReply(context.Background(), owner, owner, h.tg.sent[0].ID, "free text")
	if !handled || !strings.Contains(msg, "только кнопкой") || len(h.t3.responds) != 0 {
		t.Fatalf("custom answer accepted: %v %q", handled, msg)
	}
}

func TestFailedRespondKeepsAnswersAndRetries(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = live(question("a", false, "A1"), question("b", false, "B1", "B2"))
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	h.press(h.tg.sent[0].Rows[0][0].Args)
	h.t3.respondErr = context.DeadlineExceeded
	if msg := h.press(h.tg.sent[1].Rows[1][0].Args); !strings.Contains(msg, "ещё раз") {
		t.Fatalf("failure toast %q", msg)
	}
	if e := h.tg.edits[h.tg.sent[1].ID]; len(e.Rows) != 2 {
		t.Fatalf("failed card should get its buttons back: %+v", e)
	}
	h.t3.respondErr = nil
	if msg := h.press(h.tg.sent[1].Rows[0][0].Args); msg != "Ответ отправлен." {
		t.Fatalf("retry toast %q", msg)
	}
	if !reflect.DeepEqual(h.t3.responds[0]["answers"], map[string]any{"a": "A1", "b": "B1"}) {
		t.Fatalf("answers after retry %+v", h.t3.responds[0]["answers"])
	}
}

func TestRejectedRespondClosesOnlyWhenT3Confirms(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = live(question("q", false, "A"))
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	args := h.tg.sent[0].Rows[0][0].Args
	h.t3.respondErr = ErrRejected
	if msg := h.press(args); !strings.Contains(msg, "ещё раз") {
		t.Fatalf("unconfirmed rejection must not close: %q", msg)
	}
	if r, _ := h.store.Request("r1"); r.Status != ReqPaged {
		t.Fatalf("status %s", r.Status)
	}
	d := h.t3.details["r1"]
	d.Status = "resolved"
	h.t3.details["r1"] = d
	if msg := h.press(args); msg != "Вопрос уже закрыт в T3." {
		t.Fatalf("confirmed rejection: %q", msg)
	}
}

func TestPartialCardDeliveryRetriesMissingCards(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = live(question("a", false, "A"), question("b", false, "B"))
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.tg.failOn[2] = true
	h.advance(4 * time.Minute)
	if r, _ := h.store.Request("r1"); r.Status != ReqWaiting || len(h.tg.sent) != 1 {
		t.Fatalf("status %s sent %d", r.Status, len(h.tg.sent))
	}
	if msg := h.press(h.tg.sent[0].Rows[0][0].Args); !strings.Contains(msg, "Осталось") {
		t.Fatalf("delivered card must work while another is missing: %q", msg)
	}
	h.advance(10 * time.Second)
	if r, _ := h.store.Request("r1"); r.Status != ReqPaged || len(h.tg.sent) != 2 || !strings.Contains(h.tg.sent[1].Text, "Q b?") {
		t.Fatalf("retry: status %s sent %+v", r.Status, h.tg.sent)
	}
}

func TestCapabilities(t *testing.T) {
	h := newHarness(t)
	msgCap := live(question("q", false, "A"))
	msgCap.Capability = CapabilityMessage
	nr := live(question("q", false, "B"))
	nr.Capability = CapabilityNotResumable
	h.t3.details["r1"], h.t3.details["r2"] = msgCap, nr
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)), thread("m2", "Y manager", pending("r2", h.now)))
	h.advance(4 * time.Minute)
	for _, s := range h.tg.sent {
		h.press(s.Rows[0][0].Args)
	}
	if len(h.t3.responds) != 1 || h.t3.responds[0]["request"] != "r1" {
		t.Fatalf("message capability must use respond: %+v", h.t3.responds)
	}
	if len(h.t3.messages) != 1 || !strings.Contains(h.t3.messages[0], "→ B") {
		t.Fatalf("not_resumable must send a message: %v", h.t3.messages)
	}
}

func TestUserOnlyNotice(t *testing.T) {
	h := newHarness(t)
	h.svc.cfg.ThreadLink = threadLinkTemplate
	h.t3.details["r2"] = live(question("private question", false, "private option"))
	uo := pending("r2", h.now)
	uo.UserOnly = true
	h.snapshot(thread("mcp:notice", "Y manager", uo))
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 1 || len(h.tg.sent[0].Rows) != 0 || !strings.Contains(h.tg.sent[0].Text, "только для тебя") {
		t.Fatalf("notice %+v", h.tg.sent)
	}
	if text := h.tg.sent[0].Text; !strings.Contains(text, `href="https://app.t3.codes/threads/example/mcp%3Anotice"`) ||
		strings.Contains(text, "private question") || strings.Contains(text, "private option") {
		t.Fatalf("notice link or private content: %q", text)
	}
	if handled, msg := h.svc.HandleReply(context.Background(), owner, owner, h.tg.sent[0].ID, "x"); !handled || !strings.Contains(msg, "только в T3") {
		t.Fatalf("reply to notice %v %q", handled, msg)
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

func TestMilestoneIntervalMerges(t *testing.T) {
	h := newHarness(t)
	h.svc.cfg.ThreadLink = threadLinkTemplate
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
	if strings.Count(h.tg.sent[1].Text, `href="https://app.t3.codes/threads/example/m1"`) != 1 {
		t.Fatalf("merged message must have one shared thread link: %q", h.tg.sent[1].Text)
	}
	h.advance(11 * time.Minute)
	if len(h.tg.sent) != 2 {
		t.Fatalf("queued pages sent twice: %d", len(h.tg.sent))
	}
}

func TestActionRelayIsSingleAndRetriesSameAction(t *testing.T) {
	h := newHarness(t)
	h.snapshot(thread("m1", "Okilum manager", nil))
	act, err := h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: "milestone", Text: "PR ready", Actions: []string{"Merge", "Позже"}})
	if err != nil || act.Status != PageSent {
		t.Fatalf("action page %+v %v", act, err)
	}
	row := h.tg.sent[0].Rows[0]
	h.t3.actionErr = errors.New("timeout")
	if msg := h.press(row[0].Args); !strings.Contains(msg, "Жду подтверждения T3") {
		t.Fatalf("failed relay toast %q", msg)
	}
	h.t3.actionErr = nil
	if msg := h.press(row[1].Args); !strings.Contains(msg, "«Merge»") {
		t.Fatalf("other button must retry the chosen action: %q", msg)
	}
	if msg := h.press(row[1].Args); msg != "T3 принял ответ «Merge»." {
		t.Fatalf("third press %q", msg)
	}
	if len(h.t3.messages) != 0 || len(h.t3.actions) != 2 || h.t3.actions[0] != h.t3.actions[1] ||
		h.t3.actions[0] != "m1|page:1:action:Merge:1|Владелец нажал «Merge» в Telegram на карточке №1." {
		t.Fatalf("relay %v, messages %v", h.t3.actions, h.t3.messages)
	}
	if e := h.tg.edits[h.tg.sent[0].ID]; !strings.Contains(e.Text, "T3 принял ответ «Merge»") || strings.Contains(e.Text, "PR ready") || len(e.Rows) != 0 {
		t.Fatalf("edit %+v", e)
	}
}

func TestConcurrentActionPressesPickOneAnswer(t *testing.T) {
	h := newHarness(t)
	page, err := h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: LevelMilestone, Text: "Ready?", Actions: []string{"Yes", "No"}})
	if err != nil || page.Status != PageSent {
		t.Fatalf("notify: %+v %v", page, err)
	}
	results := make(chan string, 2)
	for _, button := range h.tg.sent[0].Rows[0] {
		go func(args []string) { results <- h.press(args) }(button.Args)
	}
	first, second := <-results, <-results
	p, err := h.store.Page(page.ID)
	if err != nil || p.ActionState != ActionDelivered || p.Attempt != 1 ||
		first != second || first != actionReceipt(p) || len(h.t3.actions) != 1 || h.tg.editNum != 1 {
		t.Fatalf("page %+v, err %v, receipts %q %q, attempts %v, edits %d", p, err, first, second, h.t3.actions, h.tg.editNum)
	}
}

func TestPendingActionRetriedByTick(t *testing.T) {
	h := newHarness(t)
	h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: "artifact", Text: "build", Actions: []string{"Ок"}})
	h.t3.actionErr = errors.New("timeout")
	h.press(h.tg.sent[0].Rows[0][0].Args)
	h.svc = h.newService(t) // the same pending choice survives a restart
	h.advance(10 * time.Second)
	if h.tg.editNum != 1 {
		t.Fatalf("pending retry edited the card again: %d edits", h.tg.editNum)
	}
	h.t3.actionErr = nil
	h.advance(10 * time.Second)
	if len(h.t3.actions) != 3 || h.t3.actions[0] != h.t3.actions[1] || h.t3.actions[0] != h.t3.actions[2] {
		t.Fatalf("retried with a different choice or key: %v", h.t3.actions)
	}
	h.advance(10 * time.Second)
	if len(h.t3.actions) != 3 || h.tg.editNum != 2 {
		t.Fatalf("delivered action retried: %v, edits: %d", h.t3.actions, h.tg.editNum)
	}
}

func TestManualActionRetriesOnlyTheFailedCardEdit(t *testing.T) {
	h := newHarness(t)
	page, err := h.svc.Notify(NotifyRequest{ThreadID: "t", Level: LevelShowstopper, Text: "Instruction", Actions: []string{"Done"}})
	if err != nil || page.Status != PageSent {
		t.Fatalf("notify: %+v %v", page, err)
	}
	card := h.tg.sent[0]
	h.tg.editErr = errors.New("temporarily unavailable")
	h.press(card.Rows[0][0].Args)
	h.tg.editErr = nil
	h.advance(10 * time.Second)
	h.advance(10 * time.Second)
	edit := h.tg.edits[card.ID]
	if h.tg.editNum != 2 || len(h.tg.sent) != 1 || len(h.t3.actions) != 1 || len(edit.Rows) != 0 ||
		!strings.Contains(edit.Text, "T3 принял ответ «Done»") || strings.Contains(edit.Text, "Instruction") {
		t.Fatalf("edits %d, card %+v, sends %d, actions %v", h.tg.editNum, edit, len(h.tg.sent), h.t3.actions)
	}
}

func TestActionReceiptsReplaceInstructionOnCardAndInSummary(t *testing.T) {
	h := newHarness(t)
	h.svc.cfg.ThreadLink = threadLinkTemplate
	res, err := h.svc.Notify(NotifyRequest{ThreadID: "mcp:example", ThreadTitle: "A & B", Level: "showstopper",
		Text: "Original instruction", Link: "https://example.test/private", Key: "secret-key", Actions: []string{"<Done>", "Later"}})
	if err != nil || res.Status != PageSent {
		t.Fatalf("notify: %+v %v", res, err)
	}
	card := h.tg.sent[0]
	check := func(state, want string, buttons int) {
		t.Helper()
		if p, err := h.store.Page(res.ID); err != nil || p.ActionState != state {
			t.Fatalf("page state %q, want %q: %v", p.ActionState, state, err)
		}
		edit := h.tg.edits[card.ID]
		if len(edit.Rows) != buttons || !strings.Contains(edit.Text, `href="https://app.t3.codes/threads/example/mcp%3Aexample"`) {
			t.Fatalf("receipt %+v", edit)
		}
		if err := h.svc.SendSummary(context.Background()); err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{edit.Text, h.tg.sent[len(h.tg.sent)-1].Text} {
			if !strings.Contains(text, want) || !strings.Contains(text, "A &amp; B") ||
				strings.Contains(text, "Original instruction") || strings.Contains(text, "private") || strings.Contains(text, "secret-key") {
				t.Fatalf("unexpected receipt %q, want %q", text, want)
			}
		}
	}
	h.t3.actionErr = errors.New("timeout")
	h.press(card.Rows[0][0].Args)
	check(ActionPending, "Выбран ответ «&lt;Done&gt;». Жду подтверждения T3.", 0)
	h.t3.actionErr = ErrRejected
	h.advance(10 * time.Second)
	check(ActionRejected, "T3 отклонил ответ «&lt;Done&gt;».", 1)
	h.t3.actionErr = nil
	h.press(h.tg.edits[card.ID].Rows[0][1].Args)
	check(ActionDelivered, "T3 принял ответ «Later».", 0)
	for _, msg := range h.t3.actions {
		if strings.Contains(msg, "Original instruction") || strings.Contains(msg, "private") || strings.Contains(msg, "secret-key") {
			t.Fatalf("action leaked page content: %q", msg)
		}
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

func TestLongTextIsCutBeforeEscaping(t *testing.T) {
	h := newHarness(t)
	long := strings.Repeat("<&>", 2000)
	h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: "milestone", Text: long, Actions: []string{"Ок"}})
	text := h.tg.sent[0].Text
	// Telegram's 4096-character limit applies to the visible text after entity parsing.
	visible := html.UnescapeString(regexp.MustCompile(`<[^>]+>`).ReplaceAllString(text, ""))
	if n := len([]rune(visible)); n > 4096 {
		t.Fatalf("message too long: %d", n)
	}
	if strings.Count(text, "<b>") != strings.Count(text, "</b>") {
		t.Fatalf("unbalanced HTML: %q", text[:80])
	}
	p, _ := h.store.Page(1)
	if !strings.Contains(text, esc(p.Text)) {
		t.Fatal("stored text differs from shown text")
	}
}

func TestDailySummaryAndRepliesToEveryCopy(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = live(question("q", false, "A"))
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
	handled, msg := h.svc.HandleReply(context.Background(), owner, owner, h.tg.sent[0].ID, "через старую копию")
	if !handled || msg != "Ответ отправлен." {
		t.Fatalf("reply to the original card: %v %q", handled, msg)
	}
	if !strings.Contains(h.tg.edits[h.tg.sent[0].ID].Text, "через старую копию") || !strings.Contains(h.tg.edits[resent.ID].Text, "через старую копию") {
		t.Fatalf("not every copy edited: %+v", h.tg.edits)
	}
}

func TestRestartKeepsStateAndFullSnapshotReconciles(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = live(question("q", false, "A"))
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	svc2 := h.newService(t)
	svc2.HandleEvent(ShellEvent{Kind: "snapshot", Snapshot: &Shell{Threads: []Thread{thread("assistant", "Ассистент", pending("r1", h.now.Add(-4*time.Minute)))}}})
	svc2.Tick(context.Background())
	if len(h.tg.sent) != 1 {
		t.Fatalf("re-paged after restart: %d", len(h.tg.sent))
	}
	// An enrichment snapshot later in the same subscription changes nothing.
	svc2.HandleEvent(ShellEvent{Kind: "snapshot", Snapshot: &Shell{}})
	if r, _ := h.store.Request("r1"); r.Status != ReqPaged {
		t.Fatalf("enrichment snapshot closed the request: %s", r.Status)
	}
	// A new subscription's first snapshot without the thread closes it, even when empty.
	svc3 := h.newService(t)
	svc3.HandleEvent(ShellEvent{Kind: "snapshot", Snapshot: &Shell{}})
	if e := h.tg.edits[h.tg.sent[0].ID]; !strings.Contains(e.Text, "Закрыт в T3") {
		t.Fatalf("thread missing from full snapshot not closed: %+v", e)
	}
}

func TestNotifyHTTP(t *testing.T) {
	h := newHarness(t)
	h.svc.cfg.ThreadLink = threadLinkTemplate + "?a=1&b=2"
	srv := httptest.NewServer(h.svc.Handler("secret"))
	defer srv.Close()
	post := func(auth, body string) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+NotifyPath, strings.NewReader(body))
		req.Header.Set("Authorization", auth)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	for _, auth := range []string{"Bearer wrong", "secret", ""} {
		if code, _ := post(auth, `{}`); code != http.StatusUnauthorized {
			t.Fatalf("auth %q: %d", auth, code)
		}
	}
	if code, out := post("Bearer secret", `{"thread_id":"m1","level":"nope","text":"x"}`); code != http.StatusBadRequest || !strings.Contains(out["error"].(string), "level") {
		t.Fatalf("validation: %d %v", code, out)
	}
	code, out := post("Bearer secret", `{"thread_id":"m1","level":"artifact","text":"page <b>x</b>","link":"https://example.test/p?a=1&b=2"}`)
	if code != http.StatusOK || out["status"] != PageSent {
		t.Fatalf("ok: %d %v", code, out)
	}
	if text := h.tg.sent[0].Text; !strings.Contains(text, "page &lt;b&gt;x&lt;/b&gt;\nhttps://example.test/p?a=1&amp;b=2") ||
		strings.Contains(text, "<a ") {
		t.Fatalf("explicit link: %q", text)
	}
	code, out = post("Bearer secret", `{"thread_id":"mcp:rot:a/b +%?&#雪!","level":"showstopper","text":"page","actions":["Continue"]}`)
	if code != http.StatusOK || out["status"] != PageSent {
		t.Fatalf("fallback page: %d %v", code, out)
	}
	p := h.tg.sent[1]
	if !strings.Contains(p.Text, `href="https://app.t3.codes/threads/example/mcp%3Arot%3Aa%2Fb%20%2B%25%3F%26%23%E9%9B%AA!?a=1&amp;b=2"`) ||
		len(p.Rows) != 1 || len(p.Rows[0]) != 1 || p.Rows[0][0].Text != "Continue" {
		t.Fatalf("fallback link or action: %+v", p)
	}
}

func TestConfigResolve(t *testing.T) {
	if s, err := (Config{}).Resolve(); s != nil || err != nil {
		t.Fatalf("disabled: %v %v", s, err)
	}
	base := Config{Enabled: true, URL: "https://x", TokenFile: "t", ChatID: 1}
	bad := []func(c *Config){
		func(c *Config) { c.URL = "ftp://x" },
		func(c *Config) { c.URL = "http://t3.example.lan:23110" },
		func(c *Config) { c.URL = "https://user:pw@x" },
		func(c *Config) { c.TokenFile = "" },
		func(c *Config) { c.ChatID = 0 },
		func(c *Config) { c.Delay = "soon" },
		func(c *Config) { c.DailySummary = "8am" },
		func(c *Config) { c.TitlePatterns = []string{"("} },
		func(c *Config) { c.NotifyListen = "127.0.0.1:1" },
		func(c *Config) { c.NotifyListen, c.NotifyTokenFile = "0.0.0.0:24180", "n" },
		func(c *Config) { c.NotifyListen, c.NotifyTokenFile, c.NotifyTLSCertFile = "0.0.0.0:24180", "n", "c" },
	}
	for i, mod := range bad {
		c := base
		mod(&c)
		if _, err := c.Resolve(); err == nil {
			t.Fatalf("case %d: want error for %+v", i, c)
		}
	}
	good := []func(c *Config){
		func(c *Config) { c.URL = "http://127.0.0.1:23110" },
		func(c *Config) { c.URL = "http://localhost:23110/" },
		func(c *Config) { c.NotifyListen, c.NotifyTokenFile = "127.0.0.1:24180", "n" },
		func(c *Config) {
			c.NotifyListen, c.NotifyTokenFile, c.NotifyTLSCertFile, c.NotifyTLSKeyFile = "0.0.0.0:24180", "n", "c", "k"
		},
	}
	for i, mod := range good {
		c := base
		mod(&c)
		if _, err := c.Resolve(); err != nil {
			t.Fatalf("good case %d: %v", i, err)
		}
	}
	s, err := Config{Enabled: true, URL: "https://x/", TokenFile: "t", ChatID: 1, DailySummary: "08:00"}.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if s.Delay != DefaultDelay || s.URL != "https://x" || s.SummarySpec() != "CRON_TZ=Asia/Jerusalem 0 0 8 * * *" {
		t.Fatalf("defaults %+v %s", s, s.SummarySpec())
	}
}

func TestRejectedActionRetriesWithNewCommand(t *testing.T) {
	h := newHarness(t)
	h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: "milestone", Text: "PR", Actions: []string{"Merge", "Позже"}})
	row := h.tg.sent[0].Rows[0]
	h.t3.actionErr = ErrRejected
	if msg := h.press(row[0].Args); !strings.Contains(msg, "отклонил") {
		t.Fatalf("rejected toast %q", msg)
	}
	h.advance(10 * time.Second) // a rejected relay is not retried by the tick
	h.t3.actionErr = nil
	if msg := h.press(row[1].Args); msg != "T3 принял ответ «Позже»." {
		t.Fatalf("new choice after rejection: %q", msg)
	}
	if len(h.t3.actions) != 2 || !strings.Contains(h.t3.actions[1], "|page:1:action:Позже:2|") {
		t.Fatalf("relay %v", h.t3.actions)
	}
}

func TestMergedPagesAreSplitBySize(t *testing.T) {
	h := newHarness(t)
	h.svc.cfg.ThreadLink = threadLinkTemplate
	h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: "milestone", Text: "first"})
	for i := 0; i < 3; i++ {
		h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: "milestone", Text: strings.Repeat("x", 2400)})
	}
	h.advance(11 * time.Minute)
	if len(h.tg.sent) != 4 {
		t.Fatalf("want 1 + 3 messages, got %d", len(h.tg.sent))
	}
	for _, m := range h.tg.sent {
		if visibleLen(m.Text) > maxVisible {
			t.Fatalf("message over the limit: %d", visibleLen(m.Text))
		}
		if !strings.Contains(m.Text, `href="https://app.t3.codes/threads/example/m1"`) {
			t.Fatalf("message missing thread link: %q", m.Text)
		}
	}
	if pages, _ := h.store.Pages(time.Time{}, PageQueued); len(pages) != 0 {
		t.Fatalf("pages left queued: %d", len(pages))
	}
}

func TestNotifyOmitsDisabledOrOversizedThreadLink(t *testing.T) {
	for _, template := range []string{"", threadLinkTemplate + "?" + strings.Repeat("x", maxLinkText)} {
		h := newHarness(t)
		h.svc.cfg.ThreadLink = template
		result, err := h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: LevelArtifact, Text: "ready"})
		if err != nil || result.Status != PageSent || len(h.tg.sent) != 1 {
			t.Fatalf("delivery: %+v, %v", result, err)
		}
		if strings.Contains(h.tg.sent[0].Text, "<a ") {
			t.Fatalf("unexpected link: %q", h.tg.sent[0].Text)
		}
	}
}

func TestLongCardFitsTelegram(t *testing.T) {
	h := newHarness(t)
	q := Question{ID: "q", Header: "H", Question: strings.Repeat("вопрос ", 300)}
	for i := 0; i < 12; i++ {
		q.Options = append(q.Options, Option{Label: strings.Repeat("L", 90) + strconv.Itoa(i), Description: strings.Repeat("d", 300)})
	}
	h.t3.details["r1"] = live(q)
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 1 || visibleLen(h.tg.sent[0].Text) > maxVisible || len(h.tg.sent[0].Rows) != 12 {
		t.Fatalf("card %d chars, %d rows", visibleLen(h.tg.sent[0].Text), len(h.tg.sent[0].Rows))
	}
	handled, _ := h.svc.HandleReply(context.Background(), owner, owner, h.tg.sent[0].ID, strings.Repeat("ответ ", 1000))
	if !handled || visibleLen(h.tg.edits[h.tg.sent[0].ID].Text) > maxVisible {
		t.Fatalf("answered card over the limit")
	}
}

func TestLostCloseIsReconciledByTick(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = live(question("q", true, "A", "B"))
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	card := h.tg.sent[0]
	// Simulate a dropped worker job: the stream unmarks, the close never runs.
	h.svc.async = func(func()) {}
	h.update(thread("assistant", "Ассистент", nil))
	if msg := h.press(card.Rows[0][0].Args); msg != "Вопрос уже закрыт." {
		t.Fatalf("stale toggle accepted: %q", msg)
	}
	h.svc.async = func(f func()) { f() }
	if r, _ := h.store.Request("r1"); r.Status != ReqClosed {
		t.Fatalf("callback did not record the close: %s", r.Status)
	}
	h2 := newHarness(t)
	h2.t3.details["r1"] = live(question("q", false, "A"))
	h2.snapshot(thread("assistant", "Ассистент", pending("r1", h2.now)))
	h2.advance(4 * time.Minute)
	h2.svc.async = func(func()) {}
	h2.update(thread("assistant", "Ассистент", nil))
	h2.svc.async = func(f func()) { f() }
	h2.advance(10 * time.Second)
	if r, _ := h2.store.Request("r1"); r.Status != ReqClosed {
		t.Fatalf("tick did not reconcile: %s", r.Status)
	}
}

func TestCardWithManyOptionsFits(t *testing.T) {
	h := newHarness(t)
	h.svc.cfg.ThreadLink = threadLinkTemplate
	q := Question{ID: "q", Header: "H", Question: "pick"}
	for i := 0; i < 50; i++ {
		q.Options = append(q.Options, Option{Label: strings.Repeat("o", 98) + strconv.Itoa(i)})
	}
	h.t3.details["r1"] = live(q)
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 1 || visibleLen(h.tg.sent[0].Text) > maxVisible || len(h.tg.sent[0].Rows) != 50 ||
		!strings.Contains(h.tg.sent[0].Text, "ещё вариантов") || !strings.Contains(h.tg.sent[0].Text, "<a ") {
		t.Fatalf("card %d chars, %d rows", visibleLen(h.tg.sent[0].Text), len(h.tg.sent[0].Rows))
	}
	h.press(h.tg.sent[0].Rows[49][0].Args)
	if visibleLen(h.tg.edits[h.tg.sent[0].ID].Text) > maxVisible {
		t.Fatal("answered card over the limit")
	}
	if len(h.svc.reqLocks) != 0 {
		t.Fatalf("request locks leak: %d", len(h.svc.reqLocks))
	}
}

func TestStuckSendingPagesAreRequeued(t *testing.T) {
	h := newHarness(t)
	p, _, _ := h.store.AddPage(Page{ThreadID: "m1", Level: LevelMilestone, Text: "x", Status: PageQueued, CreatedAt: h.now})
	if claimed, err := h.store.ClaimPages([]int64{p.ID}, h.now); err != nil || len(claimed) != 1 {
		t.Fatalf("claim %v %v", claimed, err)
	}
	h.advance(10 * time.Second)
	if len(h.tg.sent) != 0 {
		t.Fatal("fresh claim re-sent")
	}
	h.advance(20 * time.Minute)
	if len(h.tg.sent) != 0 {
		t.Fatal("claim requeued while a flood wait could still be running")
	}
	h.advance(11 * time.Minute)
	if len(h.tg.sent) != 1 {
		t.Fatalf("stuck page not re-sent: %d", len(h.tg.sent))
	}
}

func TestIncidentMixedMultiQuestionSkipsDeferrableFollowUp(t *testing.T) {
	for _, capability := range []string{CapabilityLive, CapabilityMessage} {
		t.Run(capability, func(t *testing.T) {
			testIncidentMixedMultiQuestionSkipsDeferrableFollowUp(t, capability)
		})
	}
}

func testIncidentMixedMultiQuestionSkipsDeferrableFollowUp(t *testing.T, capability string) {
	t.Helper()
	h := newHarness(t)
	urgentQ := question("approve", false, "Approve", "Abort")
	urgentQ.Urgency = UrgencyUrgent
	urgentQ.Paging = PagingPage
	deferredQ := question("followup", false, "Later", "Skip")
	deferredQ.Urgency = UrgencyDeferrable
	if capability == CapabilityMessage {
		optional := false
		deferredQ.Required = &optional
	}

	h.t3.details["r1"] = RequestDetail{
		Kind: KindUserInput, Status: "pending", Capability: capability,
		Urgency: UrgencyUrgent, Paging: PagingPage,
		Questions: []Question{urgentQ, deferredQ},
	}
	p := pending("r1", h.now)
	p.Urgency = UrgencyUrgent
	p.Paging = PagingPage
	h.snapshot(thread("w1", "Worker #12", p))

	res, err := h.svc.Notify(NotifyRequest{ThreadID: "w1", Level: LevelShowstopper, Text: "incident blocker"})
	if err != nil || res.Status != PageSent {
		t.Fatalf("notify: %+v %v", res, err)
	}
	h.advance(4 * time.Minute)
	// Showstopper + 1 urgent question card; no separate card for the deferrable follow-up.
	if len(h.tg.sent) != 2 {
		t.Fatalf("want 2 messages (showstopper + 1 urgent card), got %d: %+v", len(h.tg.sent), h.tg.sent)
	}
	card := h.tg.sent[1]
	if !strings.Contains(card.Text, "Q approve?") || strings.Contains(card.Text, "Q followup?") {
		t.Fatalf("unexpected card content: %q", card.Text)
	}
	if toast := h.press(card.Rows[0][0].Args); toast != "Ответ отправлен." {
		t.Fatalf("toast: %q", toast)
	}
	if len(h.t3.responds) != 1 || !reflect.DeepEqual(h.t3.responds[0]["answers"], map[string]any{"approve": "Approve"}) {
		t.Fatalf("responds: %+v", h.t3.responds)
	}
	if r, _ := h.store.Request("r1"); r.Status != ReqAnswered {
		t.Fatalf("status %s, want %s", r.Status, ReqAnswered)
	}
}

func TestIncidentMixedMultiQuestionWithRequiredDeferrableDirectsToT3(t *testing.T) {
	required := true
	t.Run("live explicitly required", func(t *testing.T) {
		testIncidentMixedMultiQuestionDirectsToT3(t, CapabilityLive, &required)
	})
	t.Run("message required by default", func(t *testing.T) {
		testIncidentMixedMultiQuestionDirectsToT3(t, CapabilityMessage, nil)
	})
}

func testIncidentMixedMultiQuestionDirectsToT3(t *testing.T, capability string, required *bool) {
	t.Helper()
	h := newHarness(t)
	h.svc.cfg.ThreadLink = threadLinkTemplate
	urgentQ := question("approve", false, "Approve", "Abort")
	urgentQ.Urgency = UrgencyUrgent
	deferredQ := question("followup", false, "Tomorrow", "Next week")
	deferredQ.Urgency = UrgencyDeferrable
	deferredQ.Required = required

	detail := live(urgentQ, deferredQ)
	detail.Capability = capability
	h.t3.details["r1"] = detail
	h.snapshot(thread("w1", "Worker #12", pending("r1", h.now)))
	if _, err := h.svc.Notify(NotifyRequest{ThreadID: "w1", Level: LevelShowstopper, Text: "incident blocker"}); err != nil {
		t.Fatal(err)
	}
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 2 {
		t.Fatalf("want showstopper + 1 notice, got %d: %+v", len(h.tg.sent), h.tg.sent)
	}
	notice := h.tg.sent[1]
	if len(notice.Rows) != 0 || !strings.Contains(notice.Text, "Q approve?") ||
		strings.Contains(notice.Text, "Q followup?") ||
		!strings.Contains(notice.Text, "ответь в T3") ||
		!strings.Contains(notice.Text, `href="https://app.t3.codes/threads/example/w1"`) {
		t.Fatalf("unexpected notice: %+v", notice)
	}
	if handled, msg := h.svc.HandleReply(context.Background(), owner, owner, notice.ID, "Approve"); !handled || !strings.Contains(msg, "только в T3") {
		t.Fatalf("reply to T3-only notice: %v %q", handled, msg)
	}
	if len(h.t3.responds) != 0 {
		t.Fatalf("must not submit incomplete required answers: %+v", h.t3.responds)
	}
	h.update(thread("w1", "Worker #12", nil))
	if e := h.tg.edits[notice.ID]; !strings.Contains(e.Text, "Закрыт в T3") {
		t.Fatalf("notice not closed on resolution: %+v", e)
	}
}

func TestIncidentDeferrableOrSilentRequestIsSuppressed(t *testing.T) {
	t.Run("shell-level deferrable", func(t *testing.T) {
		h := newHarness(t)
		p := pending("r1", h.now)
		p.Urgency = UrgencyDeferrable
		h.t3.details["r1"] = live(question("q", false, "A"))
		h.snapshot(thread("w1", "Worker #12", p))
		if _, err := h.svc.Notify(NotifyRequest{ThreadID: "w1", Level: LevelShowstopper, Text: "incident"}); err != nil {
			t.Fatal(err)
		}
		h.advance(4 * time.Minute)
		if len(h.tg.sent) != 1 {
			t.Fatalf("deferrable request should not page: %+v", h.tg.sent)
		}
	})

	t.Run("bounded-level silent questions", func(t *testing.T) {
		h := newHarness(t)
		q1 := question("q1", false, "A")
		q1.Paging = PagingSilent
		q2 := question("q2", false, "B")
		q2.Urgency = UrgencyDeferrable
		h.t3.details["r1"] = live(q1, q2)
		h.snapshot(thread("w1", "Worker #12", pending("r1", h.now)))
		if _, err := h.svc.Notify(NotifyRequest{ThreadID: "w1", Level: LevelShowstopper, Text: "incident"}); err != nil {
			t.Fatal(err)
		}
		h.advance(4 * time.Minute)
		if len(h.tg.sent) != 1 {
			t.Fatalf("all-deferrable request should not page: %+v", h.tg.sent)
		}
		if r, err := h.store.Request("r1"); err != nil || r.Status != ReqSuppressed {
			t.Fatalf("status=%q err=%v, want %q", r.Status, err, ReqSuppressed)
		}
		// Repeated ticks and thread updates must not re-open or page it.
		h.update(thread("w1", "Worker #12", pending("r1", h.now)))
		h.advance(4 * time.Minute)
		if len(h.tg.sent) != 1 {
			t.Fatalf("suppressed request re-paged: %+v", h.tg.sent)
		}
	})

	t.Run("deferrable with explicit paging=page still pages", func(t *testing.T) {
		h := newHarness(t)
		q := question("q", false, "A")
		q.Urgency = UrgencyDeferrable
		q.Paging = PagingPage
		p := pending("r1", h.now)
		p.Urgency = UrgencyDeferrable
		p.Paging = PagingPage
		h.t3.details["r1"] = RequestDetail{
			Kind: KindUserInput, Status: "pending", Capability: CapabilityLive,
			Urgency: UrgencyDeferrable, Paging: PagingPage,
			Questions: []Question{q},
		}
		h.snapshot(thread("w1", "Worker #12", p))
		if _, err := h.svc.Notify(NotifyRequest{ThreadID: "w1", Level: LevelShowstopper, Text: "incident"}); err != nil {
			t.Fatal(err)
		}
		h.advance(4 * time.Minute)
		if len(h.tg.sent) != 2 {
			t.Fatalf("explicit paging=page must still page: %+v", h.tg.sent)
		}
	})
}

func TestIncidentUserOnlyNoticeStillReachesOwner(t *testing.T) {
	h := newHarness(t)
	h.svc.cfg.ThreadLink = threadLinkTemplate
	uo := pending("r-secret", h.now)
	uo.UserOnly = true
	uo.Urgency = UrgencyDeferrable
	uo.Paging = PagingSilent
	h.t3.details["r-secret"] = live(question("secret prompt", false, "secret value"))
	h.snapshot(thread("w1", "Worker #12", uo))
	if _, err := h.svc.Notify(NotifyRequest{ThreadID: "w1", Level: LevelShowstopper, Text: "incident"}); err != nil {
		t.Fatal(err)
	}
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 2 {
		t.Fatalf("want showstopper + userOnly notice, got %d: %+v", len(h.tg.sent), h.tg.sent)
	}
	notice := h.tg.sent[1]
	if len(notice.Rows) != 0 || !strings.Contains(notice.Text, "только для тебя") ||
		!strings.Contains(notice.Text, `href="https://app.t3.codes/threads/example/w1"`) ||
		strings.Contains(notice.Text, "secret prompt") || strings.Contains(notice.Text, "secret value") {
		t.Fatalf("unexpected userOnly notice: %+v", notice)
	}
}

func TestExplicitlyWatchedThreadPreservesMultiQuestionSemantics(t *testing.T) {
	h := newHarness(t)
	q1 := question("approve", false, "Yes", "No")
	q1.Urgency = UrgencyUrgent
	q2 := question("followup", false, "Later", "Skip")
	q2.Urgency = UrgencyDeferrable
	q2.Paging = PagingSilent

	h.t3.details["r1"] = live(q1, q2)
	h.snapshot(thread("assistant", "Ассистент", pending("r1", h.now)))
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 2 {
		t.Fatalf("explicitly watched thread must page all questions, got %d", len(h.tg.sent))
	}
	if msg := h.press(h.tg.sent[0].Rows[0][0].Args); !strings.Contains(msg, "Осталось вопросов: 1") {
		t.Fatalf("first answer toast: %q", msg)
	}
	if len(h.t3.responds) != 0 {
		t.Fatalf("responded before all questions answered: %+v", h.t3.responds)
	}
	if msg := h.press(h.tg.sent[1].Rows[0][0].Args); msg != "Ответ отправлен." {
		t.Fatalf("second answer toast: %q", msg)
	}
	want := map[string]any{"approve": "Yes", "followup": "Later"}
	if len(h.t3.responds) != 1 || !reflect.DeepEqual(h.t3.responds[0]["answers"], want) {
		t.Fatalf("responds: %+v", h.t3.responds)
	}
}

func TestIncidentOmittedUrgencyPagingBackwardCompatible(t *testing.T) {
	h := newHarness(t)
	h.t3.details["r1"] = live(question("first", false, "A"), question("second", false, "B"))
	h.snapshot(thread("w1", "Worker #12", pending("r1", h.now)))
	if _, err := h.svc.Notify(NotifyRequest{ThreadID: "w1", Level: LevelShowstopper, Text: "incident"}); err != nil {
		t.Fatal(err)
	}
	h.advance(4 * time.Minute)
	if len(h.tg.sent) != 3 {
		t.Fatalf("omitted urgency/paging must page both questions, got %d", len(h.tg.sent))
	}
	h.press(h.tg.sent[1].Rows[0][0].Args)
	if len(h.t3.responds) != 0 {
		t.Fatalf("responded before second question answered")
	}
	h.press(h.tg.sent[2].Rows[0][0].Args)
	want := map[string]any{"first": "A", "second": "B"}
	if len(h.t3.responds) != 1 || !reflect.DeepEqual(h.t3.responds[0]["answers"], want) {
		t.Fatalf("responds: %+v", h.t3.responds)
	}
}

func TestExplicitlyWatchedRequestSurvivesRename(t *testing.T) {
	h := newHarness(t)
	urgent := question("approve", false, "Approve", "Abort")
	urgent.Urgency = UrgencyUrgent
	followup := question("followup", false, "Later", "Skip")
	followup.Urgency = UrgencyDeferrable
	h.t3.details["mixed"] = live(urgent, followup)
	p := pending("mixed", h.now)
	p.Paging = PagingPage
	// Admitted via the title pattern while an incident watch is also
	// active, then renamed so it no longer matches before delivery: the
	// request was not an incident admission and must keep every question
	// card, also across a shell reconnect.
	h.snapshot(thread("m1", "Okilum manager", nil))
	if _, err := h.svc.Notify(NotifyRequest{ThreadID: "m1", Level: LevelShowstopper, Text: "incident blocker"}); err != nil {
		t.Fatal(err)
	}
	h.snapshot(thread("m1", "Okilum manager", p))
	h.update(thread("m1", "Worker", p))
	h.svc.fullPending = true // shell reconnect: first snapshot recreates state
	h.snapshot(thread("m1", "Worker", p))
	h.advance(h.svc.cfg.Delay + time.Second)
	found := 0
	for _, c := range h.tg.sent {
		if strings.Contains(c.Text, "Q followup?") {
			found++
		}
	}
	if found == 0 {
		t.Fatalf("want the deferrable card after rename, got %+v", h.tg.sent)
	}
}

func TestIncidentMixedRequestOutlivesWatch(t *testing.T) {
	t.Run("same service", func(t *testing.T) { testIncidentMixedRequestOutlivesWatch(t, false) })
	t.Run("after restart", func(t *testing.T) { testIncidentMixedRequestOutlivesWatch(t, true) })
}

func testIncidentMixedRequestOutlivesWatch(t *testing.T, restart bool) {
	t.Helper()
	h := newHarness(t)
	h.snapshot(thread("worker", "Worker", nil))
	if _, err := h.svc.Notify(NotifyRequest{ThreadID: "worker", Level: LevelShowstopper, Text: "incident blocker"}); err != nil {
		t.Fatal(err)
	}
	// The request arrives just before the watch ends. Its grace period
	// expires after Tick has refreshed the list of temporary watches.
	h.advance(h.svc.cfg.ShowstopperWatch - time.Second)
	urgent := question("approve", false, "Approve", "Abort")
	urgent.Urgency = UrgencyUrgent
	followup := question("followup", false, "Later", "Skip")
	followup.Urgency = UrgencyDeferrable
	h.t3.details["mixed"] = live(urgent, followup)
	p := pending("mixed", h.now)
	p.Paging = PagingPage
	worker := thread("worker", "Worker", p)
	h.update(worker)
	before := len(h.tg.sent)
	if restart {
		h.now = h.now.Add(time.Second)
		h.svc = h.newService(t)
		h.svc.Tick(context.Background()) // Refresh watches before the first shell snapshot.
		h.snapshot(worker)
	}
	h.advance(h.svc.cfg.Delay + time.Second)
	cards := h.tg.sent[before:]
	if len(cards) != 1 || !strings.Contains(cards[0].Text, "Q approve?") || strings.Contains(cards[0].Text, "Q followup?") {
		t.Fatalf("want only the urgent card after watch expiry, got %+v", cards)
	}
}

func TestLegacyPermanentWatchRequestSurvivesAdmissionMigration(t *testing.T) {
	h := newHarness(t)
	db := h.store.db
	if _, err := db.Exec(`ALTER TABLE t3pager_requests DROP COLUMN incident_admission`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO t3pager_requests(request_id, thread_id, kind, created_at) VALUES (?, ?, ?, ?)`,
		"legacy", "assistant", KindUserInput, unix(h.now)); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		store, err := NewStore(db)
		if err != nil {
			t.Fatal(err)
		}
		h.store = store
	}
	followup := question("followup", false, "Later", "Skip")
	followup.Urgency = UrgencyDeferrable
	h.t3.details["legacy"] = live(followup)
	h.svc = h.newService(t)
	h.snapshot(thread("assistant", "Assistant", pending("legacy", h.now)))
	h.advance(h.svc.cfg.Delay + time.Second)
	if len(h.tg.sent) != 1 || !strings.Contains(h.tg.sent[0].Text, "Q followup?") {
		t.Fatalf("want the deferrable card for a legacy permanent-watch request, got %+v", h.tg.sent)
	}
}
