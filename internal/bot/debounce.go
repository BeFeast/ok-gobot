package bot

import (
	"strings"
	"sync"
	"time"

	"ok-gobot/internal/ai"
)

type chatInput struct {
	text          string
	blocks        []ai.ContentBlock
	lastMessageID int
}

func combineChatInputs(inputs []chatInput) chatInput {
	if len(inputs) == 1 {
		return inputs[0]
	}
	texts := make([]string, 0, len(inputs))
	multimodal := false
	var combined chatInput
	for _, input := range inputs {
		texts = append(texts, input.text)
		multimodal = multimodal || len(input.blocks) > 0
		combined.lastMessageID = max(combined.lastMessageID, input.lastMessageID)
	}
	combined.text = strings.Join(texts, "\n")
	if multimodal {
		for _, input := range inputs {
			if len(input.blocks) > 0 {
				combined.blocks = append(combined.blocks, input.blocks...)
			} else if input.text != "" {
				combined.blocks = append(combined.blocks, ai.ContentBlock{Type: "text", Text: input.text})
			}
		}
	}
	return combined
}

// Debouncer accumulates chat inputs, including attachments, within a time window.
type Debouncer struct {
	window  time.Duration
	mu      sync.Mutex
	pending map[int64]*debounceEntry
	stopped bool
}

type debounceEntry struct {
	inputs []chatInput
	timer  *time.Timer
}

// NewDebouncer creates a new debouncer with the specified window duration
func NewDebouncer(window time.Duration) *Debouncer {
	if window <= 0 {
		window = 1500 * time.Millisecond // default 1.5 seconds
	}
	return &Debouncer{
		window:  window,
		pending: make(map[int64]*debounceEntry),
	}
}

// Debounce accumulates a message for the given chat ID and schedules callback execution
// If multiple messages arrive within the window, they are combined with newlines
func (d *Debouncer) Debounce(chatID int64, text string, callback func(combined string)) {
	d.debounceInputs(chatID, []chatInput{{text: text}}, func(combined chatInput) { callback(combined.text) })
}

func (d *Debouncer) debounceInputs(chatID int64, inputs []chatInput, callback func(chatInput)) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.stopped {
		return
	}

	entry := &debounceEntry{}
	if previous := d.pending[chatID]; previous != nil {
		previous.timer.Stop()
		entry.inputs = previous.inputs
	}
	entry.inputs = append(entry.inputs, inputs...)
	d.pending[chatID] = entry

	entry.timer = time.AfterFunc(d.window, func() {
		d.mu.Lock()
		if d.pending[chatID] != entry {
			d.mu.Unlock()
			return
		}
		delete(d.pending, chatID)
		d.mu.Unlock()
		callback(combineChatInputs(entry.inputs))
	})
}

// Stop stops all timers and prevents further debouncing
func (d *Debouncer) Stop() {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.stopped = true

	// Stop all active timers
	for _, entry := range d.pending {
		entry.timer.Stop()
	}

	// Clear state
	clear(d.pending)
}

// GetDelay returns the current debounce window duration
func (d *Debouncer) GetDelay() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.window
}

// SetDelay sets a per-chat debounce delay (updates global window for now)
func (d *Debouncer) SetDelay(chatID int64, ms int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.window = time.Duration(ms) * time.Millisecond
}

// GetPendingCount returns the number of chats with pending debounced messages
func (d *Debouncer) GetPendingCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.pending)
}
