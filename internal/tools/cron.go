package tools

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"ok-gobot/internal/storage"
)

// CronScheduler interface for the scheduler
type CronScheduler interface {
	AddJob(expression, task string, chatID int64) (int64, error)
	AddExecJob(expression, task string, chatID int64, timeoutSeconds int) (int64, error)
	RemoveJob(jobID int64) error
	ToggleJob(jobID int64, enabled bool) error
	ListJobs() ([]storage.CronJob, error)
	// ListAllJobs returns every stored job, paused ones included.
	ListAllJobs() ([]storage.CronJob, error)
	GetNextRun(jobID int64) (time.Time, error)
	// GetCronRuns returns a job's delivery receipts, newest first.
	GetCronRuns(jobID int64, limit int) ([]storage.CronRun, error)
	// GetLatestCronRunsByJob returns the newest receipt of each job that has one.
	GetLatestCronRunsByJob() (map[int64]storage.CronRun, error)
}

// CronTool manages scheduled tasks
type CronTool struct {
	scheduler CronScheduler
	chatID    int64 // Current chat context
	// execJobs allows jobs of type exec, which run a shell command on every
	// tick. Off by default: the run resolver turns it on only for the
	// operator's runs whose profile keeps the shell capability.
	execJobs bool
}

// NewCronTool creates a new cron tool. It refuses jobs of type exec until
// WithExecJobs(true) is applied.
func NewCronTool(scheduler CronScheduler, chatID int64) *CronTool {
	return &CronTool{
		scheduler: scheduler,
		chatID:    chatID,
	}
}

// WithExecJobs returns a copy of the tool that accepts (true) or refuses
// (false) jobs of type exec.
func (c *CronTool) WithExecJobs(allowed bool) *CronTool {
	cp := *c
	cp.execJobs = allowed
	return &cp
}

// ErrCronExecNotAllowed is returned for `cron add --type exec` in a run that
// may not run host commands.
var ErrCronExecNotAllowed = fmt.Errorf("cron jobs of type exec run shell commands and are available only to the bot operator in a private chat with a shell-enabled profile; schedule an llm job instead")

// AsCronTool unwraps registry decorators until a CronTool is found.
func AsCronTool(tool Tool) (*CronTool, bool) {
	unwrapped := tool
	for {
		wrapped, ok := unwrapped.(interface{ Unwrap() Tool })
		if !ok {
			break
		}
		unwrapped = wrapped.Unwrap()
	}
	ct, ok := unwrapped.(*CronTool)
	return ct, ok
}

func (c *CronTool) Name() string {
	return "cron"
}

func (c *CronTool) Description() string {
	return "Manage scheduled tasks (add, list, remove, toggle)"
}

// GetSchema returns the JSON Schema for cron tool parameters
func (c *CronTool) GetSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"command": map[string]interface{}{
				"type":        "string",
				"description": "Cron command: add, list, remove, toggle",
				"enum":        []string{"add", "list", "remove", "toggle"},
			},
			"expression": map[string]interface{}{
				"type":        "string",
				"description": "Cron expression (for add command), e.g. '0 9 * * *'",
			},
			"task": map[string]interface{}{
				"type":        "string",
				"description": "Task description (for add command)",
			},
			"id": map[string]interface{}{
				"type":        "string",
				"description": "Job ID (for remove/toggle commands)",
			},
			"state": map[string]interface{}{
				"type":        "string",
				"description": "For toggle: 'off' pauses the job, 'on' resumes it. Omit to flip the current state",
				"enum":        []string{"on", "off"},
			},
			"type": map[string]interface{}{
				"type":        "string",
				"description": "Job type: 'llm' (AI agent processes task) or 'exec' (direct shell execution). Default: llm",
				"enum":        []string{"llm", "exec"},
			},
			"timeout": map[string]interface{}{
				"type":        "string",
				"description": "Timeout in seconds for exec jobs (default: 900)",
			},
		},
		"required": []string{"command"},
	}
}

func (c *CronTool) Execute(ctx context.Context, args ...string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("usage: cron <add|list|remove|toggle> [args...]")
	}

	command := args[0]
	cmdArgs := args[1:]

	switch command {
	case "add":
		return c.addJob(ctx, cmdArgs)
	case "list":
		return c.listJobs()
	case "remove", "delete":
		return c.removeJob(cmdArgs)
	case "toggle":
		return c.toggleJob(ctx, cmdArgs)
	case "help":
		return c.help(), nil
	default:
		return "", fmt.Errorf("unknown command: %s\n\n%s", command, c.help())
	}
}

