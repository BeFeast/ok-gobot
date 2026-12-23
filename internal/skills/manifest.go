// Package skills adds executable skills to the markdown skill library: a
// manifest, a static safety audit, a capability-gated runner, and the
// operator's approve, reject, enable and disable decisions.
//
// A skill without an entrypoint stays what it always was, a markdown document,
// and keeps the audit rules of internal/bootstrap.
package skills

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Capability is a permission an executable skill must declare and be granted.
type Capability string

const (
	// CapReadOnly declares that the skill changes nothing outside its scratch
	// and output directories and needs no other access.
	CapReadOnly Capability = "read_only"
	// CapWorkspaceWrite covers changing or deleting files.
	CapWorkspaceWrite Capability = "workspace_write"
	// CapNetwork covers any network access.
	CapNetwork Capability = "network"
	// CapShell covers shell scripts and starting other processes.
	CapShell Capability = "shell"
)

var knownCapabilities = []Capability{CapReadOnly, CapWorkspaceWrite, CapNetwork, CapShell}

const (
	skillFileName    = "SKILL.md"
	manifestFileName = "skill.yaml"

	// DefaultTimeout applies when the manifest sets no timeout.
	DefaultTimeout = 30 * time.Second
	// MaxTimeout is the longest timeout a manifest may ask for.
	MaxTimeout = 5 * time.Minute

	maxManifestBytes = 1 << 20
)

// interpreters maps an entrypoint extension to the program that runs it. The
// file's own shebang and permission bits are never used.
var interpreters = map[string]string{
	".sh":   "sh",
	".bash": "bash",
	".py":   "python3",
	".js":   "node",
}

// ErrInvalidManifest wraps every defect in an executable skill's manifest.
var ErrInvalidManifest = errors.New("invalid skill manifest")

// Manifest is the executable part of a skill. The zero value describes a
// markdown-only skill.
type Manifest struct {
	Executable   bool
	Entrypoint   string // slash-separated path inside the skill directory
	Capabilities []Capability
	Timeout      time.Duration
	// ArgsSchema describes the accepted arguments. A skill without a schema
	// accepts no arguments.
	ArgsSchema map[string]any
}

// Skill is a skill directory together with its parsed manifest.
type Skill struct {
	Name string
	Dir  string
	Manifest
}

type rawManifest struct {
	Entrypoint   string         `yaml:"entrypoint"`
	Capabilities []string       `yaml:"capabilities"`
	Timeout      yaml.Node      `yaml:"timeout"`
	ArgsSchema   map[string]any `yaml:"args_schema"`
}

// entrypointKey finds a top-level entrypoint key in YAML that does not parse,
// so a broken executable manifest is reported instead of being ignored.
var entrypointKey = regexp.MustCompile(`(?m)^["']?entrypoint["']?\s*:`)

// LoadSkill reads the skill in dir. The manifest comes from skill.yaml or from
// the SKILL.md frontmatter; a skill is executable only if one of them has an
// entrypoint. Errors about the manifest itself match ErrInvalidManifest and
// come with a skill that is marked executable but has nothing to run.
func LoadSkill(dir string) (*Skill, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	skill := &Skill{Name: filepath.Base(dir), Dir: dir}

	markdown, err := readSmallFile(filepath.Join(dir, skillFileName))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", skillFileName, err)
	}
	front, err := parseManifest(skillFileName, frontmatter(markdown))
	if err != nil {
		skill.Manifest = front
		return skill, err
	}

	manifestYAML, err := readSmallFile(filepath.Join(dir, manifestFileName))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", manifestFileName, err)
	}
	file, err := parseManifest(manifestFileName, manifestYAML)
	if err != nil {
		skill.Manifest = file
		return skill, err
	}

	switch {
	case front.Executable && file.Executable:
		skill.Executable = true
		return skill, fmt.Errorf("%w: entrypoint is declared in both %s and %s", ErrInvalidManifest, skillFileName, manifestFileName)
	case file.Executable:
		skill.Manifest = file
	default:
		skill.Manifest = front
	}
	return skill, nil
}

func readSmallFile(path string) (string, error) {
	// Check before opening: opening a FIFO would block.
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close() //nolint:errcheck
	data, err := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxManifestBytes {
		return "", fmt.Errorf("larger than %d bytes", maxManifestBytes)
	}
	return string(data), nil
}

