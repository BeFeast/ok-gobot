package t3pager

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// The stall watchdog closes the gap that formal questions leave: agents
// often end a turn with a request to the owner written as prose («Что от
// тебя: сыграй…») or with a promise of more work, and then nobody looks.
// For every top-level thread whose turn ended it reads the last assistant
// message of that run and classifies it:
//   - ask: the owner must do something → one page with the ask;
//   - promise: more work was promised → if the thread stays idle for
//     stall_after, the pager nudges the thread itself; if it is idle again
//     after the nudge, the owner is paged;
//   - done: nothing to do.
// One stop (thread + run) is handled once; state lives in t3pager_stops.

const (
	maxClassifyPerTick = 4
	maxStopAttempts    = 3
	maxClassifyInput   = 6000
	maxAskText         = 300
	maxNoteText        = 200
	classifyTimeout    = 60 * time.Second
	stopRetention      = 7 * 24 * time.Hour
)

// Completer runs one cheap model call: system and user prompt in, text out.
type Completer func(ctx context.Context, system, user string) (string, error)

// SetCompleter sets the model call used to classify turn endings. Without
// one the watchdog uses a keyword fallback.
func (s *Service) SetCompleter(c Completer) { s.complete = c }

// Verdict is the classification of a turn ending.
type Verdict struct {
	Kind       string `json:"kind"` // ask, promise, done
	Ask        string `json:"ask"`
	AskType    string `json:"ask_type"` // decision (yes/no) or action (something to do)
	WaitingFor string `json:"waiting_for"`
	Same       bool   `json:"same_as_previous"`
}

// watchdogEligible decides whether the watchdog follows a thread. Lock held.
func (s *Service) watchdogEligible(t Thread, now time.Time) bool {
	if !s.cfg.Watchdog || t.Gone() || t.Child() || strings.HasPrefix(t.ID, "thread:") || s.cfg.WatchdogExclude[t.ID] {
		return false
	}
	if t.Settled() {
		return false
	}
	if u := parseTime(t.SnoozedUntil); !u.IsZero() && u.After(now) {
		return false
	}
	return true
}

type wdCandidate struct {
	t         Thread
	completed time.Time
	idleSince time.Time
}

// watchdogTick runs one pass over the known threads.
func (s *Service) watchdogTick(ctx context.Context) {
	if !s.cfg.Watchdog {
		return
	}
	if !s.wdMu.TryLock() {
		return // a slow pass (model calls) is still running
	}
	defer s.wdMu.Unlock()
	now := s.now()
	var cands []wdCandidate
	s.mu.Lock()
	for id, t := range s.threads {
		if !s.watchdogEligible(t, now) {
			delete(s.lastBusy, id)
			continue
		}
		if t.Busy() {
			s.lastBusy[id] = now
		}
		if t.Status != "completed" || t.LatestRunID == "" || t.RunActive() {
			continue
		}
		completed := t.RunCompletedAt()
		if completed.IsZero() {
			continue
		}
		idle := completed
		if b := s.lastBusy[id]; b.After(idle) {
			idle = b
		}
		cands = append(cands, wdCandidate{t: t, completed: completed, idleSince: idle})
	}
	s.mu.Unlock()

	classified := 0
	for _, c := range cands {
		if ctx.Err() != nil {
			return
		}
		initial := StopNew
		if c.completed.Before(s.started.Add(-s.cfg.WatchdogBackfill)) {
			initial = StopOld
		}
		st, err := s.store.SeeStop(c.t.ID, c.t.LatestRunID, c.completed, initial, now)
		if err != nil {
			log.Printf("[t3_pager] watchdog store: %v", err)
			continue
		}
		switch st.State {
		case StopNew:
			if now.Sub(c.completed) < s.cfg.Delay || classified >= maxClassifyPerTick {
				continue
			}
			classified++
			s.checkStop(ctx, c.t, st)
		case StopPromised:
			if c.t.Busy() || now.Sub(c.idleSince) < s.cfg.StallAfter {
				continue
			}
			// Model calls earlier in this pass take time: act only on the live state.
			t, ok := s.current(c.t.ID, st.RunID)
			if !ok || t.Busy() {
				continue
			}
			s.handleStall(ctx, t, st, now)
		case StopNudged:
			// The nudge did not even start a run: the thread is still at the
			// same stop.
			idle := st.NudgedAt
			if c.idleSince.After(idle) {
				idle = c.idleSince
			}
			if c.t.Busy() || now.Sub(idle) < s.cfg.StallAfter {
				continue
			}
			t, ok := s.current(c.t.ID, st.RunID)
			if !ok || t.Busy() {
				continue
			}
			s.escalate(t, st, StopNudged, fmt.Sprintf("Пнул его в %s, но он не начал работу.", st.NudgedAt.In(s.cfg.Location).Format("15:04")))
		}
	}
	if err := s.store.PruneStops(now.Add(-stopRetention)); err != nil {
		log.Printf("[t3_pager] prune stops: %v", err)
	}
}

