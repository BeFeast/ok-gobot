package t3pager

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log"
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
	maxCardText      = 3500
	maxButtonText    = 60
	maxActions       = 4
	maxActionText    = 32
	maxSummaryGroups = 8
	reconnectMin     = 2 * time.Second
	reconnectMax     = time.Minute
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

	mu       sync.Mutex
	ready    bool
	threads  map[string]Thread
	projects map[string]string
	open     map[string]map[string]bool // thread -> open request IDs (waiting or paged)
	watch    map[string]bool
	inFlight map[string]bool
	overflow time.Time // start of the hour whose cap overflow was already reported
}

// New builds a pager service.
func New(cfg *Settings, store *Store, t3 T3, msg Messenger) (*Service, error) {
	if cfg == nil || store == nil || t3 == nil || msg == nil {
		return nil, errors.New("t3_pager: incomplete setup")
	}
	s := &Service{
		cfg: cfg, store: store, t3: t3, msg: msg, now: time.Now,
		threads: map[string]Thread{}, projects: map[string]string{},
		open: map[string]map[string]bool{}, watch: map[string]bool{}, inFlight: map[string]bool{},
	}
	reqs, err := store.RequestsByStatus(ReqWaiting, ReqPaged)
	if err != nil {
		return nil, err
	}
	for _, r := range reqs {
		s.markOpen(r.ThreadID, r.RequestID)
	}
	if s.watch, err = store.Watched(s.now()); err != nil {
		return nil, err
	}
	return s, nil
}

// SetClock replaces the clock (tests).
func (s *Service) SetClock(now func() time.Time) { s.now = now }

func (s *Service) markOpen(threadID, requestID string) {
	m := s.open[threadID]
	if m == nil {
		m = map[string]bool{}
		s.open[threadID] = m
	}
	m[requestID] = true
}

func (s *Service) unmarkOpen(threadID, requestID string) {
	if m := s.open[threadID]; m != nil {
		delete(m, requestID)
		if len(m) == 0 {
			delete(s.open, threadID)
		}
	}
}

