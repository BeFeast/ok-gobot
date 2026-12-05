package bot

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/agent"
)

// LiveStreamEditor manages rate-limited placeholder edits combining live token streaming
// with tool lifecycle status lines. It is the single source of truth for the ⏳
// placeholder message while a run is active.
//
// Edits are triggered when:
//   - streamTokenThreshold new tokens have accumulated since the last edit, OR
//   - streamEditInterval has elapsed since the last edit (time-based flush for tool events)
//
// After the run completes, call Stop() before performing the final message edit so
// that any in-flight or pending streaming edit does not overwrite the final content.
const maxToolStatusLines = 5

// toolStatusLine tracks the state of a single tool invocation.
type toolStatusLine struct {
	name       string
	done       bool
	failed     bool
	denied     bool
	denyReason string // short reason shown inline, e.g. "estop active"
}

func (line toolStatusLine) finished() bool {
	return line.done || line.failed || line.denied
}

type LiveStreamEditor struct {
	bot *telebot.Bot
	msg *telebot.Message

	mu            sync.Mutex
	toolLines     []toolStatusLine
	content       strings.Builder
	lastEdit      time.Time
	lastActivity  time.Time
	lastEditLen   int // content length at last edit
	pendingTokens int // token-appends since last edit
	pending       bool
	stopped       bool
	frame         int            // spinner frame for the running header
	stopCh        chan struct{}  // closed by Stop; ends the spinner ticker
	editWG        sync.WaitGroup // tracks in-flight Telegram edits for StopAndDrain
}

// spinnerInterval advances the running-header spinner. It is intentionally
// slower than streamEditInterval so idle animation stays well inside
// Telegram's edit budget.
const spinnerInterval = 2500 * time.Millisecond
const modelSilenceThreshold = 30 * time.Second

// NewLiveStreamEditor creates a LiveStreamEditor that updates msg as the run progresses.
func NewLiveStreamEditor(bot *telebot.Bot, msg *telebot.Message) *LiveStreamEditor {
	e := &LiveStreamEditor{
		bot:          bot,
		msg:          msg,
		stopCh:       make(chan struct{}),
		lastActivity: time.Now(),
	}
	go e.animate()
	return e
}

// animate refreshes the running or waiting header even when no tokens arrive.
func (e *LiveStreamEditor) animate() {
	ticker := time.NewTicker(spinnerInterval)
	defer ticker.Stop()
	for {
		select {
		case <-e.stopCh:
			return
		case <-ticker.C:
			e.mu.Lock()
			if e.stopped {
				e.mu.Unlock()
				return
			}
			e.frame++
			if !e.pending {
				e.pending = true
				go e.scheduleEdit()
			}
			e.mu.Unlock()
		}
	}
}

// OnToolEvent records a tool lifecycle event and schedules a time-based placeholder edit.
func (e *LiveStreamEditor) OnToolEvent(event agent.ToolEvent) {
	e.mu.Lock()
	switch event.Type {
	case agent.ToolEventStarted:
		e.lastActivity = time.Now()
		e.toolLines = append(e.toolLines, toolStatusLine{name: event.ToolName})
	case agent.ToolEventFinished:
		e.lastActivity = time.Now()
		for i := len(e.toolLines) - 1; i >= 0; i-- {
			if e.toolLines[i].name == event.ToolName && !e.toolLines[i].finished() {
				if event.Denial != nil {
					e.toolLines[i].denied = true
					e.toolLines[i].denyReason = event.Denial.Reason
				} else if event.Err != nil {
					e.toolLines[i].failed = true
				} else {
					e.toolLines[i].done = true
				}
				break
			}
		}
	}
	if !e.pending && !e.stopped {
		e.pending = true
		go e.scheduleEdit()
	}
	e.mu.Unlock()
}

// AppendDelta appends a streamed text token and schedules an edit.
// When streamTokenThreshold tokens have accumulated an immediate edit is triggered.
func (e *LiveStreamEditor) AppendDelta(delta string) {
	e.mu.Lock()
	if delta != "" {
		e.lastActivity = time.Now()
	}
	e.content.WriteString(delta)
	e.pendingTokens++
	if !e.pending && !e.stopped {
		e.pending = true
		go e.scheduleEdit()
	}
	e.mu.Unlock()
}

// ResetContent discards accumulated streaming content.
// Called when the model emits tool calls after some streamed text so the
// intermediate text does not persist in the placeholder.
func (e *LiveStreamEditor) ResetContent() {
	e.mu.Lock()
	e.content.Reset()
	e.pendingTokens = 0
	e.lastEditLen = 0
	e.mu.Unlock()
}

