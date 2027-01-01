package t3pager

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	tickInterval     = 10 * time.Second
	maxPageAttempts  = 5
	maxButtonText    = 60
	maxActions       = 4
	maxActionText    = 32
	maxPageText      = 2500
	maxLinkText      = 500
	maxQuestionText  = 1200
	maxHeaderText    = 100
	maxOptionLabel   = 100
	maxOptionDesc    = 200
	maxAnswerText    = 500
	maxTitleText     = 120
	maxVisible       = 3800 // under Telegram's 4096 visible characters, with room for status lines
	maxSummaryGroups = 8
	reconnectMin     = 2 * time.Second
	reconnectMax     = time.Minute
	asyncQueue       = 1024
)

// Button is one inline button; Args become the callback data.
type Button struct {
	Text string
	Args []string
}

// Messenger sends and edits Telegram messages (HTML parse mode).
type Messenger interface {
	Send(chatID int64, text string, rows [][]Button) (int, error)
	Edit(chatID int64, messageID int, text string, rows [][]Button) error
}

// Service is the pager.
type Service struct {
	cfg   *Settings
	store *Store
	t3    T3
	msg   Messenger
	now   func() time.Time
	async func(func())

	mu          sync.Mutex
	ready       bool
	fullPending bool // the next snapshot of this subscription is the whole shell
	threads     map[string]Thread
	projects    map[string]string
	open        map[string]map[string]*openRequest // thread -> request ID -> tracking state
	reschedule  chan struct{}                      // a new first delivery may be due sooner
	watch       map[string]bool
	reqLocks    map[string]*reqLock // serializes everything done to one request
	editRetries map[int64]int       // failed receipt edits, independent of T3 delivery
	overflow    time.Time           // start of the hour whose cap overflow was already reported

	// Stall watchdog.
	complete Completer            // classifies turn endings; nil uses the keyword fallback
	started  time.Time            // service start: older turn endings are not backfilled
	lastBusy map[string]time.Time // thread -> last time it was seen busy
	wdMu     sync.Mutex           // one watchdog pass at a time

	// cappedMu runs capped sends (everything but showstoppers) one at a
	// time, so the hourly cap and the per-thread interval hold exactly.
	cappedMu sync.Mutex
}

type reqLock struct {
	mu   sync.Mutex
	refs int
}

// Only ordinary runtime inputs have an ID we can check independently of
// the shell. User-only notices represent secret or link items instead.
type openRequest struct {
	runtimeInput bool
	// incident records whether the request was admitted only via a
	// temporary incident watch; admissionKnown is false for requests
	// restored from legacy rows until their thread is first seen.
	incident       bool
	admissionKnown bool
	firstDue       time.Time // cleared when either worker claims the first attempt
	retryAfter     time.Time // keep the next tick from repeating a timer attempt
	nextCheck      time.Time
	backoff        time.Duration
	missing        bool
}

// New builds a pager service.
func New(cfg *Settings, store *Store, t3 T3, msg Messenger) (*Service, error) {
	if cfg == nil || store == nil || t3 == nil || msg == nil {
		return nil, errors.New("t3_pager: incomplete setup")
	}
	s := &Service{
		cfg: cfg, store: store, t3: t3, msg: msg, now: time.Now, async: func(f func()) { f() },
		threads: map[string]Thread{}, projects: map[string]string{}, open: map[string]map[string]*openRequest{},
		watch: map[string]bool{}, reqLocks: map[string]*reqLock{}, fullPending: true,
		lastBusy: map[string]time.Time{}, reschedule: make(chan struct{}, 1),
	}
	s.started = s.now()
	reqs, err := store.OpenRequests()
	if err != nil {
		return nil, err
	}
	for _, r := range reqs {
		s.markOpen(r)
	}
	if s.watch, err = store.Watched(s.now()); err != nil {
		return nil, err
	}
	return s, nil
}

// SetClock replaces the clock (tests).
func (s *Service) SetClock(now func() time.Time) {
	s.now = now
	s.started = now()
}

func (s *Service) markOpen(r Request) {
	m := s.open[r.ThreadID]
	if m == nil {
		m = map[string]*openRequest{}
		s.open[r.ThreadID] = m
	}
	state := &openRequest{runtimeInput: r.Kind == KindUserInput && !r.UserOnly}
	if r.incidentAdmission != nil {
		state.incident, state.admissionKnown = *r.incidentAdmission, true
	}
	m[r.RequestID] = state
	// Leave overdue requests restored at startup to normal reconciliation.
	// A short delay may already have elapsed while recording a new request.
	if due := r.CreatedAt.Add(s.cfg.Delay); r.Status == ReqWaiting && !due.Before(s.started) {
		state.firstDue = due
		select {
		case s.reschedule <- struct{}{}:
		default:
		}
	}
}

func (s *Service) unmarkOpen(threadID, requestID string) {
	if m := s.open[threadID]; m != nil {
		delete(m, requestID)
		if len(m) == 0 {
			delete(s.open, threadID)
		}
	}
}

func (s *Service) isOpen(threadID, requestID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open[threadID][requestID] != nil
}

// lockRequest serializes work on one request (sending copies, toggles,
// answers, closing) and returns the unlock function.
func (s *Service) lockRequest(id string) func() {
	s.mu.Lock()
	l := s.reqLocks[id]
	if l == nil {
		l = &reqLock{}
		s.reqLocks[id] = l
	}
	l.refs++
	s.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(s.reqLocks, id)
		}
		s.mu.Unlock()
	}
}

// Run follows the T3 shell stream and pages due questions until ctx ends.
// Telegram work caused by stream events runs on a worker, so a slow or
// rate-limited Telegram never delays reading (and acknowledging) the stream.
func (s *Service) Run(ctx context.Context) {
	jobs := make(chan func(), asyncQueue)
	s.async = func(f func()) {
		select {
		case jobs <- f:
		default:
			// Dropping only skips a Telegram edit: buttons of a closed
			// request already answer "closed" when pressed.
			log.Printf("[t3_pager] job queue full; dropping a card update")
		}
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case f := <-jobs:
				f()
			}
		}
	}()
	go func() {
		t := time.NewTicker(tickInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.Tick(ctx)
			}
		}
	}()
	go s.runDeadlines(ctx)
	backoff := reconnectMin
	for ctx.Err() == nil {
		s.mu.Lock()
		s.fullPending = true
		s.mu.Unlock()
		started := time.Now()
		err := s.t3.SubscribeShell(ctx, s.HandleEvent)
		s.mu.Lock()
		s.ready = false
		s.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute || errors.Is(err, ErrResync) {
			backoff = reconnectMin
		}
		log.Printf("[t3_pager] shell stream ended: %v; reconnecting in %s", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > reconnectMax {
			backoff = reconnectMax
		}
	}
}

// explicitlyWatched reports whether a thread is watched by static config
// (listed thread ID, WatchAllTopLevel, or TitlePatterns). Lock held.
func (s *Service) explicitlyWatched(t Thread) bool {
	if t.Gone() {
		return false
	}
	if s.cfg.Threads[t.ID] {
		return true
	}
	if t.Child() || strings.HasPrefix(t.ID, "thread:") {
		return false // delegated and child threads: only when listed or watched
	}
	if s.cfg.WatchAllTopLevel {
		return true
	}
	for _, re := range s.cfg.TitlePatterns {
		if re.MatchString(t.Title) {
			return true
		}
	}
	return false
}

