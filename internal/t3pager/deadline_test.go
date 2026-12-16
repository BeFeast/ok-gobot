package t3pager

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Run the real subscription, maintenance ticker and deadline timer on the
// synctest clock. Wait for the workers to stop before closing SQLite.
func runPager(h *harness) func() {
	h.svc.SetClock(time.Now)
	ctx, cancel := context.WithCancel(context.Background())
	go h.svc.Run(ctx)
	synctest.Wait()
	return func() {
		cancel()
		synctest.Wait()
	}
}

func advancePager(d time.Duration) {
	<-time.After(d)
	synctest.Wait()
}

func (f *fakeTG) deliveries() (int, []sent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sendNum, slices.Clone(f.sent)
}

type timedMessenger struct {
	*fakeTG
	arrivals []time.Time
}

func (m *timedMessenger) Send(chatID int64, text string, rows [][]Button) (int, error) {
	<-time.After(1100 * time.Millisecond)
	m.arrivals = append(m.arrivals, time.Now())
	<-time.After(time.Second) // Telegram's response follows delivery.
	return m.fakeTG.Send(chatID, text, rows)
}

func TestPagerDeadlineJustAfterTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		msg := &timedMessenger{fakeTG: h.tg}
		h.svc.msg = msg
		var lookups []time.Time
		h.svc.t3 = requestProbe{h.t3, func(context.Context, string, string) (RequestDetail, error) {
			lookups = append(lookups, time.Now())
			<-time.After(900 * time.Millisecond)
			return live(question("first", false, "A"), question("second", false, "B")), nil
		}}
		defer runPager(h)()
		h.snapshot()
		advancePager(tickInterval + time.Millisecond)
		created := time.Now()
		h.update(thread("assistant", "Questions", pending("a", created)))
		advancePager(DefaultDelay + 2*time.Second)
		if r, err := h.store.Request("a"); err != nil || r.Status != ReqWaiting || !r.PagedAt.IsZero() {
			t.Fatalf("premature completion: %+v, %v", r, err)
		}
		advancePager(2 * tickInterval)
		if len(lookups) != 1 || lookups[0].Sub(created) != DefaultDelay {
			t.Fatalf("expected lookup at the deadline, got %v", lookups)
		}
		if len(msg.arrivals) != 2 || msg.arrivals[0].Sub(created) != 182*time.Second {
			t.Fatalf("deliveries at %v", msg.arrivals)
		}
		r, err := h.store.Request("a")
		if err != nil || r.Status != ReqPaged || r.PagedAt.Sub(created) != 185100*time.Millisecond {
			t.Fatalf("completion: %+v, %v", r, err)
		}
	})
}

func TestPagerDeadlineClosedBeforeDue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.svc.cfg.Delay = 3 * time.Second
		h.t3.details["a"] = live(question("first", false, "A"))
		h.t3.details["b"] = live(question("second", false, "B"))
		defer runPager(h)()
		h.snapshot(thread("assistant", "Questions", pending("a", time.Now())))
		advancePager(h.svc.cfg.Delay - time.Millisecond)
		if err := h.svc.SendSummary(t.Context()); err != nil {
			t.Fatal(err)
		}
		h.update(thread("assistant", "Questions", nil))
		h.update(thread("assistant", "Questions", pending("b", time.Now())))
		advancePager(h.svc.cfg.Delay - time.Nanosecond)
		_, sent := h.tg.deliveries()
		if r, err := h.store.Request("a"); err != nil || r.Status != ReqClosed || len(sent) != 1 {
			t.Fatalf("expected only the summary: %+v, %v, sent=%+v", r, err, sent)
		}
		advancePager(time.Nanosecond)
		if r, err := h.store.Request("b"); err != nil || r.Status != ReqPaged || len(h.tg.sent) != 2 {
			t.Fatalf("replacement missed its deadline: %+v, %v, sent=%+v", r, err, h.tg.sent)
		}
	})
}

func TestPagerDeadlineRearmedAcrossSnapshots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.svc.cfg.Delay = 8 * time.Second
		h.t3.details["a"] = live(question("first", false, "A"))
		h.t3.details["b"] = live(question("earlier", false, "B"))
		defer runPager(h)()
		disconnect := func() {
			h.svc.mu.Lock()
			h.svc.ready, h.svc.fullPending = false, true
			h.svc.mu.Unlock()
		}
		start := time.Now()
		a := thread("assistant", "Questions", pending("a", start))
		h.snapshot(a)
		advancePager(time.Second)
		// B arrives later but is older. Its deadline falls just past the
		// millisecond boundary used by the store.
		b := thread("m", "Manager", pending("b", start.Add(-3*time.Second+time.Nanosecond)))
		h.update(b)
		advancePager(time.Second)
		disconnect()
		h.snapshot(a, b)
		advancePager(3 * time.Second)
		if _, sent := h.tg.deliveries(); len(sent) != 0 {
			t.Fatalf("rounded the deadline down: %+v", sent)
		}
		advancePager(time.Millisecond)
		if len(h.tg.sent) != 1 || !strings.Contains(h.tg.sent[0].Text, "Q earlier?") {
			t.Fatalf("lost earlier deadline across reconnect: %+v", h.tg.sent)
		}
		disconnect()
		advancePager(tickInterval)
		h.snapshot(b)
		advancePager(tickInterval)
		if r, err := h.store.Request("a"); err != nil || r.Status != ReqClosed || len(h.tg.sent) != 1 {
			t.Fatalf("stale delivery while disconnected: %+v, %v, sent=%+v", r, err, h.tg.sent)
		}
	})
}

func TestPagerDeadlineOverlapsMaintenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.svc.cfg.Delay = tickInterval - time.Millisecond
		h.tg.failOn[2] = true
		reads := 0
		h.svc.t3 = requestProbe{h.t3, func(context.Context, string, string) (RequestDetail, error) {
			reads++
			<-time.After(time.Second) // The regular tick runs during this lookup.
			return live(question("first", false, "A"), question("second", false, "B")), nil
		}}
		defer runPager(h)()
		a := thread("assistant", "Questions", pending("a", time.Now()))
		h.snapshot(a)
		advancePager(tickInterval)
		h.update(a)
		advancePager(time.Second)
		if n, sent := h.tg.deliveries(); n != 2 || len(sent) != 1 {
			t.Fatalf("duplicate attempt during maintenance: sends=%d sent=%+v", n, sent)
		}
		advancePager(tickInterval - time.Second)
		if reads != 1 || h.tg.sendNum != 3 || len(h.tg.sent) != 2 || !strings.Contains(h.tg.sent[1].Text, "Q second?") {
			t.Fatalf("only the missing card should retry: reads=%d sends=%d sent=%+v", reads, h.tg.sendNum, h.tg.sent)
		}
	})
}

func TestPagerDeadlineLosesSelectionBeforeAttempt(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		disconnect, tickFirst bool
	}{
		{name: "hidden"},
		{name: "disconnected", disconnect: true},
		{name: "hidden tick wins", tickFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.t3.details["a"] = live(question("first", false, "A"))
			h.advance(time.Second)
			a := thread("assistant", "Questions", pending("a", h.now))
			h.snapshot(a)
			h.now = h.now.Add(DefaultDelay)
			threadID, id, _ := h.svc.nextDeadline()
			if id != "a" {
				t.Fatalf("timer selected %q, want a", id)
			}

			// Reproduce the gap between finding A and acquiring its lock.
			// The next regular tick is nine seconds away, at t=190s.
			if tc.disconnect {
				h.svc.ready, h.svc.fullPending = false, true
			} else {
				h.update(thread("assistant", "Questions", pending("b", h.now)))
			}
			if tc.tickFirst {
				h.advance(tickInterval - time.Second)
			}
			h.svc.pageDeadline(t.Context(), threadID, id)
			if tc.disconnect {
				h.snapshot(a)
			}
			if !tc.tickFirst {
				if len(h.tg.sent) != 0 {
					t.Fatal("timer sent without a current selection")
				}
				h.advance(tickInterval - time.Second)
			}
			r, err := h.store.Request("a")
			if err != nil || r.Status != ReqPaged || !r.PagedAt.Equal(h.now) || len(h.tg.sent) != 1 {
				t.Fatalf("expected one delivery on the first tick: %+v, %v, sent=%d", r, err, len(h.tg.sent))
			}
		})
	}
}

func TestPagerDeadlineDoesNotRetryOtherRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.svc.cfg.Delay = tickInterval
		h.t3.details["b"] = live(question("other", false, "B"))
		defer runPager(h)()
		// The ticker and timer are due together. A failed read must consume
		// only one attempt, including across repeated events and other wakes.
		a := thread("assistant", "Questions", pending("a", time.Now()))
		h.snapshot(a)
		advancePager(tickInterval)
		h.update(a)
		h.update(thread("m", "Manager", pending("b", time.Now().Add(-time.Second))))
		advancePager(tickInterval - time.Second)
		if r, err := h.store.Request("a"); err != nil || r.Attempts != 1 || len(h.tg.sent) != 1 {
			t.Fatalf("unexpected retry: %+v, %v, sent=%+v", r, err, h.tg.sent)
		}
		advancePager(time.Second)
		if r, err := h.store.Request("a"); err != nil || r.Attempts != 2 {
			t.Fatalf("expected one retry at the next tick: %+v, %v", r, err)
		}
	})
}

func TestPagerDeadlineRespectsHiddenAndDeferredInputs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.svc.cfg.Delay = 4 * time.Second
		quiet := question("later", false, "Later")
		quiet.Paging = PagingSilent
		h.t3.details["a"] = live(question("hidden", false, "A"))
		h.t3.details["b"] = live(question("urgent", false, "B"), quiet)
		defer runPager(h)()
		if _, err := h.svc.Notify(NotifyRequest{ThreadID: "w", Level: LevelShowstopper, Text: "incident"}); err != nil {
			t.Fatal(err)
		}
		h.snapshot(thread("w", "Worker", pending("a", time.Now())))
		advancePager(time.Second)
		h.update(thread("w", "Worker", pending("b", time.Now())))
		advancePager(h.svc.cfg.Delay)
		if _, sent := h.tg.deliveries(); len(sent) != 2 || !strings.Contains(sent[1].Text, "Q urgent?") {
			t.Fatalf("expected the showstopper and only the selected urgent question: %+v", sent)
		}
		advancePager(tickInterval - 5*time.Second)
		if len(h.tg.sent) != 3 || !strings.Contains(h.tg.sent[2].Text, "Q hidden?") {
			t.Fatalf("hidden request should be checked on the regular tick: %+v", h.tg.sent)
		}
	})
}
