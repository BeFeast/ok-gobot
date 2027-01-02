package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultEmbeddingBatchSize = 32
	defaultChunkTokenLimit    = 512
	defaultChunkTokenOverlap  = 64
	initialIndexCooldown      = time.Minute
	maxIndexCooldown          = time.Hour

	// pendingHashPrefix marks a chunk whose text is stored but whose vector is
	// still owed. It never equals a real content hash, so the next indexing
	// pass embeds the chunk, including after a restart.
	pendingHashPrefix = "pending:"

	// maxIndexPasses bounds how often IndexFile follows a file that changes
	// while its embeddings are being requested.
	maxIndexPasses = 3
	// maxSavePasses bounds how often a write is repeated because the file or
	// its rows changed meanwhile.
	maxSavePasses = 5
)

// ErrEmbeddingsPending reports a file that kept changing while it was indexed.
// Its text is searchable; indexing it again adds the missing vectors.
var ErrEmbeddingsPending = errors.New("file changed while it was indexed, embeddings are pending")

var markdownHeaderLineRegexp = regexp.MustCompile(`^(#{1,6})\s+(.+?)\s*$`)

// EmbeddingBatchClient produces embeddings for multiple inputs.
type EmbeddingBatchClient interface {
	GetEmbeddings(ctx context.Context, texts []string) ([][]float32, error)
}

type chunkKey struct {
	headerPath string
	ordinal    int
}

type indexedChunkRecord struct {
	HeaderPath   string
	ChunkOrdinal int
	Content      string
	ContentHash  string
	Embedding    []float32
	// storedEmbedding is the vector of the same text taken from another row; it
	// is copied as is and takes the place of Embedding.
	storedEmbedding []byte
}

func (c *indexedChunkRecord) key() chunkKey {
	return chunkKey{headerPath: c.HeaderPath, ordinal: c.ChunkOrdinal}
}

type textSection struct {
	HeaderPath string
	Content    string
}

// IndexerOption configures Indexer behavior.
type IndexerOption func(*Indexer)

// WithIndexerBatchSize overrides the embedding batch size.
func WithIndexerBatchSize(size int) IndexerOption {
	return func(i *Indexer) {
		if size > 0 {
			i.batchSize = size
		}
	}
}

// WithIndexerChunking overrides chunk size and overlap.
func WithIndexerChunking(maxTokens, overlap int) IndexerOption {
	return func(i *Indexer) {
		if maxTokens > 0 {
			i.chunkTokens = maxTokens
		}
		if overlap >= 0 {
			i.chunkOverlap = overlap
		}
	}
}

// WithIndexerLogger overrides where per-chunk diagnostics (truncated inputs,
// lexical-only fallbacks) go. nil means log.Printf.
func WithIndexerLogger(logf func(format string, args ...any)) IndexerOption {
	return func(i *Indexer) {
		i.logger = logf
	}
}

// WithIndexerRateLimitRetry enables a shared cooldown for background indexing.
// The startup pass and watchers wait on the same gate until a retry can run.
func WithIndexerRateLimitRetry() IndexerOption {
	return func(i *Indexer) {
		i.indexGate = make(chan struct{}, 1)
	}
}

// EmbeddingsPause describes a cooldown during which no embeddings are added.
type EmbeddingsPause struct {
	Reason  string    `json:"reason"`
	RetryAt time.Time `json:"retry_at"`
}

// WithIndexerPauseObserver reports every cooldown of background indexing, and
// nil once a file got past it.
func WithIndexerPauseObserver(observe func(*EmbeddingsPause)) IndexerOption {
	return func(i *Indexer) {
		i.onPause = observe
	}
}

// Indexer consumes file-change events and keeps memory_chunks synchronized.
// The embedder is optional; when absent, chunks are still indexed for lexical search.
type Indexer struct {
	rootPath string
	store    *MemoryStore
	embedder EmbeddingBatchClient
	logger   func(format string, args ...any)

	batchSize    int
	chunkTokens  int
	chunkOverlap int
	indexGate    chan struct{}
	// Protected by indexGate; reset when all changed chunks in a file are embedded.
	rateLimitBackoff time.Duration
	onPause          func(*EmbeddingsPause)
}

