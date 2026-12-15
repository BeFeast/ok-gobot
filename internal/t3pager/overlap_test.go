package t3pager

import (
	"context"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The shell projects one pending request even when both can still be answered.
func TestOverlappingInputsAnswerEitherOrder(t *testing.T) {
	for _, order := range [][]string{{"a", "b"}, {"b", "a"}} {
		t.Run(strings.Join(order, "-then-"), func(t *testing.T) {
			h := newHarness(t)
			h.t3.details["a"] = live(question("choice", false, "First"))
			h.t3.details["b"] = live(question("choice", false, "Second"))
			a := thread("assistant", "Questions", pending("a", h.now))
			h.snapshot(a)
			h.advance(3 * time.Minute)
			b := thread("assistant", "Questions", pending("b", h.now))
			h.update(b)
			h.update(b)
			h.advance(2 * time.Minute)
			if len(h.tg.sent) != 1 || len(h.tg.edits) != 0 {
				t.Fatalf("before B is due, A should still have buttons: sends=%d edits=%+v", len(h.tg.sent), h.tg.edits)
			}

			// Reconnect with B still in front, then restore both IDs from SQLite.
			h.svc.fullPending = true
			h.snapshot(b)
			h.advance(time.Minute)
			h.svc = h.newService(t)
			h.snapshot(b)
			h.advance(time.Minute)
			if len(h.tg.sent) != 2 || len(h.tg.edits) != 0 {
				t.Fatalf("want two actionable cards after reconnect: sent=%+v edits=%+v", h.tg.sent, h.tg.edits)
			}
			cards := map[string]sent{"a": h.tg.sent[0], "b": h.tg.sent[1]}
			labels := map[string]string{"a": "First", "b": "Second"}
			for i, id := range order {
				card := cards[id]
				args := card.Rows[0][0].Args
				if got := h.press(args); got != "Ответ отправлен." {
					t.Fatalf("press %s: %q", id, got)
				}
				if got := h.press(args); got != "Вопрос уже закрыт." {
					t.Fatalf("second press %s: %q", id, got)
				}
				want := map[string]any{"thread": "assistant", "request": id, "answers": map[string]any{"choice": labels[id]}}
				if len(h.t3.responds) != i+1 || !reflect.DeepEqual(h.t3.responds[i], want) {
					t.Fatalf("responses: %+v", h.t3.responds)
				}
				if i == 0 && id == "b" {
					h.advance(tickInterval) // the shell can lag behind the answer
					h.update(a)
				} else if i == 1 {
					h.update(thread("assistant", "Questions", nil))
				}
				h.advance(time.Minute)
				if e := h.tg.edits[card.ID]; len(e.Rows) != 0 || !strings.Contains(e.Text, "Ответ: "+labels[id]) || h.tg.editNum != i+1 || len(h.tg.sent) != 2 {
					t.Fatalf("after answering %s: sent=%d edits=%+v", id, len(h.tg.sent), h.tg.edits)
				}
			}
		})
	}
}

func TestOverlappingInputsKeepPartialMessageAnswersSeparate(t *testing.T) {
	h := newHarness(t)
	a := live(question("choice", false, "First"), question("other", false, "Second"))
	b := live(question("choice", false, "Third"))
	a.Capability, b.Capability = CapabilityMessage, CapabilityMessage
	h.t3.details["a"], h.t3.details["b"] = a, b
	h.snapshot(thread("assistant", "Questions", pending("a", h.now)))
	h.advance(3 * time.Minute)
	if len(h.tg.sent) != 2 {
		t.Fatalf("want two questions for A, got %d", len(h.tg.sent))
	}
	first, second := h.tg.sent[0], h.tg.sent[1]
	if got := h.press(first.Rows[0][0].Args); !strings.Contains(got, "Осталось вопросов: 1") {
		t.Fatalf("first answer: %q", got)
	}
	h.update(thread("assistant", "Questions", pending("b", h.now)))
	h.advance(3 * time.Minute)
	if len(h.t3.responds) != 0 || len(h.tg.sent) != 3 || h.tg.editNum != 1 {
		t.Fatalf("unexpected activity during overlap: responses=%+v sent=%d edits=%+v", h.t3.responds, len(h.tg.sent), h.tg.edits)
	}
	for _, card := range []sent{second, h.tg.sent[2]} {
		if got := h.press(card.Rows[0][0].Args); got != "Ответ отправлен." {
			t.Fatalf("answer to card %d: %q", card.ID, got)
		}
	}
	want := []map[string]any{
		{"thread": "assistant", "request": "a", "answers": map[string]any{"choice": "First", "other": "Second"}},
		{"thread": "assistant", "request": "b", "answers": map[string]any{"choice": "Third"}},
	}
	if !reflect.DeepEqual(h.t3.responds, want) || len(h.t3.messages) != 0 {
		t.Fatalf("responses=%+v thread messages=%+v", h.t3.responds, h.t3.messages)
	}
}

func TestHiddenInputClosesOnItsOwnStatus(t *testing.T) {
	for _, status := range []string{"resolved", "expired", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			h := newHarness(t)
			h.t3.details["a"] = live(question("a", false, "First"))
			h.t3.details["b"] = live(question("b", false, "Second"))
			h.snapshot(thread("assistant", "Questions", pending("a", h.now)))
			h.advance(3 * time.Minute)
			h.update(thread("assistant", "Questions", pending("b", h.now)))
			if status == "resolved" {
				// The shell stays on B for the entire outage and resolution.
				delete(h.t3.details, "a")
				h.advance(tickInterval)
				h.t3.details["a"] = RequestDetail{}
				h.advance(tickInterval)
				h.t3.details["a"] = live(question("a", false, "First"))
				h.advance(3 * time.Minute)
				if len(h.tg.sent) != 2 || len(h.tg.edits) != 0 {
					t.Fatalf("both inputs still pending: %+v %+v", h.tg.sent, h.tg.edits)
				}
			}
			h.t3.details["a"] = RequestDetail{Status: status}
			h.advance(tickInterval)
			if e := h.tg.edits[1]; !strings.Contains(e.Text, "Закрыт в T3") || len(e.Rows) != 0 {
				t.Fatalf("missing terminal edit: %+v", e)
			}
			if got := h.press(h.tg.sent[0].Rows[0][0].Args); got != "Вопрос уже закрыт." {
				t.Fatalf("stale press: %q", got)
			}
			h.advance(3 * time.Minute)
			if len(h.tg.sent) != 2 || h.tg.editNum != 1 || len(h.t3.responds) != 0 {
				t.Fatalf("unexpected activity: sent=%+v edits=%+v responses=%+v", h.tg.sent, h.tg.edits, h.t3.responds)
			}
			if got := h.press(h.tg.sent[1].Rows[0][0].Args); got != "Ответ отправлен." || h.t3.responds[0]["request"] != "b" {
				t.Fatalf("press B: %q %+v", got, h.t3.responds)
			}
		})
	}
}

