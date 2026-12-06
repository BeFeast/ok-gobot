package bot

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/control"
	"ok-gobot/internal/redact"
)

// ApprovalManager handles dangerous command approvals
type ApprovalManager struct {
	bot              *telebot.Bot
	pendingApprovals map[string]*PendingApproval
	mu               sync.Mutex
	controlHub       *control.Hub // optional: emit approval events over WebSocket
}

// PendingApproval represents a command awaiting approval
type PendingApproval struct {
	ChatID      int64
	RequesterID int64
	Command     string
	ResultCh    chan approvalDecision
	CreatedAt   time.Time
	ctx         context.Context
	toolAction  bool
}

type approvalDecision uint8

const (
	approvalDenied approvalDecision = iota
	approvalOnce
	approvalForRun
)

// PendingApprovalSnapshot is a read-only view of an approval that has not yet
// been resolved. It is safe to expose to local Mission Control diagnostics.
type PendingApprovalSnapshot struct {
	ID        string
	ChatID    int64
	Command   string
	CreatedAt time.Time
}

// NewApprovalManager creates a new approval manager
func NewApprovalManager(bot *telebot.Bot) *ApprovalManager {
	return &ApprovalManager{
		bot:              bot,
		pendingApprovals: make(map[string]*PendingApproval),
	}
}

// dangerousPatterns contains patterns that require user approval
var dangerousPatterns = []string{
	// Destructive file operations
	"rm -rf", "rm -r", "rm -f",
	// Process management
	"kill ", "killall", "pkill",
	// System state
	"shutdown", "reboot", "halt", "poweroff", "init 0", "init 6",
	// Disk/partition
	"dd ", "mkfs", "fdisk", "format ", "mkfs.", "parted", "cfdisk", "sfdisk", "wipefs",
	// Credentials/permissions
	"passwd", "chmod 777", "chown",
	// Networking/firewall
	"iptables", "nftables",
	// Service management
	"systemctl stop", "systemctl disable",
	// Container management
	"docker rm", "docker rmi",
	// Database destructive ops
	"DROP TABLE", "DROP DATABASE", "DELETE FROM", "truncate ",
	// Device writes
	"> /dev/",
	// Privilege escalation
	"sudo ", "su -", "su root", "doas ",
	// Remote code execution / exfiltration
	"curl | sh", "curl |sh", "curl|sh",
	"wget | sh", "wget |sh", "wget|sh",
	"curl | bash", "curl |bash", "curl|bash",
	"wget | bash", "wget |bash", "wget|bash",
	// Shell eval / exec
	"eval ", "exec ",
	// Path-qualified dangerous binaries
	"/bin/rm ", "/usr/bin/rm ",
	"/sbin/shutdown", "/sbin/reboot", "/sbin/halt",
	"/sbin/mkfs", "/sbin/fdisk",
}

// SetControlHub wires the control-server event hub so that approval events are
// pushed to connected WebSocket clients in real time.
func (am *ApprovalManager) SetControlHub(h *control.Hub) {
	am.mu.Lock()
	am.controlHub = h
	am.mu.Unlock()
}

