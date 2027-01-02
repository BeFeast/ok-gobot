package memory

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func numberedWords(prefix string, count int) []string {
	words := make([]string, count)
	for i := range words {
		words[i] = fmt.Sprintf("%s%d", prefix, i)
	}
	return words
}

func storedLayout(pieces []string) []storedChunk {
	stored := make([]storedChunk, len(pieces))
	for i, piece := range pieces {
		stored[i] = storedChunk{key: chunkKey{headerPath: "root", ordinal: i}, content: piece}
	}
	return stored
}

// Whatever the edits, the layout must cover the text completely and in order,
// must not change when the text did not, and must cost about one window.
func TestChunkLayoutSurvivesRandomEdits(t *testing.T) {
	const limit, overlap = 32, 8
	for seed := range int64(40) {
		rng := rand.New(rand.NewSource(seed))
		vocabulary := 1_000_000
		if seed%4 == 0 {
			vocabulary = 3 // repetitive text, such as tables
		}
		word := func() string { return fmt.Sprintf("w%d", rng.Intn(vocabulary)) }
		words := make([]string, 2000)
		for i := range words {
			words[i] = word()
		}
		pieces := splitChunkText(strings.Join(words, " "), limit, overlap)
		for edit := range 60 {
			at, size := rng.Intn(len(words)), 1+rng.Intn(12)
			switch rng.Intn(4) {
			case 0:
				at = 0 // the usual journal: newest entry first
			case 1:
				at = len(words)
			}
			if rng.Intn(3) == 0 {
				words = slices.Delete(words, min(at, len(words)-size), min(at, len(words)-size)+size)
			} else {
				added := make([]string, size)
				for i := range added {
					added[i] = word()
				}
				words = slices.Insert(words, at, added...)
			}
			text := strings.Join(words, " ")
			next := newChunkLayout(storedLayout(pieces), limit, overlap).split(text)

			joined := strings.Fields(next[0])
			for _, piece := range next[1:] {
				joined = append(joined, strings.Fields(piece)[overlap:]...)
			}
			if !slices.Equal(joined, words) {
				t.Fatalf("seed %d edit %d: layout does not cover the text", seed, edit)
			}
			if again := newChunkLayout(storedLayout(next), limit, overlap).split(text); !slices.Equal(again, next) {
				t.Fatalf("seed %d edit %d: layout of unchanged text moved", seed, edit)
			}
			fresh := 0
			for _, piece := range next {
				if n := len(strings.Fields(piece)); n > limit {
					t.Fatalf("seed %d edit %d: window of %d words", seed, edit, n)
				} else if !slices.Contains(pieces, piece) {
					fresh += n
				}
			}
			if vocabulary > 3 && fresh > 5*limit {
				t.Fatalf("seed %d edit %d: %d words to embed for an edit of %d", seed, edit, fresh, size)
			}
			pieces = next
		}
		if full := len(words)/(limit-overlap) + 1; len(pieces) > 2*full {
			t.Errorf("seed %d: %d windows after the edits, %d would do", seed, len(pieces), full)
		}
	}
}

// Several sections can share one heading path and so one sequence of rows.
func TestChunkLayoutKeepsLongSectionBelowNewShortOne(t *testing.T) {
	const limit, overlap = 32, 8
	long := "first line " + strings.Join(numberedWords("word", 2000), " ")
	stored := append(splitChunkText(long, limit, overlap), "short")
	edited := "inserted " + long
	split := func(stored []string) []string {
		layout := newChunkLayout(storedLayout(stored), limit, overlap)
		return slices.Concat(layout.split("short"), layout.split(edited), layout.split("short"))
	}
	next := split(stored)
	fresh := 0
	for _, piece := range next {
		if !slices.Contains(stored, piece) {
			fresh++
		}
	}
	if fresh > 2 {
		t.Errorf("%d new windows after one inserted word and section", fresh)
	}
	if !slices.Equal(split(next), next) {
		t.Error("layout of unchanged text moved")
	}
}

func TestIndexerEmbedsOnlyTextNearTheEdit(t *testing.T) {
	db, store := newBatchingTestStore(t)
	root := t.TempDir()
	path := filepath.Join(root, "note.md")
	var inputs []string
	embedder := indexEmbedderFunc(func(_ context.Context, texts []string) ([][]float32, error) {
		inputs = append(inputs, texts...)
		out := make([][]float32, len(texts))
		for i, text := range texts {
			out[i] = []float32{float32(len(text)), 1}
		}
		return out, nil
	})
	index := func(content string, maxInputs int) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		inputs = nil
		// A new indexer each time: nothing may depend on a running process.
		indexer := NewIndexer(root, store, embedder)
		if err := indexer.StoreText(t.Context(), path, "note.md"); err != nil {
			t.Fatal(err)
		}
		if err := indexer.IndexFile(t.Context(), path, "note.md"); err != nil {
			t.Fatal(err)
		}
		if len(inputs) > maxInputs {
			t.Errorf("embedded %d chunks; want at most %d", len(inputs), maxInputs)
		}
		rows, err := db.Query(`SELECT content, embedding FROM memory_chunks`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var text string
			var raw []byte
			if err := rows.Scan(&text, &raw); err != nil {
				t.Fatal(err)
			}
			want, _ := encodeEmbedding([]float32{float32(len(text)), 1})
			if !slices.Equal(raw, want) {
				t.Errorf("chunk of %d bytes has the vector of another text", len(text))
			}
		}
	}

	long := strings.Join(numberedWords("word", 20_000), " ")
	entries := func(count int) string {
		var sb strings.Builder
		for i := count; i > 0; i-- { // newest first, all under one heading text
			fmt.Fprintf(&sb, "## Entry\nbody%d\n\n", i)
		}
		return sb.String()
	}
	journal := func(top string, count int) string {
		return "# Log\n" + top + "\n" + long + "\n\n" + entries(count)
	}
	index(journal("start", 30), 1000)
	index(journal("start", 30), 0)
	index(journal("newline start", 30), 2) // the whole section used to move
	index(journal("newline start", 31), 1) // the same text at the next positions
	index(journal("another newline start", 31), 2)
	index(entries(31), 0)
	index(journal("another newline start", 31), 1000)
}
