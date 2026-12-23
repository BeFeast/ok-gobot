package skills

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/storage"
)

const (
	draftsDirName    = "skill-drafts"
	installedDirName = "skills"
	maxReasonRunes   = 500
)

var (
	// ErrSkillNotFound is returned when no installed skill has the given name.
	ErrSkillNotFound = errors.New("skill not found")
	// ErrAlreadyInstalled is returned when approving would replace a skill.
	ErrAlreadyInstalled = errors.New("a skill with this name is already installed")
	// ErrContentChanged is returned when a draft is not the reviewed version.
	ErrContentChanged = errors.New("skill draft changed since it was reviewed")
	// ErrDraftUnavailable is returned when a proposal's draft is missing or not
	// a plain directory inside the drafts directory.
	ErrDraftUnavailable = errors.New("skill draft is not available")
)

var skillNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Store persists operator decisions. *storage.Store implements it.
type Store interface {
	SetSkillState(name string, enabled bool, digest string) error
	GetSkillState(name string) (*storage.SkillState, error)
	ListSkillStates() (map[string]storage.SkillState, error)
	CreateSkillProposal(p storage.SkillProposal) (int64, error)
	GetSkillProposal(id int64) (*storage.SkillProposal, error)
	ListSkillProposals(status string, limit int) ([]storage.SkillProposal, error)
	ApproveSkillProposal(id int64, digest string) error
	RejectSkillProposal(id int64, reason string) error
}

// Manager lists installed skills and applies operator decisions about them.
type Manager struct {
	soulPath string
	options  bootstrap.LoaderOptions
	store    Store
	onChange func()
	mu       sync.Mutex // serializes decisions
}

// NewManager manages the skills under soulPath. onChange, if set, runs after a
// skill is installed, enabled or disabled; it must not block.
func NewManager(soulPath string, options bootstrap.LoaderOptions, store Store, onChange func()) *Manager {
	return &Manager{soulPath: bootstrap.ExpandPath(soulPath), options: options, store: store, onChange: onChange}
}

// SkillInfo describes an installed skill for operators.
type SkillInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
	// DisabledReason explains why Enabled is false.
	DisabledReason string                       `json:"disabled_reason,omitempty"`
	Compatibility  bootstrap.SkillCompatibility `json:"compatibility"`
	Entrypoint     string                       `json:"entrypoint,omitempty"`
	TimeoutSeconds float64                      `json:"timeout_seconds,omitempty"`
	AuditReport
}

// ProposalInfo describes a proposal. Audit covers the draft as it is now and is
// set only while the proposal is pending.
type ProposalInfo struct {
	ID          int64        `json:"id"`
	SkillName   string       `json:"skill_name"`
	Description string       `json:"description"`
	Source      string       `json:"source"`
	DraftPath   string       `json:"draft_path"`
	Status      string       `json:"status"`
	Reason      string       `json:"reason,omitempty"`
	Digest      string       `json:"digest,omitempty"`
	CreatedAt   string       `json:"created_at"`
	DecidedAt   string       `json:"decided_at,omitempty"`
	Audit       *AuditReport `json:"audit,omitempty"`
}

// List returns every installed skill with its audit and state.
func (m *Manager) List() ([]SkillInfo, error) {
	entries, err := bootstrap.ListSkillsWithOptions(m.soulPath, m.options)
	if err != nil {
		return nil, err
	}
	states, err := m.store.ListSkillStates()
	if err != nil {
		return nil, err
	}
	out := make([]SkillInfo, 0, len(entries))
	for _, entry := range entries {
		var state *storage.SkillState
		if st, ok := states[entry.Name]; ok {
			state = &st
		}
		out = append(out, describe(entry, state))
	}
	return out, nil
}

func describe(entry bootstrap.SkillEntry, state *storage.SkillState) SkillInfo {
	dir := filepath.Dir(entry.Path)
	report, err := AuditSkill(dir)
	if err != nil {
		report.Passed = false
		report.fail("", 0, "audit could not run: %v", err)
	}
	info := SkillInfo{
		Name:          entry.Name,
		Description:   entry.Description,
		Compatibility: entry.Compatibility,
		AuditReport:   report,
	}
	if skill, err := LoadSkill(dir); err == nil && skill.Executable {
		info.Entrypoint = skill.Entrypoint
		info.TimeoutSeconds = skill.Timeout.Seconds()
	}
	if err := checkState(state, report.Executable, report.Digest); err != nil {
		info.DisabledReason = err.Error()
	}
	info.Enabled = info.DisabledReason == ""
	return info
}