// Stop signals the editor to cease scheduling new edits and ends the spinner
// ticker. It does not wait for an in-flight Telegram edit — callers that
// perform a terminal edit right after should use StopAndDrain instead.
func (e *LiveStreamEditor) Stop() {
	e.mu.Lock()
	if !e.stopped {
		e.stopped = true
		if e.stopCh != nil {
			close(e.stopCh)
		}
	}
	e.pending = false
	e.mu.Unlock()
}

// StopAndDrain stops the editor and waits (bounded) for any in-flight
// Telegram edit to finish, so a terminal status edit performed right after
// cannot be overwritten by a late spinner frame.
func (e *LiveStreamEditor) StopAndDrain(timeout time.Duration) {
	e.Stop()
	done := make(chan struct{})
	go func() {
		e.editWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// HasAny reports whether at least one tool event has been recorded.
func (e *LiveStreamEditor) HasAny() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.toolLines) > 0
}

// formatLocked returns the current display text.
// Must be called with e.mu held.
func (e *LiveStreamEditor) formatLocked() string {
	header := runningHeader(e.frame)
	if silent := time.Since(e.lastActivity); !e.lastActivity.IsZero() && silent >= modelSilenceThreshold && !e.hasRunningToolLocked() {
		header = fmt.Sprintf("⏳ Waiting — no model output for %d s. Use /stop to cancel.", silent/time.Second)
	}
	statusPart := e.formatStatusLocked()
	contentPart := e.content.String()

	var body string
	switch {
	case contentPart == "":
		body = statusPart
	case statusPart != "":
		body = statusPart + "\n\n" + contentPart
	default:
		body = contentPart
	}

	if body == "" {
		return header
	}
	return header + "\n\n" + body
}

func (e *LiveStreamEditor) hasRunningToolLocked() bool {
	for _, line := range e.toolLines {
		if !line.finished() {
			return true
		}
	}
	return false
}

// formatStatusLocked formats the tool status lines.
// Must be called with e.mu held.
func (e *LiveStreamEditor) formatStatusLocked() string {
	if len(e.toolLines) == 0 {
		return ""
	}
	start := 0
	if len(e.toolLines) > maxToolStatusLines {
		start = len(e.toolLines) - maxToolStatusLines
	}
	var sb strings.Builder
	for i := start; i < len(e.toolLines); i++ {
		l := e.toolLines[i]
		phrase := toolStatusPhrase(l.name)
		switch {
		case l.denied:
			if l.denyReason != "" {
				sb.WriteString(fmt.Sprintf("%s 🚫 (%s)\n", phrase, l.denyReason))
			} else {
				sb.WriteString(fmt.Sprintf("%s 🚫\n", phrase))
			}
		case l.failed:
			sb.WriteString(fmt.Sprintf("%s ✗\n", phrase))
		case l.done:
			sb.WriteString(fmt.Sprintf("%s ✓\n", phrase))
		default:
			sb.WriteString(fmt.Sprintf("%s…\n", phrase))
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

// scheduleEdit performs rate-limited edits of the placeholder message.
// It re-runs until there is no pending content left to push.
func (e *LiveStreamEditor) scheduleEdit() {
	for {
		e.mu.Lock()
		if !e.pending || e.stopped {
			e.mu.Unlock()
			return
		}

		elapsed := time.Since(e.lastEdit)
		tokensBurst := e.pendingTokens >= streamTokenThreshold

		// Wait for the interval unless the token threshold has been reached.
		if !tokensBurst && elapsed < streamEditInterval {
			e.mu.Unlock()
			time.Sleep(streamEditInterval - elapsed)
			continue
		}

		// Snapshot state and clear pending counters.
		content := e.formatLocked()
		e.pending = false
		e.lastEdit = time.Now()
		e.lastEditLen = e.content.Len()
		e.pendingTokens = 0
		msg := e.msg
		doEdit := !e.stopped && msg != nil && content != ""
		if doEdit {
			e.editWG.Add(1)
		}
		e.mu.Unlock()

		// Perform the Telegram edit without holding the lock.
		if doEdit {
			e.bot.Edit(msg, content) //nolint:errcheck
			e.editWG.Done()
		}

		// Re-schedule if new content arrived during the edit.
		e.mu.Lock()
		if e.stopped || e.content.Len() <= e.lastEditLen {
			e.mu.Unlock()
			return
		}
		e.pending = true
		e.mu.Unlock()
	}
}

// Flush performs an immediate lifecycle/status edit without waiting for the scheduler.
func (e *LiveStreamEditor) Flush() {
	e.mu.Lock()
	defer e.mu.Unlock()

	content := e.formatLocked()
	if !e.stopped && e.msg != nil && content != "" {
		e.editWG.Add(1)
		e.bot.Edit(e.msg, content) //nolint:errcheck
		e.editWG.Done()
	}
}
