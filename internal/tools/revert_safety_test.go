package tools

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"ok-gobot/internal/delegation"
)

// freshHome points HOME at an empty directory, so no snapshot backend exists.
func freshHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return home
}

func TestRunSnapshotterAllBackendsFailReturnsError(t *testing.T) {
	freshHome(t)
	snap := NewRunSnapshotter()
	id, err := snap.Snapshot(context.Background(), "test")
	if err == nil {
		t.Fatalf("Snapshot on a fresh HOME returned id %q and nil error, want an error", id)
	}
}

func TestExecReportsPartialBtrfsSnapshot(t *testing.T) {
	dir := t.TempDir()
	btrfs := filepath.Join(dir, "btrfs")
	script := "#!/bin/sh\ncase \"$4\" in */failed) exit 1;; esac\nmkdir \"$5\"\n"
	if err := os.WriteFile(btrfs, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(btrfs, 0o700); err != nil {
		t.Fatal(err)
	}
	roots := []string{filepath.Join(dir, "first"), filepath.Join(dir, "failed"), filepath.Join(dir, "last")}
	tool := newTestExecTool(t)
	tool.Snapshotter = &RunSnapshotter{Btrfs: &BtrfsSnapshotter{
		Binary: btrfs, Subvolumes: roots, SnapshotsDir: dir,
	}}
	bound := tool.BindChat(nil, 1).(*ExecTool)
	out, err := bound.Execute(context.Background(), "true")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "snapshot=FAILED") || !strings.Contains(out, "btrfs:"+strconv.Quote(roots[1])+"=FAILED") {
		t.Fatalf("partial snapshot status missing failed root: %q", out)
	}
	for _, path := range []string{roots[0], roots[2]} {
		matches, err := filepath.Glob(filepath.Join(dir, filepath.Base(path)+"-*"))
		if err != nil || len(matches) != 1 {
			t.Fatalf("restore paths for %q = %v, %v", path, matches, err)
		}
		want := "btrfs:" + strconv.Quote(path) + "=" + strconv.Quote(matches[0])
		if !strings.Contains(out, want) {
			t.Errorf("partial snapshot status missing %q: %q", want, out)
		}
	}
}

func TestRunSnapshotterNoBackendsReturnsError(t *testing.T) {
	if _, err := (&RunSnapshotter{}).Snapshot(context.Background(), "test"); err == nil {
		t.Fatal("Snapshot with no backends returned nil error")
	}
}

func TestRunSnapshotterProbeFreshHomeUnavailable(t *testing.T) {
	freshHome(t)
	if cov := NewRunSnapshotter().Probe(); cov.Available() {
		t.Fatalf("probe on a fresh HOME reported backends %v", cov.Backends)
	}
}

// On a fresh HOME the first and every later mutating command report
// snapshot=FAILED in the output and in the audit record.
func TestExecReportsSnapshotFailureOnEveryMutatingCommand(t *testing.T) {
	freshHome(t)
	base := newTestExecTool(t)
	base.Snapshotter = NewRunSnapshotter()
	sink := &captureAuditSink{}
	base.AuditSink = sink
	tool := base.BindChat(nil, 5).(*ExecTool)

	for i, cmd := range []string{"touch first.txt", "touch second.txt"} {
		out, err := tool.ExecuteJSON(context.Background(), map[string]string{"command": cmd})
		if err != nil {
			t.Fatalf("command %d errored: %v", i, err)
		}
		if !strings.Contains(out, "snapshot=FAILED") {
			t.Errorf("command %d output lacks snapshot=FAILED: %q", i, out)
		}
	}
	if len(sink.snapshots) != 2 || sink.snapshots[0] != "FAILED" || sink.snapshots[1] != "FAILED" {
		t.Errorf("audit snapshots = %v, want [FAILED FAILED]", sink.snapshots)
	}
}

type countingSnapshotter struct {
	mu    sync.Mutex
	calls int
	id    string
}

func (c *countingSnapshotter) Snapshot(context.Context, string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return c.id, nil
}

