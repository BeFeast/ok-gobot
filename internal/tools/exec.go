package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"ok-gobot/internal/redact"
	"ok-gobot/internal/shellcmd"
)

const execMaxTimeout = 120 * time.Second

// ExecTool runs host shell commands without approval in clean runs.
// Runs that have seen untrusted content require per-command confirmation.
// Other safeguards are best-effort, not a guarantee:
//
//   - estop hard-blocks the whole exec family (the operator's panic button).
//   - Before the first state-changing command of a run, the Snapshotter (if any)
//     takes a restore point of its fixed roots. The outcome (id, FAILED or none)
//     is reported on every later command, so a missing restore point is visible.
//   - Before a state-changing command, existing regular files it names literally
//     are copied to a timestamped directory. Directories, globs and variables are
//     not covered.
//   - Every command is logged (redacted) and mirrored to job_events for traceability.
//
// exec is registered only for sub-agents: the resolver drops it from the
// main-agent registry and gives the main agent the host_task spawner instead
// (the main agent keeps `local` for short commands). Both exist only in runs
// of the bot operator (admin_id, private chat). The tool stays ChatScoped so
// the resolver can bind the owning chatID for audit attribution.
//
// ExecTool manages its own deadline (OwnsTimeout) so the generic per-tool timeout
// in the agent loop does not hand it off mid-command.
type ExecTool struct {
	// WorkDir is the default working directory for commands (usually the home dir).
	WorkDir string
	// ReadOnlyPrefixes classify non-Git commands that can skip a backup.
	// Matching is word-boundary aware.
	ReadOnlyPrefixes []string
	// DefaultTimeout is applied when the caller does not specify one.
	DefaultTimeout time.Duration
	// MaxTimeout can impose a lower cap than the hard exec limit.
	MaxTimeout time.Duration
	// MaxOutputBytes caps the combined output returned to the model. Longer
	// output keeps its head and tail with an omission marker in the middle.
	MaxOutputBytes int
	// BackupDir is where pre-command file backups are written. Empty disables
	// backups (only read-only commands are safe to run then).
	BackupDir string
	// MaxBackupFileBytes skips backing up any single file larger than this, so a
	// command that merely reads a huge file does not trigger a huge copy.
	MaxBackupFileBytes int64
	// AuditSink, when set, receives a structured record of every command. Best-effort.
	AuditSink ExecAuditSink
	// Snapshotter, when set, takes a restore point before the first mutating
	// command of a run. Lives here (not in host_task) so it fires on every spawn
	// path — including router-launched sub-agents that bypass host_task.
	Snapshotter Snapshotter
	// snap guards the once-per-run snapshot and keeps its outcome. BindChat
	// gives each run a fresh one so the restore point is taken exactly once per
	// sub-agent run and its outcome is reported on every later command.
	snap *runSnapshot
	// boundChatID identifies the chat this copy serves; set by BindChat at resolve
	// time. Used only for audit attribution (job_events).
	boundChatID int64
}

// ExecAuditSink records exec invocations for durable audit (e.g. job_events).
// snapshot is the run's restore-point outcome: an id, "FAILED", "none" (no
// snapshotter or not yet attempted), or "readonly" when the command was
// classified read-only and no snapshot was attempted for it.
type ExecAuditSink interface {
	RecordExec(chatID int64, command string, exitCode int, dur time.Duration, backup, snapshot string)
}

// Snapshot outcomes reported in the exec status line and job_events.
const (
	snapshotOutcomeFailed = "FAILED"
	snapshotOutcomeNone   = "none"
)

// runSnapshot holds the once-per-run restore point and its outcome.
type runSnapshot struct {
	once    sync.Once
	mu      sync.Mutex
	outcome string
}

func (r *runSnapshot) get() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.outcome == "" {
		return snapshotOutcomeNone
	}
	return r.outcome
}

func (r *runSnapshot) set(v string) {
	r.mu.Lock()
	r.outcome = v
	r.mu.Unlock()
}