// watched decides whether a thread's questions are paged. Lock held.
func (s *Service) watched(t Thread) bool {
	return s.explicitlyWatched(t) || (!t.Gone() && s.watch[t.ID])
}

// incidentWatched reports whether a thread is only temporarily watched
// (for example via a showstopper escalation), rather than explicitly watched.
// Lock held.
func (s *Service) incidentWatched(t Thread) bool {
	return !t.Gone() && s.watch[t.ID] && !s.explicitlyWatched(t)
}

// Only explicitly watched threads get every question. For an already open
// request, the temporary watch may expire during the delay or a retry, so
// delivery uses the admission reason recorded when the request was opened
// rather than the thread's current title or watch state.
func (s *Service) filterIncidentQuestions(threadID string, requestID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.threads[threadID]
	if r := s.open[threadID][requestID]; r != nil && r.admissionKnown {
		return r.incident
	}
	if !ok || t.Gone() {
		return false
	}
	return s.incidentWatched(t)
}

func (s *Service) pendingDeferrable(threadID, requestID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.threads[threadID]
	return ok && t.Pending != nil && t.Pending.ID == requestID && !t.Pending.UserOnly && t.Pending.Deferrable()
}

// HandleEvent applies one shell event. It never calls Telegram or blocks on
// a request lock: closing work goes to the worker.
func (s *Service) HandleEvent(ev ShellEvent) {
	var closed []string
	s.mu.Lock()
	switch ev.Kind {
	case "snapshot":
		if ev.Snapshot == nil {
			break
		}
		for _, p := range ev.Snapshot.Projects {
			s.projects[p.ID] = p.Title
		}
		present := map[string]bool{}
		for _, t := range ev.Snapshot.Threads {
			present[t.ID] = true
			closed = append(closed, s.applyThread(t)...)
		}
		if s.fullPending {
			// The first snapshot of a subscription is the whole shell (even
			// when empty): threads missing from it are gone. Later snapshots
			// only enrich.
			s.fullPending = false
			for id := range s.threads {
				if !present[id] {
					delete(s.threads, id)
				}
			}
			for threadID, reqs := range s.open {
				if present[threadID] {
					// A new subscription starts a fresh observation window.
					// Replace the state so in-flight reads from the old one
					// cannot contribute an omission after reconnect.
					for id, state := range reqs {
						reqs[id] = &openRequest{
							runtimeInput:   state.runtimeInput,
							incident:       state.incident,
							admissionKnown: state.admissionKnown,
							firstDue:       state.firstDue,
							retryAfter:     state.retryAfter,
						}
					}
					continue
				}
				for id := range reqs {
					closed = append(closed, id)
					s.unmarkOpen(threadID, id)
				}
			}
			s.ready = true
		}
	case "thread.updated":
		if ev.Thread == nil {
			break
		}
		t := *ev.Thread
		if ev.Location == "archive" {
			archived := "archive"
			t.ArchivedAt = &archived
		}
		closed = s.applyThread(t)
	case "thread.removed":
		delete(s.threads, ev.ThreadID)
		for id := range s.open[ev.ThreadID] {
			closed = append(closed, id)
			s.unmarkOpen(ev.ThreadID, id)
		}
	}
	s.mu.Unlock()
	for _, id := range closed {
		id := id
		s.async(func() { s.finishClosed(id) })
	}
}

// applyThread stores a thread, unmarks requests it no longer waits on and
// returns them. Lock held.
func (s *Service) applyThread(t Thread) []string {
	s.threads[t.ID] = t
	current := ""
	if t.Pending != nil && !t.Gone() {
		current = t.Pending.ID
	}
	var closed []string
	for id, r := range s.open[t.ID] {
		if id == current {
			r.nextCheck, r.backoff, r.missing = time.Time{}, 0, false
			if !r.admissionKnown {
				r.incident, r.admissionKnown = s.incidentWatched(t), true
			}
			continue
		}
		// The shell selects just one pending request. A different ID can
		// hide a still-live input. Tick checks it outside the stream.
		if current != "" && r.runtimeInput {
			continue
		}
		closed = append(closed, id)
		s.unmarkOpen(t.ID, id)
	}
	if current != "" && s.open[t.ID][current] == nil && s.watched(t) {
		incident := s.incidentWatched(t)
		if incident && !t.Pending.UserOnly && t.Pending.Deferrable() {
			return closed
		}
		created := t.Pending.CreatedAt
		if created.IsZero() {
			created = s.now()
		}
		// SQLite stores milliseconds. Rounding down could page before the delay.
		if rem := created.Nanosecond() % int(time.Millisecond); rem != 0 {
			created = created.Add(time.Millisecond - time.Duration(rem))
		}
		r, err := s.store.SeeRequest(Request{
			RequestID: current, ThreadID: t.ID, Kind: t.Pending.Kind, UserOnly: t.Pending.UserOnly,
			CreatedAt: created, incidentAdmission: &incident,
		}, s.now())
		if err != nil {
			log.Printf("[t3_pager] store request: %v", err)
		} else if r.Open() {
			s.markOpen(r)
			if state := s.open[t.ID][current]; state != nil && !state.admissionKnown {
				state.incident, state.admissionKnown = incident, true
			}
		}
	}
	return closed
}

// finishClosed records that T3 no longer waits on a request. It waits for
// any answer in progress, so an answer that landed first stays "answered".
func (s *Service) finishClosed(requestID string) {
	unlock := s.lockRequest(requestID)
	defer unlock()
	s.finishClosedLocked(requestID)
}

func (s *Service) finishClosedLocked(requestID string) {
	changed, err := s.store.Transition(requestID, ReqClosed, s.now(), ReqWaiting, ReqPaged)
	if err != nil {
		log.Printf("[t3_pager] close request: %v", err)
	}
	if changed {
		s.renderCards(requestID, "⏹ Закрыт в T3")
	}
}

// Tick pages due questions, retries action relays and flushes queued pages.
func (s *Service) Tick(ctx context.Context) {
	now := s.now()
	if w, err := s.store.Watched(now); err == nil {
		s.mu.Lock()
		s.watch = w
		s.mu.Unlock()
	}
	s.mu.Lock()
	ready := s.ready
	s.mu.Unlock()
	if ready {
		reqs, err := s.store.OpenRequests()
		if err != nil {
			log.Printf("[t3_pager] list requests: %v", err)
		}
		for _, r := range reqs {
			if !s.isOpen(r.ThreadID, r.RequestID) {
				// T3 no longer waits on it but the close was not recorded
				// (for example a dropped worker job): record it on the worker,
				// so a request busy with a callback does not hold up the tick.
				id := r.RequestID
				s.async(func() { s.finishClosed(id) })
				continue
			}
			if r.Status != ReqWaiting || !s.claimSelected(r, now) {
				continue
			}
			s.pageRequest(ctx, r.RequestID, nil)
		}
		s.checkHiddenInputs(ctx, reqs, now)
	}
	// Long enough to outlast Telegram flood waits of a running send.
	if err := s.store.RequeueStale(now.Add(-30 * time.Minute)); err != nil {
		log.Printf("[t3_pager] requeue stale pages: %v", err)
	}
	s.retryActionEdits()
	s.retryActions(ctx)
	s.flushQueued(now)
	if ready {
		s.watchdogTick(ctx)
	}
}

