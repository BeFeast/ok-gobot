// Package shellcmd bounds shell subprocesses and the pipes they inherit.
package shellcmd

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type Command struct {
	*exec.Cmd
	killOnce sync.Once
	killErr  error
	timedOut atomic.Bool
}

func New(ctx context.Context, name string, args ...string) *Command {
	cmd := &Command{Cmd: exec.CommandContext(ctx, name, args...)}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 3 * time.Second
	cmd.Cancel = func() error {
		err := cmd.KillGroup()
		if err == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			cmd.timedOut.Store(true)
		}
		return err
	}
	return cmd
}

// KillGroup also lets callers that disallow background children clean up
// after the shell exits normally, when os/exec would not call Cancel.
func (cmd *Command) KillGroup() error {
	if cmd.Process == nil {
		return os.ErrProcessDone
	}
	cmd.killOnce.Do(func() {
		cmd.killErr = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(cmd.killErr, syscall.ESRCH) {
			cmd.killErr = os.ErrProcessDone
		}
	})
	return cmd.killErr
}

// TimedOut reports whether deadline cancellation actually signaled the group.
func (cmd *Command) TimedOut() bool { return cmd.timedOut.Load() }