// execReadOnlyPrefixes are commands that only inspect state, so no pre-command
// snapshot or backup is taken for them. This is a backup optimization, NOT a
// security gate — everything runs regardless of whether it is on this list.
// Misclassifying a read costs one extra backup; misclassifying a write costs
// the data, so command runners (env, find -exec/-delete) are not listed, and
// mutatingArgs vetoes the write modes of the listed commands.
var execReadOnlyPrefixes = []string{
	"ls", "cat", "head", "tail", "wc", "stat", "file", "tree", "readlink", "realpath",
	"grep", "rg", "fd",
	"pwd", "whoami", "hostname", "hostnamectl", "uname", "id", "uptime", "date",
	"printenv", "df", "du", "free", "lsblk", "lscpu", "ps", "which", "type", "echo",
	"ip a", "ip addr", "ss",
	"systemctl status", "systemctl is-active", "systemctl is-enabled",
	"systemctl list-units", "systemctl list-unit-files", "systemctl show", "systemctl --version",
	"journalctl",
	"go version", "node --version", "npm --version", "python3 --version", "docker ps",
	"curl -s http://localhost", "curl -s http://127.0.0.1",
	"curl -sS http://localhost", "curl -sS http://127.0.0.1",
}

// NewExecTool builds a yolo ExecTool with conservative defaults.
func NewExecTool(workDir string) *ExecTool {
	if workDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			workDir = home
		}
	}
	backupDir := ""
	if home, err := os.UserHomeDir(); err == nil {
		backupDir = filepath.Join(home, ".ok-gobot", "exec-backups")
	}
	return &ExecTool{
		WorkDir:            workDir,
		ReadOnlyPrefixes:   append([]string(nil), execReadOnlyPrefixes...),
		DefaultTimeout:     60 * time.Second,
		MaxTimeout:         execMaxTimeout,
		MaxOutputBytes:     8000,
		BackupDir:          backupDir,
		MaxBackupFileBytes: 50 << 20, // 50 MiB
	}
}

func (t *ExecTool) Name() string { return "exec" }

func (t *ExecTool) Description() string {
	return "Execute a shell command on the host. Commands run immediately on clean runs; " +
		"after untrusted content, operator confirmation is required. Before a state-changing command, existing regular files it names " +
		"literally are copied to a backup directory (directories, globs and variables are not), " +
		"and a workspace snapshot is attempted once per run; the status line reports " +
		"snapshot=<outcomes|FAILED|none|readonly>. Nothing outside those copies and snapshot roots (for example " +
		"/etc, installed packages, systemd units) can be reverted automatically. Every command " +
		"is logged. Available only inside a host_task worker."
}

// OwnsTimeout exempts exec from the agent loop's generic per-tool timeout: it
// enforces its own deadline around the command and its restore preparation.
func (t *ExecTool) OwnsTimeout() bool { return true }

// BindChat implements ChatScoped: the resolver binds the owning chatID so audit
// records attribute to the right run. The MediaSender is unused.
func (t *ExecTool) BindChat(_ MediaSender, chatID int64) Tool {
	bound := *t
	bound.boundChatID = chatID
	bound.snap = &runSnapshot{}
	return &bound
}

// GetSchema returns the JSON Schema for exec parameters.
func (t *ExecTool) GetSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"command": map[string]interface{}{
				"type":        "string",
				"description": "The shell command to run (executed with `bash -c`).",
			},
			"cwd": map[string]interface{}{
				"type":        "string",
				"description": "Working directory (optional; defaults to the home directory).",
			},
			"timeout": map[string]interface{}{
				"type":        "integer",
				"description": fmt.Sprintf("Timeout in seconds (optional; default 60, maximum %d).", execMaxTimeout/time.Second),
			},
		},
		"required": []string{"command"},
	}
}

// Execute implements the positional Tool interface. All args are joined into the
// command; cwd/timeout use defaults. Prefer ExecuteJSON for full control.
func (t *ExecTool) Execute(ctx context.Context, args ...string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("no command specified")
	}
	return t.run(ctx, strings.Join(args, " "), "", 0)
}

// ExecuteJSON implements the structured-params path (named command/cwd/timeout,
// with tolerant aliases).
func (t *ExecTool) ExecuteJSON(ctx context.Context, params map[string]string) (string, error) {
	command := firstNonEmptyParam(params, "command", "cmd", "input")
	if strings.TrimSpace(command) == "" {
		return "", fmt.Errorf("no command specified")
	}
	cwd := firstNonEmptyParam(params, "cwd", "dir", "directory")

	var timeout time.Duration
	if raw := firstNonEmptyParam(params, "timeout", "timeout_seconds", "timeout_s"); raw != "" {
		if secs, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64); err == nil && secs > 0 {
			timeout = time.Duration(min(secs, uint64(execMaxTimeout/time.Second))) * time.Second
		}
	}
	return t.run(ctx, command, cwd, timeout)
}

