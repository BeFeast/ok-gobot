package videosummary

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	defaultPollInterval = 5 * time.Second
	defaultTimeout      = 2 * time.Hour
	maxTitleLength      = 120
	maxSlugLength       = 96
	maxJobSuffixLength  = 24
	// preflightBodyLimit caps the advisory preflight response; it is a small
	// JSON verdict, and this call must never become a memory lever.
	preflightBodyLimit = 8 << 10

	// DefaultNotesDir is the vault-relative folder that receives video
	// summaries, one YYYY/MM/DD subfolder per day.
	DefaultNotesDir = "Clippings/Videos"
	// TranscriptsDirName is the per-day subfolder for full transcripts. The
	// "@" prefix marks a service folder in the vault (hidden by Okilum).
	TranscriptsDirName = "@transcripts"
)

var (
	badFilenameChars = regexp.MustCompile(`[\\/:*?"<>|]`)
	whitespace       = regexp.MustCompile(`\s+`)
	// transcriptRefRE matches the transcript backlink Scribe puts at the top of
	// a summary. Scribe may still emit the legacy "_transcripts/" folder; the
	// whole link target (group 1) is rewritten to TranscriptsDirName.
	transcriptRefRE = regexp.MustCompile(`>\s*Transcript:\s*\[\[([_@]transcripts/([^\]|]+))`)
	slugChars       = regexp.MustCompile(`[^a-zA-Z0-9]+`)
)

// Config controls the native video-summary workflow.
type Config struct {
	ScribeURL     string
	APIToken      string
	SummaryPrompt string
	VaultDir      string
	// NotesDir is the vault-relative base folder for summaries. Empty means
	// DefaultNotesDir. It must stay inside the vault.
	NotesDir     string
	PollInterval time.Duration
	Timeout      time.Duration
	HTTPClient   *http.Client
	Now          func() time.Time
}

// Submission is the accepted Scribe job.
type Submission struct {
	JobID       string
	Title       string
	Status      string
	StatusURL   string
	QueueLink   string // Scribe UI link to the queued job, shareable immediately
	SubmittedAt time.Time
	SourceURL   string
}

// Result is the completed Obsidian write outcome.
type Result struct {
	JobID                     string
	Status                    string
	StatusURL                 string
	ScribeLink                string
	Title                     string
	SummaryPath               string
	TranscriptPath            string
	SummaryLink               string
	TranscriptLink            string
	ProcessingDuration        time.Duration
	ProcessingDurationDisplay string
}

// Run submits url to Scribe, waits for completion, writes Obsidian files, and
// returns stable Obsidian links.
func Run(ctx context.Context, rawURL string, cfg Config, progress func(string)) (Submission, Result, error) {
	if err := ValidateIngestURL(rawURL); err != nil {
		return Submission{}, Result{}, err
	}
	submission, err := Submit(ctx, rawURL, cfg)
	if err != nil {
		return Submission{}, Result{}, annotateWithPreflight(ctx, rawURL, cfg, err)
	}
	if progress != nil {
		progress(fmt.Sprintf("scribe job accepted: %s", submission.JobID))
	}
	result, err := WaitAndWrite(ctx, submission, cfg)
	return submission, result, err
}

// ValidateIngestURL mirrors the contract Scribe enforces at its own API
// boundary: any syntactically valid http(s) URL with a host is accepted and the
// extractor decision is left to the service, which resolves it through yt-dlp.
//
// Enumerating hosts on this side used to reject URLs Scribe handles perfectly
// well — an x.com link was refused here while Scribe's own preflight reported
// an available extractor for it, and the agent then told the user to download
// and re-upload the file by hand. Ask the service, do not guess for it.
func ValidateIngestURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("video URL is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid video URL")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
	default:
		return fmt.Errorf("video URL must use http or https")
	}
	if parsed.Host == "" {
		return fmt.Errorf("video URL must include a host")
	}
	return nil
}