// knownClosed reports a request known to have left the open set.
// Before the first snapshot nothing is known, so nothing counts as closed.
func (s *Service) knownClosed(r Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ready && s.open[r.ThreadID][r.RequestID] == nil
}

// shellSelected only identifies the request shown in the shell. Other open
// inputs can still accept an ID-addressed response.
func (s *Service) shellSelected(r Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selectedRequest(r.ThreadID, r.RequestID) != nil
}

// Lock held.
func (s *Service) selectedRequest(threadID, requestID string) *openRequest {
	p := s.threads[threadID].Pending
	if !s.ready || p == nil || p.ID != requestID {
		return nil
	}
	return s.open[threadID][requestID]
}

func (s *Service) threadLabel(threadID, fallback string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.threads[threadID]
	title := fallback
	if ok && t.Title != "" {
		title = t.Title
	}
	if title == "" {
		title = threadID
	}
	title = short(title, maxTitleText)
	if ok {
		if p := s.projects[t.ProjectID]; p != "" {
			return short(p, maxTitleText) + " · " + title
		}
	}
	return title
}

// pageRequest delivers every undelivered card of a due request; the request
// becomes paged only when all of them reached Telegram, so a failed send is
// retried on a maintenance tick.
func (s *Service) pageRequest(ctx context.Context, id string, detail *RequestDetail) {
	unlock := s.lockRequest(id)
	defer unlock()
	r, cards, ok := s.loadWaiting(id)
	if !ok || !s.isOpen(r.ThreadID, id) {
		return
	}
	// Only a confirmed hidden input can proceed without the shell selection.
	if detail == nil && !s.shellSelected(r) {
		return
	}
	s.deliverWaiting(ctx, r, cards, detail)
}

// Request lock held.
func (s *Service) loadWaiting(id string) (Request, []QuestionCard, bool) {
	r, err := s.store.Request(id)
	if err != nil || r.Status != ReqWaiting {
		return Request{}, nil, false
	}
	cards, err := s.store.Cards(r.RequestID)
	if err != nil {
		log.Printf("[t3_pager] load cards: %v", err)
		return Request{}, nil, false
	}
	return r, cards, true
}

// Request lock held.
func (s *Service) deliverWaiting(ctx context.Context, r Request, cards []QuestionCard, detail *RequestDetail) {
	if len(cards) == 0 {
		var err error
		cards, err = s.buildCards(ctx, r, detail)
		if err != nil || len(cards) == 0 {
			return
		}
	}
	all := true
	for _, c := range cards {
		if !s.isOpen(r.ThreadID, r.RequestID) {
			return
		}
		if !c.Delivered && !s.sendCard(r, c, len(cards)) {
			all = false
		}
	}
	if all {
		if _, err := s.store.Transition(r.RequestID, ReqPaged, s.now(), ReqWaiting); err != nil {
			log.Printf("[t3_pager] mark paged: %v", err)
		}
	}
}

// buildCards reads the request from T3 and stores its cards (or a notice).
// Request lock held.
func (s *Service) buildCards(ctx context.Context, r Request, detail *RequestDetail) ([]QuestionCard, error) {
	notice := func(text string) ([]QuestionCard, error) {
		return s.store.SaveCards(r.RequestID, "", s.cfg.ChatID, []Question{{Question: text}})
	}
	if r.UserOnly {
		return notice("Нужен ты в T3: этот вопрос только для тебя (секрет или ссылка), в Telegram его не пересылаю.")
	}
	incident := s.filterIncidentQuestions(r.ThreadID, r.RequestID)
	if incident && s.pendingDeferrable(r.ThreadID, r.RequestID) {
		s.suppressRequest(r)
		return nil, nil
	}
	if r.Kind != KindUserInput {
		return notice(fmt.Sprintf("Thread ждёт тебя в T3 (запрос %s).", r.Kind))
	}
	var err error
	if detail == nil {
		var d RequestDetail
		d, err = s.t3.Request(ctx, r.ThreadID, r.RequestID)
		detail = &d
	}
	if err == nil && detail.Status != "" && detail.Status != requestStatusPending {
		s.mu.Lock()
		s.unmarkOpen(r.ThreadID, r.RequestID)
		s.mu.Unlock()
		s.finishClosedLocked(r.RequestID)
		return nil, nil
	}
	if err != nil || len(detail.Questions) == 0 {
		n, _ := s.store.BumpAttempts(r.RequestID)
		if err != nil {
			log.Printf("[t3_pager] read request %s: %v (attempt %d)", r.RequestID, err, n)
		}
		if n >= maxPageAttempts || (err == nil && len(detail.Questions) == 0) {
			return notice("Thread задал вопрос, но прочитать его не получилось. Ответь в T3.")
		}
		return nil, err
	}
	questions := detail.Questions
	if incident {
		if detail.Deferrable() {
			s.suppressRequest(r)
			return nil, nil
		}
		var urgent []Question
		hasRequiredDeferred := false
		for _, q := range detail.Questions {
			if q.Deferrable() {
				required := q.Required != nil && *q.Required
				// T3 message responses require every answer unless the question explicitly opts out.
				if required || (q.Required == nil && detail.Capability == CapabilityMessage) {
					hasRequiredDeferred = true
				}
				continue
			}
			urgent = append(urgent, q)
		}
		if len(urgent) == 0 {
			s.suppressRequest(r)
			return nil, nil
		}
		// Only mixed requests need a notice. Fully deferrable requests stay in T3.
		if hasRequiredDeferred {
			return notice(mixedRequiredNotice(urgent))
		}
		questions = urgent
	}
	return s.store.SaveCards(r.RequestID, detail.Capability, s.cfg.ChatID, questions)
}

// Request lock held; acquires s.mu internally.
func (s *Service) suppressRequest(r Request) {
	s.mu.Lock()
	s.unmarkOpen(r.ThreadID, r.RequestID)
	s.mu.Unlock()
	if _, err := s.store.Transition(r.RequestID, ReqSuppressed, s.now(), ReqWaiting); err != nil {
		log.Printf("[t3_pager] suppress request: %v", err)
	}
}

func mixedRequiredNotice(urgent []Question) string {
	var b strings.Builder
	if len(urgent) == 1 {
		b.WriteString(urgent[0].Question)
	} else {
		b.WriteString("Срочные вопросы:")
		for _, q := range urgent {
			b.WriteString("\n• " + q.Question)
		}
	}
	b.WriteString("\n\nВ этом запросе есть ещё обязательный отложенный вопрос — ответь в T3.")
	return b.String()
}