func firstNonEmptyParam(params map[string]string, keys ...string) string {
	for _, k := range keys {
		if v, ok := params[k]; ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// isReadOnly classifies simple commands so they can skip the pre-command backup.
func (t *ExecTool) isReadOnly(command string) bool {
	c := strings.TrimSpace(command)
	if c == "" {
		return true
	}
	for _, m := range []string{";", "&", "|", "`", "$(", "${", ">", "<", "\n", "\\"} {
		if strings.Contains(c, m) {
			return false
		}
	}
	fields := strings.FieldsFunc(c, func(r rune) bool { return r == ' ' || r == '\t' })
	if fields[0] == "git" {
		// Quoting, comments or expansion can change which arguments Git sees.
		return !strings.ContainsAny(c, "\"'$#*?[]{}") && gitReadOnly(fields[1:])
	}
	if mutatingArgs(c) {
		return false
	}
	for _, prefix := range t.ReadOnlyPrefixes {
		if prefixWithBoundary(c, prefix) {
			return true
		}
	}
	return false
}

// gitBranchReadOnlyArgs are options that only display branches. An explicit
// --list also allows a positional branch pattern.
var gitBranchReadOnlyArgs = map[string]bool{
	"-a": true, "--all": true, "-r": true, "--remotes": true,
	"-v": true, "-vv": true, "--verbose": true, "--show-current": true,
	"--no-color": true, "--color": true, "--no-column": true, "--list": true,
}

func gitReadOnly(args []string) bool {
	// Consume only global options with known argument boundaries. Unknown
	// options and config overrides fall back to taking a backup.
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		name, value, hasValue := strings.Cut(args[0], "=")
		switch name {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace":
			if !hasValue {
				if len(args) < 2 || strings.HasPrefix(args[1], "-") {
					return false
				}
				args = args[1:]
				value = args[0]
			} else if name == "-C" || name == "-c" {
				return false
			}
			if name == "-c" && !strings.HasPrefix(strings.ToLower(value), "color.") {
				return false
			}
		case "-v", "--version", "-P", "--no-pager", "--no-optional-locks",
			"--no-replace-objects", "--no-lazy-fetch", "--no-advice", "--bare",
			"--literal-pathspecs", "--glob-pathspecs", "--noglob-pathspecs", "--icase-pathspecs":
			if hasValue {
				return false
			}
			if (name == "-v" || name == "--version") && len(args) == 1 {
				return true
			}
		default:
			return false
		}
		args = args[1:]
	}
	if len(args) == 0 {
		return false
	}

	subcommand, options := args[0], args[1:]
	for i, arg := range options {
		// A leading "--" unambiguously ends option parsing. Later ones may
		// be consumed as an option value, so keep looking for output flags.
		if i == 0 && arg == "--" {
			break
		}
		name, _, _ := strings.Cut(arg, "=")
		if strings.HasPrefix(name, "-o") {
			return false
		}
		if len(name) > 2 && strings.HasPrefix(name, "--") {
			for _, option := range []string{"--output", "--ext-diff", "--textconv"} {
				if strings.HasPrefix(option, name) {
					return false
				}
			}
		}
	}

	switch subcommand {
	case "status", "log", "diff", "show", "rev-parse", "describe":
		return true
	case "branch":
		list := false
		for _, arg := range options {
			if arg == "--list" {
				list = true
			}
		}
		for _, arg := range options {
			if !gitBranchReadOnlyArgs[arg] && (!list || strings.HasPrefix(arg, "-")) {
				return false
			}
		}
		return true
	case "remote":
		for len(options) > 0 && (options[0] == "-v" || options[0] == "--verbose") {
			options = options[1:]
		}
		if len(options) == 0 {
			return true
		}
		switch options[0] {
		case "show":
			// Without -n, naming a remote can run a transport helper.
			return len(options) == 1 || (len(options) == 3 && options[1] == "-n" && !strings.HasPrefix(options[2], "-"))
		case "get-url":
			options = options[1:]
			for len(options) > 0 && (options[0] == "--all" || options[0] == "--push") {
				options = options[1:]
			}
			return len(options) == 1 && !strings.HasPrefix(options[0], "-")
		default:
			return false
		}
	case "config":
		// Legacy --get takes a key and an optional value pattern.
		return (len(options) == 2 || len(options) == 3) && options[0] == "--get" &&
			!strings.HasPrefix(options[1], "-") && (len(options) == 2 || !strings.HasPrefix(options[2], "-"))
	default:
		return false
	}
}

// mutatingArgs reports whether c uses a write mode of a command whose read
// mode is on the read-only list. It is deliberately conservative.
func mutatingArgs(c string) bool {
	f := strings.Fields(c)
	if len(f) == 0 {
		return false
	}
	switch f[0] {
	case "hostnamectl":
		for _, a := range f[1:] {
			if !strings.HasPrefix(a, "-") && a != "status" {
				return true
			}
		}
	case "ip":
		if len(f) >= 2 && (f[1] == "a" || f[1] == "addr" || f[1] == "address") {
			for _, a := range f[2:] {
				switch a {
				case "add", "del", "delete", "flush", "change", "replace":
					return true
				}
			}
		}
	case "journalctl":
		for _, a := range f[1:] {
			if strings.HasPrefix(a, "--vacuum-") || a == "--rotate" || a == "--flush" ||
				a == "--sync" || a == "--relinquish-var" || a == "--smart-relinquish-var" ||
				strings.HasPrefix(a, "--setup-keys") {
				return true
			}
		}
	case "date":
		for _, a := range f[1:] {
			if a == "-s" || strings.HasPrefix(a, "--set") || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "s")) {
				return true
			}
		}
	case "curl":
		for _, a := range f[1:] {
			if curlWriteFlag(a) {
				return true
			}
		}
	}
	return false
}

