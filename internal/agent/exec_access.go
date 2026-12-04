package agent

import (
	"context"

	"ok-gobot/internal/tools"
)

// Host-command tools run commands on the machine the bot lives on. A run gets
// them only when its RunRequest.ExecAllowed is true: the transport sets that
// for the operator alone (admin_id, in a private chat). Every other sender,
// group turns and jobs created outside the operator's private chat run without
// them, and their cron tool refuses jobs of type exec.
var hostCommandTools = map[string]struct{}{
	"local":           {},
	"exec":            {},
	"ssh":             {},
	"host_task":       {},
	"frontend_verify": {}, // runs its check command through sh -c
}

// IsHostCommandTool reports whether the named tool runs commands on the host.
func IsHostCommandTool(name string) bool {
	_, ok := hostCommandTools[name]
	return ok
}

type execAllowedKey struct{}

// WithExecAllowed returns a context that carries the run's host-command
// permission. The hub puts it on every run context, so a worker started from
// inside a run (host_task, browser_task, deep_think) inherits the permission
// of the run that started it, never more.
func WithExecAllowed(ctx context.Context, allowed bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, execAllowedKey{}, allowed)
}

// ExecAllowedFromContext reports the host-command permission carried by ctx.
// A context without one denies.
func ExecAllowedFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	allowed, _ := ctx.Value(execAllowedKey{}).(bool)
	return allowed
}

// applyExecAccess drops the host-command tools when the run may not use them
// and sets whether the cron tool accepts jobs of type exec.
func applyExecAccess(base *tools.Registry, execAllowed, cronExec bool) *tools.Registry {
	out := base.Child()
	for _, tool := range base.List() {
		name := tool.Name()
		if !execAllowed && IsHostCommandTool(name) {
			continue
		}
		if ct, ok := tools.AsCronTool(tool); ok {
			// Register re-applies the registry's estop guard to the copy.
			tool = ct.WithExecJobs(cronExec)
		}
		out.Register(tool)
	}
	return out
}