// sendCard sends one more copy of a card and records it; it reports
// success only when both worked. Request lock held, so no close or answer
// can slip between the send and the record.
func (s *Service) sendCard(r Request, c QuestionCard, total int) bool {
	text, rows := s.cardView(r.ThreadID, c, total, "")
	id, err := s.msg.Send(s.cfg.ChatID, text, rows)
	if err != nil {
		log.Printf("[t3_pager] send card: %v", err)
		return false
	}
	if err := s.store.AddCardMessage(c.ID, s.cfg.ChatID, id); err != nil {
		log.Printf("[t3_pager] record card message: %v", err)
		// The copy is unknown to the store: take its buttons away.
		_ = s.msg.Edit(s.cfg.ChatID, id, text+"\n\n⚠️ Копия устарела, ответь на другую или в T3.", nil)
		return false
	}
	return true
}

var tagRE = regexp.MustCompile(`<[^>]+>`)

// visibleLen is the length Telegram counts: text after entity parsing.
func visibleLen(htmlText string) int {
	return utf8.RuneCountInString(html.UnescapeString(tagRE.ReplaceAllString(htmlText, "")))
}

// cardView renders a card within Telegram's size limit. status replaces the
// buttons when non-empty.
func (s *Service) cardView(threadID string, c QuestionCard, total int, status string) (string, [][]Button) {
	for _, budget := range []struct{ desc, question int }{{maxOptionDesc, maxQuestionText}, {0, maxQuestionText}, {0, 400}, {0, 120}} {
		text, rows := s.renderCard(threadID, c, total, status, budget.desc, budget.question, false)
		if visibleLen(text) <= maxVisible {
			return text, rows
		}
	}
	// Only a very long option list gets here: list as many as fit.
	return s.renderCard(threadID, c, total, status, 0, 120, true)
}

func (s *Service) renderCard(threadID string, c QuestionCard, total int, status string, descLimit, questionLimit int, cutOptions bool) (string, [][]Button) {
	var b strings.Builder
	b.WriteString("❓ <b>" + esc(s.threadLabel(threadID, "")) + "</b>")
	if status == "" {
		b.WriteString(s.threadLinkLine(threadID))
	}
	b.WriteByte('\n')
	q := c.Question
	if q.ID == "" { // notice card
		b.WriteString(esc(q.Question))
		if status != "" {
			b.WriteString("\n\n" + esc(short(status, maxAnswerText)))
		}
		return b.String(), nil
	}
	if q.Header != "" {
		b.WriteString("<i>" + esc(short(q.Header, maxHeaderText)) + "</i>")
		if total > 1 {
			fmt.Fprintf(&b, " (%d/%d)", c.Index+1, total)
		}
		b.WriteString("\n")
	}
	b.WriteString(esc(short(q.Question, questionLimit)) + "\n")
	for i, o := range q.Options {
		line := "\n• <b>" + esc(short(o.Label, maxOptionLabel)) + "</b>"
		if descLimit > 0 && o.Description != "" && o.Description != o.Label {
			line += " — " + esc(short(o.Description, descLimit))
		}
		// Keep room for the closing lines (≤ ~700 visible characters).
		if cutOptions && visibleLen(b.String())+visibleLen(line) > maxVisible-700 {
			fmt.Fprintf(&b, "\n… ещё вариантов: %d (все — на кнопках)", len(q.Options)-i)
			break
		}
		b.WriteString(line)
	}
	if status != "" {
		b.WriteString("\n\n" + esc(short(status, maxAnswerText)))
		return b.String(), nil
	}
	if c.Answered {
		b.WriteString("\n\n✅ Ответ: " + esc(short(c.Display, maxAnswerText)) + " (жду остальные вопросы)")
		return b.String(), nil
	}
	if q.CustomAllowed() {
		b.WriteString("\n\nОтветь кнопкой или ответом на это сообщение (свой вариант).")
	} else {
		b.WriteString("\n\nОтветь кнопкой.")
	}
	id := strconv.FormatInt(c.ID, 10)
	var rows [][]Button
	for i, o := range q.Options {
		label := o.Label
		args := []string{"a", id, strconv.Itoa(i)}
		if q.Multi {
			mark := "⬜ "
			if containsInt(c.Selected, i) {
				mark = "☑️ "
			}
			label = mark + label
			args[0] = "t"
		}
		rows = append(rows, []Button{{Text: short(label, maxButtonText), Args: args}})
	}
	if q.Multi {
		rows = append(rows, []Button{{Text: "Готово", Args: []string{"d", id}}})
	}
	return b.String(), rows
}

// renderCards edits every copy of every card of a request to a final status
// ("" means "show the answer"). Request lock held.
func (s *Service) renderCards(requestID, status string) {
	cards, err := s.store.Cards(requestID)
	if err != nil {
		return
	}
	r, err := s.store.Request(requestID)
	if err != nil {
		return
	}
	for _, c := range cards {
		st := status
		if st == "" {
			st = "✅ Ответ: " + c.Display
		}
		text, _ := s.cardView(r.ThreadID, c, len(cards), st)
		s.editCard(c, text, nil)
	}
}

func (s *Service) editCard(c QuestionCard, text string, rows [][]Button) {
	msgs, err := s.store.CardMessages(c.ID)
	if err != nil {
		return
	}
	for _, m := range msgs {
		if err := s.msg.Edit(m[0], int(m[1]), text, rows); err != nil {
			log.Printf("[t3_pager] edit card: %v", err)
		}
	}
}

// authorized limits buttons and replies to the owner in the private chat.
func (s *Service) authorized(senderID, chatID int64) bool {
	return chatID == s.cfg.ChatID && senderID == chatID
}

// HandleCallback handles an inline button press and returns the toast text.
func (s *Service) HandleCallback(ctx context.Context, senderID, chatID int64, args []string) string {
	if !s.authorized(senderID, chatID) {
		return "Недоступно."
	}
	if len(args) < 2 {
		return "Кнопка устарела."
	}
	id, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil {
		return "Кнопка устарела."
	}
	idx := -1
	if len(args) > 2 {
		if idx, err = strconv.Atoi(args[2]); err != nil {
			return "Кнопка устарела."
		}
	}
	switch args[0] {
	case "x":
		return s.pressAction(ctx, id, idx)
	case "a", "t", "d":
	default:
		return "Кнопка устарела."
	}
	card, err := s.store.Card(id)
	if err != nil {
		return "Кнопка устарела."
	}
	unlock := s.lockRequest(card.RequestID)
	defer unlock()
	if card, err = s.store.Card(id); err != nil { // re-read under the lock
		return "Кнопка устарела."
	}
	req, err := s.store.Request(card.RequestID)
	if err != nil {
		return "Кнопка устарела."
	}
	if !req.Open() {
		return "Вопрос уже закрыт."
	}
	if s.knownClosed(req) {
		s.finishClosedLocked(req.RequestID)
		return "Вопрос уже закрыт."
	}
	opts := card.Question.Options
	switch args[0] {
	case "a":
		if idx < 0 || idx >= len(opts) {
			return "Кнопка устарела."
		}
		return s.answerLocked(ctx, req, card, opts[idx].Answer(), opts[idx].Label)
	case "t":
		if idx < 0 || idx >= len(opts) {
			return "Кнопка устарела."
		}
		if containsInt(card.Selected, idx) {
			card.Selected = removeInt(card.Selected, idx)
		} else {
			card.Selected = append(card.Selected, idx)
			sort.Ints(card.Selected)
		}
		if err := s.store.SetCardSelection(card.ID, card.Selected); err != nil {
			return "Ошибка: " + err.Error()
		}
		cards, _ := s.store.Cards(card.RequestID)
		text, rows := s.cardView(req.ThreadID, card, len(cards), "")
		s.editCard(card, text, rows)
		return ""
	default: // "d"
		if len(card.Selected) == 0 {
			return "Выбери хотя бы один вариант."
		}
		values := make([]string, 0, len(card.Selected))
		labels := make([]string, 0, len(card.Selected))
		for _, i := range card.Selected {
			if i >= 0 && i < len(opts) {
				values = append(values, opts[i].Answer())
				labels = append(labels, opts[i].Label)
			}
		}
		return s.answerLocked(ctx, req, card, values, strings.Join(labels, ", "))
	}
}