func TestHiddenInputOmittedFromBoundedHistory(t *testing.T) {
	h := newHarness(t)
	h.t3.details["a"] = live(question("a", false, "First"))
	h.snapshot(thread("assistant", "Questions", pending("a", h.now)))
	h.advance(3 * time.Minute)
	h.update(thread("assistant", "Questions", pending("b", h.now)))
	// Exercise the real bounded decoder. Only consecutive, valid omissions
	// confirm that a terminal request has fallen out of the history window.
	const missing = `{"projection":{"thread":{"id":"assistant"},"runtimeRequests":[{"id":"b","status":"pending"}]}}`
	replies := []string{
		missing,
		`{"projection":{"thread":{"id":"assistant"}}}`,
		missing,
		`{"projection":{"thread":{"id":"assistant"},"runtimeRequests":[{"id":"b","status":"pending"},{"id":"a","status":"pending"}]}}`,
		missing, missing,
	}
	f := &fakeServer{t: t, bounded: func() string {
		reply := replies[0]
		replies = replies[1:]
		return reply
	}}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	h.svc.t3 = NewClient(srv.URL, "tok")
	for _, delay := range []time.Duration{10, 10, 20, 40, 10, 10} {
		if len(h.tg.edits) != 0 {
			t.Fatalf("premature closure: %+v", h.tg.edits)
		}
		h.advance(delay * time.Second)
	}
	if h.tg.editNum != 1 || !strings.Contains(h.tg.edits[1].Text, "Закрыт в T3") {
		t.Fatalf("stale card after repeated confirmed omissions: %+v", h.tg.edits)
	}
}