func (i *Indexer) logf(format string, args ...any) {
	if i.logger != nil {
		i.logger(format, args...)
		return
	}
	log.Printf(format, args...)
}

// NewIndexer creates an indexer rooted at a workspace path.
func NewIndexer(rootPath string, store *MemoryStore, embedder EmbeddingBatchClient, opts ...IndexerOption) *Indexer {
	absRoot := strings.TrimSpace(rootPath)
	if absRoot != "" {
		if resolved, err := filepath.Abs(absRoot); err == nil {
			absRoot = resolved
		}
		absRoot = filepath.Clean(absRoot)
	}

	indexer := &Indexer{
		rootPath:     absRoot,
		store:        store,
		embedder:     embedder,
		batchSize:    defaultEmbeddingBatchSize,
		chunkTokens:  defaultChunkTokenLimit,
		chunkOverlap: defaultChunkTokenOverlap,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(indexer)
		}
	}
	if indexer.chunkOverlap >= indexer.chunkTokens {
		indexer.chunkOverlap = 0
	}
	return indexer
}

// Consume reads file-change events until context cancellation or channel close.
func (i *Indexer) Consume(ctx context.Context, events <-chan FileChangedEvent) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-events:
			if !ok {
				return nil
			}
			if err := i.HandleEvent(ctx, event); err != nil {
				return err
			}
		}
	}
}

// HandleEvent processes a single file-change event.
func (i *Indexer) HandleEvent(ctx context.Context, event FileChangedEvent) error {
	return i.IndexFile(ctx, event.Path, event.RelativePath)
}

// IndexFile indexes a single file into memory_chunks.
func (i *Indexer) IndexFile(ctx context.Context, absPath, relativePath string) error {
	if i == nil || i.store == nil {
		return fmt.Errorf("indexer is not fully configured")
	}
	if i.indexGate == nil {
		return i.indexUntilCurrent(ctx, absPath, relativePath)
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case i.indexGate <- struct{}{}:
	}
	defer func() { <-i.indexGate }()

	for ctx.Err() == nil {
		err := i.indexUntilCurrent(ctx, absPath, relativePath)
		reason, detail := embeddingPauseReason(err)
		if reason == "" {
			i.reportPause(nil)
			return err
		}
		i.rateLimitBackoff = min(maxIndexCooldown, max(initialIndexCooldown, 2*i.rateLimitBackoff))
		delay := i.rateLimitBackoff
		if apiErr := embeddingRateLimit(err); apiErr != nil && apiErr.HasRetryAfter {
			delay = min(maxIndexCooldown, max(delay, apiErr.RetryAfter))
		}
		i.reportPause(&EmbeddingsPause{Reason: reason, RetryAt: time.Now().Add(delay)})
		i.logf("[memory] embeddings %s%s; indexing paused for %s", reason, detail, delay)
		if err := sleepContext(ctx, delay); err != nil {
			return err
		}
		// Read the file again: it may have changed or been deleted during cooldown.
	}
	return ctx.Err()
}

func (i *Indexer) reportPause(pause *EmbeddingsPause) {
	if i.onPause != nil {
		i.onPause(pause)
	}
}

// indexUntilCurrent follows a file that changes during the embedding request.
func (i *Indexer) indexUntilCurrent(ctx context.Context, absPath, relativePath string) (err error) {
	for range maxIndexPasses {
		if err = i.indexFile(ctx, absPath, relativePath); !errors.Is(err, ErrEmbeddingsPending) {
			return err
		}
	}
	return err
}

