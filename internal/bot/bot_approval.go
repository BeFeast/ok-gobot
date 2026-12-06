package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/evidence"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/tools"
)

// InitializeApprovalSystem sets up the approval workflow integration
func (b *Bot) InitializeApprovalSystem() {
	b.wireLocalCommandApproval()
	b.wireExecTool()
}

type approvalRequesterKey struct{}

// wireLocalCommandApproval modifies the LocalCommand tool to use approval system.
// It looks up the "local" tool from the base tool registry (shared by all runs).
func (b *Bot) wireLocalCommandApproval() {
	localTool, ok := b.toolRegistry.Get("local")
	if !ok {
		log.Println("Warning: LocalCommand tool not found in registry")
		return
	}

	localCmd, ok := tools.AsLocalCommand(localTool)
	if !ok {
		log.Println("Warning: local tool is not a LocalCommand")
		return
	}

	localCmd.ApprovalFunc = b.approveLocalCommand
}

// wireExecTool attaches audit and snapshots to exec.
func (b *Bot) wireExecTool() {
	execToolRaw, ok := b.toolRegistry.Get("exec")
	if !ok {
		log.Println("Warning: exec tool not found in registry")
		return
	}
	execTool, ok := tools.AsExecTool(execToolRaw)
	if !ok {
		log.Println("Warning: exec tool is not an *ExecTool")
		return
	}
	// The resolver restricts exec to authorized workers. Snapshots and file
	// backups are best-effort, not a guarantee of rollback. Snapshot outcomes
	// are reported in output and recorded in job_events when a job is attached.
	execTool.AuditSink = execAuditSink{bot: b}
	execTool.Snapshotter = tools.NewRunSnapshotter()
}

// execAuditSink mirrors exec invocations into job_events for the active run.
// The command it receives is already redacted by ExecTool.audit, so no secret
// reaches the database. Best-effort: failures are logged, never propagated.
type execAuditSink struct{ bot *Bot }

func (s execAuditSink) RecordExec(chatID int64, command string, exitCode int, dur time.Duration, backup, snapshot string) {
	if s.bot == nil || chatID == 0 {
		return
	}
	handle := s.bot.ackManager.Peek(chatID)
	if handle == nil || handle.JobID == "" {
		return
	}
	status := "ok"
	if exitCode != 0 {
		status = "nonzero"
	}
	payload := execEventPayload(exitCode, dur, status, backup, snapshot)
	if err := s.bot.store.AddJobEvent(storage.JobEvent{
		JobID:     handle.JobID,
		EventType: evidence.EventCommand,
		Message:   command,
		Payload:   payload,
	}); err != nil {
		log.Printf("[exec] warning: failed to record job event: %v", err)
	}
}

// execEventPayload builds the job_events payload for one exec command,
// including the run's snapshot outcome (id, FAILED, none or readonly).
func execEventPayload(exitCode int, dur time.Duration, status, backup, snapshot string) string {
	b, err := json.Marshal(struct {
		RC       int    `json:"rc"`
		DurMS    int64  `json:"dur_ms"`
		Status   string `json:"status"`
		Backup   string `json:"backup"`
		Snapshot string `json:"snapshot"`
	}{exitCode, dur.Milliseconds(), status, backup, snapshot})
	if err != nil {
		return "{}"
	}
	return string(b)
}

func (b *Bot) approveLocalCommand(ctx context.Context, chatID int64, command string) (bool, error) {
	if !b.approvalManager.IsDangerous(command) {
		return true, nil
	}
	if chatID == 0 {
		return false, fmt.Errorf("dangerous command rejected: no chat context for approval")
	}
	requesterID, _ := ctx.Value(approvalRequesterKey{}).(int64)
	if requesterID == 0 && b.adminID == 0 {
		return false, fmt.Errorf("dangerous command rejected: no requester or admin available for approval")
	}
	return b.approvalManager.RequestApproval(ctx, chatID, requesterID, command)
}

func (b *Bot) newUntrustedApproval(chatID int64) func(context.Context, string) (bool, error) {
	var grant atomic.Pointer[string]
	checkEstop := func() (string, error) {
		enabled, revision, err := b.store.EmergencyStopState()
		if err != nil {
			return "", fmt.Errorf("could not check estop state: %w", err)
		}
		if enabled {
			return "", fmt.Errorf("estop active")
		}
		return revision, nil
	}
	return func(ctx context.Context, action string) (bool, error) {
		if chatID == 0 || b.approvalManager == nil {
			return false, fmt.Errorf("no chat approval channel available")
		}
		requesterID, _ := ctx.Value(approvalRequesterKey{}).(int64)
		if requesterID == 0 && b.adminID == 0 {
			return false, fmt.Errorf("no requester or admin available for approval")
		}
		revision, err := checkEstop()
		if err != nil {
			return false, err
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if active := grant.Load(); active != nil && *active == revision {
			auditUntrustedAction(chatID, "run-grant-used", action)
			go b.announceUntrustedAction(chatID, approvalPreview(action, 160))
			return true, ctx.Err()
		}
		decision, err := b.approvalManager.requestToolApproval(ctx, chatID, requesterID, action)
		if err != nil || decision == approvalDenied {
			return false, err
		}
		current, err := checkEstop()
		if err != nil {
			return false, err
		}
		if current != revision {
			return false, fmt.Errorf("estop changed during confirmation; approval expired")
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if decision == approvalForRun {
			grant.Store(&revision)
		}
		return true, nil
	}
}

func (b *Bot) announceUntrustedAction(chatID int64, preview string) {
	_, err := b.api.Send(telebot.ChatID(chatID), "Allowed for this run: "+preview, &telebot.SendOptions{
		ParseMode:             telebot.ModeDefault,
		DisableWebPagePreview: true,
	})
	if err != nil {
		log.Printf("[approval] could not send run grant notice: chatID=%d", chatID)
	}
}