// current reports whether the thread is still idle at the given run.
func (s *Service) current(threadID, runID string) (Thread, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.threads[threadID]
	return t, ok && t.LatestRunID == runID && !t.RunActive() && s.watchdogEligible(t, s.now())
}

// checkStop reads and classifies a turn ending.
func (s *Service) checkStop(ctx context.Context, t Thread, st Stop) {
	cctx, cancel := context.WithTimeout(ctx, classifyTimeout)
	defer cancel()
	texts, err := s.t3.RunMessages(cctx, t.ID, st.RunID)
	if err != nil {
		n, _ := s.store.BumpStopAttempts(t.ID, st.RunID)
		log.Printf("[t3_pager] watchdog read %s: %v (attempt %d)", t.ID, err, n)
		if n >= maxStopAttempts {
			s.setStop(st, StopNew, StopDone)
		}
		return
	}
	if len(texts) == 0 {
		s.setStop(st, StopNew, StopDone)
		return
	}
	prevAsk, _ := s.store.LastAsk(t.ID, t.UserAuthoredAt())
	v, err := s.classify(cctx, s.threadLabel(t.ID, t.Title), prevAsk, lastMessages(texts))
	if err != nil {
		n, _ := s.store.BumpStopAttempts(t.ID, st.RunID)
		log.Printf("[t3_pager] watchdog classify %s: %v (attempt %d)", t.ID, err, n)
		if n < maxStopAttempts {
			return
		}
		v = keywordVerdict(texts[len(texts)-1])
	}
	cur, ok := s.current(t.ID, st.RunID)
	if !ok {
		s.setStop(st, StopNew, StopStale)
		return
	}
	switch v.Kind {
	case "ask":
		s.pageAsk(t, cur, st, prevAsk, v, texts)
	case "self", "stopped":
		// An ask an agent can do itself, or a stop without a real blocker
		// («до утра», «жду CI», «ресурс занят»): nudge now, not after
		// stall_after. If the previous stop was already nudged and the
		// owner has not written since, the owner hears about it instead.
		st.Ask = short(oneLine(v.Ask), maxAskText)
		st.Note = short(oneLine(v.WaitingFor), maxNoteText)
		if when, ok := s.prevNudged(t, st); ok {
			st.NudgedAt = when // keep the chain: later stops escalate, not nudge
			if v.Kind == "self" {
				v.Ask = "Агент просит тебя: " + st.Ask + " (после пинка «сделай сам» снова просит)"
				s.pageAsk(t, cur, st, prevAsk, v, texts)
				return
			}
			s.escalate(t, st, StopNew, "После пинка снова остановился без настоящего блокера: "+orDefault(st.Note, "работа отложена"))
			return
		}
		s.nudge(ctx, t, st, StopNew, nudgeText(v.Kind, st, 0))
	case "promise":
		st.Note = short(oneLine(v.WaitingFor), maxNoteText)
		s.setStopFields(st, StopNew, StopPromised)
	default:
		s.setStop(st, StopNew, StopDone)
	}
}

// pageAsk pages a prose ask once (repeats of the same ask are not paged).
func (s *Service) pageAsk(t, cur Thread, st Stop, prevAsk string, v Verdict, texts []string) {
	st.Ask = short(oneLine(v.Ask), maxAskText)
	if st.Ask == "" {
		st.Ask = short(oneLine(texts[len(texts)-1]), maxAskText)
	}
	if prevAsk != "" && strings.EqualFold(oneLine(st.Ask), oneLine(prevAsk)) {
		v.Same = true // the keyword path cannot compare asks itself
	}
	if v.Same && prevAsk != "" {
		st.Ask = prevAsk
		s.setStopFields(st, StopNew, StopAsked)
		return
	}
	page, dup, err := s.store.AddPage(Page{
		ThreadID: t.ID, ThreadTitle: short(cur.Title, maxTitleText), Level: LevelAsk, Text: st.Ask,
		Link: s.threadLink(t.ID), Actions: askActions(v.AskType), Key: "ask:" + st.RunID,
		Status: PageQueued, ChatID: s.cfg.ChatID, CreatedAt: s.now(),
	})
	if err != nil {
		log.Printf("[t3_pager] watchdog page: %v", err)
		return
	}
	st.PageID = page.ID
	if s.setStopFields(st, StopNew, StopAsked) && !dup {
		s.sendPages([]Page{page}) // a failed send stays queued for the tick
	}
}

