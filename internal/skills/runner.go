package skills

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"ok-gobot/internal/shellcmd"
)

const (
	// DefaultPath is the PATH given to skills and used to find interpreters.
	DefaultPath = "/usr/local/bin:/usr/bin:/bin"

	defaultMaxOutput = 64 << 10
	maxArtifacts     = 64
)

var (
	// ErrNotExecutable is returned for markdown-only skills.
	ErrNotExecutable = errors.New("skill is not executable")
	// ErrAuditFailed is returned when the safety audit does not pass.
	ErrAuditFailed = errors.New("skill failed its safety audit")
	// ErrDisabled is returned when an operator has not enabled the skill's
	// current content.
	ErrDisabled = errors.New("skill is not enabled")
	// ErrCapabilityDenied is returned when a declared capability was not granted.
	ErrCapabilityDenied = errors.New("skill capability not granted")
	// ErrInvalidArgs is returned when arguments do not match args_schema.
	ErrInvalidArgs = errors.New("invalid skill arguments")
	// ErrTimeout is returned when a skill exceeds its time limit.
	ErrTimeout = errors.New("skill timed out")
)

// Gate decides whether the skill content identified by digest may run.
type Gate interface {
	CheckRunnable(name, digest string) error
}

// Runner executes skills. Without a Gate it refuses every skill.
//
// Capabilities are a permission check, not an operating-system sandbox: the
// process runs with the bot user's file and network access. What limits it is
// the audit, the operator's approval of the exact content, and the grant.
type Runner struct {
	Gate Gate
	// ArtifactRoot holds one directory per run that produced files. Empty
	// means the system temp directory. The caller owns and removes them.
	ArtifactRoot string
	// MaxOutput caps captured output in bytes; 0 means 64 KiB.
	MaxOutput int
	// Path overrides DefaultPath.
	Path string
}

// Artifact is a file the skill wrote to its output directory.
type Artifact struct {
	Name string `json:"name"` // slash-separated, relative to the output directory
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// ExecutionResult describes a finished run.
type ExecutionResult struct {
	// ExitCode is -1 when the process was killed.
	ExitCode int `json:"exit_code"`
	// Output is combined stdout and stderr, cut at the runner's limit.
	Output    string        `json:"output"`
	Truncated bool          `json:"truncated"`
	Artifacts []Artifact    `json:"artifacts"`
	Duration  time.Duration `json:"duration"`
}

// Execute audits the skill and runs its entrypoint inside the skill directory.
// Args are passed as one JSON object on stdin. A non-zero exit code is a normal
// result, not an error; every refusal happens before anything is started.
//
// The manifest is read again from skill.Dir, so a stale or edited Skill value
// cannot widen what runs.
func (r *Runner) Execute(ctx context.Context, skill *Skill, args map[string]any, granted []Capability) (*ExecutionResult, error) {
	if skill == nil {
		return nil, fmt.Errorf("%w: no skill given", ErrNotExecutable)
	}
	report, err := AuditSkill(skill.Dir)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAuditFailed, err)
	}
	if !report.Executable {
		return nil, fmt.Errorf("%w: %s", ErrNotExecutable, skill.Name)
	}
	if !report.Passed {
		return nil, auditError(report)
	}
	current, err := LoadSkill(skill.Dir)
	if err != nil {
		return nil, err
	}
	if r.Gate == nil {
		return nil, fmt.Errorf("%w: no gate configured", ErrDisabled)
	}
	if err := r.Gate.CheckRunnable(current.Name, report.Digest); err != nil {
		return nil, err
	}
	for _, c := range current.Capabilities {
		if !slices.Contains(granted, c) {
			return nil, fmt.Errorf("%w: %s needs %q", ErrCapabilityDenied, current.Name, c)
		}
	}
	input, err := encodeArgs(current.ArgsSchema, args)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgs, err)
	}
	return r.run(ctx, current, input)
}

func auditError(report AuditReport) error {
	for _, f := range report.Findings {
		if f.Severity == "error" {
			return fmt.Errorf("%w: %s", ErrAuditFailed, strings.TrimSpace(f.Path+" "+f.Message))
		}
	}
	return ErrAuditFailed
}