func (c *CronTool) addJob(ctx context.Context, args []string) (string, error) {
	if len(args) < 2 {
		return "", fmt.Errorf("usage: cron add <expression> <task> [--type exec] [--timeout 900]\n\nExamples:\n" +
			"  cron add \"0 9 * * *\" \"Good morning reminder\"\n" +
			"  cron add \"0 0 * * 1\" \"Weekly summary\"\n" +
			"  cron add \"30 3 * * *\" \"ssh ops@example.invalid /usr/local/bin/update-service\" --type exec --timeout 900")
	}

	// Parse flags from args
	jobType := "llm"
	timeoutSec := 0
	var cleanArgs []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--type" && i+1 < len(args) {
			jobType = args[i+1]
			i++
		} else if args[i] == "--timeout" && i+1 < len(args) {
			if v, err := strconv.Atoi(args[i+1]); err == nil {
				timeoutSec = v
			}
			i++
		} else {
			cleanArgs = append(cleanArgs, args[i])
		}
	}

	if len(cleanArgs) < 2 {
		return "", fmt.Errorf("expression and task are required")
	}

	expression := cleanArgs[0]
	task := strings.Join(cleanArgs[1:], " ")

	// Add seconds field if not present (5 fields -> 6 fields)
	fields := strings.Fields(expression)
	if len(fields) == 5 {
		expression = "0 " + expression
	}

	if jobType == "exec" && !c.execJobs {
		return "", ErrCronExecNotAllowed
	}

	if c.scheduler == nil {
		return "", fmt.Errorf("scheduler not configured")
	}

	var jobID int64
	var err error
	if jobType == "exec" {
		if timeoutSec == 0 {
			timeoutSec = 900
		}
		if err := confirmUntrustedAction(ctx, c.Name(), fmt.Sprintf("schedule recurring shell command %q (schedule %q, timeout %ds)", task, expression, timeoutSec)); err != nil {
			return "", err
		}
		jobID, err = c.scheduler.AddExecJob(expression, task, c.chatID, timeoutSec)
	} else {
		jobID, err = c.scheduler.AddJob(expression, task, c.chatID)
	}
	if err != nil {
		return "", fmt.Errorf("failed to add job: %w", err)
	}

	nextRun, err := c.scheduler.GetNextRun(jobID)
	nextRunStr := "not scheduled"
	if err == nil && !nextRun.IsZero() {
		nextRunStr = nextRun.Format("2006-01-02 15:04:05")
	}
	typeLabel := "AI"
	if jobType == "exec" {
		typeLabel = "exec"
	}
	return fmt.Sprintf("Job #%d created (%s)\nTask: %s\nSchedule: %s\nNext run: %s",
		jobID, typeLabel, task, expression, nextRunStr), nil
}

func (c *CronTool) listJobs() (string, error) {
	if c.scheduler == nil {
		return "", fmt.Errorf("scheduler not configured")
	}

	jobs, err := c.scheduler.ListAllJobs()
	if err != nil {
		return "", fmt.Errorf("failed to list jobs: %w", err)
	}

	// Filter to only show jobs belonging to the current chat
	var filtered []storage.CronJob
	for _, job := range jobs {
		if c.chatID == 0 || job.ChatID == c.chatID {
			filtered = append(filtered, job)
		}
	}

	if len(filtered) == 0 {
		return "📅 No scheduled jobs", nil
	}

	var sb strings.Builder
	sb.WriteString("📅 Scheduled Jobs:\n\n")

	for _, job := range filtered {
		status := "✅"
		nextRun := "not scheduled"
		if !job.Enabled {
			status = "⏸️"
			nextRun = "paused"
		} else if t, err := c.scheduler.GetNextRun(job.ID); err == nil && !t.IsZero() {
			nextRun = t.Format("2006-01-02 15:04")
		} else {
			status = "⏸️"
		}

		typeTag := ""
		if job.Type == "exec" {
			typeTag = " [exec]"
		}
		sb.WriteString(fmt.Sprintf("%s #%d%s: %s\n", status, job.ID, typeTag, job.Task))
		sb.WriteString(fmt.Sprintf("   Schedule: %s\n", job.Expression))
		sb.WriteString(fmt.Sprintf("   Next: %s\n\n", nextRun))
	}

	return sb.String(), nil
}

func (c *CronTool) removeJob(args []string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("usage: cron remove <job_id>")
	}

	jobID, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil {
		return "", fmt.Errorf("invalid job ID: %s", args[0])
	}

	if c.scheduler == nil {
		return "", fmt.Errorf("scheduler not configured")
	}

	if _, err := c.ownedJob(jobID); err != nil {
		return "", err
	}

	if err := c.scheduler.RemoveJob(jobID); err != nil {
		return "", fmt.Errorf("failed to remove job: %w", err)
	}

	return fmt.Sprintf("✅ Job #%d removed", jobID), nil
}