// askActions are the buttons of an ask page; a press is relayed into the
// thread and the agent acts on it with its own rights.
func askActions(askType string) []string {
	if askType == "decision" {
		return []string{"Да", "Нет", "Позже"}
	}
	return []string{"Сделал", "Позже"}
}

// prevNudged reports whether the thread's previous stop was nudged (or is a
// page that followed a nudge) after the owner's last own message: then
// another nudge would only loop. It returns the time of that nudge.
func (s *Service) prevNudged(t Thread, st Stop) (time.Time, bool) {
	prev, err := s.store.PrevStop(t.ID, st.RunID, st.CompletedAt)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[t3_pager] watchdog prev stop: %v", err)
		}
		return time.Time{}, false
	}
	chained := prev.State == StopNudged || prev.State == StopEscalated || (prev.State == StopAsked && !prev.NudgedAt.IsZero())
	return prev.NudgedAt, chained && prev.NudgedAt.After(t.UserAuthoredAt())
}

const nudgeRules = "Олега будить можно только для настоящего блокера: физическое действие руками, sudo, трата денег, продуктовое решение, restart T3 или CLIProxy, вход/2FA. " +
	"Всё остальное делай сам: закрыть или перезапустить приложение, освободить занятый ресурс, кликнуть в UI, который ты можешь вести, дождаться CI tracked-ожиданием (background task, t3_background_wait или schedule_task). " +
	"Если для шага нужно решение Олега, возьми обратимый recommended default или отложи этот пункт и делай остальное. " +
	"Если без Олега дальше никак, одной строкой напиши, что именно он должен сделать: пейджер перешлёт это в Telegram. Если всё уже сделано, подтверди одной строкой."

