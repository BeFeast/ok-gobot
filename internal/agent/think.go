package agent

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	thinkOpen  = "<think>"
	thinkClose = "</think>"
)

// StripThinkTags removes balanced reasoning blocks and drops orphan tags
// without dropping their surrounding text. If removing blocks would leave no
// non-whitespace text, it returns the original response rather than guessing
// whether the provider put the whole answer inside the tags.
func StripThinkTags(s string) string {
	if !strings.Contains(s, thinkOpen) && !strings.Contains(s, thinkClose) {
		return s
	}
	var result strings.Builder
	filter := thinkFilter{emit: func(text string) { result.WriteString(text) }}
	filter.write(s)
	filter.finish()
	return result.String()
}

// thinkFilter holds a possible tag across chunks, and keeps the contents of
// open blocks until their closing tags confirm that they can be discarded.
// Before emitting any text, it also remembers the original for the empty-output
// fallback. Once it finds visible text, it can emit without waiting for EOF.
type thinkFilter struct {
	emit         func(string)
	partialTag   string
	pending      []byte
	openOffsets  []int
	original     strings.Builder
	checkedSpace int
	removedBlock bool
	started      bool
}

func (filter *thinkFilter) write(chunk string) {
	if !filter.started {
		filter.original.WriteString(chunk)
	}
	if filter.partialTag != "" {
		chunk = filter.partialTag + chunk
		filter.partialTag = ""
	}
	for chunk != "" {
		idx := strings.IndexByte(chunk, '<')
		if idx < 0 {
			filter.text(chunk)
			return
		}
		filter.text(chunk[:idx])
		chunk = chunk[idx:]
		switch {
		case strings.HasPrefix(chunk, thinkOpen):
			filter.openOffsets = append(filter.openOffsets, len(filter.pending))
			chunk = chunk[len(thinkOpen):]
		case strings.HasPrefix(chunk, thinkClose):
			if depth := len(filter.openOffsets); depth > 0 {
				filter.pending = filter.pending[:filter.openOffsets[depth-1]]
				filter.openOffsets = filter.openOffsets[:depth-1]
				filter.removedBlock = true
			}
			chunk = chunk[len(thinkClose):]
		case strings.HasPrefix(thinkOpen, chunk), strings.HasPrefix(thinkClose, chunk):
			filter.partialTag = strings.Clone(chunk)
			return
		default:
			filter.text(chunk[:1])
			chunk = chunk[1:]
		}
	}
}

func (filter *thinkFilter) text(text string) {
	if text == "" {
		return
	}
	if filter.started && len(filter.openOffsets) == 0 {
		filter.emit(text)
		return
	}
	filter.pending = append(filter.pending, text...)
	if len(filter.openOffsets) > 0 {
		return
	}
	for rest := filter.pending[filter.checkedSpace:]; utf8.FullRune(rest); rest = filter.pending[filter.checkedSpace:] {
		char, size := utf8.DecodeRune(rest)
		if !unicode.IsSpace(char) {
			filter.started = true
			filter.original.Reset()
			filter.emit(string(filter.pending))
			filter.pending = nil
			return
		}
		filter.checkedSpace += size
	}
}

func (filter *thinkFilter) finish() {
	filter.text(filter.partialTag)
	text := string(filter.pending)
	if !filter.started && filter.removedBlock && strings.TrimSpace(text) == "" {
		text = filter.original.String()
	}
	if text != "" {
		filter.emit(text)
	}
}
