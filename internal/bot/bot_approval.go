package bot

import (
	"context"
	"fmt"
	"log"
	"time"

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

// wireExecTool attaches audit and snapshots to exec, which does not prompt for approval.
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
	// Yolo: no approval gate. Safety = estop kill switch + per-run workspace
	// snapshot (btrfs + restic) + per-command file backup + audit.
	execTool.AuditSink = execAuditSink{bot: b}
	execTool.Snapshotter = tools.NewRunSnapshotter()
}

// execAuditSink mirrors exec invocations into job_events for the active run.
// The command it receives is already redacted by ExecTool.audit, so no secret
// reaches the database. Best-effort: failures are logged, never propagated.
type execAuditSink struct{ bot *Bot }

func (s execAuditSink) RecordExec(chatID int64, command string, exitCode int, dur time.Duration, backup string) {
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
	payload := fmt.Sprintf(`{"rc":%d,"dur_ms":%d,"status":%q,"backup":%q}`, exitCode, dur.Milliseconds(), status, backup)
	if err := s.bot.store.AddJobEvent(storage.JobEvent{
		JobID:     handle.JobID,
		EventType: evidence.EventCommand,
		Message:   command,
		Payload:   payload,
	}); err != nil {
		log.Printf("[exec] warning: failed to record job event: %v", err)
	}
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