// embeddingPauseReason describes errors that affect every file alike, so the
// same request is worth repeating after a cooldown. It returns "" for errors
// that may be specific to one file: retrying those would block all others.
// detail quotes the provider and is meant for the log only.
func embeddingPauseReason(err error) (reason, detail string) {
	if apiErr := embeddingRateLimit(err); apiErr != nil {
		// The body separates an exhausted quota from short-term throttling.
		body := []rune(strings.Join(strings.Fields(apiErr.Body), " "))
		if len(body) == 0 {
			return "rate limited (HTTP 429)", ""
		}
		return "rate limited (HTTP 429)", ": " + string(body[:min(len(body), 200)])
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return "provider unreachable", ""
	}
	return "", ""
}

// StoreText makes a file's current text searchable without calling the
// embedding provider. New and changed chunks are stored without a vector and
// marked pending; unchanged chunks keep theirs. IndexFile adds the vectors.
func (i *Indexer) StoreText(ctx context.Context, absPath, relativePath string) error {
	if i == nil || i.store == nil {
		return fmt.Errorf("indexer is not fully configured")
	}
	if i.embedder == nil {
		return nil // IndexFile does not wait for a provider.
	}
	_, err := i.saveFile(ctx, absPath, relativePath, nil)
	return err
}

// saveFile brings the index in line with the file as it is now. vectors maps
// content hashes to embeddings; changed chunks missing from it, such as text
// written while a request was running, are stored as pending and counted.
//
// Another Indexer, possibly in another process, may work on the same file.
// Each write applies only to the row state its plan has seen, and saveFile
// returns only after a fresh look at the file and its rows finds nothing left
// to write. So whoever writes last has compared the index with the file.
func (i *Indexer) saveFile(ctx context.Context, absPath, relativePath string, vectors map[string][]float32) (pending int, err error) {
	for range maxSavePasses {
		plan, err := i.planFile(ctx, absPath, relativePath)
		if err != nil {
			return 0, err
		}
		pending = 0
		unsaved := make([]int, 0, len(plan.changed))
		for _, idx := range plan.changed {
			chunk := &plan.chunks[idx]
			if vector, done := vectors[chunk.ContentHash]; done {
				chunk.Embedding = vector
				unsaved = append(unsaved, idx)
				continue
			}
			if stored, done := plan.known[chunk.ContentHash]; done {
				chunk.storedEmbedding = stored
				unsaved = append(unsaved, idx)
				continue
			}
			pending++
			chunk.ContentHash = pendingHashPrefix + chunk.ContentHash
			if plan.stored[chunk.key()] != chunk.ContentHash {
				unsaved = append(unsaved, idx)
			}
		}
		if len(unsaved) == 0 && len(plan.stale) == 0 {
			return pending, nil
		}
		if err := i.persistChunks(ctx, plan, unsaved); err != nil {
			return 0, err
		}
	}
	return 0, fmt.Errorf("index of %s kept changing: %w", relativePath, ErrEmbeddingsPending)
}

// StoreSourcesText runs StoreText for every source. One unreadable file does
// not keep the others out of text search. Files that are gone by now keep their
// rows, see IndexExtraPaths.
func (i *Indexer) StoreSourcesText(ctx context.Context, sources []ManagedSource) error {
	var errs []error
	for _, source := range sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := os.Stat(source.Path); isGone(err) {
			continue
		}
		if err := i.StoreText(ctx, source.Path, source.RelativePath); err != nil {
			errs = append(errs, fmt.Errorf("store text of %s: %w", source.RelativePath, err))
		}
	}
	return errors.Join(errs...)
}

// filePlan is the difference between a file on disk and its stored chunks.
type filePlan struct {
	sourceFile string
	chunks     []indexedChunkRecord
	changed    []int               // indexes into chunks without a current vector
	stored     map[chunkKey]string // hashes of all stored chunks
	stale      map[chunkKey]string // stored chunks that left the file
	known      map[string][]byte   // vectors already stored for this file, by content hash
}

