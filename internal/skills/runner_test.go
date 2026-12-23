//go:build unix

package skills

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type gateFunc func(name, digest string) error

func (f gateFunc) CheckRunnable(name, digest string) error { return f(name, digest) }

func openGate(string, string) error { return nil }

func loadTestSkill(t *testing.T, files map[string]string) *Skill {
	t.Helper()
	skill, err := LoadSkill(writeSkill(t, t.TempDir(), "demo", files))
	if err != nil {
		t.Fatalf("LoadSkill: %v", err)
	}
	return skill
}

func TestExecuteRunsEntrypoint(t *testing.T) {
	t.Parallel()
	skill := loadTestSkill(t, shellSkill(
		"pwd\ncat\necho warn >&2\nmkdir \"$SKILL_OUTPUT_DIR/sub\"\nprintf data > \"$SKILL_OUTPUT_DIR/sub/out.txt\"\nexit 3\n",
		"args_schema: {type: object, properties: {city: {type: string}}}"))
	runner := &Runner{Gate: gateFunc(openGate), ArtifactRoot: t.TempDir()}

	result, err := runner.Execute(context.Background(), skill, map[string]any{"city": "$(id); x"}, []Capability{CapShell})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.ExitCode != 3 || result.Truncated || result.Duration <= 0 {
		t.Errorf("result = %+v", result)
	}
	dir, err := filepath.EvalSymlinks(skill.Dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{dir + "\n", `{"city":"$(id); x"}`, "warn"} {
		if !strings.Contains(result.Output, want) {
			t.Errorf("output %q lacks %q", result.Output, want)
		}
	}
	if len(result.Artifacts) != 1 || result.Artifacts[0].Name != "sub/out.txt" || result.Artifacts[0].Size != 4 {
		t.Fatalf("artifacts = %+v", result.Artifacts)
	}
	if data, err := os.ReadFile(result.Artifacts[0].Path); err != nil || string(data) != "data" {
		t.Errorf("artifact = %q, %v", data, err)
	}
}

// Not parallel: it changes the process environment.
func TestExecuteStripsEnvironment(t *testing.T) {
	t.Setenv("OKGOBOT_TEST_PRIVATE", "must-not-leak")
	home := os.Getenv("HOME")
	skill := loadTestSkill(t, shellSkill("env\n"))
	runner := &Runner{Gate: gateFunc(openGate), ArtifactRoot: t.TempDir()}
	result, err := runner.Execute(context.Background(), skill, nil, []Capability{CapShell})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(result.Output, "must-not-leak") {
		t.Fatalf("host variable leaked: %q", result.Output)
	}
	allowed := map[string]bool{
		"PATH": true, "HOME": true, "TMPDIR": true, "LANG": true, "PYTHONDONTWRITEBYTECODE": true,
		"SKILL_NAME": true, "SKILL_DIR": true, "SKILL_OUTPUT_DIR": true,
		// Set by the shell itself.
		"PWD": true, "OLDPWD": true, "SHLVL": true, "_": true,
	}
	for _, line := range strings.Split(strings.TrimSpace(result.Output), "\n") {
		key, value, _ := strings.Cut(line, "=")
		if !allowed[key] {
			t.Errorf("unexpected variable %q", line)
		}
		if key == "HOME" && home != "" && value == home {
			t.Error("skill got the bot's HOME")
		}
	}
	entries, err := os.ReadDir(runner.ArtifactRoot)
	if err != nil || len(entries) != 0 {
		t.Errorf("empty output directory left behind: %v, %v", entries, err)
	}
}

func TestExecuteFailsClosed(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "ran")
	script := "touch " + marker + "\n"
	networked := shellSkill(script)
	networked["SKILL.md"] = "---\nentrypoint: run.sh\ncapabilities: [shell, network]\n---\n"
	denied := errors.New("denied")

	for name, tc := range map[string]struct {
		files   map[string]string
		gate    Gate
		args    map[string]any
		granted []Capability
		want    error
	}{
		"markdown":          {map[string]string{"SKILL.md": "# Doc\n"}, gateFunc(openGate), nil, knownCapabilities, ErrNotExecutable},
		"failed-audit":      {shellSkill(script + "sudo id\n"), gateFunc(openGate), nil, knownCapabilities, ErrAuditFailed},
		"no-gate":           {shellSkill(script), nil, nil, knownCapabilities, ErrDisabled},
		"gate-refuses":      {shellSkill(script), gateFunc(func(string, string) error { return denied }), nil, knownCapabilities, denied},
		"nothing-granted":   {shellSkill(script), gateFunc(openGate), nil, nil, ErrCapabilityDenied},
		"partially-granted": {networked, gateFunc(openGate), nil, []Capability{CapShell}, ErrCapabilityDenied},
		"bad-args":          {shellSkill(script), gateFunc(openGate), map[string]any{"x": 1}, knownCapabilities, ErrInvalidArgs},
	} {
		t.Run(name, func(t *testing.T) {
			skill := loadTestSkill(t, tc.files)
			// The caller's copy must not be trusted.
			skill.Executable = true
			skill.Capabilities = nil
			result, err := (&Runner{Gate: tc.gate, ArtifactRoot: t.TempDir()}).Execute(context.Background(), skill, tc.args, tc.granted)
			if !errors.Is(err, tc.want) || result != nil {
				t.Fatalf("result = %+v, err = %v, want %v", result, err, tc.want)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("refused skill ran")
			}
		})
	}
	if _, err := (&Runner{}).Execute(context.Background(), nil, nil, nil); !errors.Is(err, ErrNotExecutable) {
		t.Errorf("nil skill: err = %v", err)
	}
}

func TestExecuteTimeout(t *testing.T) {
	t.Parallel()
	skill := loadTestSkill(t, shellSkill("echo started\nsleep 60 &\nwait\n", "timeout: 300ms"))
	started := time.Now()
	result, err := (&Runner{Gate: gateFunc(openGate), ArtifactRoot: t.TempDir()}).
		Execute(context.Background(), skill, nil, []Capability{CapShell})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if result == nil || result.ExitCode != -1 {
		t.Fatalf("result = %+v", result)
	}
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Fatalf("took %s; the background child was not killed", elapsed)
	}
}

func TestExecuteCanceled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	skill := loadTestSkill(t, shellSkill("echo ok\n"))
	_, err := (&Runner{Gate: gateFunc(openGate), ArtifactRoot: t.TempDir()}).Execute(ctx, skill, nil, []Capability{CapShell})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestExecuteBoundsOutput(t *testing.T) {
	t.Parallel()
	skill := loadTestSkill(t, shellSkill("i=0\nwhile [ $i -lt 500 ]; do echo 0123456789; i=$((i+1)); done\n"))
	result, err := (&Runner{Gate: gateFunc(openGate), ArtifactRoot: t.TempDir(), MaxOutput: 100}).
		Execute(context.Background(), skill, nil, []Capability{CapShell})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Output) != 100 || !result.Truncated || result.ExitCode != 0 {
		t.Fatalf("len = %d, truncated = %v, exit = %d", len(result.Output), result.Truncated, result.ExitCode)
	}
}

func TestExecuteReportsMissingInterpreter(t *testing.T) {
	t.Parallel()
	skill := loadTestSkill(t, shellSkill("echo ok\n"))
	_, err := (&Runner{Gate: gateFunc(openGate), Path: t.TempDir()}).
		Execute(context.Background(), skill, nil, []Capability{CapShell})
	if err == nil || !strings.Contains(err.Error(), "interpreter") {
		t.Fatalf("err = %v", err)
	}
}