// HandleReply treats a text reply to a card as a free-form answer.
func (s *Service) HandleReply(ctx context.Context, senderID, chatID int64, replyTo int, text string) (bool, string) {
	if !s.authorized(senderID, chatID) || replyTo == 0 {
		return false, ""
	}
	card, err := s.store.CardByMessage(chatID, replyTo)
	if err != nil {
		return s.replyToPage(ctx, chatID, replyTo, text)
	}
	unlock := s.lockRequest(card.RequestID)
	defer unlock()
	req, err := s.store.Request(card.RequestID)
	if err != nil || !req.Open() {
		return true, "Этот вопрос уже закрыт."
	}
	if s.knownClosed(req) {
		s.finishClosedLocked(req.RequestID)
		return true, "Этот вопрос уже закрыт."
	}
	if card.Question.ID == "" {
		return true, "На этот запрос можно ответить только в T3."
	}
	if !card.Question.CustomAllowed() {
		return true, "Здесь можно ответить только кнопкой."
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return true, "Пустой ответ не отправляю."
	}
	var value any = text
	if card.Question.Multi {
		value = []string{text}
	}
	return true, s.answerLocked(ctx, req, card, value, text)
}

// answerLocked stores one card's answer and responds when every card is
// answered. The request lock is held for the whole exchange, so a close
// from T3 is applied only after the outcome is recorded.
func (s *Service) answerLocked(ctx context.Context, req Request, card QuestionCard, value any, display string) string {
	if err := s.store.SetCardAnswer(card.ID, value, display); err != nil {
		return "Ошибка: " + err.Error()
	}
	cards, err := s.store.Cards(req.RequestID)
	if err != nil {
		return "Ошибка: " + err.Error()
	}
	answers := map[string]any{}
	pending := 0
	for _, c := range cards {
		if !c.Answered {
			pending++
			continue
		}
		answers[c.Question.ID] = c.Answer
	}
	if pending > 0 {
		card.Answer, card.Display, card.Answered = value, display, true
		text, _ := s.cardView(req.ThreadID, card, len(cards), "")
		s.editCard(card, text, nil)
		return fmt.Sprintf("Принято. Осталось вопросов: %d.", pending)
	}
	if !s.isOpen(req.ThreadID, req.RequestID) {
		// T3 already reported the request resolved; its close waits for this lock.
		s.finishClosedLocked(req.RequestID)
		return "Вопрос уже закрыт в T3."
	}

	retryText := "Не отправилось в T3, нажми ещё раз."
	if cards[0].Capability == CapabilityNotResumable {
		// A thread message cannot target a hidden input by ID. Re-check
		// both the request and the selected ID immediately before sending.
		d, derr := s.t3.Request(ctx, req.ThreadID, req.RequestID)
		if (derr == nil && d.Status != "" && d.Status != requestStatusPending) || !s.isOpen(req.ThreadID, req.RequestID) {
			s.mu.Lock()
			s.unmarkOpen(req.ThreadID, req.RequestID)
			s.mu.Unlock()
			s.finishClosedLocked(req.RequestID)
			return "Вопрос уже закрыт в T3."
		}
		if derr != nil {
			err = derr // unknown state: do not send blind, let the owner retry
		} else if d.Status != requestStatusPending || !s.shellSelected(req) {
			err = errors.New("cannot address a thread message to this request")
			retryText = "Ответь в T3 или повтори, когда этот вопрос снова станет активным."
		} else {
			err = s.t3.Message(ctx, req.ThreadID, answersText(cards), "answer:"+req.RequestID)
		}
	} else {
		err = s.t3.Respond(ctx, req.ThreadID, req.RequestID, answers)
	}
	if errors.Is(err, ErrRejected) {
		// Close only when T3 confirms the request is no longer pending; an
		// empty status is unknown, not closed.
		if d, derr := s.t3.Request(ctx, req.ThreadID, req.RequestID); derr == nil && d.Status != "" && d.Status != requestStatusPending {
			s.mu.Lock()
			s.unmarkOpen(req.ThreadID, req.RequestID)
			s.mu.Unlock()
			s.finishClosedLocked(req.RequestID)
			return "Вопрос уже закрыт в T3."
		}
	}
	if err != nil {
		// Keep the collected answers; reopen only this card so a press retries.
		if rerr := s.store.ReopenCard(card.ID); rerr != nil {
			log.Printf("[t3_pager] reopen card: %v", rerr)
		}
		if fresh, ferr := s.store.Card(card.ID); ferr == nil {
			text, rows := s.cardView(req.ThreadID, fresh, len(cards), "")
			s.editCard(fresh, text+"\n\n⚠️ "+retryText, rows)
		}
		log.Printf("[t3_pager] respond %s: %v", req.RequestID, err)
		return retryText
	}
	if _, err := s.store.Transition(req.RequestID, ReqAnswered, s.now(), ReqWaiting, ReqPaged); err != nil {
		log.Printf("[t3_pager] mark answered: %v", err)
	}
	s.mu.Lock()
	s.unmarkOpen(req.ThreadID, req.RequestID)
	s.mu.Unlock()
	s.renderCards(req.RequestID, "")
	return "Ответ отправлен."
}

func answersText(cards []QuestionCard) string {
	var b strings.Builder
	b.WriteString("Ответ владельца из Telegram (пейджер):")
	for _, c := range cards {
		b.WriteString("\n- " + c.Question.Question + " → " + c.Display)
	}
	return b.String()
}

// NotifyRequest is the body of POST /t3pager/notify.
type NotifyRequest struct {
	ThreadID    string   `json:"thread_id"`
	ThreadTitle string   `json:"thread_title"`
	Level       string   `json:"level"`
	Text        string   `json:"text"`
	Link        string   `json:"link"`
	Actions     []string `json:"actions"`
	Key         string   `json:"key"`
}

// NotifyResult tells the agent what happened to its page.
type NotifyResult struct {
	ID     int64  `json:"id"`
	Status string `json:"status"` // sent, queued, held, duplicate
}