// checkState decides whether a skill is enabled. Markdown skills are on until
// an operator turns them off. Executable skills are off until an operator
// enables exactly the content that is on disk now.
func checkState(state *storage.SkillState, executable bool, digest string) error {
	switch {
	case state != nil && !state.Enabled:
		return fmt.Errorf("%w: disabled by an operator", ErrDisabled)
	case !executable:
		return nil
	case state == nil:
		return fmt.Errorf("%w: executable skill was never approved", ErrDisabled)
	case digest == "" || state.Digest != digest:
		return fmt.Errorf("%w: files changed since approval", ErrDisabled)
	}
	return nil
}

// CheckRunnable implements Gate for executable skills.
func (m *Manager) CheckRunnable(name, digest string) error {
	state, err := m.store.GetSkillState(name)
	if err != nil {
		return fmt.Errorf("%w: read state: %w", ErrDisabled, err)
	}
	return checkState(state, true, digest)
}

// SetEnabled turns an installed skill on or off. Enabling an executable skill
// approves its current content and requires a passing audit.
func (m *Manager) SetEnabled(name string, enabled bool) (*SkillInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	entries, err := bootstrap.ListSkillsWithOptions(m.soulPath, m.options)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.Name != name {
			continue
		}
		info := describe(entry, nil)
		if enabled && info.Executable && !info.Passed {
			return &info, auditError(info.AuditReport)
		}
		if err := m.store.SetSkillState(name, enabled, info.Digest); err != nil {
			return nil, err
		}
		m.changed()
		info = describe(entry, &storage.SkillState{Name: name, Enabled: enabled, Digest: info.Digest})
		return &info, nil
	}
	return nil, fmt.Errorf("%w: %q", ErrSkillNotFound, name)
}

// Propose records a draft for review. It never installs or enables anything.
// The draft must be a directory under the workspace's skill-drafts directory;
// its base name becomes the skill name.
func (m *Manager) Propose(draftDir, source, description string) (int64, error) {
	name := filepath.Base(draftDir)
	if !skillNamePattern.MatchString(name) {
		return 0, fmt.Errorf("invalid skill name %q", name)
	}
	rel, err := filepath.Rel(m.draftsDir(), draftDir)
	if err != nil {
		return 0, err
	}
	if _, err := m.resolveDraft(rel); err != nil {
		return 0, err
	}
	return m.store.CreateSkillProposal(storage.SkillProposal{
		SkillName: name, Description: description, Source: source, DraftPath: filepath.ToSlash(rel),
	})
}

// ListProposals returns proposals newest first. An empty status lists all.
func (m *Manager) ListProposals(status string) ([]ProposalInfo, error) {
	proposals, err := m.store.ListSkillProposals(status, 0)
	if err != nil {
		return nil, err
	}
	out := make([]ProposalInfo, 0, len(proposals))
	for _, p := range proposals {
		out = append(out, m.describeProposal(p))
	}
	return out, nil
}

func (m *Manager) describeProposal(p storage.SkillProposal) ProposalInfo {
	info := ProposalInfo{
		ID: p.ID, SkillName: p.SkillName, Description: p.Description, Source: p.Source,
		DraftPath: p.DraftPath, Status: p.Status, Reason: p.Reason, Digest: p.Digest,
		CreatedAt: p.CreatedAt, DecidedAt: p.DecidedAt,
	}
	if p.Status != storage.SkillProposalPending {
		return info
	}
	report := AuditReport{Findings: []Finding{}, Capabilities: []Capability{}}
	draft, err := m.resolveDraft(p.DraftPath)
	if err == nil {
		report, err = AuditSkill(draft)
	}
	if err != nil {
		report.Passed = false
		report.fail("", 0, "audit could not run: %v", err)
	}
	info.Audit = &report
	return info
}

