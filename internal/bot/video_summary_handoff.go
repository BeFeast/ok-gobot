package bot

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/runtime"
	"ok-gobot/internal/videosummary"
)

// videoHandoffTag starts every handoff message. The receiving service keys on
// it together with the transcript ID that follows.
const videoHandoffTag = "#scribe transcript"

// videoHandoffChatID resolves video_summary.handoff_chat: a contacts alias or
// a numeric chat ID. Zero means no handoff.
func (b *Bot) videoHandoffChatID() (int64, error) {
	target := strings.TrimSpace(b.videoSummaryConfig.HandoffChat)
	if target == "" {
		return 0, nil
	}
	if id, ok := b.contacts[target]; ok {
		return id, nil
	}
	id, err := strconv.ParseInt(target, 10, 64)
	if err != nil || id == 0 {
		return 0, fmt.Errorf("video_summary.handoff_chat %q is neither a contacts alias nor a chat ID", target)
	}
	return id, nil
}

// videoHandoffText is plain text: the receiving side parses it, and bare URLs
// stay clickable without entity parsing.
func videoHandoffText(transcript videosummary.Transcript, sourceURL string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s %d\n", videoHandoffTag, transcript.ID)
	if title := strings.TrimSpace(transcript.Title); title != "" {
		sb.WriteString(title + "\n")
	}
	if src := strings.TrimSpace(sourceURL); src != "" {
		sb.WriteString("Source: " + src + "\n")
	}
	if link := strings.TrimSpace(transcript.ScribeLink); link != "" {
		sb.WriteString("Scribe: " + link + "\n")
	}
	return strings.TrimRight(sb.String(), "\n")
}

// handoffVideoTranscript posts the finished transcript to the handoff chat.
// A failed handoff is logged and does not fail the user's job: the Scribe
// transcript exists either way and can be handed off again by ID.
func (b *Bot) handoffVideoTranscript(transcript videosummary.Transcript, sourceURL string) {
	chatID, err := b.videoHandoffChatID()
	if err != nil {
		log.Printf("[video_summary] handoff skipped for transcript %d: %v", transcript.ID, err)
		return
	}
	if chatID == 0 || b.api == nil {
		return
	}
	if _, err := b.api.Send(&telebot.Chat{ID: chatID}, videoHandoffText(transcript, sourceURL)); err != nil {
		log.Printf("[video_summary] handoff of transcript %d to chat %d failed: %v", transcript.ID, chatID, err)
		return
	}
	log.Printf("[video_summary] handoff transcript=%d chat=%d delivered", transcript.ID, chatID)
}

// waitVideoSummarySkillJob watches a vault-less video job and, on success,
// runs the configured summary skill for the transcript.
func (b *Bot) waitVideoSummarySkillJob(c telebot.Context, jobID string, skill bootstrap.SkillEntry, transcripts <-chan videosummary.Transcript, maxWait time.Duration) {
	if b == nil || b.store == nil || c == nil {
		return
	}
	ctx := b.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	chat := c.Chat()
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
				if job == nil || !isTerminalRoleJobStatus(job.Status) {
					continue
				}
				if job.Status != string(runtime.JobStatusSucceeded) {
					b.sendVideoSummaryFinalNotification(chat, *job)
					return
				}
				select {
				case transcript := <-transcripts:
					log.Printf("[video_summary] transcript=%d ready chat=%d — running skill %s", transcript.ID, chat.ID, skill.Name)
					if err := b.dispatchAgentTurn(ctx, c, videoSummarySkillPrompt(skill, transcript), nil); err != nil {
						log.Printf("[video_summary] skill turn dispatch failed: %v", err)
						b.sendVideoSummaryFinalNotification(chat, *job)
					}
				default:
					b.sendVideoSummaryFinalNotification(chat, *job)
				}
				return
			case <-deadline.C:
				log.Printf("[video_summary] timed out waiting for job %s", jobID)
				return
			case <-ctx.Done():
				return
			}
		}
	}()
}

func videoSummarySkillPrompt(skill bootstrap.SkillEntry, transcript videosummary.Transcript) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "The user sent a video link. Scribe has transcribed it: transcript id %d", transcript.ID)
	if title := strings.TrimSpace(transcript.Title); title != "" {
		fmt.Fprintf(&sb, " (%q)", title)
	}
	sb.WriteString(".\n")
	fmt.Fprintf(&sb, "Run the skill `%s` for this transcript now. Read %s with the `file` tool and follow it. Do not consider other skills. Do not write vault notes: another service files this transcript.\n", skill.Name, skill.Path)
	fmt.Fprintf(&sb, "In SKILL.md, replace `{baseDir}` with %s.\n\n", filepath.Dir(skill.Path))
	sb.WriteString("User request:\n")
	fmt.Fprintf(&sb, "Scribe transcript %d", transcript.ID)
	return sb.String()
}