// planFile compares a file with its rows and writes nothing. A missing or empty
// file has no chunks, so all its rows are stale. The rows are read first: a row
// written from a newer version of the file then no longer matches the plan.
func (i *Indexer) planFile(ctx context.Context, absPath, relativePath string) (*filePlan, error) {
	sourceFile := normalizeSourceFile(i.rootPath, absPath, relativePath)
	if sourceFile == "" {
		return nil, fmt.Errorf("source file is empty")
	}
	stored, err := i.loadChunkHashes(ctx, sourceFile)
	if err != nil {
		return nil, err
	}
	contentBytes, err := os.ReadFile(absPath)
	if err != nil && !isGone(err) {
		return nil, fmt.Errorf("read changed file %s: %w", absPath, err)
	}

	plan := newFilePlan(sourceFile, i.chunkFile(sourceFile, string(contentBytes)), stored)
	if len(plan.changed) == 0 || len(stored) == 0 {
		return plan, nil
	}

	// Something changed: keep the windows and vectors of text that did not.
	// A vector belongs to its text, so rows written meanwhile do no harm here.
	rows, err := i.loadChunks(ctx, sourceFile)
	if err != nil {
		return nil, err
	}
	plan = newFilePlan(sourceFile, i.chunkFileLike(sourceFile, string(contentBytes), rows), stored)
	plan.known = make(map[string][]byte, len(rows))
	for _, row := range rows {
		if len(row.embedding) > 0 && !strings.HasPrefix(row.hash, pendingHashPrefix) {
			plan.known[row.hash] = row.embedding
		}
	}
	return plan, nil
}

func newFilePlan(sourceFile string, chunks []indexedChunkRecord, stored map[chunkKey]string) *filePlan {
	plan := &filePlan{sourceFile: sourceFile, chunks: chunks, stored: stored, stale: maps.Clone(stored)}
	for idx := range chunks {
		key := chunks[idx].key()
		if hash, exists := stored[key]; !exists || hash != chunks[idx].ContentHash {
			plan.changed = append(plan.changed, idx)
		}
		delete(plan.stale, key)
	}
	return plan
}

func (i *Indexer) indexFile(ctx context.Context, absPath, relativePath string) error {
	plan, err := i.planFile(ctx, absPath, relativePath)
	if err != nil || len(plan.changed)+len(plan.stale) == 0 {
		return err
	}

	missing := slices.DeleteFunc(slices.Clone(plan.changed), func(idx int) bool {
		_, known := plan.known[plan.chunks[idx].ContentHash]
		return known
	})
	vectors := make(map[string][]float32, len(missing))
	if len(missing) > 0 {
		embeddings, err := i.embedChangedChunks(ctx, plan.sourceFile, plan.chunks, missing)
		if err != nil {
			return err
		}
		if i.indexGate != nil {
			i.rateLimitBackoff = 0
		}
		for pos, chunkIndex := range missing {
			vectors[plan.chunks[chunkIndex].ContentHash] = embeddings[pos]
		}
	}

	// The file may have changed or disappeared during the request.
	pending, err := i.saveFile(ctx, absPath, relativePath, vectors)
	if err == nil && pending > 0 {
		return ErrEmbeddingsPending
	}
	return err
}

// embedJob is one file's worth of changed chunks being embedded.
type embedJob struct {
	sourceFile string
	chunks     []indexedChunkRecord
	changed    []int       // indexes into chunks, in embedding order
	inputs     []string    // text actually sent, parallel to changed
	out        [][]float32 // resulting vectors, parallel to changed
}

func (j *embedJob) chunkLabel(pos int) string {
	chunk := j.chunks[j.changed[pos]]
	return fmt.Sprintf("%s#%d", chunk.HeaderPath, chunk.ChunkOrdinal)
}

