package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ok-gobot/internal/bootstrap"
)

func TestLoaderHidesDisabledSkillsWithoutReload(t *testing.T) {
	soul := t.TempDir()
	for _, name := range []string{"alpha", "beta"} {
		dir := filepath.Join(soul, "skills", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# "+name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	disabled := map[string]bool{}
	p, err := NewPersonalityWithOptions(soul, bootstrap.LoaderOptions{
		DisabledSkills: func() map[string]bool { return disabled },
	})
	if err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		summary := p.GetSkillsSummary()
		if strings.Contains(summary, "- alpha ") != want || !strings.Contains(summary, "- beta ") {
			t.Fatalf("alpha listed should be %v: %q", want, summary)
		}
	}
	check(true)
	disabled["alpha"] = true
	check(false)
	delete(disabled, "alpha")
	check(true)
}