// Notify stores and, when allowed, sends a page.
func (s *Service) Notify(req NotifyRequest) (NotifyResult, error) {
	req.ThreadID = strings.TrimSpace(req.ThreadID)
	req.Text = strings.TrimSpace(req.Text)
	req.Level = strings.ToLower(strings.TrimSpace(req.Level))
	if req.ThreadID == "" || req.Text == "" {
		return NotifyResult{}, errors.New("thread_id and text are required")
	}
	switch req.Level {
	case LevelShowstopper, LevelMilestone, LevelArtifact:
	default:
		return NotifyResult{}, errors.New("level must be showstopper, milestone or artifact")
	}
	if len(req.Actions) > maxActions {
		return NotifyResult{}, fmt.Errorf("at most %d actions", maxActions)
	}
	for i, a := range req.Actions {
		a = strings.TrimSpace(a)
		if a == "" || utf8.RuneCountInString(a) > maxActionText {
			return NotifyResult{}, fmt.Errorf("action labels must be 1-%d characters", maxActionText)
		}
		req.Actions[i] = a
	}
	now := s.now()
	// Store the text shown on the original page.
	page, dup, err := s.store.AddPage(Page{
		ThreadID: req.ThreadID, ThreadTitle: short(strings.TrimSpace(req.ThreadTitle), maxTitleText), Level: req.Level,
		Text: short(req.Text, maxPageText), Link: short(strings.TrimSpace(req.Link), maxLinkText),
		Actions: req.Actions, Key: strings.TrimSpace(req.Key), Status: PageQueued, ChatID: s.cfg.ChatID, CreatedAt: now,
	})
	if err != nil {
		return NotifyResult{}, err
	}
	if dup {
		return NotifyResult{ID: page.ID, Status: "duplicate"}, nil
	}
	if req.Level == LevelShowstopper {
		if err := s.store.Watch(req.ThreadID, now.Add(s.cfg.ShowstopperWatch), "showstopper"); err == nil {
			var closed []string
			s.mu.Lock()
			s.watch[req.ThreadID] = true
			if t, ok := s.threads[req.ThreadID]; ok {
				closed = s.applyThread(t) // a question already pending in this thread now counts
			}
			s.mu.Unlock()
			for _, id := range closed {
				id := id
				s.async(func() { s.finishClosed(id) })
			}
		}
	}
	if page.Level == LevelShowstopper {
		return NotifyResult{ID: page.ID, Status: s.sendPages([]Page{page})}, nil
	}
	// Never make the agent wait behind a slow capped send: the tick flushes
	// the page instead.
	if !s.cappedMu.TryLock() {
		return NotifyResult{ID: page.ID, Status: PageQueued}, nil
	}
	defer s.cappedMu.Unlock()
	if page.Plain() {
		last, err := s.store.LastSent(req.ThreadID)
		if err == nil && !last.IsZero() && now.Sub(last) < s.cfg.MilestoneInterval {
			return NotifyResult{ID: page.ID, Status: PageQueued}, nil
		}
	}
	status := s.sendPagesCapped([]Page{page})
	if cur, err := s.store.Page(page.ID); err == nil && cur.Status == PageSent {
		status = PageSent
	}
	return NotifyResult{ID: page.ID, Status: status}, nil
}

// flushQueued retries queued pages: showstoppers and pages with buttons one
// by one, plain pages merged per thread once the thread interval passed.
func (s *Service) flushQueued(now time.Time) {
	pages, err := s.store.Pages(now.Add(-48*time.Hour), PageQueued)
	if err != nil || len(pages) == 0 {
		return
	}
	for _, p := range pages {
		switch {
		case p.Level == LevelAsk || p.Level == LevelStall:
			s.sendWatchdogPage(p) // retries stay inside the noise budget
		case uncapped(p.Level):
			s.sendPages([]Page{p})
		}
	}
	s.cappedMu.Lock()
	defer s.cappedMu.Unlock()
	plain := map[string][]Page{}
	var order []string
	for _, p := range pages {
		if uncapped(p.Level) {
			continue
		}
		if !p.Plain() {
			s.sendPagesCapped([]Page{p})
			continue
		}
		if _, ok := plain[p.ThreadID]; !ok {
			order = append(order, p.ThreadID)
		}
		plain[p.ThreadID] = append(plain[p.ThreadID], p)
	}
	for _, th := range order {
		last, err := s.store.LastSent(th)
		if err == nil && !last.IsZero() && now.Sub(last) < s.cfg.MilestoneInterval {
			continue
		}
		for _, group := range s.groupBySize(plain[th]) {
			s.sendPagesCapped(group)
		}
	}
}