// Run follows the T3 shell stream and pages due questions until ctx ends.
func (s *Service) Run(ctx context.Context) {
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
	backoff := reconnectMin
	for ctx.Err() == nil {
		started := time.Now()
		err := s.t3.SubscribeShell(ctx, s.HandleEvent)
		s.mu.Lock()
		s.ready = false
		s.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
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

// watched decides whether a thread's questions are paged. Lock held.
func (s *Service) watched(t Thread) bool {
	if t.Gone() {
		return false
	}
	if s.cfg.Threads[t.ID] || s.watch[t.ID] {
		return true
	}
	if t.Child() || strings.HasPrefix(t.ID, "thread:") {
		return false // delegated and child threads: only when listed or watched
	}
	for _, re := range s.cfg.TitlePatterns {
		if re.MatchString(t.Title) {
			return true
		}
	}
	return false
}

// HandleEvent applies one shell event.
func (s *Service) HandleEvent(ev ShellEvent) {
	var closed []Request
	s.mu.Lock()
	switch {
	case ev.Kind == "snapshot" && ev.Snapshot != nil:
		for _, p := range ev.Snapshot.Projects {
			s.projects[p.ID] = p.Title
		}
		if len(ev.Snapshot.Threads) > 0 {
			present := map[string]bool{}
			for _, t := range ev.Snapshot.Threads {
				present[t.ID] = true
				closed = append(closed, s.applyThread(t)...)
			}
			// A full snapshot: open requests of threads missing from it are gone.
			for threadID, reqs := range s.open {
				if present[threadID] {
					continue
				}
				for id := range reqs {
					closed = append(closed, Request{RequestID: id, ThreadID: threadID})
				}
			}
			s.ready = true
		}
	case ev.Thread != nil:
		closed = s.applyThread(*ev.Thread)
	}
	s.mu.Unlock()
	for _, r := range closed {
		s.closeRequest(r)
	}
}

// applyThread stores a thread and returns open requests it no longer waits on. Lock held.
func (s *Service) applyThread(t Thread) []Request {
	s.threads[t.ID] = t
	current := ""
	if t.Pending != nil && !t.Gone() {
		current = t.Pending.ID
	}
	var closed []Request
	for id := range s.open[t.ID] {
		if id != current {
			closed = append(closed, Request{RequestID: id, ThreadID: t.ID})
		}
	}
	if current != "" && !s.open[t.ID][current] && s.watched(t) {
		created := t.Pending.CreatedAt
		if created.IsZero() {
			created = s.now()
		}
		r, err := s.store.SeeRequest(Request{RequestID: current, ThreadID: t.ID, Kind: t.Pending.Kind, UserOnly: t.Pending.UserOnly, CreatedAt: created}, s.now())
		if err != nil {
			log.Printf("[t3_pager] store request: %v", err)
		} else if r.Status == ReqWaiting || r.Status == ReqPaged {
			s.markOpen(t.ID, current)
		}
	}
	return closed
}

// closeRequest marks a request resolved elsewhere and updates its cards.
func (s *Service) closeRequest(r Request) {
	s.mu.Lock()
	s.unmarkOpen(r.ThreadID, r.RequestID)
	inFlight := s.inFlight[r.RequestID]
	s.mu.Unlock()
	if inFlight {
		return // our own answer is landing; respond() settles the status
	}
	stored, err := s.store.Request(r.RequestID)
	if err != nil {
		return
	}
	if stored.Status != ReqWaiting && stored.Status != ReqPaged {
		return
	}
	if err := s.store.SetRequestStatus(r.RequestID, ReqClosed, s.now()); err != nil {
		log.Printf("[t3_pager] close request: %v", err)
	}
	if stored.Status == ReqPaged {
		s.renderCards(r.RequestID, "⏹ Закрыт в T3")
	}
}

// Tick pages due questions and flushes queued pages.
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
		reqs, err := s.store.RequestsByStatus(ReqWaiting)
		if err != nil {
			log.Printf("[t3_pager] list requests: %v", err)
		}
		for _, r := range reqs {
			if now.Sub(r.CreatedAt) < s.cfg.Delay || !s.stillPending(r) {
				continue
			}
			s.pageRequest(ctx, r)
		}
	}
	s.flushQueued(now)
}

func (s *Service) stillPending(r Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.threads[r.ThreadID]
	return ok && t.Pending != nil && t.Pending.ID == r.RequestID && s.open[r.ThreadID][r.RequestID]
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
	if ok {
		if p := s.projects[t.ProjectID]; p != "" {
			return p + " · " + title
		}
	}
	return title
}

// pageRequest sends a due request to Telegram.
func (s *Service) pageRequest(ctx context.Context, r Request) {
	notice := func(text string) {
		cards, err := s.store.SaveCards(r.RequestID, "", s.cfg.ChatID, []Question{{Question: text}})
		if err != nil || len(cards) == 0 {
			log.Printf("[t3_pager] save notice: %v", err)
			return
		}
		s.sendCard(r, cards[0], 1)
		_ = s.store.SetRequestStatus(r.RequestID, ReqPaged, s.now())
	}
	if r.UserOnly {
		notice("Нужен ты в T3: этот вопрос только для тебя (секрет или ссылка), в Telegram его не пересылаю.")
		return
	}
	if r.Kind != KindUserInput {
		notice(fmt.Sprintf("Thread ждёт тебя в T3 (запрос %s).", r.Kind))
		return
	}
	detail, err := s.t3.Request(ctx, r.ThreadID, r.RequestID)
	if err == nil && detail.Status != "" && detail.Status != requestStatusPending {
		s.closeRequest(r)
		return
	}
	if err != nil || len(detail.Questions) == 0 {
		n, _ := s.store.BumpAttempts(r.RequestID)
		if err != nil {
			log.Printf("[t3_pager] read request %s: %v (attempt %d)", r.RequestID, err, n)
		}
		if n >= maxPageAttempts || (err == nil && len(detail.Questions) == 0) {
			notice("Thread задал вопрос, но прочитать его не получилось. Ответь в T3.")
		}
		return
	}
	cards, err := s.store.SaveCards(r.RequestID, detail.Capability, s.cfg.ChatID, detail.Questions)
	if err != nil {
		log.Printf("[t3_pager] save cards: %v", err)
		return
	}
	for _, c := range cards {
		if c.MessageID == 0 {
			s.sendCard(r, c, len(cards))
		}
	}
	_ = s.store.SetRequestStatus(r.RequestID, ReqPaged, s.now())
}

