package storage

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestSkillStateRoundTripAcrossReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "skills.db")
	store, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := store.GetSkillState("notes"); err != nil || st != nil {
		t.Fatalf("undecided skill = %+v, %v; want nil", st, err)
	}
	if err := store.SetSkillState("notes", true, "sha256:a"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetSkillState("notes", false, "sha256:b"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Migrations run again and must keep existing rows.
	store, err = New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close() //nolint:errcheck
	st, err := store.GetSkillState("notes")
	if err != nil || st == nil || st.Enabled || st.Digest != "sha256:b" || st.UpdatedAt == "" {
		t.Fatalf("state = %+v, %v", st, err)
	}
	states, err := store.ListSkillStates()
	if err != nil || len(states) != 1 || states["notes"] != *st {
		t.Fatalf("states = %+v, %v", states, err)
	}
}

func TestCreateSkillProposalIsAlwaysPending(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	id, err := store.CreateSkillProposal(SkillProposal{
		SkillName: "demo", DraftPath: "d/demo", Source: "job:1", Status: SkillProposalApproved, Digest: "sha256:x",
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := store.GetSkillProposal(id)
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != SkillProposalPending || p.Digest != "" || p.DecidedAt != "" || p.CreatedAt == "" || p.Source != "job:1" {
		t.Fatalf("proposal = %+v", p)
	}
	if st, err := store.GetSkillState("demo"); err != nil || st != nil {
		t.Fatalf("proposing changed the skill state: %+v, %v", st, err)
	}
	if _, err := store.CreateSkillProposal(SkillProposal{SkillName: "demo"}); err == nil {
		t.Fatal("proposal without a draft path was accepted")
	}
}

func TestApproveSkillProposalEnablesSkillOnce(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	id, err := store.CreateSkillProposal(SkillProposal{SkillName: "demo", DraftPath: "d/demo"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ApproveSkillProposal(id, "sha256:x"); err != nil {
		t.Fatal(err)
	}
	p, err := store.GetSkillProposal(id)
	if err != nil || p.Status != SkillProposalApproved || p.Digest != "sha256:x" || p.DecidedAt == "" {
		t.Fatalf("proposal = %+v, %v", p, err)
	}
	st, err := store.GetSkillState("demo")
	if err != nil || st == nil || !st.Enabled || st.Digest != "sha256:x" {
		t.Fatalf("state = %+v, %v", st, err)
	}
	if err := store.RejectSkillProposal(id, "late"); !errors.Is(err, ErrSkillProposalNotPending) {
		t.Fatalf("reject after approve: %v", err)
	}
}

func TestRejectSkillProposalLeavesSkillStateAlone(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	id, err := store.CreateSkillProposal(SkillProposal{SkillName: "demo", DraftPath: "d/demo"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RejectSkillProposal(id, "no"); err != nil {
		t.Fatal(err)
	}
	if err := store.ApproveSkillProposal(id, "sha256:x"); !errors.Is(err, ErrSkillProposalNotPending) {
		t.Fatalf("approve after reject: %v", err)
	}
	p, err := store.GetSkillProposal(id)
	if err != nil || p.Status != SkillProposalRejected || p.Reason != "no" {
		t.Fatalf("proposal = %+v, %v", p, err)
	}
	if st, err := store.GetSkillState("demo"); err != nil || st != nil {
		t.Fatalf("rejected proposal changed the skill state: %+v, %v", st, err)
	}
	for _, err := range []error{store.ApproveSkillProposal(99, ""), store.RejectSkillProposal(99, "")} {
		if !errors.Is(err, ErrSkillProposalNotFound) {
			t.Fatalf("unknown ID: %v", err)
		}
	}
}

func TestListSkillProposalsFiltersNewestFirst(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	defer store.Close() //nolint:errcheck

	var ids []int64
	for _, name := range []string{"a", "b", "c"} {
		id, err := store.CreateSkillProposal(SkillProposal{SkillName: name, DraftPath: "d/" + name})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := store.RejectSkillProposal(ids[1], ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		status string
		limit  int
		want   string
	}{
		{"", 0, "cba"}, {SkillProposalPending, 0, "ca"}, {SkillProposalRejected, 0, "b"}, {"", 1, "c"},
	} {
		list, err := store.ListSkillProposals(tc.status, tc.limit)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, p := range list {
			got += p.SkillName
		}
		if got != tc.want {
			t.Errorf("ListSkillProposals(%q, %d) = %q, want %q", tc.status, tc.limit, got, tc.want)
		}
	}
}