func nudgeText(kind string, st Stop, idleMin int) string {
	switch kind {
	case "self":
		return fmt.Sprintf("⏰ Пейджер: ты остановился и просишь Олега: «%s». Это может сделать агент — сделай сам, прямо сейчас, и продолжай работу.\n\n%s", orDefault(st.Ask, "действие"), nudgeRules)
	case "stopped":
		return fmt.Sprintf("⏰ Пейджер: ты остановил работу («%s»), но это не настоящий блокер: «до утра», «жду CI», «ресурс занят» и «жду scheduled task» не причина стоять, а Олег сейчас не смотрит. Продолжай прямо сейчас.\n\n%s", orDefault(st.Note, "работа отложена"), nudgeRules)
	default:
		return fmt.Sprintf("⏰ Пейджер: твой turn закончился %d мин назад обещанием продолжить («%s»), но thread стоит: нет активного run, фоновых задач и вопросов, а Олег сейчас не смотрит. Продолжай сам, прямо сейчас.\n\n%s", idleMin, orDefault(st.Note, "продолжить работу"), nudgeRules)
	}
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// nudge sends a nudge into the thread and records it.
func (s *Service) nudge(ctx context.Context, t Thread, st Stop, from, msg string) {
	now := s.now()
	if err := s.t3.Message(ctx, t.ID, msg, "nudge:"+st.RunID); err != nil {
		log.Printf("[t3_pager] watchdog nudge %s: %v", t.ID, err)
		if errors.Is(err, ErrRejected) {
			s.escalate(t, st, from, "Пнуть не получилось: T3 отклонил сообщение.")
		}
		return
	}
	st.NudgedAt = now
	s.setStopFields(st, from, StopNudged)
	log.Printf("[t3_pager] watchdog nudged %s (%s after the turn)", t.ID, now.Sub(st.CompletedAt).Round(time.Minute))
}

// handleStall nudges a thread that promised work and went idle, or pages the
// owner when the previous stop of the thread was already nudged and the owner
// has not written since.
func (s *Service) handleStall(ctx context.Context, t Thread, st Stop, now time.Time) {
	if when, ok := s.prevNudged(t, st); ok {
		st.NudgedAt = when
		s.escalate(t, st, StopPromised, fmt.Sprintf("Пнул его в %s, он поработал и снова стоит.", when.In(s.cfg.Location).Format("15:04")))
		return
	}
	s.nudge(ctx, t, st, StopPromised, nudgeText("promise", st, int(now.Sub(st.CompletedAt).Minutes())))
}

// escalate pages the owner about a thread that stays idle.
func (s *Service) escalate(t Thread, st Stop, from, why string) {
	text := why
	if st.Note != "" && !strings.Contains(why, st.Note) {
		text = "Обещал: " + st.Note + "\n" + why
	}
	page, dup, err := s.store.AddPage(Page{
		ThreadID: t.ID, ThreadTitle: short(t.Title, maxTitleText), Level: LevelStall, Text: short(text, maxPageText),
		Link: s.threadLink(t.ID), Actions: []string{"Пнуть ещё раз"}, Key: "stall:" + st.RunID,
		Status: PageQueued, ChatID: s.cfg.ChatID, CreatedAt: s.now(),
	})
	if err != nil {
		log.Printf("[t3_pager] watchdog stall page: %v", err)
		return
	}
	st.PageID = page.ID
	if s.setStopFields(st, from, StopEscalated) && !dup {
		s.sendPages([]Page{page})
	}
}

func (s *Service) setStop(st Stop, from, to string) bool {
	st.State = to
	return s.setStopFields(st, from, to)
}

func (s *Service) setStopFields(st Stop, from, to string) bool {
	st.State = to
	ok, err := s.store.SetStop(st, from, s.now())
	if err != nil {
		log.Printf("[t3_pager] watchdog state: %v", err)
	}
	return ok
}

func (s *Service) threadLink(threadID string) string {
	if s.cfg.ThreadLink == "" {
		return ""
	}
	return strings.ReplaceAll(s.cfg.ThreadLink, "{thread}", url.PathEscape(threadID))
}

// replyToPage relays a text reply to a sent page into the page's thread.
func (s *Service) replyToPage(ctx context.Context, chatID int64, replyTo int, text string) (bool, string) {
	p, err := s.store.PageByMessage(chatID, replyTo)
	if err != nil {
		return false, ""
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return true, "Пустой ответ не отправляю."
	}
	sum := sha256.Sum256([]byte(text))
	key := fmt.Sprintf("reply:%d:%s", p.ID, hex.EncodeToString(sum[:8]))
	msg := fmt.Sprintf("Ответ владельца из Telegram (пейджер) на сообщение «%s»:\n%s", short(p.Text, 500), text)
	if err := s.t3.Message(ctx, p.ThreadID, msg, key); err != nil {
		log.Printf("[t3_pager] relay reply: %v", err)
		return true, "Не отправилось в T3, попробуй ещё раз."
	}
	return true, "Отправлено в thread."
}

const classifySystem = `You watch AI agents that work for their owner, Oleg, in T3 Code threads. Agents have a shell, SSH to his hosts, T3 tools (they can message other threads, including threads on his Mac that drive apps), CI and deploy access. A thread's turn has just ended and the agent is now idle. You get the last assistant message(s) of that turn. Classify the ending:

- "ask": the message needs Oleg himself, for a genuine blocker only an owner can clear: a decision (approve a merge, a release, a purchase, a product choice), a physical action with his hands or body (play the guitar, plug in a cable, press a device's power button, listen and judge), sudo, spending money, a restart of T3 or CLIProxy, a login/2FA or secret, or an answer only he knows. Asks are often plain prose, e.g. "Что от тебя: …", "нужно твоё решение", "сыграй и напиши".
- "self": the message asks or waits for Oleg to do something an agent can do itself: close, quit or restart an app, click in a UI an agent can drive, run a command, merge, deploy, check a log or a status, free a busy resource.
- "stopped": the agent stopped working without a genuine blocker and nothing is running: "на ночь больше ничего не запущено", "отложено до утра", "остальное потом", "жду scheduled task", "ресурс занят", "жду CI", "продолжу, когда …" with no tracked wait.
- "promise": the agent says more work is in progress or will happen soon on its own (an agent is working, a build or merge is running, it will report back), and nothing is needed from Oleg.
- "done": a finished answer or report, nothing pending, or purely informational.

If the message asks Oleg for a genuine blocker, answer "ask" even if it also promises work. "От тебя ничего не нужно" is not an ask.

How to write "ask" (it is sent to Oleg's phone as is): one short self-contained Russian line, addressing him as «ты» without his name, about what HE decides or physically does, in plain words, with a few words of context (what it is and the state). Never pass on the agent's mechanical step: no commands, labels, tokens, codes, IDs, file paths or tool names (not «поставь OLEG-OK a667a854», «напиши /approve», «добавь label»); the agent performs those itself after his answer. Set "ask_type": "decision" when the ask is a yes/no decision, written as a question («Влить PR #3500 — DoH-фолбэк для updater? Review пройден.»), or "action" when he must do something («Нажми кнопку питания на Beam Mini и напиши, загорелся ли индикатор.»).

Reply with JSON only:
{"kind":"ask|self|stopped|promise|done","ask":"<for ask and self, as above>","ask_type":"decision|action","waiting_for":"<for promise and stopped: in a few Russian words, what the agent said happens next or why it stopped>","same_as_previous":<true only if previous_ask is given and the new ask requests the same thing>}`

// classify asks the model; without a model it uses keywords.
func (s *Service) classify(ctx context.Context, label, prevAsk, text string) (Verdict, error) {
	if s.complete == nil {
		return keywordVerdict(text), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "thread: %s\n", label)
	if prevAsk != "" {
		fmt.Fprintf(&b, "previous_ask: %s\n", prevAsk)
	}
	b.WriteString("last assistant message(s):\n<<<\n" + text + "\n>>>")
	out, err := s.complete(ctx, classifySystem, b.String())
	if err != nil {
		return Verdict{}, err
	}
	return parseVerdict(out)
}

var jsonObjectRE = regexp.MustCompile(`(?s)\{.*\}`)

func parseVerdict(out string) (Verdict, error) {
	raw := jsonObjectRE.FindString(out)
	if raw == "" {
		return Verdict{}, errors.New("no JSON in classifier reply")
	}
	var v Verdict
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return Verdict{}, fmt.Errorf("classifier reply: %w", err)
	}
	v.Kind = strings.ToLower(strings.TrimSpace(v.Kind))
	switch v.Kind {
	case "ask", "self", "stopped", "promise", "done":
	default:
		return Verdict{}, fmt.Errorf("classifier kind %q", v.Kind)
	}
	return v, nil
}