// curlWriteFlag reports whether a curl argument sends data, picks a request
// method, or writes a local file.
func curlWriteFlag(a string) bool {
	if strings.HasPrefix(a, "--") {
		name := strings.SplitN(a, "=", 2)[0]
		switch {
		case name == "--request", name == "--form", strings.HasPrefix(name, "--form-"),
			strings.HasPrefix(name, "--data"), name == "--json", name == "--upload-file",
			name == "--output", name == "--remote-name", name == "--remote-name-all",
			name == "--output-dir", name == "--cookie-jar", name == "--dump-header":
			return true
		}
		return false
	}
	if !strings.HasPrefix(a, "-") || len(a) < 2 {
		return false
	}
	// Short-option group such as -sX or -XDELETE: any write flag letter counts.
	return strings.ContainsAny(a[1:], "XdFToOcD")
}

// prefixWithBoundary reports whether c begins with prefix followed by a token
// boundary (space, tab, '/', ':' or end of string).
func prefixWithBoundary(c, prefix string) bool {
	if c == prefix {
		return true
	}
	if !strings.HasPrefix(c, prefix) {
		return false
	}
	b := c[len(prefix)]
	return b == ' ' || b == '\t' || b == '/' || b == ':'
}

// referencesSensitiveProcFile catches direct references in shell input.
// Bash expansions and programs can construct paths dynamically, so this is a
// guard against incidental reads, not filesystem isolation.
func referencesSensitiveProcFile(command, workDir string) bool {
	command = strings.NewReplacer("'", "", "\"", "", "\\", "").Replace(command)
	for _, token := range strings.FieldsFunc(command, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("=;|&<>()", r)
	}) {
		if !filepath.IsAbs(token) {
			token = filepath.Join(workDir, token)
		}
		path := filepath.Clean(token)
		if !strings.HasPrefix(path, "/proc/") {
			continue
		}
		switch filepath.Base(path) {
		case "environ", "cmdline":
			// /proc/cmdline is the kernel command line, not a process file.
			if filepath.Dir(path) != "/proc" {
				return true
			}
		}
	}
	return false
}

