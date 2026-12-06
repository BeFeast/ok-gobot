package tools

import (
	"context"
	"fmt"

	"ok-gobot/internal/untrusted"
)

type untrustedApprovalKey struct{}
type untrustedApprovalDisabledKey struct{}

// WithUntrustedApprovalMode sets whether this run restores legacy approvals.
func WithUntrustedApprovalMode(ctx context.Context, disabled bool) context.Context {
	return context.WithValue(ctx, untrustedApprovalDisabledKey{}, disabled)
}

func needsUntrustedApproval(ctx context.Context) bool {
	return untrusted.Seen(ctx) && ctx.Value(untrustedApprovalDisabledKey{}) != true
}

// WithUntrustedApproval binds operator confirmation to a foreground run's
// lifetime, even when an invocation also has a background execution context.
func WithUntrustedApproval(ctx context.Context, request func(context.Context, string) (bool, error)) context.Context {
	return context.WithValue(ctx, untrustedApprovalKey{}, func(action string) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		approved, err := request(ctx, action)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return approved, err
	})
}

// KeepUntrustedApprovalForeground prevents the tool handoff timer from
// expiring while a tainted run is waiting for the operator's decision.
func KeepUntrustedApprovalForeground(ctx context.Context, toolName string) bool {
	if !needsUntrustedApproval(ctx) {
		return false
	}
	switch toolName {
	case "host_task", "local", "exec", "cron", "ssh":
		return true
	default:
		return false
	}
}

func confirmUntrustedAction(ctx context.Context, toolName, detail string) error {
	if !needsUntrustedApproval(ctx) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	family, _ := DangerousToolFamily(toolName)
	denial := &ToolDenial{ToolName: toolName, Family: family}
	request, _ := ctx.Value(untrustedApprovalKey{}).(func(string) (bool, error))
	if request == nil {
		denial.Reason = "operator confirmation unavailable after untrusted content"
		return denial
	}
	approved, err := request(fmt.Sprintf("%s: %s", toolName, detail))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		denial.Reason = "operator confirmation failed after untrusted content: " + err.Error()
		return denial
	}
	if !approved {
		denial.Reason = "operator denied confirmation after untrusted content"
		return denial
	}
	return nil
}