// PreflightVerdict is Scribe's answer to "can you extract media from this URL".
type PreflightVerdict struct {
	Supported bool   `json:"supported"`
	Extractor string `json:"extractor"`
	Reason    string `json:"reason"`
}

// Preflight asks Scribe whether it has an extractor for rawURL. It is advisory:
// callers use it to explain a rejection, never to pre-refuse a submission, so
// that this client can never again be stricter than the service it calls.
func Preflight(ctx context.Context, rawURL string, cfg Config) (PreflightVerdict, error) {
	cfg = cfg.withDefaults()
	if cfg.ScribeURL == "" {
		return PreflightVerdict{}, fmt.Errorf("scribe service URL is not configured")
	}
	endpoint := strings.TrimRight(cfg.ScribeURL, "/") + "/preflight?url=" + url.QueryEscape(strings.TrimSpace(rawURL))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return PreflightVerdict{}, err
	}
	setAPIHeaders(req, cfg.APIToken, "application/json")

	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		return PreflightVerdict{}, fmt.Errorf("scribe preflight failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return PreflightVerdict{}, fmt.Errorf("scribe preflight failed: HTTP %d: %s", resp.StatusCode, limitedBody(resp.Body))
	}
	var verdict PreflightVerdict
	if err := json.NewDecoder(io.LimitReader(resp.Body, preflightBodyLimit)).Decode(&verdict); err != nil {
		return PreflightVerdict{}, fmt.Errorf("decode scribe preflight response: %w", err)
	}
	return verdict, nil
}

// annotateWithPreflight enriches a failed submission with Scribe's own verdict
// on the URL, so the user learns that the source is unsupported rather than
// reading a bare HTTP status. A preflight that itself fails changes nothing:
// the original submit error is returned untouched.
func annotateWithPreflight(ctx context.Context, rawURL string, cfg Config, submitErr error) error {
	if submitErr == nil {
		return nil
	}
	verdict, err := Preflight(ctx, rawURL, cfg)
	if err != nil || verdict.Supported {
		return submitErr
	}
	if reason := strings.TrimSpace(verdict.Reason); reason != "" {
		return fmt.Errorf("%w (scribe cannot extract media from this URL: %s)", submitErr, reason)
	}
	return fmt.Errorf("%w (scribe has no extractor for this URL)", submitErr)
}

// ValidateYouTubeURL accepts normal YouTube watch URLs and youtu.be short links.
func ValidateYouTubeURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("YouTube URL is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("invalid YouTube URL")
	}
	host := strings.ToLower(parsed.Hostname())
	switch {
	case host == "youtu.be":
		return nil
	case host == "youtube.com" || host == "www.youtube.com" || strings.HasSuffix(host, ".youtube.com"):
		return nil
	default:
		return fmt.Errorf("URL host %q is not YouTube", host)
	}
}

