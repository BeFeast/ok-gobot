package t3pager

import (
	"context"
	"errors"
	"sort"
	"time"
)

const maxHiddenChecks = 4

// checkHiddenInputs runs after normal paging. An input can resolve without
// changing the shell's selected ID, including after its cards were delivered.
// Check the oldest deadlines first so slow reads cannot starve later IDs.
func (s *Service) checkHiddenInputs(ctx context.Context, reqs []Request, now time.Time) {
	type check struct {
		req   Request
		due   time.Time
		state *openRequest
	}
	var due []check
	s.mu.Lock()
	for _, r := range reqs {
		if r.Status == ReqWaiting && now.Sub(r.CreatedAt) < s.cfg.Delay {
			continue
		}
		state := s.hiddenInput(r)
		if state == nil || state.nextCheck.After(now) || (r.Status == ReqWaiting && state.retryAfter.After(now)) {
			continue
		}
		if r.Status == ReqWaiting {
			state.firstDue = time.Time{}
		}
		due = append(due, check{r, state.nextCheck, state})
	}
	s.mu.Unlock()
	if len(due) == 0 {
		return
	}
	sort.SliceStable(due, func(i, j int) bool { return due[i].due.Before(due[j].due) })
	budget, cancel := context.WithTimeout(ctx, tickInterval/2)
	defer cancel()
	for _, c := range due[:min(len(due), maxHiddenChecks)] {
		if budget.Err() != nil {
			break
		}
		r := c.req
		// Hold neither the shell nor the callback lock during the read.
		d, err := s.t3.Request(budget, r.ThreadID, r.RequestID)
		s.mu.Lock()
		state := s.hiddenInput(r)
		if state != c.state { // answered, removed, selected or reconnected during the read
			s.mu.Unlock()
			continue
		}
		pending, closed := state.observe(now, d, err)
		if closed {
			s.unmarkOpen(r.ThreadID, r.RequestID)
		}
		s.mu.Unlock()
		if closed {
			s.async(func() { s.finishClosed(r.RequestID) })
		} else if pending && r.Status == ReqWaiting {
			s.pageRequest(ctx, r.RequestID, &d)
		}
	}
}

// summaryRequests rechecks delivered cards hidden by a newer selection.
// Tick owns their initial delivery, including the grace period and urgency
// filter. Summary reads never count toward closing an omitted request.
func (s *Service) summaryRequests(ctx context.Context, reqs []Request) ([]Request, bool) {
	budget, cancel := context.WithTimeout(ctx, tickInterval/2)
	defer cancel()
	var open []Request
	uncertain := false
	remaining := maxHiddenChecks
	for _, r := range reqs {
		s.mu.Lock()
		state := s.open[r.ThreadID][r.RequestID]
		ready := s.ready
		selected := s.threads[r.ThreadID].Pending
		s.mu.Unlock()
		if state == nil {
			continue
		}
		if !ready {
			uncertain = true
			continue
		}
		if selected != nil && selected.ID == r.RequestID {
			open = append(open, r)
			continue
		}
		if r.Status != ReqPaged || !state.runtimeInput {
			continue
		}
		if remaining == 0 || budget.Err() != nil {
			uncertain = true
			continue
		}
		remaining--
		d, err := s.t3.Request(budget, r.ThreadID, r.RequestID)
		s.mu.Lock()
		current := s.open[r.ThreadID][r.RequestID]
		ready = s.ready
		// A confirmed pending input breaks the sequence of omissions,
		// even when the confirmation came from the daily summary.
		if ready && current == state && err == nil && d.Status == requestStatusPending {
			current.missing = false
		}
		s.mu.Unlock()
		if current == nil {
			continue
		}
		if !ready || current != state || err != nil {
			uncertain = true
			continue
		}
		switch d.Status {
		case requestStatusPending:
			open = append(open, r)
		case "resolved", "cancelled", "expired":
			// Tick owns terminal edits.
		default:
			uncertain = true
		}
	}
	return open, uncertain
}

// Lock held.
func (s *Service) hiddenInput(r Request) *openRequest {
	state := s.open[r.ThreadID][r.RequestID]
	p := s.threads[r.ThreadID].Pending
	if !s.ready || state == nil || !state.runtimeInput || p == nil || p.ID == r.RequestID {
		return nil
	}
	return state
}

// observe accepts explicit terminal states or two consecutive omissions from
// complete pending lists. Transport failures and unknown states leave the
// buttons alone and retry with capped backoff, independently of page attempts.
func (r *openRequest) observe(now time.Time, d RequestDetail, err error) (pending, closed bool) {
	absent := errors.Is(err, errRequestAbsent)
	closed = absent && r.missing
	r.missing = absent
	if err == nil {
		switch d.Status {
		case requestStatusPending:
			pending = true
		case "resolved", "cancelled", "expired":
			closed = true
		}
	}
	if pending {
		r.backoff = 0
	} else {
		r.backoff = min(time.Minute, max(tickInterval, 2*r.backoff))
	}
	r.nextCheck = now.Add(max(tickInterval, r.backoff))
	return pending, closed
}