func (c *CronTool) toggleJob(ctx context.Context, args []string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("usage: cron toggle <job_id> [on|off]")
	}

	jobID, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil {
		return "", fmt.Errorf("invalid job ID: %s", args[0])
	}

	// nil = no state given: flip the current value.
	var want *bool
	if len(args) > 1 {
		v, err := parseToggleState(args[1])
		if err != nil {
			return "", err
		}
		want = &v
	}

	if c.scheduler == nil {
		return "", fmt.Errorf("scheduler not configured")
	}

	job, err := c.ownedJob(jobID)
	if err != nil {
		return "", err
	}

	enabled := !job.Enabled
	if want != nil {
		enabled = *want
	}
	if enabled && job.Type == "exec" {
		if err := confirmUntrustedAction(ctx, c.Name(), fmt.Sprintf("enable shell job #%d: %q (schedule %q)", jobID, job.Task, job.Expression)); err != nil {
			return "", err
		}
	}

	if err := c.scheduler.ToggleJob(jobID, enabled); err != nil {
		return "", fmt.Errorf("failed to toggle job: %w", err)
	}

	status := "enabled"
	if !enabled {
		status = "paused"
	}

	return fmt.Sprintf("✅ Job #%d %s", jobID, status), nil
}

// parseToggleState reads an on/off argument. Anything else is an error, so a
// typo never silently enables a job.
func parseToggleState(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "false", "0", "disable", "disabled", "pause", "paused":
		return false, nil
	case "on", "true", "1", "enable", "enabled", "resume":
		return true, nil
	}
	return false, fmt.Errorf("invalid toggle state %q: use on or off", v)
}

// ownedJob looks the job up among all stored jobs, paused ones included, and
// checks that it belongs to the current chat. A tool without a chat binding
// (chatID 0, admin/TUI) may manage any job.
func (c *CronTool) ownedJob(jobID int64) (storage.CronJob, error) {
	jobs, err := c.scheduler.ListAllJobs()
	if err != nil {
		return storage.CronJob{}, fmt.Errorf("failed to list jobs: %w", err)
	}
	for _, job := range jobs {
		if job.ID != jobID {
			continue
		}
		if c.chatID != 0 && job.ChatID != c.chatID {
			return storage.CronJob{}, fmt.Errorf("job #%d does not belong to this chat", jobID)
		}
		return job, nil
	}
	return storage.CronJob{}, fmt.Errorf("job #%d not found", jobID)
}

func (c *CronTool) help() string {
	return `📅 Cron Tool - Manage scheduled tasks

Commands:
  cron add <expression> <task>  - Create a new scheduled task
  cron list                     - List all scheduled tasks
  cron remove <job_id>          - Remove a task
  cron toggle <job_id> [on|off] - Resume/pause a task (no state: flip it)

Cron Expression Format (5 fields):
  minute hour day-of-month month day-of-week

Examples:
  "0 9 * * *"     - Every day at 9:00 AM
  "0 9 * * 1"     - Every Monday at 9:00 AM
  "*/30 * * * *"  - Every 30 minutes
  "0 0 1 * *"     - First day of every month
  "0 18 * * 1-5"  - Weekdays at 6:00 PM`
}

// ExecuteJSON maps the schema's named params onto the positional subcommand
// grammar (tool-schema disease, fixed fleet-wide 2026-08-21).
func (c *CronTool) ExecuteJSON(ctx context.Context, params map[string]string) (string, error) {
	command, state := cronJSONCommandAndState(params)
	if command == "" {
		return "", fmt.Errorf("cron: 'command' is required (add|list|remove|toggle)")
	}
	args := []string{command}
	switch command {
	case "add":
		expr := firstNonEmpty(params["expression"], params["cron"], params["schedule"])
		task := firstNonEmpty(params["task"], params["text"], params["prompt"])
		if expr == "" || task == "" {
			return "", fmt.Errorf("cron add: 'expression' and 'task' are required")
		}
		args = append(args, expr, task)
		if t := params["type"]; t != "" {
			args = append(args, "--type", t)
		}
		if to := params["timeout"]; to != "" {
			args = append(args, "--timeout", to)
		}
	case "remove", "delete", "toggle":
		id := firstNonEmpty(params["id"], params["job_id"])
		if id == "" {
			return "", fmt.Errorf("cron %s: 'id' is required", command)
		}
		args = append(args, id)
		if command == "toggle" && state != "" {
			args = append(args, state)
		}
	}
	return c.Execute(ctx, args...)
}

func cronJSONCommandAndState(params map[string]string) (command, state string) {
	return firstNonEmpty(params["command"], params["operation"], params["action"]),
		firstNonEmpty(params["state"], params["enabled"])
}