func TestHiddenInputOmissionsStayWithinSubscription(t *testing.T) {
	for _, inFlight := range []bool{false, true} {
		t.Run("reconnectDuringRead="+strconv.FormatBool(inFlight), func(t *testing.T) {
			h := newHarness(t)
			h.t3.details["a"] = live(question("a", false, "First"))
			h.snapshot(thread("assistant", "Questions", pending("a", h.now)))
			h.advance(3 * time.Minute)
			b := thread("assistant", "Questions", pending("b", h.now))
			h.update(b)
			reconnect := func() {
				h.svc.ready = false
				h.svc.fullPending = true
				h.snapshot(b)
			}
			reads := 0
			h.svc.t3 = requestProbe{h.t3, func(context.Context, string, string) (RequestDetail, error) {
				reads++
				if inFlight && reads == 1 {
					reconnect()
				}
				return RequestDetail{}, errRequestAbsent
			}}
			h.advance(tickInterval)
			if !inFlight {
				reconnect()
			}
			h.advance(tickInterval)
			if reads != 2 || h.tg.editNum != 0 {
				t.Fatalf("closure across subscriptions: reads=%d edits=%+v", reads, h.tg.edits)
			}
			h.advance(tickInterval)
			if reads != 3 || h.tg.editNum != 1 || !strings.Contains(h.tg.edits[1].Text, "Закрыт в T3") {
				t.Fatalf("expected closure after two fresh omissions: reads=%d edits=%+v", reads, h.tg.edits)
			}
		})
	}
}

func TestHiddenInputSummaryChecksBothRequests(t *testing.T) {
	h := newHarness(t)
	h.t3.details["a"] = live(question("a", false, "First"))
	h.t3.details["b"] = live(question("b", false, "Second"))
	h.snapshot(thread("assistant", "Questions", pending("a", h.now)))
	h.advance(3 * time.Minute)
	h.update(thread("assistant", "Questions", pending("b", h.now)))
	h.advance(3 * time.Minute)
	summary := func(want int) []sent {
		t.Helper()
		before := len(h.tg.sent)
		if err := h.svc.SendSummary(t.Context()); err != nil {
			t.Fatal(err)
		}
		got := h.tg.sent[before:]
		if len(got) != 1+want || strings.Count(got[0].Text, "Proj · Questions") != want {
			t.Fatalf("want %d pending requests and copies: %+v", want, got)
		}
		return got
	}
	both := summary(2)
	if got := h.press(both[2].Rows[0][0].Args); got != "Ответ отправлен." || h.t3.responds[0]["request"] != "b" {
		t.Fatalf("answer B: %s %+v", got, h.t3.responds)
	}
	// The shell still selects B. A is the only remaining request.
	one := summary(1)
	if !strings.Contains(one[1].Text, "Q a?") || len(one[1].Rows) == 0 {
		t.Fatalf("missing A: %+v", one)
	}
	unknown := func() {
		t.Helper()
		if got := summary(0); !strings.Contains(got[0].Text, "Не удалось проверить") || strings.Contains(got[0].Text, "Ждут ответа</b>: нет") {
			t.Fatalf("unknown status reported as closed: %+v", got)
		}
	}
	h.svc.ready = false
	unknown()
	h.svc.ready = true
	delete(h.t3.details, "a")
	unknown()
	h.t3.details["a"] = RequestDetail{Status: "unknown"}
	unknown()
	h.t3.details["a"] = RequestDetail{Status: "resolved"}
	if got := summary(0); !strings.Contains(got[0].Text, "Ждут ответа</b>: нет") {
		t.Fatalf("resolved input still in summary: %+v", got)
	}
}