// Pending returns a stable read-only snapshot of unresolved approvals.
func (am *ApprovalManager) Pending() []PendingApprovalSnapshot {
	if am == nil {
		return nil
	}
	am.mu.Lock()
	defer am.mu.Unlock()

	out := make([]PendingApprovalSnapshot, 0, len(am.pendingApprovals))
	for id, pending := range am.pendingApprovals {
		if pending == nil {
			continue
		}
		out = append(out, PendingApprovalSnapshot{
			ID:        id,
			ChatID:    pending.ChatID,
			Command:   pending.Command,
			CreatedAt: pending.CreatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// IsDangerous checks if a command matches dangerous patterns
func (am *ApprovalManager) IsDangerous(command string) bool {
	lower := strings.ToLower(command)

	for _, pattern := range dangerousPatterns {
		if strings.Contains(lower, strings.ToLower(pattern)) {
			return true
		}
	}

	return false
}

const approvalTimeout = time.Minute

// approvalPreview limits the chat display, not the action recorded for audit.
func approvalPreview(action string, limit int) string {
	if utf8.RuneCountInString(action) <= limit {
		return action
	}
	remaining := limit - 1
	for index := range action {
		if remaining == 0 {
			return action[:index] + "…"
		}
		remaining--
	}
	return action
}

// RequestApproval sends the inline prompt and waits for the decision or cancellation.
func (am *ApprovalManager) RequestApproval(ctx context.Context, chatID, requesterID int64, command string) (bool, error) {
	decision, err := am.requestApproval(ctx, chatID, requesterID, command, false)
	return decision == approvalOnce, err
}

func (am *ApprovalManager) requestToolApproval(ctx context.Context, chatID, requesterID int64, action string) (approvalDecision, error) {
	auditUntrustedAction(chatID, "requested", action)
	return am.requestApproval(ctx, chatID, requesterID, action, true)
}

func auditUntrustedAction(chatID int64, event, action string) {
	log.Printf("[approval] chatID=%d event=%s action=%q", chatID, event, redact.Redact(redact.Assignments(action)))
}

func (am *ApprovalManager) hasPendingToolApproval(chatID int64) bool {
	if am == nil {
		return false
	}
	am.mu.Lock()
	defer am.mu.Unlock()
	for _, pending := range am.pendingApprovals {
		if pending.toolAction && pending.ChatID == chatID && pending.ctx.Err() == nil {
			return true
		}
	}
	return false
}

func (am *ApprovalManager) requestApproval(ctx context.Context, chatID, requesterID int64, command string, toolAction bool) (approvalDecision, error) {
	ctx, cancel := context.WithTimeout(ctx, approvalTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return approvalDenied, err
	}
	requestID := rand.Text()
	pending := &PendingApproval{
		ChatID:      chatID,
		RequesterID: requesterID,
		Command:     command,
		ResultCh:    make(chan approvalDecision, 1),
		CreatedAt:   time.Now(),
		ctx:         ctx,
		toolAction:  toolAction,
	}
	am.mu.Lock()
	am.pendingApprovals[requestID] = pending
	if am.controlHub != nil {
		am.controlHub.Emit(control.EvtApprovalRequest, control.ApprovalRequestPayload{
			ApprovalID: requestID,
			ChatID:     chatID,
			Command:    command,
		})
	}
	am.mu.Unlock()
	defer func() {
		am.mu.Lock()
		defer am.mu.Unlock()
		if am.pendingApprovals[requestID] != nil {
			am.resolveLocked(requestID, approvalDenied)
		}
	}()

	keyboard := &telebot.ReplyMarkup{}
	btnApprove := keyboard.Data("✅ Approve", approveEndpoint, requestID)
	btnDeny := keyboard.Data("❌ Deny", denyEndpoint, requestID)
	keyboard.Inline(keyboard.Row(btnApprove, btnDeny))

	msg := fmt.Sprintf("⚠️ Command Approval Required\n\n"+
		"Command: %s\n\nThis command runs on the host. Approve within %s?", command, approvalTimeout)
	if toolAction {
		btnRun := keyboard.Data("Approve for this run", approveRunEndpoint, requestID)
		keyboard.Inline(keyboard.Row(btnApprove, btnDeny), keyboard.Row(btnRun))
		msg = fmt.Sprintf("⚠️ Tool Approval Required\n\n"+
			"Action: %s\n\nThis run has seen untrusted content. Approve once, or allow further host actions in this run and its workers, within %s.", approvalPreview(command, 600), approvalTimeout)
	}
	sent := make(chan error, 1)
	go func() {
		_, err := am.bot.Send(telebot.ChatID(chatID), msg, &telebot.SendOptions{
			ParseMode:             telebot.ModeDefault,
			ReplyMarkup:           keyboard,
			DisableWebPagePreview: true,
		})
		sent <- err
	}()
	select {
	case err := <-sent:
		if err != nil {
			if toolAction {
				return approvalDenied, fmt.Errorf("could not send approval prompt")
			}
			return approvalDenied, fmt.Errorf("send approval prompt: %w", err)
		}
	case <-ctx.Done():
		return approvalDenied, fmt.Errorf("approval wait ended: %w", ctx.Err())
	}

	select {
	case approved := <-pending.ResultCh:
		return approved, nil
	case <-ctx.Done():
		return approvalDenied, fmt.Errorf("approval wait ended: %w", ctx.Err())
	}
}

var (
	errApprovalExpired   = errors.New("approval request not found or expired")
	errApprovalForbidden = errors.New("only the requester or bot admin can answer this approval")
)

func (am *ApprovalManager) resolveTelegram(id string, decision approvalDecision, chatID, senderID, adminID int64) error {
	am.mu.Lock()
	defer am.mu.Unlock()
	pending := am.pendingApprovals[id]
	if pending == nil || pending.ctx.Err() != nil || pending.ChatID != chatID || (decision == approvalForRun && !pending.toolAction) {
		return errApprovalExpired
	}
	if senderID == 0 || (senderID != pending.RequesterID && senderID != adminID) {
		return errApprovalForbidden
	}
	am.resolveLocked(id, decision)
	return nil
}

// Resolve handles decisions from the authenticated control server.
func (am *ApprovalManager) Resolve(id string, approved bool) error {
	am.mu.Lock()
	defer am.mu.Unlock()
	if pending := am.pendingApprovals[id]; pending == nil || pending.ctx.Err() != nil {
		return errApprovalExpired
	}
	decision := approvalDenied
	if approved {
		decision = approvalOnce
	}
	am.resolveLocked(id, decision)
	return nil
}

func (am *ApprovalManager) resolveLocked(id string, decision approvalDecision) {
	pending := am.pendingApprovals[id]
	delete(am.pendingApprovals, id)
	pending.ResultCh <- decision
	log.Printf("[approval] resolved: chatID=%d approved=%t for_run=%t", pending.ChatID, decision != approvalDenied, decision == approvalForRun)

	if am.controlHub != nil {
		am.controlHub.Emit(control.EvtApprovalResolved, control.ApprovalResolvedPayload{
			ApprovalID: id,
			Approved:   decision != approvalDenied,
		})
	}
}

// CancelAllPending denies every unresolved approval at once. It is invoked
// when the emergency stop engages so no host operation can slip through a
// window that was opened before the stop.
func (am *ApprovalManager) CancelAllPending(reason string) int {
	if am == nil {
		return 0
	}
	am.mu.Lock()
	defer am.mu.Unlock()

	n := 0
	for id := range am.pendingApprovals {
		am.resolveLocked(id, approvalDenied)
		n++
	}
	if n > 0 {
		log.Printf("[approval] cancelled %d pending requests: %s", n, reason)
	}
	return n
}