// groupBySize splits pages of one thread into messages that fit Telegram.
func (s *Service) groupBySize(pages []Page) [][]Page {
	var out [][]Page
	var cur []Page
	for _, p := range pages {
		next := append(append([]Page(nil), cur...), p)
		if len(cur) > 0 {
			if text, _ := s.pageView(next); visibleLen(text) > maxVisible {
				out = append(out, cur)
				next = []Page{p}
			}
		}
		cur = next
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// sendPagesCapped sends milestone, artifact and action pages within the
// hourly cap. cappedMu held, so counts and claims cannot race.
func (s *Service) sendPagesCapped(pages []Page) string {
	now := s.now()
	n, err := s.store.MessagesSince(now.Add(-time.Hour))
	if err == nil && n >= s.cfg.MaxPerHour {
		claimed, err := s.store.ClaimPages(pageIDs(pages), now)
		if err != nil || len(claimed) == 0 {
			return PageQueued
		}
		if err := s.store.HoldPages(pageIDs(claimed)); err != nil {
			log.Printf("[t3_pager] hold pages: %v", err)
		}
		hourStart := now.Truncate(time.Hour)
		s.mu.Lock()
		report := !s.overflow.Equal(hourStart)
		s.overflow = hourStart
		s.mu.Unlock()
		if report {
			_, _ = s.msg.Send(s.cfg.ChatID, "📟 Слишком много вех за час: остальные покажу в ежедневной сводке.", nil)
		}
		return PageHeld
	}
	return s.sendPages(pages)
}

// sendPages claims queued pages and sends them as one Telegram message.
// Showstoppers call it directly, without any service lock.
func (s *Service) sendPages(pages []Page) string {
	now := s.now()
	claimed, err := s.store.ClaimPages(pageIDs(pages), now)
	if err != nil {
		log.Printf("[t3_pager] claim pages: %v", err)
		return PageQueued
	}
	if len(claimed) == 0 {
		return PageSent // another sender has them
	}
	text, rows := s.pageView(claimed)
	msgID, err := s.msg.Send(s.cfg.ChatID, text, rows)
	if err != nil {
		log.Printf("[t3_pager] send page: %v", err)
		if rerr := s.store.ReleasePages(pageIDs(claimed)); rerr != nil {
			log.Printf("[t3_pager] release pages: %v", rerr) // RequeueStale picks them up
		}
		return PageQueued
	}
	if err := s.store.MarkPagesSent(pageIDs(claimed), msgID, now); err != nil {
		if err = s.store.MarkPagesSent(pageIDs(claimed), msgID, now); err != nil {
			log.Printf("[t3_pager] record sent pages: %v", err)
		}
	}
	return PageSent
}

func pageIDs(pages []Page) []int64 {
	ids := make([]int64, len(pages))
	for i, p := range pages {
		ids[i] = p.ID
	}
	return ids
}

var levelIcon = map[string]string{
	LevelShowstopper: "🚨 Showstopper", LevelMilestone: "📍 Веха", LevelArtifact: "📦 Готово",
	LevelAsk: "🙋 Нужен ты", LevelStall: "⏸ Стоит",
}

func (s *Service) pageView(pages []Page) (string, [][]Button) {
	p := pages[0]
	var b strings.Builder
	b.WriteString("<b>" + levelIcon[p.Level] + "</b> · " + esc(s.threadLabel(p.ThreadID, p.ThreadTitle)) + "\n")
	needsThreadLink := false
	for i, pg := range pages {
		if i > 0 {
			b.WriteString("\n")
		}
		if len(pages) > 1 {
			b.WriteString("• ")
		}
		b.WriteString(esc(pg.Text))
		if pg.Link != "" {
			b.WriteString("\n" + esc(pg.Link))
		} else {
			needsThreadLink = true
		}
	}
	if needsThreadLink {
		b.WriteString(s.threadLinkLine(p.ThreadID))
	}
	if len(pages) == 1 && (p.Level == LevelAsk || p.Level == LevelStall) {
		b.WriteString("\n\n<i>Ответ на это сообщение уйдёт текстом в thread.</i>")
	}
	if len(pages) != 1 || len(p.Actions) == 0 {
		return b.String(), nil
	}
	return b.String(), actionButtons(p)
}

func actionButtons(p Page) [][]Button {
	id := strconv.FormatInt(p.ID, 10)
	row := make([]Button, 0, len(p.Actions))
	for i, a := range p.Actions {
		row = append(row, Button{Text: a, Args: []string{"x", id, strconv.Itoa(i)}})
	}
	return [][]Button{row}
}

func (p Page) watchdogAction() bool {
	return p.Level == LevelAsk || p.Level == LevelStall
}

func actionReceipt(p Page) string {
	choice := "«" + oneLine(p.Chosen) + "»"
	switch p.ActionState {
	case ActionDelivered:
		return "T3 принял ответ " + choice + "."
	case ActionRejected:
		return "T3 отклонил ответ " + choice + "."
	default:
		return "Выбран ответ " + choice + ". Жду подтверждения T3."
	}
}

// Edit the original card in place. A pending choice is locked until T3
// confirms it or definitively refuses the command.
func (s *Service) editAction(p Page) {
	if p.MessageID == 0 {
		return
	}
	text := "<b>" + esc(actionReceipt(p)) + "</b>\n" + esc(s.threadLabel(p.ThreadID, p.ThreadTitle)) + s.threadLinkLine(p.ThreadID)
	var rows [][]Button
	if p.ActionState == ActionRejected {
		rows = actionButtons(p)
	}
	err := s.msg.Edit(p.ChatID, p.MessageID, text, rows)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.editRetries, p.ID)
		return
	}
	log.Printf("[t3_pager] failed to edit action receipt for page %d", p.ID)
	if s.editRetries == nil {
		s.editRetries = make(map[int64]int)
	}
	s.editRetries[p.ID]++
	if s.editRetries[p.ID] >= maxPageAttempts {
		delete(s.editRetries, p.ID)
	}
}

// A transient Telegram failure must not replay the choice or create a new
// card. Re-read under the page lock so a late edit cannot undo confirmation.
func (s *Service) retryActionEdits() {
	s.mu.Lock()
	ids := make([]int64, 0, len(s.editRetries))
	for id := range s.editRetries {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		unlock := s.lockRequest(fmt.Sprintf("page:%d", id))
		s.mu.Lock()
		pending := s.editRetries[id] > 0
		s.mu.Unlock()
		if pending {
			if p, err := s.store.Page(id); err == nil {
				s.editAction(p)
			}
		}
		unlock()
	}
}

// pressAction records a pressed action and relays it into the page's
// thread. While the outcome of a relay is unknown (pending), every press and
// the tick retry that same command; after T3 rejected it, a new press picks
// an action again with a new command ID.
func (s *Service) pressAction(ctx context.Context, pageID int64, idx int) string {
	unlock := s.lockRequest(fmt.Sprintf("page:%d", pageID))
	defer unlock()
	p, err := s.store.Page(pageID)
	if err != nil || idx < 0 || idx >= len(p.Actions) {
		return "Кнопка устарела."
	}
	firstPress := p.ActionState != ActionPending
	switch p.ActionState {
	case ActionDelivered:
		return actionReceipt(p)
	case ActionPending:
		// Even a stale tap on another button retries the original choice.
	case "", ActionRejected:
		ok, err := s.store.ChooseAction(p.ID, p.Actions[idx])
		if err != nil {
			return "Ошибка: " + err.Error()
		}
		if !ok {
			return "Кнопка устарела."
		}
		if p, err = s.store.Page(pageID); err != nil {
			return "Ошибка: " + err.Error()
		}
	default:
		return "Кнопка устарела."
	}
	p.ActionState = s.deliverAction(ctx, p)
	if p.ActionState == ActionPending && firstPress && !p.watchdogAction() {
		s.editAction(p)
	}
	if p.ActionState == ActionDelivered && p.watchdogAction() {
		return "Отправлено в thread."
	}
	return actionReceipt(p)
}

// deliverAction relays the chosen action and returns the durable state.
// Both the callback and tick hold the page lock.
func (s *Service) deliverAction(ctx context.Context, p Page) string {
	key := fmt.Sprintf("page:%d:action:%s:%d", p.ID, p.Chosen, p.Attempt)
	var err error
	if p.watchdogAction() {
		msg := fmt.Sprintf("Владелец нажал «%s» в Telegram (пейджер) на сообщение:\n%s", p.Chosen, p.Text)
		err = s.t3.Message(ctx, p.ThreadID, msg, key)
	} else {
		// The originating thread has the page ID. Repeating the page body
		// here would turn a confirmation back into the original request.
		msg := fmt.Sprintf("Владелец нажал «%s» в Telegram на карточке №%d.", oneLine(p.Chosen), p.ID)
		err = s.t3.Action(ctx, p.ThreadID, msg, key)
	}
	if err != nil && !errors.Is(err, ErrRejected) {
		return ActionPending
	}
	p.ActionState = ActionDelivered
	if err != nil {
		p.ActionState = ActionRejected
	}
	if storeErr := s.store.SetActionState(p.ID, p.ActionState); storeErr != nil {
		log.Printf("[t3_pager] record action result: %v", storeErr)
		return ActionPending
	}
	if !p.watchdogAction() {
		s.editAction(p)
	} else if err == nil && p.MessageID != 0 {
		text, _ := s.pageView([]Page{p})
		_ = s.msg.Edit(p.ChatID, p.MessageID, text+"\n\n→ В thread отправлено: «"+esc(p.Chosen)+"»", nil)
	}
	return p.ActionState
}

// retryActions re-sends chosen actions whose relay outcome is unknown.
func (s *Service) retryActions(ctx context.Context) {
	pages, err := s.store.PendingActions()
	if err != nil {
		return
	}
	for _, p := range pages {
		unlock := s.lockRequest(fmt.Sprintf("page:%d", p.ID))
		if cur, err := s.store.Page(p.ID); err == nil && cur.ActionState == ActionPending {
			s.deliverAction(ctx, cur)
		}
		unlock()
	}
}