func (s *Service) sendCard(r Request, c QuestionCard, total int) {
	text, rows := s.cardView(r.ThreadID, c, total, "")
	id, err := s.msg.Send(s.cfg.ChatID, text, rows)
	if err != nil {
		log.Printf("[t3_pager] send card: %v", err)
		return
	}
	_ = s.store.SetCardMessage(c.ID, id)
}

// cardView renders a card. status replaces the buttons when non-empty.
func (s *Service) cardView(threadID string, c QuestionCard, total int, status string) (string, [][]Button) {
	var b strings.Builder
	b.WriteString("❓ <b>" + esc(s.threadLabel(threadID, "")) + "</b>\n")
	q := c.Question
	if q.ID == "" { // notice card
		b.WriteString(esc(q.Question))
		if status != "" {
			b.WriteString("\n\n" + esc(status))
		}
		return clip(b.String()), nil
	}
	if q.Header != "" {
		b.WriteString("<i>" + esc(q.Header) + "</i>")
		if total > 1 {
			fmt.Fprintf(&b, " (%d/%d)", c.Index+1, total)
		}
		b.WriteString("\n")
	}
	b.WriteString(esc(q.Question) + "\n")
	for _, o := range q.Options {
		b.WriteString("\n• <b>" + esc(o.Label) + "</b>")
		if o.Description != "" {
			b.WriteString(" — " + esc(o.Description))
		}
	}
	if status != "" {
		b.WriteString("\n\n" + esc(status))
		return clip(b.String()), nil
	}
	if c.Answered {
		b.WriteString("\n\n✅ Ответ: " + esc(c.Answer) + " (жду остальные вопросы)")
		return clip(b.String()), nil
	}
	b.WriteString("\n\nОтветь кнопкой или ответом на это сообщение (свой вариант).")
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
	return clip(b.String()), rows
}

// renderCards edits every shown card of a request to a final status.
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
		if c.MessageID == 0 {
			continue
		}
		st := status
		if st == "" {
			st = "✅ Ответ: " + c.Answer
		}
		text, _ := s.cardView(r.ThreadID, c, len(cards), st)
		if err := s.msg.Edit(c.ChatID, c.MessageID, text, nil); err != nil {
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
	req, err := s.store.Request(card.RequestID)
	if err != nil {
		return "Кнопка устарела."
	}
	if req.Status != ReqPaged {
		return "Вопрос уже закрыт."
	}
	opts := card.Question.Options
	switch args[0] {
	case "a":
		if idx < 0 || idx >= len(opts) {
			return "Кнопка устарела."
		}
		return s.answer(ctx, req, card, opts[idx].Label)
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
		_ = s.msg.Edit(card.ChatID, card.MessageID, text, rows)
		return ""
	default: // "d"
		if len(card.Selected) == 0 {
			return "Выбери хотя бы один вариант."
		}
		labels := make([]string, 0, len(card.Selected))
		for _, i := range card.Selected {
			if i >= 0 && i < len(opts) {
				labels = append(labels, opts[i].Label)
			}
		}
		return s.answer(ctx, req, card, strings.Join(labels, ", "))
	}
}

