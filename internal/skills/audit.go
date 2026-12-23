package skills

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/bootstrap"
)

const (
	maxSkillFiles   = 512
	maxSkillFileLen = 1 << 20
)

// Finding is one issue found by an audit. Findings with severity "error" fail
// the audit.
type Finding struct {
	Severity bootstrap.AuditSeverity `json:"severity"`
	Path     string                  `json:"path,omitempty"`
	Line     int                     `json:"line,omitempty"`
	Message  string                  `json:"message"`
}

// AuditReport is the outcome of auditing one skill directory.
type AuditReport struct {
	Passed       bool         `json:"passed"`
	Executable   bool         `json:"executable"`
	Findings     []Finding    `json:"findings"`
	Capabilities []Capability `json:"capabilities"`
	// EstimatedContextTokens approximates what reading SKILL.md costs.
	EstimatedContextTokens int `json:"estimated_context_tokens"`
	// Digest identifies the audited content, so a later approval or run can
	// tell whether the files changed.
	Digest string `json:"digest"`
}

func (r *AuditReport) fail(path string, line int, format string, args ...any) {
	r.Findings = append(r.Findings, Finding{
		Severity: bootstrap.SeverityError, Path: path, Line: line, Message: fmt.Sprintf(format, args...),
	})
}

type codeRule struct {
	pattern *regexp.Regexp
	message string
}

const shells = `(?:sh|bash|zsh|dash|ksh|fish|python[\d.]*|node|ruby|perl)\b`

// pathStart and pathEnd delimit one component of a path in source text.
const (
	pathStart = `(?:^|[\s"'` + "`" + `=:(/~}])`
	pathEnd   = `(?:$|[\s"'` + "`" + `;)&|/])`
)

// everywhereRules apply to every text file, documentation included: an agent
// may follow instructions it reads there.
var everywhereRules = []codeRule{
	{regexp.MustCompile(`(?i)\b(?:curl|wget|fetch)\b[^\n]*\|\s*(?:\S*/)?(?:env\s+|sudo\s+)*(?:\S*/)?` + shells),
		"pipes a download into an interpreter"},
	{regexp.MustCompile(`(?i)(?:\b(?:eval|source|sh|bash|zsh|dash)\b|(?:^|[;&|]\s*)\.)\s[^\n]*(?:<\(|\$\()\s*(?:curl|wget)\b`),
		"runs downloaded content"},
	{regexp.MustCompile(`\brm\s+(?:-\S+\s+)+["']?(?:/|~/?|\$\{?HOME\}?/?)(?:\*|["'\s;&|)]|$)`),
		"deletes the filesystem root or home directory"},
}

// forbiddenRules apply to every file that is not documentation. No capability
// allows these.
var forbiddenRules = []codeRule{
	{regexp.MustCompile(`(?:^|[^\w.-])(?:sudo|doas|pkexec)\s+\S`), "escalates privileges"},
	{regexp.MustCompile(`["'](?:sudo|doas|pkexec)["']`), "escalates privileges"},
	{regexp.MustCompile(`\brm\s+(?:-\S+\s+)+["']?/(?:bin|boot|dev|etc|home|lib\w*|opt|root|sbin|srv|sys|usr|var)\b`),
		"deletes a system directory"},
	{regexp.MustCompile(`--no-preserve-root|\bmkfs(?:\.\w+)?\s|\bof=/dev/|>\s*/dev/(?:sd|nvme|vd|mmcblk)`),
		"destroys a filesystem or device"},
	{regexp.MustCompile("`\\s*(?:curl|wget)\\b[^`]*`"), "runs downloaded content"},
	{regexp.MustCompile(`:\s*\(\s*\)\s*\{\s*:\s*\|`), "is a fork bomb"},
	{regexp.MustCompile(pathStart + `\.(?:ssh|aws|gnupg|kube|docker|netrc|git-credentials|pgpass|npmrc|pypirc|env)` + pathEnd),
		"references a credential path"},
	{regexp.MustCompile(`\.config/(?:gh|gcloud|op|rclone)\b|/etc/(?:g?shadow|sudoers)\b|/proc/[^\s/]+/environ\b|\bid_(?:rsa|dsa|ecdsa|ed25519)\b`),
		"references a credential path"},
	{regexp.MustCompile(pathStart + `\.\.` + pathEnd), "references a parent directory"},
	{regexp.MustCompile(`\|\s*(?:\S*/)?(?:sh|bash|zsh|dash|ksh)(?:\s+-s\b|\s*(?:;|$))`), "pipes text into a shell"},
}

type capabilityRule struct {
	capability Capability
	codeRule
}