// ApproveProposal audits a pending draft, installs it and enables it. A failed
// audit leaves the proposal pending and nothing installed. When reviewedDigest
// is set, the draft must still have that digest.
func (m *Manager) ApproveProposal(id int64, reviewedDigest string) (*ProposalInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	proposal, err := m.pendingProposal(id)
	if err != nil {
		return nil, err
	}
	if !skillNamePattern.MatchString(proposal.SkillName) {
		return nil, fmt.Errorf("invalid skill name %q", proposal.SkillName)
	}
	draft, err := m.resolveDraft(proposal.DraftPath)
	if err != nil {
		return nil, err
	}
	if err := passAudit(draft); err != nil {
		info := m.describeProposal(*proposal)
		return &info, err
	}

	// Install from a private copy, and audit that copy, so a draft edited in
	// the meantime cannot slip in unchecked.
	staging, err := os.MkdirTemp(m.soulPath, ".skill-staging-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging) //nolint:errcheck
	staged := filepath.Join(staging, proposal.SkillName)
	if err := copySkill(draft, staged); err != nil {
		return nil, fmt.Errorf("copy skill draft: %w", err)
	}
	report, err := AuditSkill(staged)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAuditFailed, err)
	}
	if !report.Passed {
		return nil, auditError(report)
	}
	if reviewedDigest != "" && reviewedDigest != report.Digest {
		return nil, ErrContentChanged
	}

	installed := filepath.Join(m.soulPath, installedDirName, proposal.SkillName)
	if err := os.MkdirAll(filepath.Dir(installed), 0o755); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(installed); err == nil {
		return nil, fmt.Errorf("%w: %s", ErrAlreadyInstalled, proposal.SkillName)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := os.Rename(staged, installed); err != nil {
		return nil, fmt.Errorf("install skill: %w", err)
	}
	if err := m.store.ApproveSkillProposal(id, report.Digest); err != nil {
		if removeErr := os.RemoveAll(installed); removeErr != nil {
			err = errors.Join(err, removeErr)
		}
		return nil, err
	}
	m.changed()
	return m.proposalInfo(id)
}

// RejectProposal closes a pending proposal. The draft stays on disk.
func (m *Manager) RejectProposal(id int64, reason string) (*ProposalInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	reason = strings.TrimSpace(reason)
	if runes := []rune(reason); len(runes) > maxReasonRunes {
		reason = string(runes[:maxReasonRunes])
	}
	if err := m.store.RejectSkillProposal(id, reason); err != nil {
		return nil, err
	}
	return m.proposalInfo(id)
}

func (m *Manager) pendingProposal(id int64) (*storage.SkillProposal, error) {
	proposal, err := m.store.GetSkillProposal(id)
	if err != nil {
		return nil, err
	}
	if proposal.Status != storage.SkillProposalPending {
		return nil, storage.ErrSkillProposalNotPending
	}
	return proposal, nil
}

func (m *Manager) proposalInfo(id int64) (*ProposalInfo, error) {
	proposal, err := m.store.GetSkillProposal(id)
	if err != nil {
		return nil, err
	}
	info := m.describeProposal(*proposal)
	return &info, nil
}

func (m *Manager) changed() {
	if m.onChange != nil {
		m.onChange()
	}
}

// DisabledLookup returns a function that reports the skills an operator turned
// off, for bootstrap.LoaderOptions. If the store cannot be read it repeats the
// last known answer, so a passing error does not bring a disabled skill back.
func DisabledLookup(store Store) func() map[string]bool {
	var mu sync.Mutex
	var last map[string]bool
	return func() map[string]bool {
		states, err := store.ListSkillStates()
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			log.Printf("[skills] could not read skill states: %v", err)
			return last
		}
		disabled := make(map[string]bool)
		for name, state := range states {
			if !state.Enabled {
				disabled[name] = true
			}
		}
		last = disabled
		return disabled
	}
}

func (m *Manager) draftsDir() string { return filepath.Join(m.soulPath, draftsDirName) }

// resolveDraft turns a stored draft path into a directory that is really
// inside the drafts directory, symlinks included.
func (m *Manager) resolveDraft(rel string) (string, error) {
	rel = filepath.FromSlash(rel)
	if !filepath.IsLocal(rel) || filepath.Clean(rel) == "." {
		return "", fmt.Errorf("%w: it must be inside %s", ErrDraftUnavailable, draftsDirName)
	}
	root, err := filepath.EvalSymlinks(m.draftsDir())
	if err != nil {
		return "", ErrDraftUnavailable
	}
	draft, err := filepath.EvalSymlinks(filepath.Join(root, rel))
	if err != nil {
		return "", ErrDraftUnavailable
	}
	if draft != filepath.Join(root, filepath.Clean(rel)) {
		return "", fmt.Errorf("%w: its path contains symlinks", ErrDraftUnavailable)
	}
	return draft, nil
}

func passAudit(dir string) error {
	report, err := AuditSkill(dir)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAuditFailed, err)
	}
	if !report.Passed {
		return auditError(report)
	}
	return nil
}

// copySkill copies regular files without permission bits. Anything else fails
// the copy, since the audit accepts only regular files.
func copySkill(src, dst string) error {
	return filepath.WalkDir(src, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, name)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case entry.IsDir() && entry.Name() == ".git" && rel != ".":
			return fs.SkipDir
		case entry.IsDir():
			return os.MkdirAll(target, 0o755)
		case !entry.Type().IsRegular():
			return fmt.Errorf("%s is not a regular file", filepath.ToSlash(rel))
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}
