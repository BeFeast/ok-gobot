package bot

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/redact"
	"ok-gobot/internal/storage"
)

const (
	cronsHistoryLimit   = 5
	cronsTaskRunes      = 80
	cronsDetailRunes    = 200
	cronsMessageMaxSize = 4000 // UTF-16 units; Telegram's limit is 4096
	cronsTimeLayout     = "2006-01-02 15:04 MST"
	cronsUsage          = "Usage: /crons — list scheduled jobs\n/crons <id> — recent runs of one job"
)

// handleCronsCommand handles /crons, /crons <id> and /crons history <id>.
// Replies are plain text: tasks and errors are arbitrary and would break markup.
func (b *Bot) handleCronsCommand(c telebot.Context) error {
	if b.scheduler == nil {
		return c.Send("❌ Scheduler is not configured.")
	}
	args := strings.Fields(c.Message().Payload)
	if len(args) == 0 {
		return b.sendCronList(c)
	}
	if strings.EqualFold(args[0], "history") {
		args = args[1:]
	}
	if len(args) != 1 {
		return c.Send(cronsUsage)
	}
	jobID, err := strconv.ParseInt(strings.TrimPrefix(args[0], "#"), 10, 64)
	if err != nil || jobID <= 0 {
		return c.Send(cronsUsage)
	}
	return b.sendCronHistory(c, jobID)
}

func (b *Bot) sendCronList(c telebot.Context) error {
	jobs, err := b.chatCronJobs(c.Chat().ID)
	if err != nil {
		log.Printf("[crons] list jobs: %v", err)
		return c.Send("❌ Failed to list scheduled jobs.")
	}
	if len(jobs) == 0 {
		return c.Send("📅 No scheduled jobs in this chat.")
	}
	latest, receiptsErr := b.scheduler.GetLatestCronRunsByJob()
	if receiptsErr != nil {
		log.Printf("[crons] latest receipts: %v", receiptsErr)
	}

	blocks := []string{fmt.Sprintf("📅 Scheduled jobs: %d", len(jobs))}
	for _, job := range jobs {
		lastRun := "last run: never"
		if receiptsErr != nil {
			lastRun = "last run: unknown (receipts unavailable)"
		} else if run, ok := latest[job.ID]; ok {
			lastRun = "last run: " + formatCronRun(run)
		}
		blocks = append(blocks, b.formatCronJob(job)+"\n"+lastRun)
	}
	blocks = append(blocks, "Recent runs of one job: /crons <id>")
	return sendCronBlocks(c, blocks)
}

func (b *Bot) sendCronHistory(c telebot.Context, jobID int64) error {
	jobs, err := b.chatCronJobs(c.Chat().ID)
	if err != nil {
		log.Printf("[crons] list jobs: %v", err)
		return c.Send("❌ Failed to list scheduled jobs.")
	}
	for _, job := range jobs {
		if job.ID != jobID {
			continue
		}
		runs, err := b.scheduler.GetCronRuns(jobID, cronsHistoryLimit)
		if err != nil {
			log.Printf("[crons] receipts of job %d: %v", jobID, err)
			return c.Send("❌ Failed to load delivery receipts.")
		}
		blocks := []string{b.formatCronJob(job)}
		if len(runs) == 0 {
			blocks = append(blocks, "No runs recorded yet.")
		} else {
			blocks = append(blocks, fmt.Sprintf("Last %d run(s), newest first:", len(runs)))
		}
		for _, run := range runs {
			block := cronRunIcon(run) + " " + formatCronRun(run)
			if d := run.FinishedAt.Sub(run.StartedAt); d > 0 {
				block += fmt.Sprintf(", took %s", d.Round(time.Millisecond))
			}
			if run.Error != "" {
				block += "\n   " + oneLinePreview(run.Error, cronsDetailRunes)
			} else if run.Summary != "" {
				block += "\n   " + oneLinePreview(run.Summary, cronsDetailRunes)
			}
			blocks = append(blocks, block)
		}
		return sendCronBlocks(c, blocks)
	}
	// The same answer for a missing job and for another chat's job.
	return c.Send(fmt.Sprintf("Job #%d not found in this chat.", jobID))
}

// chatCronJobs returns the jobs visible in a chat: its own ones, plus, in the
// operator's private chat, the console jobs stored with chat 0.
func (b *Bot) chatCronJobs(chatID int64) ([]storage.CronJob, error) {
	all, err := b.scheduler.ListAllJobs()
	if err != nil {
		return nil, err
	}
	var jobs []storage.CronJob
	for _, job := range all {
		if job.ChatID == chatID || (job.ChatID == 0 && b.OperatorChat(chatID)) {
			jobs = append(jobs, job)
		}
	}
	return jobs, nil
}

// formatCronJob describes one job. The next run comes from the live scheduler
// entry, not the stored row, so a job that is enabled but not armed shows up.
func (b *Bot) formatCronJob(job storage.CronJob) string {
	state, next := "⏸️ disabled", "—"
	if job.Enabled {
		state = "✅ enabled"
		if t, err := b.scheduler.GetNextRun(job.ID); err == nil && !t.IsZero() {
			next = t.Local().Format(cronsTimeLayout)
		} else {
			state, next = "⚠️ enabled", "not scheduled"
		}
	}
	kind := ""
	if job.Type == "exec" {
		kind = " [exec]"
	}
	task := redact.Redact(redact.Assignments(job.Task))
	return fmt.Sprintf("#%d %s%s\n%s\nschedule: %s\nnext run: %s",
		job.ID, state, kind, oneLinePreview(task, cronsTaskRunes), job.Expression, next)
}

func formatCronRun(run storage.CronRun) string {
	delivered := "no"
	if run.Delivered {
		delivered = "yes"
	}
	return fmt.Sprintf("%s at %s, delivered: %s", run.Status, run.StartedAt.Local().Format(cronsTimeLayout), delivered)
}

func cronRunIcon(run storage.CronRun) string {
	switch {
	case run.Status == storage.CronRunSkipped:
		return "⏭️"
	case run.Status == storage.CronRunTimeout:
		return "⏰"
	case run.Status != storage.CronRunOK:
		return "❌"
	case !run.Delivered:
		return "⚠️"
	}
	return "✅"
}

// oneLinePreview collapses whitespace and cuts text to at most limit runes.
func oneLinePreview(text string, limit int) string {
	runes := []rune(strings.Join(strings.Fields(text), " "))
	if len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}
	return string(runes)
}

// sendCronBlocks sends blocks separated by blank lines, starting a new message
// when the next block would not fit, so no job is dropped from a long list.
func sendCronBlocks(c telebot.Context, blocks []string) error {
	message := ""
	for _, block := range blocks {
		joined := block
		if message != "" {
			joined = message + "\n\n" + block
		}
		if message != "" && len(utf16.Encode([]rune(joined))) > cronsMessageMaxSize {
			if err := c.Send(message); err != nil {
				return err
			}
			joined = block
		}
		message = joined
	}
	return c.Send(message)
}