// embedChangedChunks returns one vector per changed chunk, in changedIndexes
// order. Requests are planned under both provider caps (element count and
// estimated tokens), oversize chunks are embedded head-only, and a chunk the
// provider still refuses degrades to a nil vector (lexical-only) instead of
// failing the file. Before 2026-09-03 a fixed 32-chunk batch of one daily
// note reached 171 168 tokens, the whole file was abandoned and two later
// notes never entered the index at all.
func (i *Indexer) embedChangedChunks(ctx context.Context, sourceFile string, chunks []indexedChunkRecord, changedIndexes []int) ([][]float32, error) {
	if len(changedIndexes) == 0 {
		return nil, nil
	}
	if i.embedder == nil {
		return make([][]float32, len(changedIndexes)), nil
	}

	job := &embedJob{
		sourceFile: sourceFile,
		chunks:     chunks,
		changed:    changedIndexes,
		inputs:     make([]string, len(changedIndexes)),
		out:        make([][]float32, len(changedIndexes)),
	}
	for pos, idx := range changedIndexes {
		text, truncated := TruncateEmbeddingInput(chunks[idx].Content)
		if truncated {
			i.logf("[memory] embedding input truncated file=%s chunk=%s runes=%d",
				sourceFile, job.chunkLabel(pos), utf8.RuneCountInString(chunks[idx].Content))
		}
		job.inputs[pos] = text
	}

	for _, span := range planEmbeddingBatches(job.inputs, i.batchSize, embeddingRequestTokenBudget) {
		if err := i.embedSpan(ctx, job, span[0], span[1]); err != nil {
			return nil, err
		}
	}
	return job.out, nil
}

// embedSpan embeds job.inputs[start:end]. When the provider rejects the
// request as too large the span is halved and retried down to single inputs;
// a single input that is still refused stays nil and is logged. Every other
// error (auth, transport after retries) is fatal for the file as before.
func (i *Indexer) embedSpan(ctx context.Context, job *embedJob, start, end int) error {
	embeddings, err := i.embedBatch(ctx, job.inputs[start:end])
	if err == nil {
		if len(embeddings) != end-start {
			return fmt.Errorf("embedding count mismatch: got %d, want %d", len(embeddings), end-start)
		}
		copy(job.out[start:end], embeddings)
		return nil
	}
	if !IsEmbeddingInputTooLarge(err) {
		return fmt.Errorf("embed batch %d-%d: %w", start, end, err)
	}
	if end-start > 1 {
		mid := start + (end-start)/2
		if err := i.embedSpan(ctx, job, start, mid); err != nil {
			return err
		}
		return i.embedSpan(ctx, job, mid, end)
	}
	i.logf("[memory] embedding skipped, chunk stays lexical-only file=%s chunk=%s: %v",
		job.sourceFile, job.chunkLabel(start), err)
	job.out[start] = nil
	return nil
}

func (i *Indexer) embedBatch(ctx context.Context, inputs []string) ([][]float32, error) {
	if client, ok := i.embedder.(*EmbeddingClient); ok {
		return client.getEmbeddings(ctx, inputs, false)
	}
	return i.embedder.GetEmbeddings(ctx, inputs)
}

func (i *Indexer) loadChunkHashes(ctx context.Context, sourceFile string) (map[chunkKey]string, error) {
	rows, err := i.store.db.QueryContext(
		ctx,
		`SELECT header_path, chunk_ordinal, content_hash
		 FROM memory_chunks
		 WHERE source_file = ?`,
		sourceFile,
	)
	if err != nil {
		return nil, fmt.Errorf("query existing chunk hashes for %s: %w", sourceFile, err)
	}
	defer rows.Close()

	hashes := make(map[chunkKey]string)
	for rows.Next() {
		var (
			headerPath string
			ordinal    int
			hash       string
		)
		if err := rows.Scan(&headerPath, &ordinal, &hash); err != nil {
			return nil, fmt.Errorf("scan chunk hash for %s: %w", sourceFile, err)
		}
		hashes[chunkKey{headerPath: headerPath, ordinal: ordinal}] = hash
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chunk hashes for %s: %w", sourceFile, err)
	}
	return hashes, nil
}

