package skills

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/storage"
)

type managerFixture struct {
	*Manager
	soul    string
	store   *storage.Store
	changes int
}

func newManagerFixture(t *testing.T) *managerFixture {
	t.Helper()
	store, err := storage.New(filepath.Join(t.TempDir(), "skills.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f := &managerFixture{soul: t.TempDir(), store: store}
	f.Manager = NewManager(f.soul, bootstrap.LoaderOptions{}, store, func() { f.changes++ })
	return f
}

func (f *managerFixture) propose(t *testing.T, name string, files map[string]string) (int64, string) {
	t.Helper()
	draft := writeSkill(t, filepath.Join(f.soul, "skill-drafts", name+"-1"), name, files)
	id, err := f.Propose(draft, "job:test", "A test")
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	return id, draft
}

func (f *managerFixture) installedSkill(t *testing.T, name string) SkillInfo {
	t.Helper()
	list, err := f.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, info := range list {
		if info.Name == name {
			return info
		}
	}
	t.Fatalf("skill %q not in %+v", name, list)
	return SkillInfo{}
}

func (f *managerFixture) assertNotInstalled(t *testing.T, name string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(f.soul, "skills", name)); !os.IsNotExist(err) {
		t.Fatalf("skill %q is installed (err %v)", name, err)
	}
	leftovers, err := filepath.Glob(filepath.Join(f.soul, ".skill-staging-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("staging left behind: %v, %v", leftovers, err)
	}
}

func TestProposalNeverActivatesByItself(t *testing.T) {
	t.Parallel()
	f := newManagerFixture(t)
	id, _ := f.propose(t, "demo", shellSkill("echo ok\n"))

	proposals, err := f.ListProposals(storage.SkillProposalPending)
	if err != nil || len(proposals) != 1 {
		t.Fatalf("proposals = %+v, %v", proposals, err)
	}
	p := proposals[0]
	if p.ID != id || p.SkillName != "demo" || p.DraftPath != "demo-1/demo" || p.Audit == nil || !p.Audit.Passed {
		t.Errorf("proposal = %+v", p)
	}
	f.assertNotInstalled(t, "demo")
	if err := f.CheckRunnable("demo", p.Audit.Digest); !errors.Is(err, ErrDisabled) {
		t.Errorf("CheckRunnable = %v, want ErrDisabled", err)
	}
	if f.changes != 0 {
		t.Errorf("proposing reported %d changes", f.changes)
	}
}

func TestApproveInstallsAndEnables(t *testing.T) {
	t.Parallel()
	f := newManagerFixture(t)
	id, _ := f.propose(t, "demo", shellSkill("echo ok\n"))

	info, err := f.ApproveProposal(id, "")
	if err != nil {
		t.Fatalf("ApproveProposal: %v", err)
	}
	if info.Status != storage.SkillProposalApproved || info.DecidedAt == "" {
		t.Errorf("proposal = %+v", info)
	}
	skill := f.installedSkill(t, "demo")
	if !skill.Enabled || !skill.Executable || !skill.Passed || skill.Entrypoint != "run.sh" || skill.EstimatedContextTokens == 0 {
		t.Errorf("skill = %+v", skill)
	}
	if skill.Digest != info.Digest {
		t.Errorf("installed digest %s differs from approved %s", skill.Digest, info.Digest)
	}
	if err := f.CheckRunnable("demo", skill.Digest); err != nil {
		t.Errorf("CheckRunnable = %v", err)
	}
	if f.changes != 1 {
		t.Errorf("changes = %d, want 1", f.changes)
	}
	if _, err := f.ApproveProposal(id, ""); !errors.Is(err, storage.ErrSkillProposalNotPending) {
		t.Errorf("second approval: %v", err)
	}
}

func TestApproveIsAuditGated(t *testing.T) {
	t.Parallel()
	f := newManagerFixture(t)
	id, draft := f.propose(t, "demo", shellSkill("sudo id\n"))

	if _, err := f.ApproveProposal(id, ""); !errors.Is(err, ErrAuditFailed) {
		t.Fatalf("err = %v, want ErrAuditFailed", err)
	}
	f.assertNotInstalled(t, "demo")
	proposals, err := f.ListProposals(storage.SkillProposalPending)
	if err != nil || len(proposals) != 1 || proposals[0].Audit.Passed {
		t.Fatalf("proposals = %+v, %v; want one pending with a failed audit", proposals, err)
	}

	// The operator can fix the draft and approve it.
	if err := os.WriteFile(filepath.Join(draft, "run.sh"), []byte("echo ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ApproveProposal(id, ""); err != nil {
		t.Fatalf("approve after fix: %v", err)
	}
}

func TestApproveChecksReviewedDigest(t *testing.T) {
	t.Parallel()
	f := newManagerFixture(t)
	id, draft := f.propose(t, "demo", shellSkill("echo ok\n"))
	reviewed := mustAudit(t, draft).Digest
	if err := os.WriteFile(filepath.Join(draft, "run.sh"), []byte("echo swapped\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ApproveProposal(id, reviewed); !errors.Is(err, ErrContentChanged) {
		t.Fatalf("err = %v, want ErrContentChanged", err)
	}
	f.assertNotInstalled(t, "demo")
	if _, err := f.ApproveProposal(id, mustAudit(t, draft).Digest); err != nil {
		t.Fatalf("approve reviewed content: %v", err)
	}
}

func TestApproveNeverReplacesAnInstalledSkill(t *testing.T) {
	t.Parallel()
	f := newManagerFixture(t)
	existing := writeSkill(t, filepath.Join(f.soul, "skills"), "demo", map[string]string{"SKILL.md": "# Mine\n"})
	id, _ := f.propose(t, "demo", map[string]string{"SKILL.md": "# Theirs\n"})
	if _, err := f.ApproveProposal(id, ""); !errors.Is(err, ErrAlreadyInstalled) {
		t.Fatalf("err = %v, want ErrAlreadyInstalled", err)
	}
	if data, err := os.ReadFile(filepath.Join(existing, "SKILL.md")); err != nil || string(data) != "# Mine\n" {
		t.Fatalf("installed skill = %q, %v", data, err)
	}
}

type failingApproval struct{ *storage.Store }

func (failingApproval) ApproveSkillProposal(int64, string) error { return errors.New("disk full") }

func TestApproveRollsBackWhenStateCannotBeSaved(t *testing.T) {
	t.Parallel()
	f := newManagerFixture(t)
	id, _ := f.propose(t, "demo", shellSkill("echo ok\n"))
	broken := NewManager(f.soul, bootstrap.LoaderOptions{}, failingApproval{f.store}, nil)
	if _, err := broken.ApproveProposal(id, ""); err == nil {
		t.Fatal("approval succeeded without saving state")
	}
	f.assertNotInstalled(t, "demo")
}

func TestRejectProposal(t *testing.T) {
	t.Parallel()
	f := newManagerFixture(t)
	id, draft := f.propose(t, "demo", shellSkill("echo ok\n"))
	info, err := f.RejectProposal(id, "  not useful ")
	if err != nil {
		t.Fatal(err)
	}
	if info.Status != storage.SkillProposalRejected || info.Reason != "not useful" {
		t.Errorf("proposal = %+v", info)
	}
	if _, err := os.Stat(draft); err != nil {
		t.Errorf("draft removed: %v", err)
	}
	if _, err := f.ApproveProposal(id, ""); !errors.Is(err, storage.ErrSkillProposalNotPending) {
		t.Errorf("approve after reject: %v", err)
	}
	f.assertNotInstalled(t, "demo")
	if _, err := f.RejectProposal(999, ""); !errors.Is(err, storage.ErrSkillProposalNotFound) {
		t.Errorf("unknown ID: %v", err)
	}
}

func TestProposeRefusesPathsOutsideDrafts(t *testing.T) {
	t.Parallel()
	f := newManagerFixture(t)
	outside := writeSkill(t, f.soul, "elsewhere", shellSkill("echo ok\n"))
	drafts := filepath.Join(f.soul, "skill-drafts")
	if err := os.MkdirAll(drafts, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(drafts, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, dir := range []string{outside, link, drafts, filepath.Join(drafts, "missing"), filepath.Join(drafts, "bad name")} {
		if id, err := f.Propose(dir, "", ""); err == nil {
			t.Errorf("Propose(%s) = %d, want an error", dir, id)
		}
	}
	// A stored path is checked again when it is used.
	id, err := f.store.CreateSkillProposal(storage.SkillProposal{SkillName: "elsewhere", DraftPath: "../elsewhere"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ApproveProposal(id, ""); !errors.Is(err, ErrDraftUnavailable) {
		t.Errorf("err = %v, want ErrDraftUnavailable", err)
	}
	f.assertNotInstalled(t, "elsewhere")
}

func TestMarkdownSkillToggle(t *testing.T) {
	t.Parallel()
	f := newManagerFixture(t)
	writeSkill(t, filepath.Join(f.soul, "skills"), "notes", map[string]string{"SKILL.md": "---\ndescription: Notes\n---\nBody text\n"})
	if info := f.installedSkill(t, "notes"); !info.Enabled || info.Executable || info.Description != "Notes" {
		t.Fatalf("default state = %+v, want enabled", info)
	}
	for _, enabled := range []bool{false, true} {
		info, err := f.SetEnabled("notes", enabled)
		if err != nil || info.Enabled != enabled {
			t.Fatalf("SetEnabled(%v) = %+v, %v", enabled, info, err)
		}
		if got := f.installedSkill(t, "notes"); got.Enabled != enabled || (got.DisabledReason == "") != enabled {
			t.Fatalf("listed = %+v, want enabled=%v", got, enabled)
		}
		if hidden := DisabledLookup(f.store)()["notes"]; hidden == enabled {
			t.Fatalf("hidden = %v with enabled = %v", hidden, enabled)
		}
	}
	if f.changes != 2 {
		t.Errorf("changes = %d, want 2", f.changes)
	}
	for _, name := range []string{"missing", "../skills/notes", ""} {
		if _, err := f.SetEnabled(name, true); !errors.Is(err, ErrSkillNotFound) {
			t.Errorf("SetEnabled(%q): %v, want ErrSkillNotFound", name, err)
		}
	}
}

func TestExecutableSkillNeedsApprovalOfCurrentContent(t *testing.T) {
	t.Parallel()
	f := newManagerFixture(t)
	dir := writeSkill(t, filepath.Join(f.soul, "skills"), "tool", shellSkill("echo ok\n"))
	if info := f.installedSkill(t, "tool"); info.Enabled || info.DisabledReason == "" {
		t.Fatalf("unapproved executable skill = %+v, want disabled", info)
	}
	if info, err := f.SetEnabled("tool", true); err != nil || !info.Enabled {
		t.Fatalf("SetEnabled = %+v, %v", info, err)
	}

	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte("echo changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	info := f.installedSkill(t, "tool")
	if info.Enabled {
		t.Fatal("skill stayed enabled after its files changed")
	}
	if err := f.CheckRunnable("tool", info.Digest); !errors.Is(err, ErrDisabled) {
		t.Errorf("CheckRunnable = %v, want ErrDisabled", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte("sudo id\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.SetEnabled("tool", true); !errors.Is(err, ErrAuditFailed) {
		t.Errorf("enabling an unsafe skill: %v, want ErrAuditFailed", err)
	}
	if _, err := f.SetEnabled("tool", false); err != nil {
		t.Errorf("an unsafe skill must still be possible to disable: %v", err)
	}
}

func TestMarkdownSkillThatBecomesExecutableIsNotEnabled(t *testing.T) {
	t.Parallel()
	f := newManagerFixture(t)
	dir := writeSkill(t, filepath.Join(f.soul, "skills"), "notes", map[string]string{"SKILL.md": "# Notes\n"})
	if _, err := f.SetEnabled("notes", true); err != nil {
		t.Fatal(err)
	}
	for name, content := range shellSkill("echo ok\n") {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if info := f.installedSkill(t, "notes"); info.Enabled || !info.Executable {
		t.Fatalf("skill = %+v, want executable and disabled", info)
	}
}

type brokenStates struct {
	*storage.Store
	broken bool
}

func (s *brokenStates) ListSkillStates() (map[string]storage.SkillState, error) {
	if s.broken {
		return nil, errors.New("locked")
	}
	return s.Store.ListSkillStates()
}

func TestDisabledLookupKeepsLastAnswerOnError(t *testing.T) {
	t.Parallel()
	f := newManagerFixture(t)
	if err := f.store.SetSkillState("notes", false, ""); err != nil {
		t.Fatal(err)
	}
	states := &brokenStates{Store: f.store}
	lookup := DisabledLookup(states)
	if !lookup()["notes"] {
		t.Fatal("disabled skill not reported")
	}
	states.broken = true
	if !lookup()["notes"] {
		t.Fatal("a read error brought the disabled skill back")
	}
}