// HandleReply treats a text reply to a card as a free-form answer.
func (s *Service) HandleReply(ctx context.Context, senderID, chatID int64, replyTo int, text string) (bool, string) {
	if !s.authorized(senderID, chatID) || replyTo == 0 {
		return false, ""
	}
	card, err := s.store.CardByMessage(chatID, replyTo)
	if err != nil {
		return false, ""
	}
	req, err := s.store.Request(card.RequestID)
	if err != nil || req.Status != ReqPaged {
		return true, "Этот вопрос уже закрыт."
	}
	if card.Question.ID == "" {
		return true, "На этот запрос можно ответить только в T3."
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return true, "Пустой ответ не отправляю."
	}
	return true, s.answer(ctx, req, card, text)
}

// answer stores one card's answer and responds when every card is answered.
func (s *Service) answer(ctx context.Context, req Request, card QuestionCard, value string) string {
	s.mu.Lock()
	if s.inFlight[req.RequestID] {
		s.mu.Unlock()
		return "Уже отправляю ответ."
	}
	s.inFlight[req.RequestID] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.inFlight, req.RequestID)
		s.mu.Unlock()
	}()

	if err := s.store.SetCardAnswer(card.ID, value); err != nil {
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
		card.Answer, card.Answered = value, true
		text, _ := s.cardView(req.ThreadID, card, len(cards), "")
		_ = s.msg.Edit(card.ChatID, card.MessageID, text, nil)
		return fmt.Sprintf("Принято. Осталось вопросов: %d.", pending)
	}
	capability := cards[0].Capability
	if capability == CapabilityLive || capability == "" {
		err = s.t3.Respond(ctx, req.ThreadID, req.RequestID, answers)
	} else {
		err = s.t3.Message(ctx, req.ThreadID, answersText(cards), "answer:"+req.RequestID)
	}
	if errors.Is(err, ErrRejected) {
		_ = s.store.SetRequestStatus(req.RequestID, ReqClosed, s.now())
		s.renderCards(req.RequestID, "⏹ Закрыт в T3")
		return "Вопрос уже закрыт в T3."
	}
	if err != nil {
		_ = s.store.ClearCardAnswers(req.RequestID)
		log.Printf("[t3_pager] respond %s: %v", req.RequestID, err)
		return "Не отправилось в T3, нажми ещё раз."
	}
	_ = s.store.SetRequestStatus(req.RequestID, ReqAnswered, s.now())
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
		b.WriteString("\n- " + c.Question.Question + " → " + c.Answer)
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
	page, dup, err := s.store.AddPage(Page{
		ThreadID: req.ThreadID, ThreadTitle: req.ThreadTitle, Level: req.Level, Text: short(req.Text, 3000),
		Link: strings.TrimSpace(req.Link), Actions: req.Actions, Key: strings.TrimSpace(req.Key),
		Status: PageQueued, ChatID: s.cfg.ChatID, CreatedAt: now,
	})
	if err != nil {
		return NotifyResult{}, err
	}
	if dup {
		return NotifyResult{ID: page.ID, Status: "duplicate"}, nil
	}
	if req.Level == LevelShowstopper {
		if err := s.store.Watch(req.ThreadID, now.Add(s.cfg.ShowstopperWatch), "showstopper"); err == nil {
			var closed []Request
			s.mu.Lock()
			s.watch[req.ThreadID] = true
			if t, ok := s.threads[req.ThreadID]; ok {
				closed = s.applyThread(t) // a question already pending in this thread now counts
			}
			s.mu.Unlock()
			for _, r := range closed {
				s.closeRequest(r)
			}
		}
		return NotifyResult{ID: page.ID, Status: s.sendPages([]Page{page})}, nil
	}
	if len(req.Actions) == 0 {
		last, err := s.store.LastSent(req.ThreadID)
		if err == nil && !last.IsZero() && now.Sub(last) < s.cfg.MilestoneInterval {
			return NotifyResult{ID: page.ID, Status: PageQueued}, nil
		}
	}
	return NotifyResult{ID: page.ID, Status: s.sendPages([]Page{page})}, nil
}