// loadChunks reads a file's rows with their text and vectors.
func (i *Indexer) loadChunks(ctx context.Context, sourceFile string) ([]storedChunk, error) {
	rows, err := i.store.db.QueryContext(ctx, `
		SELECT header_path, chunk_ordinal, content, content_hash, embedding
		FROM memory_chunks
		WHERE source_file = ?`, sourceFile)
	if err != nil {
		return nil, fmt.Errorf("query stored chunks of %s: %w", sourceFile, err)
	}
	defer rows.Close()

	var out []storedChunk
	for rows.Next() {
		chunk := storedChunk{}
		if err := rows.Scan(&chunk.key.headerPath, &chunk.key.ordinal, &chunk.content, &chunk.hash, &chunk.embedding); err != nil {
			return nil, fmt.Errorf("scan stored chunk of %s: %w", sourceFile, err)
		}
		out = append(out, chunk)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate stored chunks of %s: %w", sourceFile, err)
	}
	return out, nil
}

const (
	insertChunkSQL = `
		INSERT INTO memory_chunks (
			content, content_hash, embedding, source_file, header_path, chunk_ordinal, indexed_at
		) VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(source_file, header_path, chunk_ordinal) DO NOTHING`
	updateChunkSQL = `
		UPDATE memory_chunks
		SET content = ?, content_hash = ?, embedding = ?, indexed_at = CURRENT_TIMESTAMP
		WHERE source_file = ? AND header_path = ? AND chunk_ordinal = ? AND content_hash = ?`
	deleteChunkSQL = `
		DELETE FROM memory_chunks
		WHERE source_file = ? AND header_path = ? AND chunk_ordinal = ? AND content_hash = ?`
)