func (r *Runner) run(ctx context.Context, skill *Skill, input []byte) (*ExecutionResult, error) {
	searchPath := r.Path
	if searchPath == "" {
		searchPath = DefaultPath
	}
	interpreter, err := findProgram(interpreters[filepath.Ext(skill.Entrypoint)], searchPath)
	if err != nil {
		return nil, err
	}

	scratch, err := os.MkdirTemp("", "ok-gobot-skill-run-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch) //nolint:errcheck
	outputDir, err := os.MkdirTemp(r.ArtifactRoot, "ok-gobot-skill-output-")
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, skill.Timeout)
	defer cancel()
	cmd := shellcmd.New(ctx, interpreter, filepath.Join(skill.Dir, filepath.FromSlash(skill.Entrypoint)))
	cmd.Dir = skill.Dir
	// The full environment. Nothing is inherited, so host secrets stay out.
	cmd.Env = []string{
		"PATH=" + searchPath,
		"HOME=" + scratch,
		"TMPDIR=" + scratch,
		"LANG=C.UTF-8",
		// Cached bytecode in the skill directory would change its digest.
		"PYTHONDONTWRITEBYTECODE=1",
		"SKILL_NAME=" + skill.Name,
		"SKILL_DIR=" + skill.Dir,
		"SKILL_OUTPUT_DIR=" + outputDir,
	}
	cmd.Stdin = bytes.NewReader(input)
	limit := r.MaxOutput
	if limit <= 0 {
		limit = defaultMaxOutput
	}
	// One writer for both streams: os/exec then never writes concurrently.
	output := &cappedBuffer{limit: limit}
	cmd.Stdout = output
	cmd.Stderr = output

	started := time.Now()
	runErr := cmd.Run()
	duration := time.Since(started)
	// The entrypoint may leave background children behind.
	_ = cmd.KillGroup()

	result := &ExecutionResult{
		ExitCode:  -1,
		Output:    strings.ToValidUTF8(output.buf.String(), "\uFFFD"),
		Truncated: output.truncated,
		Duration:  duration,
	}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	artifacts, artifactErr := collectArtifacts(outputDir)
	result.Artifacts = artifacts
	if len(artifacts) == 0 {
		_ = os.RemoveAll(outputDir)
	}

	var exitErr *exec.ExitError
	switch {
	case cmd.ProcessState == nil:
		return nil, fmt.Errorf("start skill %s: %w", skill.Name, runErr)
	case cmd.TimedOut():
		return result, fmt.Errorf("%w after %s", ErrTimeout, duration.Round(time.Millisecond))
	case ctx.Err() != nil && runErr != nil:
		return result, ctx.Err()
	case runErr != nil && !errors.As(runErr, &exitErr) && !errors.Is(runErr, exec.ErrWaitDelay):
		return result, runErr
	}
	return result, artifactErr
}

// findProgram looks a program up in searchPath instead of the bot's own PATH.
func findProgram(name, searchPath string) (string, error) {
	for _, dir := range filepath.SplitList(searchPath) {
		if !filepath.IsAbs(dir) {
			continue
		}
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("interpreter %q not found in %s", name, searchPath)
}

// collectArtifacts lists the regular files in dir. Symlinks are ignored: they
// could present a file from elsewhere as the skill's output.
func collectArtifacts(dir string) ([]Artifact, error) {
	artifacts := []Artifact{}
	err := filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		if len(artifacts) == maxArtifacts {
			return fmt.Errorf("skill wrote more than %d artifacts", maxArtifacts)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return err
		}
		artifacts = append(artifacts, Artifact{Name: filepath.ToSlash(rel), Path: name, Size: info.Size()})
		return nil
	})
	return artifacts, err
}

// cappedBuffer keeps the first limit bytes and discards the rest, so a noisy
// skill neither blocks on a full pipe nor exhausts memory.
type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	keep := min(len(p), b.limit-b.buf.Len())
	b.buf.Write(p[:keep])
	if keep < len(p) {
		b.truncated = true
	}
	return len(p), nil
}