func TestHiddenInputSummaryBreaksOmissionStreak(t *testing.T) {
	h := newHarness(t)
	a := live(question("a", false, "First"))
	h.t3.details["a"] = a
	h.t3.details["b"] = live(question("b", false, "Second"))
	h.snapshot(thread("assistant", "Questions", pending("a", h.now)))
	h.advance(3 * time.Minute)
	h.update(thread("assistant", "Questions", pending("b", h.now)))
	h.advance(3 * time.Minute)
	reads := 0
	h.svc.t3 = requestProbe{h.t3, func(_ context.Context, _, id string) (RequestDetail, error) {
		if id != "a" {
			t.Fatalf("unexpected lookup of %q", id)
		}
		reads++
		if reads == 2 {
			return a, nil // The summary confirms A between two tick omissions.
		}
		return RequestDetail{}, errRequestAbsent
	}}
	h.advance(tickInterval)
	if err := h.svc.SendSummary(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.advance(tickInterval)
	if reads != 3 || h.tg.editNum != 0 || !h.svc.isOpen("assistant", "a") {
		t.Fatalf("nonconsecutive omissions closed A: reads=%d edits=%+v", reads, h.tg.edits)
	}
	h.advance(2 * tickInterval)
	if reads != 4 || h.svc.isOpen("assistant", "a") {
		t.Fatalf("two subsequent omissions failed to close A: reads=%d", reads)
	}
}

func TestHiddenInputDueDuringOverlap(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.Notify(NotifyRequest{ThreadID: "w", Level: LevelShowstopper, Text: "incident"}); err != nil {
		t.Fatal(err)
	}
	quiet := question("quiet", false, "Later")
	quiet.Paging = PagingSilent
	h.snapshot(thread("w", "Worker", pending("a", h.now)))
	h.advance(time.Minute)
	b := pending("b", h.now)
	b.Paging = PagingSilent
	h.update(thread("w", "Worker", b))
	h.advance(time.Minute)
	if len(h.tg.sent) != 1 {
		t.Fatalf("early page: %+v", h.tg.sent)
	}
	h.advance(time.Minute)
	if len(h.tg.sent) != 1 {
		t.Fatalf("paged A without confirming it was pending: %+v", h.tg.sent)
	}
	h.t3.details["a"] = live(question("urgent", false, "Now"), quiet)
	h.advance(tickInterval)
	h.advance(time.Minute)
	if len(h.tg.sent) != 2 || !strings.Contains(h.tg.sent[1].Text, "urgent") {
		t.Fatalf("want showstopper and only the urgent question: %+v", h.tg.sent)
	}
	if _, got := h.svc.HandleReply(context.Background(), owner, owner, h.tg.sent[1].ID, "custom"); got != "Ответ отправлен." ||
		len(h.t3.responds) != 1 || h.t3.responds[0]["request"] != "a" || !reflect.DeepEqual(h.t3.responds[0]["answers"], map[string]any{"urgent": "custom"}) {
		t.Fatalf("reply: %q %+v", got, h.t3.responds)
	}
}

func TestHiddenInputCannotSendUntargetedMessage(t *testing.T) {
	h := newHarness(t)
	d := live(question("a", false, "First"))
	d.Capability = CapabilityNotResumable
	h.t3.details["a"] = d
	a := thread("assistant", "Questions", pending("a", h.now))
	h.snapshot(a)
	h.advance(3 * time.Minute)
	args := h.tg.sent[0].Rows[0][0].Args
	h.update(thread("assistant", "Questions", pending("b", h.now)))
	if got := h.press(args); !strings.Contains(got, "Ответь в T3") || len(h.t3.messages) != 0 || len(h.t3.responds) != 0 {
		t.Fatalf("sent a thread message while B was selected: %q %+v", got, h.t3.messages)
	}
	h.update(a)
	h.svc.ready = false
	if got := h.press(args); !strings.Contains(got, "Ответь в T3") || len(h.t3.messages) != 0 {
		t.Fatalf("sent a thread message using a disconnected selection: %q %+v", got, h.t3.messages)
	}
	h.svc.fullPending = true
	h.snapshot(a)
	if got := h.press(args); got != "Ответ отправлен." || len(h.t3.messages) != 1 {
		t.Fatalf("retry when A is selected: %q %+v", got, h.t3.messages)
	}
}

type requestProbe struct {
	T3
	read func(context.Context, string, string) (RequestDetail, error)
}

func (p requestProbe) Request(ctx context.Context, threadID, id string) (RequestDetail, error) {
	return p.read(ctx, threadID, id)
}

func TestHiddenInputSlowLookupDoesNotBlockAnswer(t *testing.T) {
	h := newHarness(t)
	h.t3.details["a"] = live(question("a", false, "First"))
	h.snapshot(thread("assistant", "Questions", pending("a", h.now)))
	h.advance(3 * time.Minute)
	b := thread("assistant", "Questions", pending("b", h.now))
	h.update(b)
	started, done := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.svc.t3 = requestProbe{h.t3, func(ctx context.Context, threadID, id string) (RequestDetail, error) {
		close(started)
		<-ctx.Done()
		return RequestDetail{ThreadID: threadID, RequestID: id, Status: "resolved"}, nil
	}}
	go func() {
		defer close(done)
		h.svc.Tick(ctx)
	}()
	select {
	case <-started:
	case <-done:
		t.Fatal("missing lookup")
	}
	h.update(b)
	got := h.press(h.tg.sent[0].Rows[0][0].Args)
	cancel()
	<-done
	if got != "Ответ отправлен." || len(h.t3.responds) != 1 || h.tg.editNum != 1 || !strings.Contains(h.tg.edits[1].Text, "Ответ: First") {
		t.Fatalf("answer lost to a concurrent lookup: %q %+v", got, h.tg.edits)
	}
}

func TestHiddenInputChecksBoundedAndFair(t *testing.T) {
	h := newHarness(t)
	reads := map[string]int{}
	h.svc.t3 = requestProbe{h.t3, func(ctx context.Context, threadID, id string) (RequestDetail, error) {
		if _, ok := ctx.Deadline(); !ok || threadID != "assistant" {
			t.Fatalf("unexpected lookup: %s/%s (%v)", threadID, id, ctx)
		}
		reads[id]++
		return RequestDetail{}, context.DeadlineExceeded
	}}
	h.snapshot(thread("ignored", "Unwatched", pending("other", h.now)))
	old := h.now.Add(-4 * time.Minute)
	for i := 0; i < maxHiddenChecks+1; i++ {
		h.update(thread("assistant", "Questions", pending(strconv.Itoa(i), old)))
	}
	notice := pending("notice", old)
	notice.UserOnly = true
	h.update(thread("assistant", "Questions", notice))
	for range 100 {
		h.update(thread("assistant", "Questions", pending("front", h.now)))
	}
	if len(reads) != 0 {
		t.Fatalf("shell caused reads: %+v", reads)
	}
	h.advance(tickInterval)
	if len(reads) != maxHiddenChecks {
		t.Fatalf("first batch: %+v", reads)
	}
	h.advance(tickInterval)
	if len(reads) != maxHiddenChecks+1 || reads["notice"] != 0 || reads["front"] != 0 {
		t.Fatalf("starved or unrelated lookup: %+v", reads)
	}
	h.svc.HandleEvent(ShellEvent{Kind: "thread.removed", ThreadID: "assistant"})
	h.advance(5 * time.Minute)
	if open, err := h.store.OpenRequests(); err != nil || len(open) != 0 || len(h.tg.sent) != 0 {
		t.Fatalf("removed thread: open=%+v err=%v sent=%+v", open, err, h.tg.sent)
	}
}
