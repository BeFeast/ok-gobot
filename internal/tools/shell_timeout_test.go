//go:build unix

package tools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestShellToolsStopCompoundCommands(t *testing.T) {
	for name, command := range map[string]string{
		"compound": "sleep 30; true",
		"pipeline": "sleep 30 | cat",
		"child":    "sleep 30 & echo $! > child.pid; wait",
	} {
		t.Run(name, func(t *testing.T) {
			for _, local := range []bool{false, true} {
				name := "exec"
				if local {
					name = "local"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					tool := newTestExecTool(t)
					start := time.Now()
					if local {
						ctx, cancel := context.WithTimeout(t.Context(), time.Second)
						defer cancel()
						if _, err := approvedLocalCommand(tool.WorkDir).Execute(ctx, command); err == nil || ctx.Err() == nil {
							t.Fatalf("local did not time out: err=%v ctx=%v", err, ctx.Err())
						}
					} else {
						out, err := tool.ExecuteJSON(t.Context(), map[string]string{"command": command, "timeout": "2"})
						if err != nil || !strings.Contains(out, "timed out after 2s (killed)") {
							t.Fatalf("exec did not report the timeout kill: %q, %v", out, err)
						}
					}
					if elapsed := time.Since(start); elapsed >= 4*time.Second {
						t.Fatalf("shell command did not stop promptly: %s", elapsed)
					}
					if strings.Contains(command, "child.pid") {
						waitForDeadShellChild(t, shellChildPID(t, tool.WorkDir))
					}
				})
			}
		})
	}
}

func TestExecReportsParentDeadline(t *testing.T) {
	t.Parallel()
	tool := newTestExecTool(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	out, err := tool.ExecuteJSON(ctx, map[string]string{"command": "echo started; sleep 30", "timeout": "30"})
	if err != nil || !strings.Contains(out, "parent deadline exceeded (command killed)\nstarted\n") || strings.Contains(out, "timed out after 30s") {
		t.Fatalf("exec did not report the parent deadline and partial output: %q, %v", out, err)
	}
}

func TestShellToolsPreserveOutputOnNormalExitWithBackgroundChild(t *testing.T) {
	for _, name := range []string{"exec", "local"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tool := newTestExecTool(t)
			const command = "echo start; sleep 30 & echo $! > child.pid"
			var out string
			var err error
			start := time.Now()
			if name == "exec" {
				out, err = tool.ExecuteJSON(t.Context(), map[string]string{"command": command, "timeout": "2"})
				if !strings.Contains(out, "exit=0") {
					t.Errorf("exec exit status was lost: %q", out)
				}
			} else {
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				out, err = approvedLocalCommand(tool.WorkDir).Execute(ctx, command)
			}
			pid := shellChildPID(t, tool.WorkDir)
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			if err != nil || !strings.Contains(out, "start\n") || !strings.Contains(out, "background process detached") || strings.Contains(out, "killed") {
				t.Fatalf("unexpected detached result: %q, %v", out, err)
			}
			if elapsed := time.Since(start); elapsed >= 5*time.Second {
				t.Fatalf("output pipes held too long: %s", elapsed)
			}
			if !shellChildAlive(t, pid) {
				t.Fatal("normal shell exit killed its intentionally detached child")
			}
		})
	}
}

func TestFrontendVerifyStopsDevServerProcessGroup(t *testing.T) {
	for _, name := range []string{"stopDevServer", "Stop"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			tool := NewFrontendVerifyTool(dir, "", "", nil)
			t.Cleanup(tool.Stop)
			command := "sleep 30 & echo $! > child.pid; wait"
			if err := tool.ensureDevServer(t.Context(), command, dir); err != nil {
				t.Fatal(err)
			}
			pid := shellChildPID(t, dir)
			if name == "Stop" {
				tool.Stop()
			} else {
				tool.stopDevServer(dir)
			}
			waitForDeadShellChild(t, pid)
		})
	}
}

func approvedLocalCommand(dir string) *LocalCommand {
	return &LocalCommand{WorkDir: dir, ApprovalFunc: func(context.Context, int64, string) (bool, error) { return true, nil }}
}

func shellChildPID(t *testing.T, dir string) int {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		data, err := os.ReadFile(filepath.Join(dir, "child.pid"))
		if pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && parseErr == nil && pid > 0 {
			return pid
		}
	}
	t.Fatal("shell did not record child PID")
	return 0
}

func waitForDeadShellChild(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if !shellChildAlive(t, pid) {
			return
		}
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("child %d survived shell cancellation", pid)
}

func shellChildAlive(t *testing.T, pid int) bool {
	t.Helper()
	output, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("inspect child %d: %v", pid, err)
		}
	}
	state := strings.TrimSpace(string(output))
	return state != "" && !strings.HasPrefix(state, "Z")
}
