package t3pager

import (
	"context"
	"time"
)

// runDeadlines owns one timer for first deliveries. A slow maintenance pass
// must not delay a new question, and a new question must not run maintenance.
func (s *Service) runDeadlines(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for ctx.Err() == nil {
		threadID, id, next := s.nextDeadline()
		if id != "" {
			s.pageDeadline(ctx, threadID, id)
			continue
		}
		var wake <-chan time.Time
		if !next.IsZero() {
			timer.Reset(next.Sub(s.now()))
			wake = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case <-s.reschedule:
		case <-wake:
		}
	}
}

// nextDeadline finds one due first delivery or returns the earliest future
// deadline. Hidden inputs still require Tick's bounded status check. If the
// shell is disconnected, Tick will reconcile after the next full snapshot.
func (s *Service) nextDeadline() (string, string, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var next time.Time
	for threadID, requests := range s.open {
		for id, state := range requests {
			due := state.firstDue
			if due.IsZero() {
				continue
			}
			if due.After(now) {
				if next.IsZero() || due.Before(next) {
					next = due
				}
				continue
			}
			if s.selectedRequest(threadID, id) != nil {
				return threadID, id, time.Time{}
			}
			state.firstDue = time.Time{}
		}
	}
	return "", "", next
}

// The timer is the sole consumer of nextDeadline. Leave the first attempt
// available to Tick until we have the request lock and the data to act on.
func (s *Service) pageDeadline(ctx context.Context, threadID, id string) {
	unlock := s.lockRequest(id)
	defer unlock()
	r, cards, ok := s.loadWaiting(id)

	s.mu.Lock()
	state := s.open[threadID][id]
	if state == nil || state.firstDue.IsZero() {
		s.mu.Unlock()
		return // Closed or claimed by another delivery path.
	}
	state.firstDue = time.Time{}
	if !ok || s.selectedRequest(threadID, id) == nil {
		s.mu.Unlock()
		return // Tick can check a hidden or reconnected request immediately.
	}
	state.retryAfter = s.now().Add(tickInterval)
	s.mu.Unlock()
	s.deliverWaiting(ctx, r, cards, nil)
}

// claimSelected lets a regular tick or a summary win a race with the timer.
func (s *Service) claimSelected(r Request, now time.Time) bool {
	if now.Sub(r.CreatedAt) < s.cfg.Delay {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.selectedRequest(r.ThreadID, r.RequestID)
	if state == nil || now.Before(state.retryAfter) {
		return false
	}
	state.firstDue = time.Time{}
	return true
}