// flushQueued sends queued pages whose thread interval has passed, merged per thread.
func (s *Service) flushQueued(now time.Time) {
	pages, err := s.store.Pages(now.Add(-48*time.Hour), PageQueued)
	if err != nil || len(pages) == 0 {
		return
	}
	byThread := map[string][]Page{}
	var order []string
	for _, p := range pages {
		if _, ok := byThread[p.ThreadID]; !ok {
			order = append(order, p.ThreadID)
		}
		byThread[p.ThreadID] = append(byThread[p.ThreadID], p)
	}
	for _, th := range order {
		last, err := s.store.LastSent(th)
		if err == nil && !last.IsZero() && now.Sub(last) < s.cfg.MilestoneInterval {
			continue
		}
		s.sendPages(byThread[th])
	}
}

// sendPages sends one or more pages of one thread as a single message.
func (s *Service) sendPages(pages []Page) string {
	if len(pages) == 0 {
		return ""
	}
	now := s.now()
	ids := make([]int64, len(pages))
	for i, p := range pages {
		ids[i] = p.ID
	}
	if pages[0].Level != LevelShowstopper {
		hourStart := now.Truncate(time.Hour)
		n, err := s.store.SentSince(now.Add(-time.Hour))
		if err == nil && n >= s.cfg.MaxPerHour {
			for _, id := range ids {
				_ = s.store.SetPageStatus(id, PageHeld)
			}
			s.mu.Lock()
			report := !s.overflow.Equal(hourStart)
			s.overflow = hourStart
			s.mu.Unlock()
			if report {
				_, _ = s.msg.Send(s.cfg.ChatID, "📟 Слишком много вех за час: остальные покажу в ежедневной сводке.", nil)
			}
			return PageHeld
		}
	}
	text, rows := s.pageView(pages)
	msgID, err := s.msg.Send(s.cfg.ChatID, text, rows)
	if err != nil {
		log.Printf("[t3_pager] send page: %v", err)
		return PageQueued // retried by the next tick
	}
	_ = s.store.MarkPagesSent(ids, msgID, now)
	return PageSent
}

var levelIcon = map[string]string{LevelShowstopper: "🚨 Showstopper", LevelMilestone: "📍 Веха", LevelArtifact: "📦 Готово"}

func (s *Service) pageView(pages []Page) (string, [][]Button) {
	p := pages[0]
	var b strings.Builder
	b.WriteString("<b>" + levelIcon[p.Level] + "</b> · " + esc(s.threadLabel(p.ThreadID, p.ThreadTitle)) + "\n")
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
		}
	}
	text := clip(b.String())
	if len(pages) != 1 || len(p.Actions) == 0 {
		return text, nil
	}
	id := strconv.FormatInt(p.ID, 10)
	row := make([]Button, 0, len(p.Actions))
	for i, a := range p.Actions {
		row = append(row, Button{Text: a, Args: []string{"x", id, strconv.Itoa(i)}})
	}
	return text, [][]Button{row}
}

// pressAction relays an action button into the page's thread.
func (s *Service) pressAction(ctx context.Context, pageID int64, idx int) string {
	p, err := s.store.Page(pageID)
	if err != nil || idx < 0 || idx >= len(p.Actions) {
		return "Кнопка устарела."
	}
	action := p.Actions[idx]
	ok, err := s.store.ChooseAction(p.ID, action)
	if err != nil {
		return "Ошибка: " + err.Error()
	}
	if !ok {
		return "Уже отправлено."
	}
	msg := fmt.Sprintf("Владелец нажал «%s» в Telegram (пейджер) на сообщение:\n%s", action, p.Text)
	if err := s.t3.Message(ctx, p.ThreadID, msg, fmt.Sprintf("page:%d:action", p.ID)); err != nil {
		_ = s.store.ResetAction(p.ID)
		log.Printf("[t3_pager] relay action: %v", err)
		return "Не отправилось в T3, нажми ещё раз."
	}
	text, _ := s.pageView([]Page{p})
	_ = s.msg.Edit(p.ChatID, p.MessageID, text+"\n\n→ В thread отправлено: «"+esc(action)+"»", nil)
	return "Отправлено в thread."
}