// capabilityRules map visible use of an ability to the capability that must be
// declared for it.
var capabilityRules = []capabilityRule{
	{CapNetwork, codeRule{regexp.MustCompile(
		`(?:^|[\s;&|("'` + "`" + `/])(?:curl|wget|nc|ncat|netcat|ssh|scp|sftp|rsync|telnet)(?:["'][,\]]|\s+\S)` +
			`|/dev/(?:tcp|udp)/|\bgit\s+(?:clone|fetch|pull|push)\b` +
			`|\b(?:import|from)\s+(?:requests|urllib\w*|http|socket|aiohttp|httpx|ftplib|smtplib)\b` +
			`|\bfetch\s*\(|(?:require\(\s*|\bfrom\s+|\bimport\(?\s*)["'](?:node:)?(?:https?|http2|net|tls|dgram|undici|axios)["']`),
		"uses the network"}},
	{CapShell, codeRule{regexp.MustCompile(
		`\bsubprocess\b|\bos\.(?:system|popen|exec\w*|spawn\w*|posix_spawn\w*)\b|\bpty\.spawn\b|\bchild_process\b` +
			`|(?:^|[^.\w])(?:eval|exec)\s*\(|\b__import__\b`),
		"starts processes or evaluates code"}},
	{CapWorkspaceWrite, codeRule{regexp.MustCompile(
		`(?:^|[\s;&|(])(?:rm|mv|truncate|shred)\s+\S|\bsed\s+-i|\bgit\s+(?:commit|reset|checkout|clean)\b` +
			`|\bos\.(?:remove|unlink|rename|replace|rmdir)\b|\bshutil\.(?:rmtree|move)\b|\bfs\.(?:promises\.)?(?:rm|unlink|rename)`),
		"changes or deletes files"}},
}

var (
	escapingLink     = regexp.MustCompile(`\]\(\s*\.\.(?:/|\))`)
	lineContinuation = regexp.MustCompile(`\\\r?\n`)
	docExtensions    = []string{".md", ".txt", ".rst", ".adoc"}
	mediaExtensions  = []string{".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico", ".pdf", ".ttf", ".otf", ".woff", ".woff2", ".mp3", ".ogg", ".wav"}
	binaryMagic      = [][]byte{[]byte("\x7fELF"), []byte("MZ"), []byte("\xcf\xfa\xed\xfe"), []byte("\xca\xfe\xba\xbe")}
)

// AuditSkill statically checks the skill in dir without running anything.
//
// Markdown-only skills get the existing bootstrap audit unchanged. Executable
// skills may contain scripts, but every file is scanned for escapes, forbidden
// patterns, and use of abilities the manifest does not declare.
//
// The scan recognizes known-dangerous text. It cannot prove a script harmless
// and does not replace reading a skill before approving it.
//
// An error means the directory could not be audited; it is not a pass.
func AuditSkill(dir string) (AuditReport, error) {
	report := AuditReport{Findings: []Finding{}, Capabilities: []Capability{}}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return report, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return report, err
	}
	if !info.IsDir() {
		return report, fmt.Errorf("%s is not a directory", filepath.Base(dir))
	}

	skill, err := LoadSkill(dir)
	switch {
	case errors.Is(err, ErrInvalidManifest):
		report.fail("", 0, "%v", err)
	case err != nil:
		return report, err
	}
	report.Executable = skill.Executable
	if skill.Capabilities != nil {
		report.Capabilities = skill.Capabilities
	}

	markdown, err := readSmallFile(filepath.Join(dir, skillFileName))
	if err != nil {
		return report, err
	}
	report.EstimatedContextTokens = agent.NewTokenCounter().CountTokens(markdown)

	if skill.Executable {
		err = auditExecutable(skill, &report)
	} else {
		err = auditMarkdownOnly(dir, &report)
	}
	if err != nil {
		return report, err
	}
	if report.Digest, err = digestSkill(dir); err != nil {
		return report, err
	}
	report.Passed = !slices.ContainsFunc(report.Findings, func(f Finding) bool {
		return f.Severity == bootstrap.SeverityError
	})
	return report, nil
}

func auditMarkdownOnly(dir string, report *AuditReport) error {
	findings, err := bootstrap.AuditSkill(dir)
	if err != nil {
		return err
	}
	for _, f := range findings {
		report.Findings = append(report.Findings, Finding{Severity: f.Severity, Path: filepath.ToSlash(f.Path), Message: f.Message})
	}
	return nil
}

