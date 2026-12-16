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
		id, next := s.nextDeadline()
		if id != "" {
			s.pageRequest(ctx, id, nil)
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

// nextDeadline claims one due first delivery or returns the earliest future
// deadline. Hidden inputs still require Tick's bounded status check. If the
// shell is disconnected, Tick will reconcile after the next full snapshot.
func (s *Service) nextDeadline() (string, time.Time) {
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
			state.firstDue = time.Time{}
			if s.selectedRequest(threadID, id) != nil {
				// Replace the upcoming tick's attempt, even if this send fails.
				state.retryAfter = now.Add(tickInterval)
				return id, time.Time{}
			}
		}
	}
	return "", next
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