// persistChunks writes the chunks listed in save and deletes stale rows. A row
// that no longer is as the plan saw it stays untouched: a changed row is not
// overwritten, a deleted one is not restored. saveFile then plans again.
func (i *Indexer) persistChunks(ctx context.Context, plan *filePlan, save []int) error {
	tx, err := i.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin memory index transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	for _, idx := range save {
		chunk := &plan.chunks[idx]
		embedding := chunk.storedEmbedding
		if embedding == nil {
			if embedding, err = encodeEmbedding(chunk.Embedding); err != nil {
				return fmt.Errorf("encode embedding: %w", err)
			}
		}
		query := insertChunkSQL
		args := []any{chunk.Content, chunk.ContentHash, embedding, plan.sourceFile, chunk.HeaderPath, chunk.ChunkOrdinal}
		if seen, exists := plan.stored[chunk.key()]; exists {
			query = updateChunkSQL
			args = append(args, seen)
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("save chunk (%s, %s, %d): %w", plan.sourceFile, chunk.HeaderPath, chunk.ChunkOrdinal, err)
		}
	}

	for key, seen := range plan.stale {
		if _, err := tx.ExecContext(ctx, deleteChunkSQL, plan.sourceFile, key.headerPath, key.ordinal, seen); err != nil {
			return fmt.Errorf("delete stale chunk (%s, %s, %d): %w", plan.sourceFile, key.headerPath, key.ordinal, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit memory index transaction: %w", err)
	}
	return nil
}

func (i *Indexer) chunkFile(sourceFile, content string) []indexedChunkRecord {
	return i.chunkFileLike(sourceFile, content, nil)
}

// chunkFileLike cuts a file like chunkFile, but keeps the bounds of stored
// chunks whose text is still there.
func (i *Indexer) chunkFileLike(sourceFile, content string, stored []storedChunk) []indexedChunkRecord {
	byHeader := make(map[string][]storedChunk)
	for _, chunk := range stored {
		byHeader[chunk.key.headerPath] = append(byHeader[chunk.key.headerPath], chunk)
	}
	layouts := make(map[string]*chunkLayout, len(byHeader))
	for header, chunks := range byHeader {
		layouts[header] = newChunkLayout(chunks, i.chunkTokens, i.chunkOverlap)
	}

	sections := splitIntoSections(sourceFile, content)
	if len(sections) == 0 {
		return nil
	}

	ordinals := make(map[string]int)
	out := make([]indexedChunkRecord, 0, len(sections))
	for _, section := range sections {
		headerPath := strings.TrimSpace(section.HeaderPath)
		if headerPath == "" {
			headerPath = "root"
		}
		var pieces []string
		if layout := layouts[headerPath]; layout != nil {
			pieces = layout.split(section.Content)
		} else {
			pieces = splitChunkText(section.Content, i.chunkTokens, i.chunkOverlap)
		}
		for _, piece := range pieces {
			trimmed := strings.TrimSpace(piece)
			if trimmed == "" {
				continue
			}

			ordinal := ordinals[headerPath]
			ordinals[headerPath] = ordinal + 1

			out = append(out, indexedChunkRecord{
				HeaderPath:   headerPath,
				ChunkOrdinal: ordinal,
				Content:      trimmed,
				ContentHash:  hashChunkContent(trimmed),
			})
		}
	}
	return out
}

func splitIntoSections(sourceFile, content string) []textSection {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return nil
	}

	switch strings.ToLower(filepath.Ext(sourceFile)) {
	case ".md", ".qmd":
		return splitMarkdownSections(content)
	case ".txt", ".yaml":
		return []textSection{
			{
				HeaderPath: "root",
				Content:    trimmed,
			},
		}
	default:
		return nil
	}
}

func splitMarkdownSections(content string) []textSection {
	lines := strings.Split(content, "\n")
	stack := make([]string, 0, 6)
	currentHeader := "root"
	var buffer []string
	sections := make([]textSection, 0)

	flush := func() {
		text := strings.TrimSpace(strings.Join(buffer, "\n"))
		if text != "" {
			sections = append(sections, textSection{
				HeaderPath: currentHeader,
				Content:    text,
			})
		}
		buffer = nil
	}

	for _, line := range lines {
		matches := markdownHeaderLineRegexp.FindStringSubmatch(line)
		if len(matches) == 3 {
			flush()

			level := len(matches[1])
			title := cleanMarkdownHeader(matches[2])
			if level-1 < len(stack) {
				stack = stack[:level-1]
			}
			stack = append(stack, title)

			currentHeader = strings.Join(stack, " > ")
			if currentHeader == "" {
				currentHeader = "root"
			}

			buffer = append(buffer, strings.TrimSpace(line))
			continue
		}
		buffer = append(buffer, line)
	}

	flush()
	if len(sections) == 0 {
		return []textSection{
			{
				HeaderPath: "root",
				Content:    strings.TrimSpace(content),
			},
		}
	}
	return sections
}

func splitChunkText(text string, maxTokens, overlap int) []string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil
	}
	if maxTokens <= 0 {
		return []string{strings.Join(words, " ")}
	}
	if overlap < 0 || overlap >= maxTokens {
		overlap = 0
	}

	if len(words) <= maxTokens {
		return []string{strings.Join(words, " ")}
	}

	step := maxTokens - overlap
	chunks := make([]string, 0, len(words)/step+1)
	for start := 0; start < len(words); start += step {
		end := start + maxTokens
		if end > len(words) {
			end = len(words)
		}
		chunks = append(chunks, strings.Join(words[start:end], " "))
		if end == len(words) {
			break
		}
	}
	return chunks
}

func hashChunkContent(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func cleanMarkdownHeader(raw string) string {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimRight(raw, "#")
	raw = strings.TrimSpace(raw)
	return strings.Join(strings.Fields(raw), " ")
}

func normalizeSourceFile(rootPath, absPath, relativePath string) string {
	trimmedRelative := strings.TrimSpace(relativePath)
	if trimmedRelative != "" {
		return filepath.ToSlash(filepath.Clean(trimmedRelative))
	}

	trimmedPath := strings.TrimSpace(absPath)
	if trimmedPath == "" {
		return ""
	}

	cleanPath := filepath.Clean(trimmedPath)
	if rootPath == "" {
		return filepath.ToSlash(cleanPath)
	}

	rel, err := filepath.Rel(rootPath, cleanPath)
	if err != nil {
		return filepath.ToSlash(cleanPath)
	}
	rel = filepath.Clean(rel)
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(cleanPath)
	}
	return filepath.ToSlash(rel)
}