func (t *ExecTool) run(parent context.Context, command, cwd string, timeout time.Duration) (string, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return "", fmt.Errorf("no command specified")
	}

	if timeout <= 0 {
		timeout = t.DefaultTimeout
	}
	timeout = min(timeout, execMaxTimeout)
	if t.MaxTimeout > 0 {
		timeout = min(timeout, t.MaxTimeout)
	}

	workDir := t.WorkDir
	if strings.TrimSpace(cwd) != "" {
		if filepath.IsAbs(cwd) {
			workDir = filepath.Clean(cwd)
		} else {
			workDir = filepath.Join(t.WorkDir, cwd)
		}
	}
	if referencesSensitiveProcFile(command, workDir) {
		return "", &ToolDenial{
			ToolName: "exec",
			Family:   "exec",
			Reason:   "access to process environ and cmdline files under /proc is blocked",
		}
	}
	if err := confirmUntrustedAction(parent, t.Name(), fmt.Sprintf("run %q (working directory %q, timeout %s)", command, workDir, timeout)); err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeoutCause(parent, timeout, errExecTimeout)
	defer cancel()

	// Best-effort revertability: take a per-run restore point before the first
	// mutating command, then back up the specific files this command names.
	backupNote := "readonly"
	snapshotNote := "readonly"
	if !t.isReadOnly(command) {
		snapshotNote = t.takeRunSnapshotOnce(ctx)
		backupNote = t.backup(ctx, command, workDir)
	}

	start := time.Now()
	cmd := shellcmd.New(ctx, "bash", "-c", command)
	if workDir != "" {
		cmd.Dir = workDir
	}
	outBytes, runErr := cmd.CombinedOutput()
	dur := time.Since(start)

	rc := -1
	if cmd.ProcessState != nil {
		rc = cmd.ProcessState.ExitCode()
	}

	t.audit(command, rc, dur, backupNote, snapshotNote)

	output := t.truncate(string(outBytes))

	var b strings.Builder
	if cmd.TimedOut() || errors.Is(runErr, context.DeadlineExceeded) {
		if errors.Is(context.Cause(ctx), errExecTimeout) {
			fmt.Fprintf(&b, "⏱️ command timed out after %s (killed)\n", formatDuration(timeout))
		} else {
			b.WriteString("⏱️ parent deadline exceeded (command killed)\n")
		}
	}
	b.WriteString(output)
	if output != "" && !strings.HasSuffix(output, "\n") {
		b.WriteByte('\n')
	}
	if errors.Is(runErr, exec.ErrWaitDelay) {
		b.WriteString("[exec] background process detached (output stopped)\n")
	}
	fmt.Fprintf(&b, "[exec] exit=%d duration=%s backup=%s snapshot=%s", rc, formatDuration(dur), backupNote, snapshotNote)
	return b.String(), nil
}

var errExecTimeout = errors.New("exec timeout")

// takeRunSnapshotOnce captures a restore point exactly once per run, before the
// first state-changing command, and returns the run's snapshot outcome: the id,
// "FAILED", or "none" when no snapshotter is configured or the tool is not bound
// to a run. Every later call returns the stored outcome without retrying.
// Best-effort: a snapshot failure is logged and never blocks the command (yolo).
func (t *ExecTool) takeRunSnapshotOnce(ctx context.Context) string {
	if t.Snapshotter == nil || t.snap == nil {
		return snapshotOutcomeNone
	}
	t.snap.once.Do(func() {
		id, err := t.Snapshotter.Snapshot(ctx, fmt.Sprintf("exec-run:%d", t.boundChatID))
		if err != nil {
			log.Printf("[exec] pre-run snapshot FAILED, no restore point for this run: %v", err)
			t.snap.set(snapshotOutcomeFailed)
			return
		}
		if strings.TrimSpace(id) == "" {
			id = "unknown-id"
		}
		log.Printf("[exec] pre-run snapshot %s", id)
		t.snap.set(id)
	})
	return t.snap.get()
}

