package role

import (
	"strings"
	"testing"
)

const sourcedOpportunity = `## Opportunity 1: Invoice matching for small clinics
- **Problem:** Clinic managers match invoices by hand every week.
- **Sources:** https://news.ycombinator.com/item?id=101 https://github.com/acme/ledger/issues/42
- **Fit score:** 8/10 — the documented invoice parser applies directly
- **Score breakdown:** pain 3/3, demand 1/2, asset fit 3/3, effort 1/2
- **Next step:** Ask both thread authors for a sample export.
- **Handoff:** Build a one-page invoice matching demo.
`

const unsourcedOpportunity = `## Opportunity 2: AI for everything
- **Problem:** Businesses everywhere struggle with productivity.
- **Sources:** Various online discussions and industry reports
- **Fit score:** 9/10 — general automation skills
- **Next step:** Launch a landing page.
`

func hasBriefIssue(result BriefValidationResult, field, message string) bool {
	for _, issue := range result.Issues {
		if issue.Field == field && strings.Contains(issue.Message, message) {
			return true
		}
	}
	return false
}

func TestValidateOpportunityBrief_Valid(t *testing.T) {
	tests := map[string]string{
		"documented format": "# Opportunity Brief\n\nScanned two forums.\n\n" + sourcedOpportunity,
		"fields as headings": `# Opportunity 1: Backups
## Problem
Hobbyists lose data because restores are never tested.
## Source URLs
- [Forum thread](https://forum.selfhosted.dev/t/restore/77)
## Fit score
7/10, matches the backup scripts asset
## Next step
Publish a restore checker script.`,
		"bold titles and nested sources": `**Opportunity 1: Backups**
Problem: Restores are never tested.
Sources:
  - Forum thread: https://forum.selfhosted.dev/t/restore/77.
Fit score: 7.5/10 (backup scripts)
Next step: Publish a restore checker script.`,
		"CRLF and code fence":      strings.ReplaceAll("```markdown\n"+sourcedOpportunity+"```\n", "\n", "\r\n"),
		"trailing sources section": sourcedOpportunity + "\n## Sources checked\nhttps://news.ycombinator.com/newest\n",
	}
	for name, brief := range tests {
		t.Run(name, func(t *testing.T) {
			got := ValidateOpportunityBrief(brief)
			if !got.Valid || got.OpportunityCount != 1 || got.SourcedCount != 1 || len(got.Issues) != 0 {
				t.Fatalf("result = %+v, want one valid sourced opportunity", got)
			}
		})
	}
}

func TestValidateOpportunityBrief_RejectsUnsourced(t *testing.T) {
	got := ValidateOpportunityBrief(unsourcedOpportunity)
	if got.Valid || got.OpportunityCount != 1 || got.SourcedCount != 0 {
		t.Fatalf("result = %+v, want one unsourced opportunity", got)
	}
	if len(got.Issues) != 1 || !hasBriefIssue(got, BriefFieldSources, "no concrete http(s) source link") {
		t.Fatalf("issues = %v, want only the missing source", got.Issues)
	}
}

func TestValidateOpportunityBrief_MixedEntries(t *testing.T) {
	got := ValidateOpportunityBrief(sourcedOpportunity + "\n" + unsourcedOpportunity)
	if got.Valid || got.OpportunityCount != 2 || got.SourcedCount != 1 {
		t.Fatalf("result = %+v, want 1 of 2 sourced", got)
	}
	if len(got.Issues) != 1 || got.Issues[0].Opportunity != "Opportunity 2: AI for everything" {
		t.Fatalf("issues = %v, want one issue naming the unsourced entry", got.Issues)
	}
	if text := got.Issues[0].String(); !strings.HasPrefix(text, "Opportunity 2: AI for everything: ") {
		t.Errorf("String() = %q", text)
	}
}

func TestValidateOpportunityBrief_NoEntries(t *testing.T) {
	for _, brief := range []string{"", "No evidence-backed opportunities found.", "# Opportunity Brief\n\nThe market is huge."} {
		got := ValidateOpportunityBrief(brief)
		if got.Valid || got.OpportunityCount != 0 || len(got.Issues) != 1 {
			t.Errorf("ValidateOpportunityBrief(%q) = %+v, want an invalid empty brief", brief, got)
		}
	}
}

