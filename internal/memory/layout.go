package memory

import (
	"slices"
	"strings"
)

// storedChunk is a row of memory_chunks as the layout of a changed file needs it.
type storedChunk struct {
	key       chunkKey
	content   string
	hash      string
	embedding []byte // as stored
}

// chunkLayout cuts a changed file so that windows whose text survived the edit
// keep their bounds. Counting windows from the start of a section instead would
// move all of them when a line is inserted near its top, and every moved window
// has to be embedded again.
//
// Neighbouring windows of a section always share exactly overlap words. So a
// stored window fits when its text stands where the next window has to start.
type chunkLayout struct {
	limit, overlap int
	rows           []layoutRow // stored chunks of one header path, by ordinal
	starts         map[string][]int
	next           int // rows before it are used up
	budget         int // row comparisons left, see find
}

type layoutRow struct {
	words []string
	text  string
}

// layoutKeyWords is how many leading words find candidate rows.
const layoutKeyWords = 8

func newChunkLayout(stored []storedChunk, limit, overlap int) *chunkLayout {
	l := &chunkLayout{limit: limit, overlap: overlap, starts: make(map[string][]int)}
	l.budget = 10_000 + 20*len(stored)
	stored = slices.Clone(stored)
	slices.SortFunc(stored, func(a, b storedChunk) int { return a.key.ordinal - b.key.ordinal })
	for idx, chunk := range stored {
		words := strings.Fields(chunk.content)
		l.rows = append(l.rows, layoutRow{words: words, text: chunk.content})
		if len(words) > max(overlap, layoutKeyWords) {
			key := strings.Join(words[:layoutKeyWords], " ")
			l.starts[key] = append(l.starts[key], idx)
		}
	}
	return l
}

// split returns the chunks of the next section. For a section that did not
// change it returns exactly the stored chunks.
func (l *chunkLayout) split(text string) []string {
	words := strings.Fields(text)
	if len(words) <= l.limit || l.overlap < layoutKeyWords || l.overlap >= l.limit/2 {
		pieces := splitChunkText(text, l.limit, l.overlap)
		for _, piece := range pieces {
			if l.next < len(l.rows) && l.rows[l.next].text == piece {
				l.next++
			}
		}
		return pieces
	}

	var out []string
	for start := 0; ; {
		row, at := l.find(words, start)
		if row < 0 {
			return append(out, splitChunkText(strings.Join(words[start:], " "), l.limit, l.overlap)...)
		}
		if at > start {
			// New text, up to where the surviving window takes over.
			out = append(out, splitChunkText(strings.Join(words[start:at+l.overlap], " "), l.limit, l.overlap)...)
		}
		out = append(out, l.rows[row].text)
		l.next = row + 1
		end := at + len(l.rows[row].words)
		if end == len(words) {
			return out
		}
		start = end - l.overlap
	}
}

// find returns the first surviving window at or after start, or -1. Away from
// start it skips short windows, so that repeated small insertions are merged
// with them instead of leaving a trail of tiny chunks. Unchanged text takes one
// comparison per window; the budget stops a rewrite of repetitive text, where
// every position resembles every row, from taking quadratic time.
func (l *chunkLayout) find(words []string, start int) (row, at int) {
	for at = start; at+layoutKeyWords <= len(words); at++ {
		for _, idx := range l.starts[strings.Join(words[at:at+layoutKeyWords], " ")] {
			if idx < l.next || (at > start && len(l.rows[idx].words) < l.limit/2) {
				continue
			}
			if l.budget--; l.budget < 0 {
				return -1, 0
			}
			if l.fits(words, at, idx) {
				return idx, at
			}
		}
	}
	return -1, 0
}

// fits reports whether row idx can be the window starting at words[at]. A
// window below the limit fits only at the end of the section or when the stored
// window after it follows here too; otherwise text appended to a section would
// add a chunk each time instead of filling up the last one.
func (l *chunkLayout) fits(words []string, at, idx int) bool {
	row := l.rows[idx].words
	if len(row) > l.limit || !hasWordsAt(words, at, row) {
		return false
	}
	end := at + len(row)
	if end == len(words) || len(row) == l.limit {
		return true
	}
	return idx+1 < len(l.rows) && len(l.rows[idx+1].words) > l.overlap &&
		hasWordsAt(words, end-l.overlap, l.rows[idx+1].words)
}

func hasWordsAt(words []string, at int, part []string) bool {
	return at+len(part) <= len(words) && slices.Equal(words[at:at+len(part)], part)
}
