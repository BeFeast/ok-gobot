package bot

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/messages"
	"ok-gobot/internal/runtime"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/videosummary"
)

const videoSummaryKind = "video_summary"

func (b *Bot) handleVideoSummaryCommand(c telebot.Context) error {
	rawURL := strings.TrimSpace(c.Message().Payload)
	if rawURL == "" {
		return b.promptForCommandInput(c, commandInputVideoSummary)
	}
	b.clearPendingCommandInput(c)
	if err := videosummary.ValidateIngestURL(rawURL); err != nil {
		return c.Send(b.messages.Render(messages.VideoUsage, nil))
	}
	if b.store == nil {
		return c.Send(b.messages.Render(messages.VideoUnavailable, nil))
	}

	chat := c.Chat()
	message := c.Message()
	sender := c.Sender()
	sessionKey := string(sessionKeyForChat(chat))
	if err := b.store.SaveSessionRoute(storage.SessionRoute{
		SessionKey:       sessionKey,
		Channel:          "telegram",
		ChatID:           chat.ID,
		ReplyToMessageID: message.ID,
		UserID:           sender.ID,
		Username:         sender.Username,
	}); err != nil {
		log.Printf("[video_summary] failed to persist delivery route for %s: %v", sessionKey, err)
	}

	cfg, err := b.videoSummaryRuntimeConfig()
	if err != nil {
		return c.Send(b.messages.Render(messages.VideoConfigError, map[string]string{"error": err.Error()}))
	}
	writeNotes := b.videoSummaryConfig.WritesVaultNotes()
	var (
		skill       bootstrap.SkillEntry
		useSkill    bool
		transcripts chan videosummary.Transcript
	)
	if !writeNotes {
		transcripts = make(chan videosummary.Transcript, 1)
		if name := strings.TrimSpace(b.videoSummaryConfig.SummarySkill); name != "" {
			if skill, useSkill = b.findSkill(name); !useSkill {
				log.Printf("[video_summary] summary skill %q is not installed; replying with the Scribe link only", name)
			}
		}
	}
	timeout := cfg.Timeout + time.Minute

	parentCtx := b.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	// Preserve forum-topic routing: raw b.api sends carry no thread id, so
	// the notice would otherwise land in the General topic.
	var sendOpts []interface{}
	if message.ThreadID != 0 {
		sendOpts = append(sendOpts, &telebot.Topic{ThreadID: message.ThreadID})
	}

	// Send the start notice before the job runs so it can be edited with the
	// Scribe queue link as soon as the submission is accepted.
	startMsg, startErr := b.api.Send(chat, b.messages.Render(messages.VideoStarted, nil), sendOpts...)
	if startErr != nil {
		log.Printf("[video_summary] failed to send start notice: %v", startErr)
	}

	job, err := b.jobService.StartDetached(parentCtx, runtime.JobSpec{
		Kind:               videoSummaryKind,
		Worker:             "native",
		SessionKey:         sessionKey,
		DeliverySessionKey: sessionKey,
		Description:        "video summary: " + rawURL,
		Timeout:            timeout,
		ArtifactRoots:      append([]string(nil), b.artifactRoots...),
	}, b.videoSummaryRunner(rawURL, cfg, writeNotes, transcripts, func(queueLink string) {
		b.updateVideoSummaryStartNotice(chat, startMsg, queueLink, sendOpts...)
	}))
	if err != nil {
		// Rewrite the already-sent start notice so the chat does not keep a
		// stale "started" message for a job that never existed.
		failText := b.messages.Render(messages.VideoStartError, map[string]string{"error": err.Error()})
		if startMsg != nil {
			if _, editErr := b.api.Edit(startMsg, failText); editErr == nil {
				return nil
			}
		}
		return c.Send(failText)
	}

	if useSkill {
		b.waitVideoSummarySkillJob(c, job.JobID, skill, transcripts, timeout+time.Minute)
		return nil
	}
	b.waitAndNotifyVideoSummaryJob(chat, job.JobID, timeout+time.Minute)
	return nil
}

