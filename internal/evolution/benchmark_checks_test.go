package evolution

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const checkedFixture = "# Example\n\n## Description\nDo something\n\n## Checks\n" +
	"- output-contains: done\n- output-regex: '^done [0-9]+$'\n- artifact-file-exists: result/report.txt\n"

func benchmarkFixture(t *testing.T, manifest string) string {
	t.Helper()
	dir := t.TempDir()
	for name, data := range map[string]string{
		"a.md": checkedFixture, "b.md": checkedFixture,
		"legacy.md":   "# Manual\n## Scoring Rubric\nReview manually",
		"splits.yaml": manifest,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLoadBenchmarkSplits(t *testing.T) {
	dir := benchmarkFixture(t, "held_in: [b.md]\nheld_out: [a.md]")
	var warnings bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&warnings)
	got, err := LoadBenchmarkSplits(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.HeldIn) != 1 || len(got.HeldOut) != 1 || filepath.Base(got.HeldIn[0].Path) != "b.md" || filepath.Base(got.HeldOut[0].Path) != "a.md" {
		t.Fatalf("wrong split: %+v", got)
	}
	task := got.HeldIn[0]
	want := []BenchmarkCheck{{OutputContains, "done"}, {OutputRegex, "^done [0-9]+$"}, {ArtifactFileExists, "result/report.txt"}}
	if task.Name != "Example" || task.Description != "Do something" || !reflect.DeepEqual(task.Checks, want) {
		t.Fatalf("unexpected task: %+v", task)
	}
	if !strings.Contains(warnings.String(), "legacy.md without Checks") {
		t.Fatalf("missing warning: %s", warnings.String())
	}
}

func TestInvalidBenchmarkSplits(t *testing.T) {
	for _, tc := range []struct{ name, in, out, want string }{
		{"missing", "a.md, missing.md", "b.md", "unknown task"},
		{"ineligible", "legacy.md", "b.md", "has no Checks"},
		{"overlap", "a.md", "b.md, a.md", "already assigned"},
		{"duplicate", "a.md, a.md", "b.md", "already assigned"},
		{"omitted", "a.md", "b.md", "missing from both splits"},
		{"empty held in", "", "a.md, b.md", "held_in: empty split"},
		{"empty held out", "a.md, b.md", "", "held_out: empty split"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := benchmarkFixture(t, "held_in: ["+tc.in+"]\nheld_out: ["+tc.out+"]")
			if tc.name == "omitted" {
				if err := os.WriteFile(filepath.Join(dir, "extra.md"), []byte(checkedFixture), 0600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := LoadBenchmarkSplits(dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) || got.HeldIn != nil || got.HeldOut != nil {
				t.Fatalf("got %+v, %v, want error containing %q", got, err, tc.want)
			}
		})
	}
}

func TestMalformedBenchmarkChecks(t *testing.T) {
	for _, body := range []string{
		"", "[]", "null", "not a list", "- unknown: test", "- output-regex: '['",
		"- output-contains: ' '", "- output-contains: true", "- output-contains: [",
		"- artifact-file-exists: ../file", "- artifact-file-exists: /file",
		"- output-contains: ok\n  output-regex: ok", "- output-contains: ok\n- null",
		"- output-contains: ok\n---\n[]", "- output-contains: ok\n## Checks\n- output-contains: ok",
	} {
		t.Run(body, func(t *testing.T) {
			dir := benchmarkFixture(t, "held_in: [a.md]\nheld_out: [b.md]")
			if err := os.WriteFile(filepath.Join(dir, "legacy.md"), []byte("# Bad\n## Checks\n"+body), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadBenchmarkSplits(dir); err == nil || !strings.Contains(err.Error(), "legacy.md: Checks:") {
				t.Fatalf("expected explicit check error, got %v", err)
			}
		})
	}
}

func TestRepositoryBenchmarkSplits(t *testing.T) {
	got, err := LoadBenchmarkSplits(filepath.Join("..", "..", "benchmarks"))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(got.HeldIn) + len(got.HeldOut); n < 8 {
		t.Fatalf("only %d checked benchmarks", n)
	}
}