// Submit creates a Scribe transcription job.
func Submit(ctx context.Context, rawURL string, cfg Config) (Submission, error) {
	cfg = cfg.withDefaults()
	if cfg.ScribeURL == "" {
		return Submission{}, fmt.Errorf("scribe service URL is not configured")
	}
	payload := map[string]any{
		"url":       rawURL,
		"source":    "ok-gobot",
		"summarize": true,
		"notify":    false,
	}
	if prompt := strings.TrimSpace(cfg.SummaryPrompt); prompt != "" {
		payload["summary_prompt"] = prompt
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return Submission{}, err
	}
	endpoint := strings.TrimRight(cfg.ScribeURL, "/") + "/jobs"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return Submission{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	setAPIHeaders(req, cfg.APIToken, "application/json")

	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		return Submission{}, fmt.Errorf("scribe submit failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Submission{}, fmt.Errorf("scribe submit failed: HTTP %d: %s", resp.StatusCode, limitedBody(resp.Body))
	}

	var data struct {
		JobID  any    `json:"job_id"`
		Title  string `json:"title"`
		Status string `json:"status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return Submission{}, fmt.Errorf("decode scribe submit response: %w", err)
	}
	jobID := strings.TrimSpace(fmt.Sprint(data.JobID))
	if jobID == "" || jobID == "<nil>" {
		return Submission{}, fmt.Errorf("scribe submit returned no job id")
	}
	title := strings.TrimSpace(data.Title)
	now := cfg.now()
	return Submission{
		JobID:       jobID,
		Title:       title,
		Status:      strings.TrimSpace(data.Status),
		StatusURL:   strings.TrimRight(cfg.ScribeURL, "/") + "/jobs/" + url.PathEscape(jobID),
		QueueLink:   strings.TrimRight(cfg.ScribeURL, "/") + "/#/jobs/" + url.PathEscape(jobID),
		SubmittedAt: now,
		SourceURL:   rawURL,
	}, nil
}

// WaitAndWrite polls Scribe until terminal success and writes summary/transcript
// Markdown into <NotesDir>/YYYY/MM/DD (default Clippings/Videos) under the
// configured Obsidian vault, with transcripts in its @transcripts subfolder.
func WaitAndWrite(ctx context.Context, submission Submission, cfg Config) (Result, error) {
	cfg = cfg.withDefaults()
	statusData, err := waitDone(ctx, submission, cfg)
	if err != nil {
		return Result{}, err
	}
	return writeResult(ctx, cfg, submission, statusData)
}

// Transcript identifies a finished Scribe transcript.
type Transcript struct {
	ID         int
	Title      string
	ScribeLink string // Scribe UI link built from the configured service URL
}

// WaitForTranscript polls Scribe until terminal success and returns the
// transcript identity without fetching artifacts or writing anything locally.
func WaitForTranscript(ctx context.Context, submission Submission, cfg Config) (Transcript, error) {
	cfg = cfg.withDefaults()
	statusData, err := waitDone(ctx, submission, cfg)
	if err != nil {
		return Transcript{}, err
	}
	if statusData.Transcript == nil || statusData.Transcript.ID <= 0 {
		return Transcript{}, fmt.Errorf("scribe completed but transcript metadata is missing")
	}
	id := statusData.Transcript.ID
	return Transcript{
		ID:         id,
		Title:      firstNonEmpty(statusData.Transcript.Title, statusData.Title, submission.Title),
		ScribeLink: strings.TrimRight(cfg.ScribeURL, "/") + "/#/transcript/" + strconv.Itoa(id),
	}, nil
}

// waitDone polls the job status until Scribe reports success, a terminal
// failure, or cfg.Timeout elapses. cfg must already carry defaults.
func waitDone(ctx context.Context, submission Submission, cfg Config) (scribeStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()

	for {
		statusData, err := fetchStatus(ctx, cfg, submission.StatusURL)
		if err != nil {
			return scribeStatus{}, err
		}
		status := strings.ToLower(strings.TrimSpace(statusData.Status))
		switch status {
		case "done", "completed":
			return statusData, nil
		case "failed", "error", "cancelled", "canceled", "timeout":
			reason := strings.TrimSpace(statusData.Error)
			if reason == "" {
				reason = "no error detail returned"
			}
			return scribeStatus{}, fmt.Errorf("scribe job ended with status %q: %s", status, reason)
		}

		select {
		case <-ctx.Done():
			return scribeStatus{}, fmt.Errorf("scribe job timed out after %s while status=%q", cfg.Timeout, status)
		case <-ticker.C:
		}
	}
}

func (cfg Config) withDefaults() Config {
	cfg.ScribeURL = strings.TrimSpace(cfg.ScribeURL)
	cfg.APIToken = strings.TrimSpace(cfg.APIToken)
	cfg.SummaryPrompt = strings.TrimSpace(cfg.SummaryPrompt)
	cfg.VaultDir = strings.TrimSpace(cfg.VaultDir)
	cfg.NotesDir = strings.TrimSpace(cfg.NotesDir)
	if cfg.NotesDir == "" {
		cfg.NotesDir = DefaultNotesDir
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 60 * time.Second}
	}
	return cfg
}

func (cfg Config) now() time.Time {
	if cfg.Now != nil {
		return cfg.Now()
	}
	return time.Now()
}

type scribeStatus struct {
	JobID      any               `json:"job_id"`
	Status     string            `json:"status"`
	Title      string            `json:"title"`
	Error      string            `json:"error"`
	Transcript *scribeTranscript `json:"transcript"`
}

type scribeTranscript struct {
	ID                  int    `json:"id"`
	Title               string `json:"title"`
	SummaryShortlink    string `json:"summary_shortlink"`
	TranscriptShortlink string `json:"transcript_shortlink"`
}

func fetchStatus(ctx context.Context, cfg Config, statusURL string) (scribeStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, statusURL, nil)
	if err != nil {
		return scribeStatus{}, err
	}
	setAPIHeaders(req, cfg.APIToken, "application/json")
	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		return scribeStatus{}, fmt.Errorf("scribe status failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return scribeStatus{}, fmt.Errorf("scribe status failed: HTTP %d: %s", resp.StatusCode, limitedBody(resp.Body))
	}
	var data scribeStatus
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return scribeStatus{}, fmt.Errorf("decode scribe status response: %w", err)
	}
	return data, nil
}

func writeResult(ctx context.Context, cfg Config, submission Submission, statusData scribeStatus) (Result, error) {
	if cfg.VaultDir == "" {
		return Result{}, fmt.Errorf("obsidian vault directory is not configured")
	}
	if statusData.Transcript == nil || statusData.Transcript.ID <= 0 {
		return Result{}, fmt.Errorf("scribe completed but transcript metadata is missing")
	}
	baseURL := strings.TrimRight(cfg.ScribeURL, "/")
	transcriptID := strconv.Itoa(statusData.Transcript.ID)
	summaryURL := baseURL + "/transcripts/" + url.PathEscape(transcriptID) + "/summary.md"
	transcriptURL := baseURL + "/transcripts/" + url.PathEscape(transcriptID) + "/transcript.md"
	summaryText, err := fetchText(ctx, cfg, summaryURL)
	if err != nil {
		return Result{}, fmt.Errorf("fetch summary artifact: %w", err)
	}
	transcriptText, err := fetchText(ctx, cfg, transcriptURL)
	if err != nil {
		return Result{}, fmt.Errorf("fetch transcript artifact: %w", err)
	}

	title := sanitizeTitle(firstNonEmpty(statusData.Title, statusData.Transcript.Title, submission.Title, "Untitled video"))
	notesDir, err := ResolveNotesDir(cfg.VaultDir, cfg.NotesDir)
	if err != nil {
		return Result{}, err
	}
	day := cfg.now()
	digestDir := filepath.Join(notesDir, day.Format("2006"), day.Format("01"), day.Format("02"))
	transcriptDir := filepath.Join(digestDir, TranscriptsDirName)
	if err := os.MkdirAll(transcriptDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("create digest directory: %w", err)
	}

	transcriptSlug := transcriptSlugFromSummary(summaryText, title)
	transcriptPath, err := writeUnique(filepath.Join(transcriptDir, transcriptSlug+".md"), submission.JobID, transcriptText)
	if err != nil {
		return Result{}, fmt.Errorf("write transcript: %w", err)
	}
	transcriptTarget := TranscriptsDirName + "/" + strings.TrimSuffix(filepath.Base(transcriptPath), ".md")
	if match := transcriptRefRE.FindStringSubmatchIndex(summaryText); len(match) >= 4 {
		summaryText = summaryText[:match[2]] + transcriptTarget + summaryText[match[3]:]
	} else {
		summaryText = fmt.Sprintf("> Transcript: [[%s|Transcript]]\n\n%s", transcriptTarget, summaryText)
	}
	summaryPath, err := writeUnique(filepath.Join(digestDir, title+".md"), submission.JobID, summaryText)
	if err != nil {
		return Result{}, fmt.Errorf("write summary: %w", errors.Join(err, os.Remove(transcriptPath)))
	}

	duration := cfg.now().Sub(submission.SubmittedAt).Round(time.Second)
	if duration < 0 {
		duration = 0
	}
	return Result{
		JobID:                     submission.JobID,
		Status:                    statusData.Status,
		StatusURL:                 submission.StatusURL,
		ScribeLink:                baseURL + "/#/transcript/" + url.PathEscape(transcriptID),
		Title:                     title,
		SummaryPath:               summaryPath,
		TranscriptPath:            transcriptPath,
		SummaryLink:               obsidianURL(cfg.VaultDir, summaryPath),
		TranscriptLink:            obsidianURL(cfg.VaultDir, transcriptPath),
		ProcessingDuration:        duration,
		ProcessingDurationDisplay: formatDuration(duration),
	}, nil
}

func fetchText(ctx context.Context, cfg Config, rawURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	setAPIHeaders(req, cfg.APIToken, "text/markdown,text/plain,*/*")
	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, limitedBody(resp.Body))
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func limitedBody(r io.Reader) string {
	data, _ := io.ReadAll(io.LimitReader(r, 4096))
	return strings.TrimSpace(string(data))
}

func setAPIHeaders(req *http.Request, token, accept string) {
	req.Header.Set("Accept", accept)
	if token = strings.TrimSpace(token); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

func sanitizeTitle(value string) string {
	value = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, value)
	value = badFilenameChars.ReplaceAllString(strings.TrimSpace(value), " ")
	value = whitespace.ReplaceAllString(value, " ")
	value = truncateRunes(strings.Trim(value, " ."), maxTitleLength)
	value = strings.Trim(value, " .")
	if value == "" {
		return "Untitled Video"
	}
	return value
}

// ResolveNotesDir joins the vault-relative notesDir (empty = DefaultNotesDir)
// onto vaultDir and rejects absolute paths or anything that leaves the vault.
func ResolveNotesDir(vaultDir, notesDir string) (string, error) {
	notesDir = strings.TrimSpace(notesDir)
	if notesDir == "" {
		notesDir = DefaultNotesDir
	}
	native := filepath.FromSlash(notesDir)
	if filepath.IsAbs(native) || strings.HasPrefix(notesDir, "/") || strings.HasPrefix(notesDir, `\`) {
		return "", fmt.Errorf("video summary notes_dir %q must be relative to the vault", notesDir)
	}
	clean := filepath.Clean(native)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("video summary notes_dir %q must stay inside the vault", notesDir)
	}
	return filepath.Join(vaultDir, clean), nil
}

func transcriptSlugFromSummary(summary, title string) string {
	match := transcriptRefRE.FindStringSubmatch(summary)
	if len(match) > 2 {
		if slug := strings.TrimSpace(match[2]); slug != "" {
			return safeSlug(slug, "transcript", maxSlugLength)
		}
	}
	return slugify(title)
}

func slugify(value string) string {
	return safeSlug(value, "transcript", maxSlugLength)
}

func safeSlug(value, fallback string, maxLength int) string {
	slug := slugChars.ReplaceAllString(strings.ToLower(strings.TrimSpace(value)), "-")
	slug = strings.Trim(slug, "-")
	slug = truncateRunes(slug, maxLength)
	slug = strings.Trim(slug, "-")
	if slug == "" {
		return fallback
	}
	return slug
}

func truncateRunes(value string, maxLength int) string {
	if maxLength <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= maxLength {
		return value
	}
	return string(runes[:maxLength])
}

// Reserve each name exclusively so simultaneous completions cannot overwrite notes.
func writeUnique(path, jobID, text string) (string, error) {
	ext := filepath.Ext(path)
	stem := strings.TrimSuffix(path, ext) + " - " + safeSlug(jobID, "job", maxJobSuffixLength)
	candidate := path
	for n := 1; ; n++ {
		f, err := os.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if os.IsExist(err) {
			candidate = stem + ext
			if n > 1 {
				candidate = stem + " - " + strconv.Itoa(n) + ext
			}
			continue
		}
		if err != nil {
			return "", err
		}
		_, writeErr := f.WriteString(text)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return "", errors.Join(err, os.Remove(candidate))
		}
		return candidate, nil
	}
}

func obsidianURL(vaultDir, filePath string) string {
	rel, err := filepath.Rel(vaultDir, filePath)
	if err != nil {
		rel = filePath
	}
	rel = filepath.ToSlash(rel)
	return "obsidian://open?vault=" + url.PathEscape(filepath.Base(vaultDir)) + "&file=" + url.PathEscape(rel)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func formatDuration(d time.Duration) string {
	seconds := int(d.Seconds())
	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	minutes := seconds / 60
	secs := seconds % 60
	if minutes < 60 {
		return fmt.Sprintf("%dm %ds", minutes, secs)
	}
	hours := minutes / 60
	minutes = minutes % 60
	return fmt.Sprintf("%dh %dm %ds", hours, minutes, secs)
}

// SubmitUpload creates a Scribe transcription job from a local media file
// (e.g. a video forwarded to the Telegram bot) via POST /jobs/upload.
// The polling/result flow is identical to URL submissions: use WaitAndWrite
// on the returned Submission.
func SubmitUpload(ctx context.Context, filePath, sourceLabel string, cfg Config) (Submission, error) {
	cfg = cfg.withDefaults()
	if cfg.ScribeURL == "" {
		return Submission{}, fmt.Errorf("scribe service URL is not configured")
	}

	f, err := os.Open(filePath)
	if err != nil {
		return Submission{}, fmt.Errorf("open upload file: %w", err)
	}
	defer f.Close()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", filepath.Base(filePath))
	if err != nil {
		return Submission{}, fmt.Errorf("create form file: %w", err)
	}
	if _, err := io.Copy(part, f); err != nil {
		return Submission{}, fmt.Errorf("read upload file: %w", err)
	}
	if sourceLabel != "" {
		if err := mw.WriteField("source", sourceLabel); err != nil {
			return Submission{}, fmt.Errorf("write source field: %w", err)
		}
	}
	if err := mw.WriteField("summarize", "true"); err != nil {
		return Submission{}, fmt.Errorf("write summarize field: %w", err)
	}
	if cfg.SummaryPrompt != "" {
		if err := mw.WriteField("summary_prompt", cfg.SummaryPrompt); err != nil {
			return Submission{}, fmt.Errorf("write summary_prompt field: %w", err)
		}
	}
	if err := mw.Close(); err != nil {
		return Submission{}, fmt.Errorf("finalize multipart body: %w", err)
	}

	endpoint := strings.TrimRight(cfg.ScribeURL, "/") + "/jobs/upload"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
	if err != nil {
		return Submission{}, fmt.Errorf("build upload request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if cfg.APIToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIToken)
	}

	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		return Submission{}, fmt.Errorf("submit upload job: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Submission{}, fmt.Errorf("scribe upload returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	// Scribe returns job_id as a JSON number ("job_id":550) — decode leniently.
	var created struct {
		ID    json.Number `json:"id"`
		JobID json.Number `json:"job_id"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		return Submission{}, fmt.Errorf("parse upload response: %w", err)
	}
	jobID := created.JobID.String()
	if jobID == "" || jobID == "0" {
		jobID = created.ID.String()
	}
	if jobID == "" || jobID == "0" {
		return Submission{}, fmt.Errorf("scribe upload response has no job id: %s", strings.TrimSpace(string(body)))
	}

	return Submission{
		JobID:       jobID,
		StatusURL:   strings.TrimRight(cfg.ScribeURL, "/") + "/jobs/" + url.PathEscape(jobID),
		QueueLink:   strings.TrimRight(cfg.ScribeURL, "/") + "/#/jobs/" + url.PathEscape(jobID),
		SubmittedAt: cfg.now(),
		SourceURL:   sourceLabel,
	}, nil
}