// updateVideoSummaryStartNotice rewrites the start notice with the Scribe
// queue link, falling back to a fresh message when the edit fails. The
// fallback is deliberately at-least-once: a lost edit response can produce a
// duplicate notice, which beats silently losing the link.
func (b *Bot) updateVideoSummaryStartNotice(chat *telebot.Chat, startMsg *telebot.Message, queueLink string, sendOpts ...interface{}) {
	if b == nil || b.api == nil || strings.TrimSpace(queueLink) == "" {
		return
	}
	// A bare URL stays clickable in a plain Telegram message.
	text := b.messages.Render(messages.VideoQueued, map[string]string{"queue_link": queueLink})
	if startMsg != nil {
		if _, err := b.api.Edit(startMsg, text); err == nil {
			return
		} else {
			log.Printf("[video_summary] failed to edit start notice with queue link: %v", err)
		}
	}
	if chat != nil {
		if _, err := b.api.Send(chat, text, sendOpts...); err != nil {
			log.Printf("[video_summary] failed to send queue link: %v", err)
		}
	}
}

func (b *Bot) videoSummaryRunner(rawURL string, cfg videosummary.Config, writeNotes bool, transcripts chan<- videosummary.Transcript, onQueued func(queueLink string)) runtime.JobRunner {
	return func(ctx context.Context, job *storage.Job, svc *runtime.JobService) (runtime.JobRunResult, error) {
		submission, err := videosummary.Submit(ctx, rawURL, cfg)
		if err != nil {
			return runtime.JobRunResult{}, err
		}
		if onQueued != nil && submission.QueueLink != "" {
			onQueued(submission.QueueLink)
		}
		if err := svc.AppendEvent(job.JobID, runtime.JobEventProgress, "scribe job accepted", map[string]any{
			"scribe_job_id": submission.JobID,
			"status_url":    submission.StatusURL,
			"queue_link":    submission.QueueLink,
		}); err != nil {
			log.Printf("[video_summary] failed to append submit event for %s: %v", job.JobID, err)
		}
		if !writeNotes {
			transcript, err := videosummary.WaitForTranscript(ctx, submission, cfg)
			if err != nil {
				return runtime.JobRunResult{}, err
			}
			b.handoffVideoTranscript(transcript, rawURL)
			if transcripts != nil {
				transcripts <- transcript
			}
			return runtime.JobRunResult{
				Summary: b.formatVideoSummaryResult(videosummary.Result{
					Title:      transcript.Title,
					ScribeLink: transcript.ScribeLink,
				}),
				Artifacts: []runtime.JobArtifactSpec{
					{Name: "transcript-link", Type: runtime.JobArtifactTypeURL, URI: transcript.ScribeLink},
				},
			}, nil
		}
		result, err := videosummary.WaitAndWrite(ctx, submission, cfg)
		if err != nil {
			return runtime.JobRunResult{}, err
		}
		summary := b.formatVideoSummaryResult(result)
		return runtime.JobRunResult{
			Summary: summary,
			Artifacts: []runtime.JobArtifactSpec{
				{Name: "summary-link", Type: runtime.JobArtifactTypeURL, URI: result.SummaryLink},
				{Name: "transcript-link", Type: runtime.JobArtifactTypeURL, URI: result.TranscriptLink},
				{Name: "summary-file", Type: runtime.JobArtifactTypeFile, URI: result.SummaryPath, MimeType: "text/markdown"},
				{Name: "transcript-file", Type: runtime.JobArtifactTypeFile, URI: result.TranscriptPath, MimeType: "text/markdown"},
			},
			ArtifactRoots: []string{cfg.VaultDir},
		}, nil
	}
}

func (b *Bot) videoSummaryRuntimeConfig() (videosummary.Config, error) {
	return b.scribeRuntimeConfig(b.videoSummaryConfig.WritesVaultNotes())
}

// scribeRuntimeConfig builds the Scribe client config. requireVault is false
// for flows that never write Obsidian files (the audio skill pipeline).
func (b *Bot) scribeRuntimeConfig(requireVault bool) (videosummary.Config, error) {
	if strings.TrimSpace(b.videoSummaryConfig.ScribeURL) == "" {
		return videosummary.Config{}, fmt.Errorf("video_summary.scribe_url is required")
	}
	if requireVault && strings.TrimSpace(b.videoSummaryConfig.VaultDir) == "" {
		return videosummary.Config{}, fmt.Errorf("obsidian.vault_dir is required")
	}
	pollInterval := 5 * time.Second
	if raw := strings.TrimSpace(b.videoSummaryConfig.PollInterval); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			return videosummary.Config{}, fmt.Errorf("video_summary.poll_interval: %w", err)
		}
		pollInterval = parsed
	}
	timeout := 2 * time.Hour
	if raw := strings.TrimSpace(b.videoSummaryConfig.Timeout); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			return videosummary.Config{}, fmt.Errorf("video_summary.timeout: %w", err)
		}
		timeout = parsed
	}
	return videosummary.Config{
		ScribeURL:     b.videoSummaryConfig.ScribeURL,
		APIToken:      b.videoSummaryConfig.APIToken,
		SummaryPrompt: b.videoSummaryConfig.SummaryPrompt,
		VaultDir:      b.videoSummaryConfig.VaultDir,
		NotesDir:      b.videoSummaryConfig.NotesDir,
		PollInterval:  pollInterval,
		Timeout:       timeout,
	}, nil
}

