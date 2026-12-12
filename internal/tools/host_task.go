package tools

import (
	"context"
	"fmt"
	"strings"
	"time"

	"ok-gobot/internal/delegation"
)

const (
	hostTaskMaxDuration   = 15 * time.Minute
	hostTaskParentReserve = 2 * time.Minute
	hostTaskReportGrace   = time.Second
)

// HostTaskTool delegates host operations to a sub-agent. It is the main agent's
// only door to execution: SOUL.md forbids the main session from running any
// shell itself, so the main agent spawns a host-ops worker that owns the exec
// tool (commands run immediately on clean runs). This mirrors browser_task,
// but for mutating host work rather than read-only browsing.
//
// Before building the worker prompt, the tool probes the host snapshot backends
// (btrfs, restic). With no usable backend the prompt warns the worker that
// changes are not revertible; with one, it names the covered roots and states
// that /etc, packages and units are not covered. The snapshot itself is taken by
// exec before the first state-changing command, and its outcome is reported in
// every exec status line (snapshot=<outcomes|FAILED|none|readonly>).
type HostTaskTool struct {
	submitter SubagentSubmitter
	chatID    int64
	// probe reports which snapshot backends are usable. Nil means the host
	// layout probe (NewRunSnapshotter().Probe).
	probe func() SnapshotCoverage
}

func NewHostTaskTool(submitter SubagentSubmitter, chatID int64) *HostTaskTool {
	return &HostTaskTool{submitter: submitter, chatID: chatID}
}

func (t *HostTaskTool) Name() string { return "host_task" }

// OwnsTimeout: the tool blocks on SubmitAndWait, which enforces the sub-agent's
// own MaxDuration, so the generic per-tool timeout must not apply.
func (t *HostTaskTool) OwnsTimeout() bool { return true }

func (t *HostTaskTool) Description() string {
	return "Spawn a host-operations worker to carry out a task on the machine: install packages, " +
		"edit configuration files, restart services, run smoke tests, and record evidence. Commands " +
		"run immediately unless the run has seen untrusted content, which requires operator confirmation. Reverting is NOT guaranteed: a workspace snapshot is attempted " +
		"only when the host has a snapshot backend, it never covers /etc, installed packages or " +
		"systemd units, and per-command backups cover only existing files named in the command. " +
		"Use this to actually perform host operations instead of writing a runbook and stopping."
}

func (t *HostTaskTool) Execute(ctx context.Context, args ...string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("task description required")
	}
	return t.run(ctx, args[0])
}

func (t *HostTaskTool) ExecuteJSON(ctx context.Context, params map[string]string) (string, error) {
	task := firstNonEmptyParam(params, "task", "input", "description")
	if task == "" {
		return "", fmt.Errorf("'task' is required")
	}
	return t.run(ctx, task)
}

func (t *HostTaskTool) run(ctx context.Context, task string) (string, error) {
	if t.submitter == nil {
		return "", fmt.Errorf("subagent submitter not configured")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := confirmUntrustedAction(ctx, t.Name(), fmt.Sprintf("delegate host task %q", task)); err != nil {
		return "", err
	}

	probe := t.probe
	if probe == nil {
		probe = NewRunSnapshotter().Probe
	}
	prompt := buildHostTaskPrompt(task, probe())

	now := time.Now()
	wait := hostTaskMaxDuration + hostTaskReportGrace
	if deadline, ok := ctx.Deadline(); ok {
		remaining := deadline.Sub(now)
		// For short turns, reserve a quarter of the remaining time.
		wait = min(wait, remaining-min(hostTaskParentReserve, remaining/4))
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if wait <= 0 {
		return "", context.DeadlineExceeded
	}

	// Let the worker return its partial results after its run deadline while
	// bounding how long the parent can wait for that report.
	workerCtx, cancel := context.WithDeadline(ctx, now.Add(wait))
	defer cancel()
	job := delegation.Job{
		MaxToolCalls: 20,
		MaxDuration:  wait - min(hostTaskReportGrace, wait/10),
		OutputFormat: delegation.OutputFormatText,
		OutputSchema: `Return a concise report: what changed, what was verified (with rc/output), the snapshot= value exec reported, and which backups exist. Do not describe restore steps for anything that was not backed up.`,
		MemoryPolicy: delegation.MemoryPolicyReadOnly,
		ToolAllowlist: []string{
			"exec",
			"obsidian",
			"grep",
			"search_file",
		},
	}.WithDefaults()

	result, err := t.submitter.SubmitAndWait(workerCtx, t.chatID, prompt, job)
	if err != nil {
		return "", fmt.Errorf("host task failed: %w", err)
	}
	return result, nil
}

func (t *HostTaskTool) GetSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"task": map[string]interface{}{
				"type": "string",
				"description": "Focused host-operations task, e.g. 'Add the ox-alpha provider to the OpenCode config: " +
					"back up the config, add the provider block, run a smoke test, and record evidence in the setup note.'",
			},
		},
		"required": []string{"task"},
	}
}

// buildHostTaskPrompt renders the worker prompt. The revert section depends on
// the probed snapshot coverage so the worker is never promised a restore point
// that does not exist.
func buildHostTaskPrompt(task string, cov SnapshotCoverage) string {
	var revert string
	if cov.Available() {
		revert = fmt.Sprintf(`REVERT SAFETY (partial): exec attempts a snapshot (%s) before your first state-changing command. It covers only these directories:
%s
It does NOT cover /etc, installed packages, systemd units or anything else outside those directories. A snapshot can capture only some listed directories. Before changing a path without a confirmed restore point, copy it yourself with cp -a. Never rm -rf a directory without a backup.`,
			strings.Join(cov.Backends, ", "), "- "+strings.Join(cov.Roots, "\n- "))
	} else {
		revert = `WARNING — NO SNAPSHOT: this host has no snapshot backend, so your changes are NOT revertible. Before editing a file, copy it with cp -a (for example cp -a file file.bak-<timestamp>). Never rm -rf a directory without first making a backup copy of it.`
	}
	return fmt.Sprintf(`You are a host-operations worker on this machine. Complete the task below and report exactly what you did with evidence.

TASK: %s

%s

HOW YOU WORK:
- Use the exec tool to run shell commands on the host. After the run sees untrusted content, each command requires operator confirmation.
- Start with task-specific paths. If targeted checks fail, report what you checked and what information is missing.
- Prefer the smallest, most reversible step. exec copies existing regular files that a command names literally; it does not copy directories or paths behind globs or variables.
- After a change, run a smoke test and verify the result yourself (rc=0 and a real check) before claiming success.
- Never send private code, credentials, or personal data to third-party services.
- If you record evidence in a note, use the obsidian tool.

RULES:
- Do NOT claim a step succeeded without live verification.
- Report failures honestly with the command output.
- Return a concise summary: what changed, what was verified (with rc/output), the snapshot= value exec reported, and which backups exist.
- In the snapshot footer, btrfs entries name each root and its restore path or FAILED. A restic ID covers the roots backed up by restic. The restic:unchanged status carries no new ID. Report failed roots or backends separately. Overall FAILED means no restore point was captured, none means no snapshotter ran, and readonly marks a read-only command that did not request a snapshot. Describe restore steps only for reported restore paths, snapshot IDs or file backups.`, task, revert)
}