func TestValidateOpportunityBrief_SourceLinks(t *testing.T) {
	tests := []struct {
		sources string
		want    bool
	}{
		{"https://news.ycombinator.com/item?id=101", true},
		{"http://forum.selfhosted.dev/t/77", true},
		{"[thread](https://forum.selfhosted.dev/t/77),", true},
		{"<https://forum.selfhosted.dev/t/77>", true},
		{"https://example.com/thread https://forum.selfhosted.dev/t/77", true},
		{"https://forum.selfhosted.dev", false},
		{"https://forum.selfhosted.dev/", false},
		{"https://example.com/thread/1", false},
		{"https://forum.example.org/thread/1", false},
		{"https://forum.selfhosted.dev/t/...", false},
		{"https://forum.selfhosted.dev/t/…", false},
		{"https://localhost/thread/1", false},
		{"https://127.0.0.1/thread/1", false},
		{"https://", false},
		{"ftp://forum.selfhosted.dev/t/77", false},
		{"forum.selfhosted.dev/t/77", false},
		{"TBD", false},
	}
	for _, tc := range tests {
		t.Run(tc.sources, func(t *testing.T) {
			brief := "## Opportunity 1: Backups\nProblem: Restores fail.\nSources: " + tc.sources +
				"\nFit score: 7/10, backup scripts\nNext step: Publish a script."
			got := ValidateOpportunityBrief(brief)
			if got.Valid != tc.want || (got.SourcedCount == 1) != tc.want {
				t.Fatalf("result = %+v, want sourced = %v", got, tc.want)
			}
		})
	}
}

func TestValidateOpportunityBrief_LinkOutsideSourcesDoesNotCount(t *testing.T) {
	brief := strings.Replace(unsourcedOpportunity, "Launch a landing page.",
		"Copy https://github.com/acme/ledger/issues/42.\n- **Handoff:** See https://github.com/acme/ledger/issues/43.", 1)
	got := ValidateOpportunityBrief(brief)
	if got.Valid || got.SourcedCount != 0 {
		t.Fatalf("result = %+v, want links in other fields to be ignored", got)
	}
}

func TestValidateOpportunityBrief_FieldIssues(t *testing.T) {
	const (
		problem  = "- **Problem:** Clinic managers match invoices by hand every week.\n"
		fitScore = "8/10 — the documented invoice parser applies directly"
		nextStep = "- **Next step:** Ask both thread authors for a sample export.\n"
	)
	tests := []struct {
		name, old, new string
		field, message string
	}{
		{"missing problem", problem, "", BriefFieldProblem, "missing problem"},
		{"placeholder problem", problem, "- **Problem:** TBD\n", BriefFieldProblem, "missing problem"},
		{"missing next step", nextStep, "", BriefFieldNextStep, "missing next step"},
		{"template next step", nextStep, "- **Next step:** <one concrete action>\n", BriefFieldNextStep, "missing next step"},
		{"missing fit score", "- **Fit score:** " + fitScore + "\n", "", BriefFieldFitScore, "missing fit score"},
		{"fit score without number", fitScore, "high, invoice parser", BriefFieldFitScore, "not a number"},
		{"fit score above maximum", fitScore, "12/10, invoice parser", BriefFieldFitScore, "out of range"},
		{"fit score with zero maximum", fitScore, "0/0, invoice parser", BriefFieldFitScore, "out of range"},
		{"fit score without asset", fitScore, "8/10", BriefFieldFitScore, "does not name"},
		{"two problems in one entry", problem, problem + problem, BriefFieldProblem, "repeated problem"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			brief := strings.Replace(sourcedOpportunity, tc.old, tc.new, 1)
			if brief == sourcedOpportunity {
				t.Fatal("test did not change the brief")
			}
			got := ValidateOpportunityBrief(brief)
			if got.Valid || len(got.Issues) != 1 || !hasBriefIssue(got, tc.field, tc.message) {
				t.Fatalf("result = %+v, want one %s issue containing %q", got, tc.field, tc.message)
			}
		})
	}
}

// A model must not avoid validation by dropping "Opportunity" from a heading.
func TestValidateOpportunityBrief_RenamedHeadingIsStillChecked(t *testing.T) {
	renamed := strings.Replace(unsourcedOpportunity, "Opportunity 2: ", "", 1)
	got := ValidateOpportunityBrief(sourcedOpportunity + renamed)
	if got.Valid || got.OpportunityCount != 2 || got.SourcedCount != 1 {
		t.Fatalf("result = %+v, want the renamed entry to be rejected", got)
	}
}

// The labels in the bundled prompt and in the validator must stay in step.
func TestOpportunityScoutFormatMatchesValidator(t *testing.T) {
	data, err := bundledFS.ReadFile("prebuilt/opportunity-scout.md")
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse("opportunity-scout", data)
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(m.Prompt, "    ## Opportunity 1:")
	if start < 0 {
		t.Fatal("prompt has no example entry")
	}
	example, _, _ := strings.Cut(m.Prompt[start:], "\n\n")
	var lines []string
	for _, line := range strings.Split(example, "\n") {
		lines = append(lines, strings.TrimPrefix(line, "    "))
	}

	entries := parseBriefEntries(strings.Join(lines, "\n"))
	if len(entries) != 1 {
		t.Fatalf("example parsed into %d entries, want 1", len(entries))
	}
	for _, field := range requiredBriefFields {
		if len(entries[0].fields[field]) == 0 {
			t.Errorf("example entry has no %s field", field)
		}
	}
	if got := ValidateOpportunityBrief(strings.Join(lines, "\n")); got.Valid || got.SourcedCount != 0 {
		t.Errorf("unfilled template must not validate: %+v", got)
	}
}