func (b *Bot) formatVideoSummaryResult(result videosummary.Result) string {
	title := escapeTelegramRichMarkdownText(strings.TrimSpace(result.Title))
	if title == "" {
		title = escapeTelegramRichMarkdownText(b.messages.Render(messages.VideoUntitled, nil))
	}
	// Escape personality text before the rich renderer sees it. The heading
	// placeholder is replaced with the existing bold formatting after escaping.
	const headingMarker = "{heading}"
	heading := escapeTelegramRichMarkdownText(b.messages.Render(messages.VideoReady, map[string]string{"heading": headingMarker}))
	bold := "**" + escapeTelegramRichMarkdownText(b.messages.Render(messages.VideoReadyTitle, nil)) + "**"
	header := strings.ReplaceAll(heading, escapeTelegramRichMarkdownText(headingMarker), bold)
	scribeLink := escapeTelegramRichMarkdownLink(result.ScribeLink)
	if scribeLink == "" {
		return header + "\n\n" + title
	}
	link := "[" + escapeTelegramRichMarkdownText(b.messages.Render(messages.VideoOpenJob, nil)) + "](" + scribeLink + ")"
	if duration := strings.TrimSpace(result.ProcessingDurationDisplay); duration != "" {
		link += " · " + escapeTelegramRichMarkdownText(duration)
	}
	return header + "\n\n" + title + "\n" + link
}

func (b *Bot) waitAndNotifyVideoSummaryJob(chat *telebot.Chat, jobID string, maxWait time.Duration) {
	if b == nil || b.api == nil || b.store == nil || chat == nil || strings.TrimSpace(jobID) == "" {
		return
	}
	if maxWait <= 0 {
		maxWait = 2*time.Hour + time.Minute
	}
	ctx := b.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		deadline := time.NewTimer(maxWait)
		defer deadline.Stop()

		for {
			select {
			case <-ticker.C:
				job, err := b.store.GetJob(jobID)
				if err != nil {
					log.Printf("[video_summary] failed to poll job %s: %v", jobID, err)
					continue
				}
				if job != nil && isTerminalRoleJobStatus(job.Status) {
					b.sendVideoSummaryFinalNotification(chat, *job)
					return
				}
			case <-deadline.C:
				log.Printf("[video_summary] timed out waiting for job %s terminal notification", jobID)
				return
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (b *Bot) sendVideoSummaryFinalNotification(chat *telebot.Chat, job storage.Job) {
	if job.Status == string(runtime.JobStatusSucceeded) {
		if _, err := b.sendTelegramRichMarkdown(chat, strings.TrimSpace(job.Summary)); err != nil {
			log.Printf("[video_summary] failed to send final notification for %s: %v", job.JobID, err)
		}
		return
	}
	reason := strings.TrimSpace(job.Error)
	if reason == "" {
		reason = strings.TrimSpace(job.Summary)
	}
	if reason == "" {
		reason = job.Status
	}
	text := b.messages.Render(messages.VideoFailed, map[string]string{
		"job_id": job.JobID, "status": job.Status, "reason": truncateTelegramField(reason, 900),
	})
	if _, err := b.api.Send(chat, text); err != nil {
		log.Printf("[video_summary] failed to send failure notification for %s: %v", job.JobID, err)
	}
}

func escapeTelegramRichMarkdownText(text string) string {
	const special = `\\` + "`*_{}[]<>()#+-.!|>"
	var escaped strings.Builder
	escaped.Grow(len(text))
	for _, r := range text {
		if strings.ContainsRune(special, r) {
			escaped.WriteByte('\\')
		}
		escaped.WriteRune(r)
	}
	return escaped.String()
}

func escapeTelegramRichMarkdownLink(rawURL string) string {
	return strings.ReplaceAll(strings.TrimSpace(rawURL), ")", "%29")
}