// SendSummary sends the daily summary: open questions (re-sent with
// buttons), pages of the last 24 hours and model or limit problems.
func (s *Service) SendSummary(ctx context.Context) error {
	now := s.now()
	reqs, err := s.store.OpenRequests()
	if err != nil {
		return err
	}
	open, uncertain := s.summaryRequests(ctx, reqs)
	pages, err := s.store.Pages(now.Add(-24*time.Hour), "")
	if err != nil {
		return err
	}
	var lines []string
	lines = append(lines, "<b>📟 Сводка за сутки</b>", "")
	if len(open) == 0 && !uncertain {
		lines = append(lines, "<b>Ждут ответа</b>: нет")
	} else {
		lines = append(lines, "<b>Ждут ответа</b>")
	}
	for _, r := range open {
		lines = append(lines, fmt.Sprintf("• %s — с %s", esc(s.threadLabel(r.ThreadID, "")), r.CreatedAt.In(s.cfg.Location).Format("02.01 15:04")))
	}
	if uncertain {
		lines = append(lines, "Не удалось проверить часть вопросов в T3.")
	}
	lines = append(lines, "")
	if len(pages) == 0 {
		lines = append(lines, "<b>Вехи</b>: нет")
	} else {
		lines = append(lines, "<b>Вехи</b>")
	}
	for _, p := range pages {
		if p.Chosen != "" {
			lines = append(lines, "• "+esc(s.threadLabel(p.ThreadID, p.ThreadTitle))+" — "+esc(actionReceipt(p)))
			continue
		}
		mark := ""
		if p.Status != PageSent {
			mark = " (не отправлялось)"
		}
		lines = append(lines, fmt.Sprintf("• %s %s — %s%s", strings.Fields(levelIcon[p.Level])[0],
			esc(s.threadLabel(p.ThreadID, p.ThreadTitle)), esc(short(firstLine(p.Text), 160)), mark))
	}
	lines = append(lines, "")
	problems := s.limitProblems(now)
	if len(problems) == 0 {
		lines = append(lines, "<b>Модели и лимиты</b>: проблем нет")
	} else {
		lines = append(lines, "<b>Модели и лимиты</b>")
	}
	for _, line := range problems {
		lines = append(lines, "• "+esc(line))
	}
	for _, chunk := range splitLines(lines, maxVisible) {
		if _, err := s.msg.Send(s.cfg.ChatID, chunk, nil); err != nil {
			return err
		}
	}
	// Re-send open questions with their buttons; every copy keeps working.
	for _, r := range open {
		if r.Status == ReqWaiting {
			if s.claimSelected(r, s.now()) {
				s.pageRequest(ctx, r.RequestID, nil)
			}
			continue
		}
		s.resendCards(r)
	}
	return nil
}

func (s *Service) resendCards(r Request) {
	unlock := s.lockRequest(r.RequestID)
	defer unlock()
	cur, err := s.store.Request(r.RequestID)
	if err != nil || cur.Status != ReqPaged || !s.isOpen(r.ThreadID, r.RequestID) {
		return
	}
	cards, err := s.store.Cards(r.RequestID)
	if err != nil {
		return
	}
	for _, c := range cards {
		if !c.Answered {
			s.sendCard(r, c, len(cards))
		}
	}
}

// limitProblems groups threads that hit usage limits or provider errors in the last 24 hours.
func (s *Service) limitProblems(now time.Time) []string {
	type group struct {
		class, model string
		count        int
		reset        time.Time
	}
	groups := map[string]*group{}
	s.mu.Lock()
	for _, t := range s.threads {
		if t.Gone() {
			continue
		}
		updated, _ := time.Parse(time.RFC3339Nano, t.UpdatedAt)
		if !updated.IsZero() && now.Sub(updated) > 24*time.Hour {
			continue
		}
		class := ""
		var reset time.Time
		if t.UsageLimitResetAt != nil && *t.UsageLimitResetAt != "" {
			if r, err := time.Parse(time.RFC3339Nano, *t.UsageLimitResetAt); err == nil && r.After(now) {
				class, reset = "usage_limit", r
			}
		}
		if class == "" && t.LastErrorClass != nil && *t.LastErrorClass != "" && t.Status == "failed" {
			class = *t.LastErrorClass
		}
		if class == "" {
			continue
		}
		model := t.ModelSelection.Model
		if model == "" {
			model = t.ModelSelection.InstanceID
		}
		key := class + "|" + model
		g := groups[key]
		if g == nil {
			g = &group{class: class, model: model}
			groups[key] = g
		}
		g.count++
		if !reset.IsZero() && (g.reset.IsZero() || reset.Before(g.reset)) {
			g.reset = reset
		}
	}
	s.mu.Unlock()
	list := make([]*group, 0, len(groups))
	for _, g := range groups {
		list = append(list, g)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].count != list[j].count {
			return list[i].count > list[j].count
		}
		return list[i].class+list[i].model < list[j].class+list[j].model
	})
	var out []string
	for i, g := range list {
		if i == maxSummaryGroups {
			out = append(out, fmt.Sprintf("и ещё групп: %d", len(list)-maxSummaryGroups))
			break
		}
		line := fmt.Sprintf("%s: %s — threads: %d", g.class, g.model, g.count)
		if !g.reset.IsZero() {
			line += ", сброс " + g.reset.In(s.cfg.Location).Format("02.01 15:04")
		}
		out = append(out, line)
	}
	return out
}

func esc(s string) string { return html.EscapeString(s) }

// threadLinkLine renders a compact link so its URL doesn't consume the
// message's visible character budget. Omit oversized URLs to keep them intact.
func (s *Service) threadLinkLine(threadID string) string {
	if s.cfg.ThreadLink == "" || threadID == "" || len(threadID) > maxLinkText {
		return ""
	}
	link := strings.ReplaceAll(s.cfg.ThreadLink, "{thread}", encodeThreadID(threadID))
	if len(link) > maxLinkText {
		return ""
	}
	return "\n" + `<a href="` + esc(link) + `">Открыть в T3</a>`
}

// encodeThreadID matches encodeURIComponent in T3's universal link builder.
func encodeThreadID(id string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(id); i++ {
		c := id[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' ||
			strings.ContainsRune("-_.!~*'()", rune(c)) {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}

// short cuts plain text (before HTML escaping) to n runes.
func short(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// splitLines joins complete lines into messages of at most n visible
// characters, so HTML tags (which never span lines here) stay balanced.
func splitLines(lines []string, n int) []string {
	var out []string
	var cur strings.Builder
	for _, l := range lines {
		if cur.Len() > 0 && visibleLen(cur.String())+1+visibleLen(l) > n {
			out = append(out, cur.String())
			cur.Reset()
		}
		if cur.Len() > 0 {
			cur.WriteString("\n")
		}
		cur.WriteString(l)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func containsInt(xs []int, v int) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func removeInt(xs []int, v int) []int {
	out := xs[:0]
	for _, x := range xs {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}