func auditExecutable(skill *Skill, report *AuditReport) error {
	files := 0
	entrypointFound := false
	err := filepath.WalkDir(skill.Dir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(skill.Dir, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)

		if entry.IsDir() {
			if entry.Name() == ".git" && rel != "." {
				report.fail(rel, 0, "executable skills must not contain a .git directory")
				return fs.SkipDir
			}
			return nil
		}
		if files++; files > maxSkillFiles {
			report.fail("", 0, "more than %d files", maxSkillFiles)
			return fs.SkipAll
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			auditSymlink(skill.Dir, name, rel, report)
			return nil
		}
		if !entry.Type().IsRegular() {
			report.fail(rel, 0, "not a regular file")
			return nil
		}
		if rel == skill.Entrypoint {
			entrypointFound = true
		}
		return auditFile(skill, name, rel, report)
	})
	if err != nil {
		return err
	}
	// An invalid manifest has no entrypoint and was already reported.
	if skill.Entrypoint != "" && !entrypointFound {
		report.fail(skill.Entrypoint, 0, "entrypoint is not a regular file in the skill directory")
	}
	return nil
}

func auditSymlink(root, name, rel string, report *AuditReport) {
	message := "symlinks are not allowed in executable skills"
	realRoot, rootErr := filepath.EvalSymlinks(root)
	target, err := filepath.EvalSymlinks(name)
	if rootErr != nil || err != nil {
		message = "symlink target cannot be resolved"
	} else if inside, err := filepath.Rel(realRoot, target); err != nil || !filepath.IsLocal(inside) {
		message = "symlink escapes the skill directory"
	}
	report.fail(rel, 0, "%s", message)
}

func auditFile(skill *Skill, name, rel string, report *AuditReport) error {
	info, err := os.Stat(name)
	if err != nil {
		return err
	}
	if info.Size() > maxSkillFileLen {
		report.fail(rel, 0, "larger than %d bytes", maxSkillFileLen)
		return nil
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}

	ext := strings.ToLower(path.Ext(rel))
	// Text we cannot scan could still be sourced by a script, so only known
	// media files may be opaque.
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		isProgram := slices.ContainsFunc(binaryMagic, func(magic []byte) bool { return bytes.HasPrefix(data, magic) })
		if isProgram || !slices.Contains(mediaExtensions, ext) || info.Mode()&0o111 != 0 {
			report.fail(rel, 0, "binary or non-UTF-8 file cannot be audited")
		}
		return nil
	}

	// Join continued lines so a pattern cannot hide across them, keeping the
	// line count intact for the reported positions.
	text := lineContinuation.ReplaceAllString(string(data), " \x00")
	lineNumber := 1
	isDoc := slices.Contains(docExtensions, ext) || strings.HasPrefix(path.Base(rel), skillFileName)
	for _, line := range strings.Split(text, "\n") {
		scanned := strings.TrimSuffix(strings.ReplaceAll(line, "\x00", ""), "\r")
		scanLine(skill, scanned, rel, lineNumber, isDoc, report)
		lineNumber += 1 + strings.Count(line, "\x00")
	}
	if ext == ".sh" || ext == ".bash" {
		if !slices.Contains(skill.Capabilities, CapShell) {
			report.fail(rel, 0, "shell script needs the undeclared capability %q", CapShell)
		}
	}
	return nil
}

func scanLine(skill *Skill, line, rel string, lineNumber int, isDoc bool, report *AuditReport) {
	for _, rule := range everywhereRules {
		if rule.pattern.MatchString(line) {
			report.fail(rel, lineNumber, "%s", rule.message)
		}
	}
	if isDoc {
		if escapingLink.MatchString(line) {
			report.fail(rel, lineNumber, "link leaves the skill directory")
		}
		return
	}
	for _, rule := range forbiddenRules {
		if rule.pattern.MatchString(line) {
			report.fail(rel, lineNumber, "%s", rule.message)
		}
	}
	for _, rule := range capabilityRules {
		if !slices.Contains(skill.Capabilities, rule.capability) && rule.pattern.MatchString(line) {
			report.fail(rel, lineNumber, "%s without declaring the capability %q", rule.message, rule.capability)
		}
	}
}

// digestSkill hashes the names and contents of all files except .git, which is
// never installed. Permission bits are left out because installing drops them.
func digestSkill(dir string) (string, error) {
	hash := sha256.New()
	err := filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ".git" && name != dir {
				return fs.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			target, _ := os.Readlink(name)
			fmt.Fprintf(hash, "%q %s %q\n", filepath.ToSlash(rel), entry.Type(), target)
			return nil
		}
		sum, err := hashFile(name)
		if err != nil {
			return err
		}
		fmt.Fprintf(hash, "%q %x\n", filepath.ToSlash(rel), sum)
		return nil
	})
	if err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

func hashFile(name string) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return nil, err
	}
	return hash.Sum(nil), nil
}