// SendSummary sends the daily summary: open questions (re-sent with
// buttons), pages of the last 24 hours and model or limit problems.
func (s *Service) SendSummary(ctx context.Context) error {
	now := s.now()
	reqs, err := s.store.RequestsByStatus(ReqPaged, ReqWaiting)
	if err != nil {
		return err
	}
	var open []Request
	for _, r := range reqs {
		if s.stillPending(r) {
			open = append(open, r)
		}
	}
	pages, err := s.store.Pages(now.Add(-24*time.Hour), "")
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("<b>📟 Сводка за сутки</b>\n")
	b.WriteString("\n<b>Ждут ответа</b>")
	if len(open) == 0 {
		b.WriteString(": нет")
	}
	for _, r := range open {
		fmt.Fprintf(&b, "\n• %s — с %s", esc(s.threadLabel(r.ThreadID, "")), r.CreatedAt.In(s.cfg.Location).Format("02.01 15:04"))
	}
	b.WriteString("\n\n<b>Вехи</b>")
	if len(pages) == 0 {
		b.WriteString(": нет")
	}
	for _, p := range pages {
		line := firstLine(p.Text)
		mark := ""
		if p.Status == PageHeld || p.Status == PageQueued {
			mark = " (не отправлялось)"
		}
		fmt.Fprintf(&b, "\n• %s %s — %s%s", strings.Fields(levelIcon[p.Level])[0], esc(s.threadLabel(p.ThreadID, p.ThreadTitle)), esc(short(line, 160)), mark)
	}
	b.WriteString("\n\n<b>Модели и лимиты</b>")
	problems := s.limitProblems(now)
	if len(problems) == 0 {
		b.WriteString(": проблем нет")
	}
	for _, line := range problems {
		b.WriteString("\n• " + esc(line))
	}
	for _, chunk := range splitMessage(b.String(), 4000) {
		if _, err := s.msg.Send(s.cfg.ChatID, chunk, nil); err != nil {
			return err
		}
	}
	for _, id := range pagesHeld(pages) {
		_ = s.store.SetPageStatus(id, PageSent)
	}
	// Re-send open questions with their buttons; old messages keep working.
	for _, r := range open {
		if r.Status == ReqWaiting {
			s.pageRequest(ctx, r)
			continue
		}
		cards, err := s.store.Cards(r.RequestID)
		if err != nil {
			continue
		}
		for _, c := range cards {
			if !c.Answered {
				s.sendCard(r, c, len(cards))
			}
		}
	}
	return nil
}

func pagesHeld(pages []Page) []int64 {
	var ids []int64
	for _, p := range pages {
		if p.Status == PageHeld {
			ids = append(ids, p.ID)
		}
	}
	return ids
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

func short(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// clip keeps a message under Telegram's limit (HTML may be cut, so cut on a line).
func clip(s string) string {
	if len(s) <= maxCardText {
		return s
	}
	cut := s[:maxCardText]
	if i := strings.LastIndex(cut, "\n"); i > maxCardText/2 {
		cut = cut[:i]
	}
	for !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "\n…"
}

func splitMessage(s string, n int) []string {
	var out []string
	for len(s) > n {
		i := strings.LastIndex(s[:n], "\n")
		if i <= 0 {
			i = n
			for !utf8.ValidString(s[:i]) {
				i--
			}
		}
		out = append(out, s[:i])
		s = strings.TrimLeft(s[i:], "\n")
	}
	if s != "" {
		out = append(out, s)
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