// The snapshot is taken once per run; its id is reported on every later
// mutating command, and read-only commands report snapshot=readonly.
func TestExecReportsStoredSnapshotIDAfterFirstCommand(t *testing.T) {
	base := newTestExecTool(t)
	snap := &countingSnapshotter{id: "btrfs:20260101T000000.000"}
	base.Snapshotter = snap
	tool := base.BindChat(nil, 6).(*ExecTool)

	for i := 0; i < 2; i++ {
		out, err := tool.ExecuteJSON(context.Background(), map[string]string{"command": "touch f.txt"})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "snapshot=btrfs:20260101T000000.000") {
			t.Errorf("command %d output lacks snapshot id: %q", i, out)
		}
	}
	if snap.calls != 1 {
		t.Errorf("snapshot taken %d times, want 1", snap.calls)
	}
	out, err := tool.ExecuteJSON(context.Background(), map[string]string{"command": "ls"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "snapshot=readonly") {
		t.Errorf("read-only command output = %q, want snapshot=readonly", out)
	}
}

func TestExecWithoutSnapshotterReportsNone(t *testing.T) {
	tool := newTestExecTool(t).BindChat(nil, 7).(*ExecTool)
	out, err := tool.ExecuteJSON(context.Background(), map[string]string{"command": "touch f.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "snapshot=none") {
		t.Errorf("output = %q, want snapshot=none", out)
	}
}

func TestExecReadOnlyClassificationWriteModes(t *testing.T) {
	tool := newTestExecTool(t)
	mutating := []string{
		"env rm -rf x",
		"find x -delete",
		"find . -exec rm {} +",
		"git branch -D main",
		"git branch -m old new",
		"git branch feature",
		"git diff --output=patch.txt",
		"git diff --output patch.txt",
		"git diff -o patch.txt",
		"git diff -opatch.txt",
		"git diff '--output=patch.txt'",
		"git show --output=patch.txt",
		"git log --output=log.txt",
		"git log --output log.txt",
		"git log -o log.txt",
		"git log --outpu=log.txt",
		"git log --grep -- --output=log.txt",
		"git status --output=log.txt",
		"git -C repo -c color.ui=never --git-dir=.git log --output=log.txt",
		"git -C repo --git-dir .git remote -v add mirror destination",
		"git -v remote -v add mirror destination",
		"git remote --verbose rename old new",
		"git remote -v remove mirror",
		"git remote -v set-url mirror destination",
		"git remote -v set-head mirror main",
		"git remote -v prune mirror",
		"git remote -v update",
		"git remote show mirror",
		"git remote --future-option",
		"git config --get branch.main.remote --replace-all",
		"git -c core.editor=editor unknown",
		"git branch feature # --list",
		"hostnamectl set-hostname x",
		"ip addr flush dev x",
		"ip addr add 192.0.2.1/24 dev x",
		"journalctl --vacuum-time=1s",
		"journalctl --rotate",
		"curl -s http://localhost/x -X DELETE",
		"curl -s http://localhost/x -d a=b",
		"curl -sXPOST http://localhost/x",
		"curl -s http://localhost/x -o out.bin",
		"date -s 2020-01-01",
	}
	for _, c := range mutating {
		if tool.isReadOnly(c) {
			t.Errorf("%q must NOT be classified read-only", c)
		}
	}
	readOnly := []string{
		"git branch",
		"git branch -a",
		"git branch --show-current",
		"git branch --list",
		"git branch --list feature",
		"git log",
		"git status --short",
		"git remote",
		"git remote -v",
		"git remote --verbose",
		"git remote show",
		"git remote show -n mirror",
		"git remote -v get-url --push mirror",
		"git -C repo -c color.ui=never --git-dir=.git --no-pager log --oneline",
		"git -C repo --git-dir .git remote -v",
		"git -v status",
		"git config --get branch.main.remote",
		"git diff",
		"git diff --stat",
		"git diff -- --output",
		"hostnamectl",
		"hostnamectl status",
		"ip addr",
		"ip addr show",
		"journalctl -u ok-gobot -n 50",
		"curl -s http://localhost:8080/health",
		"date",
		"date +%s",
	}
	for _, c := range readOnly {
		if !tool.isReadOnly(c) {
			t.Errorf("%q should be read-only", c)
		}
	}
}

func TestExecBacksUpGitLogOutput(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is unavailable")
	}
	base := newTestExecTool(t)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(base.WorkDir, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, args := range [][]string{
		{"init", "--quiet"},
		{"-c", "user.name=Fixture", "-c", "user.email=fixture", "commit", "--allow-empty", "-m", "fixture"},
	} {
		cmd := exec.Command(git, args...)
		cmd.Dir = base.WorkDir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	target := filepath.Join(base.WorkDir, "history.txt")
	if err := os.WriteFile(target, []byte("original contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot := &countingSnapshotter{id: "git-read-only-regression"}
	base.Snapshotter = snapshot
	tool := base.BindChat(nil, 1).(*ExecTool)
	out, err := tool.Execute(context.Background(), "git log --output=history.txt")
	if err != nil || !strings.Contains(out, "exit=0") || !strings.Contains(out, "snapshot="+snapshot.id) || snapshot.calls != 1 {
		t.Fatalf("git log returned %q, %v; snapshot calls = %d", out, err, snapshot.calls)
	}
	if got, err := os.ReadFile(target); err != nil || !strings.Contains(string(got), "fixture") {
		t.Fatalf("git log output = %q, %v", got, err)
	}
	backups, err := filepath.Glob(filepath.Join(base.BackupDir, "*", target))
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups = %v, %v; want one copy", backups, err)
	}
	if got, err := os.ReadFile(backups[0]); err != nil || string(got) != "original contents" {
		t.Fatalf("backup = %q, %v; want original contents", got, err)
	}
}

// Under umask 022 every directory the backup creates is 0700, so a file from a
// private directory is not exposed through the mirror tree.
func TestExecBackupDirectoriesAreOwnerOnly(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)

	tool := newTestExecTool(t)
	private := filepath.Join(tool.WorkDir, "private")
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(private, "secret.conf")
	if err := os.WriteFile(target, []byte("ORIGINAL"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.ExecuteJSON(context.Background(), map[string]string{"command": "rm -f " + target}); err != nil {
		t.Fatal(err)
	}
	dirs := 0
	err := filepath.WalkDir(tool.BackupDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		dirs++
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Errorf("backup dir %s has mode %#o, want 0700", p, perm)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if dirs == 0 {
		t.Fatal("no backup directories were created")
	}
}

func TestHostTaskPromptWithoutBackendWarns(t *testing.T) {
	prompt := buildHostTaskPrompt("install foo", SnapshotCoverage{})
	if strings.Contains(prompt, "can be reverted") {
		t.Errorf("prompt promises a revert without a backend:\n%s", prompt)
	}
	for _, want := range []string{"NO SNAPSHOT", "NOT revertible", "cp -a", "rm -rf"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
}

func TestHostTaskPromptWithBackendListsRoots(t *testing.T) {
	cov := SnapshotCoverage{Backends: []string{"btrfs"}, Roots: []string{"/srv/ws-one", "/srv/ws-two"}}
	prompt := buildHostTaskPrompt("install foo", cov)
	if strings.Contains(prompt, "can be reverted") {
		t.Errorf("prompt still carries the unconditional promise:\n%s", prompt)
	}
	for _, want := range []string{"/srv/ws-one", "/srv/ws-two", "/etc", "systemd units", "restore path or FAILED", "readonly"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
}

type capturePromptSubmitter struct{ prompt string }

func (c *capturePromptSubmitter) SubmitAndWait(_ context.Context, _ int64, task string, _ delegation.Job) (string, error) {
	c.prompt = task
	return "ok", nil
}

// host_task probes the host: on a fresh HOME the worker gets the warning.
func TestHostTaskUsesProbeOnFreshHome(t *testing.T) {
	freshHome(t)
	sub := &capturePromptSubmitter{}
	tool := NewHostTaskTool(sub, 1)
	if _, err := tool.ExecuteJSON(context.Background(), map[string]string{"task": "install foo"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sub.prompt, "NO SNAPSHOT") || strings.Contains(sub.prompt, "can be reverted") {
		t.Errorf("fresh-HOME prompt is wrong:\n%s", sub.prompt)
	}
}