// backup copies existing files named in the command to a timestamped directory
// under BackupDir, mirroring their absolute paths so a restore is a plain copy.
// It over-backs-up (a file that is only read is still copied) — harmless — but
// never claims safety it did not deliver: directories and oversized files are
// skipped and reported. Returns a short human-readable note for the audit line.
func (t *ExecTool) backup(ctx context.Context, command, workDir string) string {
	if ctx.Err() != nil {
		return "none"
	}
	if strings.TrimSpace(t.BackupDir) == "" {
		return "disabled"
	}
	paths := candidateBackupPaths(command, workDir, t.WorkDir)
	if len(paths) == 0 {
		return "none"
	}

	stamp := time.Now().Format("20060102T150405.000")
	dest := filepath.Join(t.BackupDir, stamp)

	saved := 0
	skipped := 0
	for _, p := range paths {
		if ctx.Err() != nil {
			break
		}
		info, err := os.Stat(p)
		if err != nil || !info.Mode().IsRegular() {
			// New file, directory, device, or unreadable — nothing to snapshot.
			if err == nil {
				skipped++
			}
			continue
		}
		if t.MaxBackupFileBytes > 0 && info.Size() > t.MaxBackupFileBytes {
			skipped++
			continue
		}
		target := filepath.Join(dest, p)
		if err := copyFilePreserving(p, target); err != nil {
			log.Printf("[exec] backup: failed to copy %s: %v", redact.Redact(p), err)
			skipped++
			continue
		}
		saved++
	}

	if saved == 0 && skipped == 0 {
		return "none"
	}
	note := fmt.Sprintf("%d file(s)->%s", saved, dest)
	if skipped > 0 {
		note += fmt.Sprintf(" (%d skipped: dir/oversized)", skipped)
	}
	log.Printf("[exec] backup: %s", note)
	return note
}

// candidateBackupPaths extracts tokens from the command that resolve to existing
// paths. It strips quotes, common redirection/assignment prefixes, expands ~, and
// resolves relatives against the command's working dir.
func candidateBackupPaths(command, workDir, homeBase string) []string {
	home, _ := os.UserHomeDir()
	seen := map[string]struct{}{}
	var out []string

	fields := strings.FieldsFunc(command, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '=' || r == '"' || r == '\''
	})
	for _, tok := range fields {
		tok = strings.TrimLeft(tok, "<>|&;")
		tok = strings.Trim(tok, "\"'")
		if tok == "" || strings.HasPrefix(tok, "-") {
			continue
		}
		if tok == "~" {
			tok = home
		} else if strings.HasPrefix(tok, "~/") && home != "" {
			tok = filepath.Join(home, tok[2:])
		}

		var abs string
		if filepath.IsAbs(tok) {
			abs = filepath.Clean(tok)
		} else {
			base := workDir
			if base == "" {
				base = homeBase
			}
			if base == "" {
				continue
			}
			abs = filepath.Join(base, tok)
		}
		if _, err := os.Stat(abs); err != nil {
			continue
		}
		if _, dup := seen[abs]; dup {
			continue
		}
		seen[abs] = struct{}{}
		out = append(out, abs)
	}
	return out
}

func copyFilePreserving(src, dst string) error {
	// Owner-only: the mirror tree holds copies of files from private
	// directories, so it must not widen their exposure.
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// audit emits the durable structured log line and forwards to the sink. The
// command is redacted so secrets passed inline never reach the journal or DB.
func (t *ExecTool) audit(command string, rc int, dur time.Duration, backup, snapshot string) {
	safe := redact.Redact(redact.Assignments(command))
	log.Printf("[exec] cmd=%q rc=%d dur=%dms backup=%s snapshot=%s", safe, rc, dur.Milliseconds(), backup, snapshot)
	if t.AuditSink != nil {
		t.AuditSink.RecordExec(t.boundChatID, safe, rc, dur, backup, snapshot)
	}
}

func (t *ExecTool) truncate(s string) string {
	max := t.MaxOutputBytes
	if max <= 0 {
		max = 8000
	}
	return TruncateHeadTail(s, max)
}

// TruncateHeadTail caps s at max bytes (plus a marker line) by keeping the
// first quarter and the last three quarters of the budget and dropping the
// middle. The end of command output usually carries the result or the error
// (e.g. `cat LONG.md && ./tool` prints its JSON verdict last), so it gets the
// larger share. Both cuts land on rune boundaries, so multibyte text stays
// valid UTF-8; rounding only ever shrinks the kept parts, never grows them.
func TruncateHeadTail(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	headEnd := max / 4
	for headEnd > 0 && !utf8.RuneStart(s[headEnd]) {
		headEnd--
	}
	tailStart := len(s) - (max - max/4)
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	return s[:headEnd] +
		fmt.Sprintf("\n… [output truncated: %d of %d bytes omitted from the middle] …\n", tailStart-headEnd, len(s)) +
		s[tailStart:]
}
