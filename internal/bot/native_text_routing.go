package bot

import (
	"context"
	"log"
	"net/url"
	"path"
	"strings"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/videosummary"
)

// bareURLPreflightTimeout bounds the Scribe extractor check that decides
// whether a bare URL is media. The check runs on the message path, so it must
// stay short; on timeout the URL goes to the agent like any other message.
const bareURLPreflightTimeout = 8 * time.Second

// directMediaExtensions are file types yt-dlp's generic extractor downloads
// directly. Scribe's preflight reports such links as generic_only, so they are
// recognised locally.
var directMediaExtensions = map[string]bool{
	".mp4": true, ".m4v": true, ".mov": true, ".mkv": true, ".webm": true,
	".avi": true, ".m3u8": true, ".mpd": true,
	".mp3": true, ".m4a": true, ".aac": true, ".wav": true, ".flac": true,
	".ogg": true, ".oga": true, ".opus": true,
}

// handleNativeTextCommand routes unambiguous plain-text inputs to native
// workflows before they enter the model-driven agent path.
func (b *Bot) handleNativeTextCommand(c telebot.Context) (bool, error) {
	if c == nil || c.Message() == nil {
		return false, nil
	}

	rawURL, ok := bareURL(c.Message().Text)
	if !ok {
		return false, nil
	}
	if !b.bareURLIsMedia(rawURL) {
		// An ordinary link (an app store page, an article, a repository) is
		// regular agent input, not a transcription job.
		return false, nil
	}

	originalPayload := c.Message().Payload
	c.Message().Payload = rawURL
	defer func() {
		c.Message().Payload = originalPayload
	}()

	return true, b.handleVideoSummaryCommand(c)
}

// bareURL returns the message text when it is a single http(s) URL and
// nothing else.
func bareURL(input string) (string, bool) {
	raw := strings.TrimSpace(input)
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return "", false
	}
	if videosummary.ValidateIngestURL(raw) != nil {
		return "", false
	}
	return raw, true
}

// bareURLIsMedia decides whether a bare URL goes to the native video summary
// workflow. YouTube and direct media files are recognised locally; for any
// other URL Scribe's preflight must report a dedicated extractor. A URL only
// the generic extractor would try (any web page) is not media. The explicit
// /video_summary command keeps accepting every URL and lets Scribe decide.
func (b *Bot) bareURLIsMedia(rawURL string) bool {
	if videosummary.ValidateYouTubeURL(rawURL) == nil || hasDirectMediaExtension(rawURL) {
		return true
	}
	cfg, err := b.scribeRuntimeConfig(false)
	if err != nil {
		return false
	}
	parent := b.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, bareURLPreflightTimeout)
	defer cancel()
	verdict, err := videosummary.Preflight(ctx, rawURL, cfg)
	if err != nil {
		log.Printf("[video_summary] bare URL preflight failed, passing URL to the agent: %v", err)
		return false
	}
	return verdict.Supported
}

func hasDirectMediaExtension(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return directMediaExtensions[strings.ToLower(path.Ext(parsed.Path))]
}