var (
	noAskRE    = regexp.MustCompile(`(?i)от тебя ничего|ничего не нужно|ничего делать не нужно`)
	askRE      = regexp.MustCompile(`(?i)(что от тебя|от тебя нужно|нужно от тебя|нужн[оа] тво[её]|тво[её] решени|жду теб|жду твоего|жду, пока ты|подтверди|нажми|сыграй|поиграй|напиши мне)`)
	finishedRE = regexp.MustCompile(`(?i)(все задачи (выполнены|сделаны|закрыты)|всё (сделано|готово|выполнено)|работа (закончена|завершена))`)
	stoppedRE  = regexp.MustCompile(`(?i)(до утра|на ночь|остальное потом|отложен|ничего не запущено|ресурс занят)`)
	promiseRE  = regexp.MustCompile(`(?i)(сейчас идёт|сейчас иду|в работе|добивает|продолжаю|вернусь|пришлю|слежу|запущен|дальше я|что дальше)`)
)

// keywordVerdict is the fallback when no model is available.
func keywordVerdict(text string) Verdict {
	if !noAskRE.MatchString(text) {
		if loc := askRE.FindStringIndex(text); loc != nil {
			return Verdict{Kind: "ask", Ask: short(oneLine(text[loc[0]:]), maxAskText)}
		}
	}
	if finishedRE.MatchString(text) {
		return Verdict{Kind: "done"}
	}
	if loc := stoppedRE.FindStringIndex(text); loc != nil {
		return Verdict{Kind: "stopped", WaitingFor: short(oneLine(text[loc[0]:]), maxNoteText)}
	}
	if promiseRE.MatchString(text) {
		return Verdict{Kind: "promise"}
	}
	return Verdict{Kind: "done"}
}

// lastMessages joins the run's messages, keeping the tail within the input budget.
func lastMessages(texts []string) string {
	joined := strings.Join(texts, "\n\n---\n\n")
	r := []rune(joined)
	if len(r) > maxClassifyInput {
		return "…" + string(r[len(r)-maxClassifyInput:])
	}
	return joined
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