// frontmatter returns the YAML between the opening and closing --- lines, or
// "" when the document does not start with a frontmatter block.
func frontmatter(markdown string) string {
	lines := strings.Split(strings.TrimPrefix(markdown, "\ufeff"), "\n")
	if strings.TrimSpace(lines[0]) != "---" {
		return ""
	}
	for i, line := range lines[1:] {
		if strings.TrimSpace(line) == "---" {
			return strings.Join(lines[1:i+1], "\n")
		}
	}
	return ""
}

// parseManifest reads executable metadata from YAML. Documents without an
// entrypoint key are not ours to judge: existing skills carry frontmatter that
// is not strict YAML, and unrelated tools also use a file named skill.yaml.
func parseManifest(source, text string) (Manifest, error) {
	invalid := func(format string, args ...any) (Manifest, error) {
		return Manifest{Executable: true}, fmt.Errorf("%w: %s: %s", ErrInvalidManifest, source, fmt.Sprintf(format, args...))
	}

	var keys map[string]yaml.Node
	if err := yaml.Unmarshal([]byte(text), &keys); err != nil {
		if entrypointKey.MatchString(text) {
			return invalid("%v", err)
		}
		return Manifest{}, nil
	}
	if _, ok := keys["entrypoint"]; !ok {
		return Manifest{}, nil
	}

	var raw rawManifest
	if err := yaml.Unmarshal([]byte(text), &raw); err != nil {
		return invalid("%v", err)
	}

	entrypoint, err := cleanEntrypoint(raw.Entrypoint)
	if err != nil {
		return invalid("%v", err)
	}
	capabilities, err := parseCapabilities(raw.Capabilities)
	if err != nil {
		return invalid("%v", err)
	}
	timeout, err := parseTimeout(raw.Timeout)
	if err != nil {
		return invalid("%v", err)
	}
	if err := checkSchema(raw.ArgsSchema); err != nil {
		return invalid("args_schema: %v", err)
	}
	return Manifest{
		Executable:   true,
		Entrypoint:   entrypoint,
		Capabilities: capabilities,
		Timeout:      timeout,
		ArgsSchema:   raw.ArgsSchema,
	}, nil
}

func cleanEntrypoint(entrypoint string) (string, error) {
	entrypoint = strings.TrimSpace(entrypoint)
	if entrypoint == "" {
		return "", fmt.Errorf("entrypoint is empty")
	}
	if strings.Contains(entrypoint, `\`) || !filepath.IsLocal(filepath.FromSlash(entrypoint)) {
		return "", fmt.Errorf("entrypoint %q must be a relative path inside the skill directory", entrypoint)
	}
	entrypoint = path.Clean(entrypoint)
	if _, ok := interpreters[path.Ext(entrypoint)]; !ok {
		return "", fmt.Errorf("entrypoint %q must end in .sh, .bash, .py or .js", entrypoint)
	}
	return entrypoint, nil
}

func parseCapabilities(raw []string) ([]Capability, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("an executable skill must declare its capabilities")
	}
	var out []Capability
	for _, value := range raw {
		c := Capability(strings.TrimSpace(value))
		if !slices.Contains(knownCapabilities, c) {
			return nil, fmt.Errorf("unknown capability %q", value)
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	if slices.Contains(out, CapReadOnly) && slices.Contains(out, CapWorkspaceWrite) {
		return nil, fmt.Errorf("capabilities %s and %s contradict each other", CapReadOnly, CapWorkspaceWrite)
	}
	slices.Sort(out)
	return out, nil
}

// parseTimeout accepts a Go duration ("45s") or a whole number of seconds.
func parseTimeout(node yaml.Node) (time.Duration, error) {
	if node.IsZero() {
		return DefaultTimeout, nil
	}
	var timeout time.Duration
	var seconds int64
	if node.ShortTag() == "!!int" {
		if err := node.Decode(&seconds); err != nil {
			return 0, fmt.Errorf("timeout: %w", err)
		}
		// Bound before multiplying so a huge value cannot overflow.
		seconds = max(0, min(seconds, int64(MaxTimeout/time.Second)+1))
		timeout = time.Duration(seconds) * time.Second
	} else {
		var err error
		if timeout, err = time.ParseDuration(node.Value); err != nil {
			return 0, fmt.Errorf("timeout %q is not a duration", node.Value)
		}
	}
	if timeout <= 0 || timeout > MaxTimeout {
		return 0, fmt.Errorf("timeout must be positive and at most %s", MaxTimeout)
	}
	return timeout, nil
}
