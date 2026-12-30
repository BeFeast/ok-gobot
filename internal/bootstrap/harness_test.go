package bootstrap

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestHarnessDefaultPrompt(t *testing.T) {
	dir := t.TempDir()
	if _, err := Scaffold(dir); err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(filepath.Join(dir, harnessFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(doc) != defaultHarness {
		t.Fatal("unexpected scaffold harness")
	}
	if err := ValidateHarnessDoc(string(doc)); err != nil {
		t.Fatal(err)
	}
	l, err := NewLoader(dir)
	if err != nil {
		t.Fatal(err)
	}
	golden, err := os.ReadFile("testdata/harness.golden")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.NewReplacer("{{os}}", runtime.GOOS, "{{arch}}", runtime.GOARCH).Replace(string(golden))
	got := BuildPrompt(l, nil, PromptOptions{Now: func() time.Time { return time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC) }})
	if got != want {
		t.Fatalf("default prompt differs from golden:\n%s", got)
	}
}

func TestValidateHarnessDoc(t *testing.T) {
	for name, doc := range map[string]string{
		"empty":     "",
		"unknown":   defaultHarness + "\n## Unknown\ntext",
		"duplicate": defaultHarness + "\n## Execution\ntext",
		"missing":   strings.Split(defaultHarness, "## Output discipline")[0],
		"blank":     strings.Split(defaultHarness, "## Output discipline")[0] + "## Output discipline\n  ",
		"oversized": defaultHarness + strings.Repeat("x", maxHarnessBytes),
		"preamble":  "text\n" + defaultHarness,
		"nested":    defaultHarness + "\n### Unknown\ntext",
	} {
		if ValidateHarnessDoc(doc) == nil {
			t.Errorf("accepted %s document", name)
		}
	}
}

func TestHarnessFallback(t *testing.T) {
	var buf bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&buf)
	dir := t.TempDir()
	for _, doc := range []string{"", "## Unknown\ntext", defaultHarness + strings.Repeat("x", maxHarnessBytes)} {
		if doc != "" {
			writeWatcherFile(t, filepath.Join(dir, harnessFile), doc)
		}
		buf.Reset()
		l, err := NewLoader(dir)
		if err != nil {
			t.Fatal(err)
		}
		if l.Files[harnessFile] != defaultHarness || !strings.Contains(buf.String(), "WARNING: HARNESS.md") {
			t.Fatalf("expected fallback with warning, got %q", buf.String())
		}
	}
}

func TestHarnessWatcher(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, harnessFile)
	writeWatcherFile(t, path, defaultHarness)
	l, err := NewLoader(dir)
	if err != nil {
		t.Fatal(err)
	}
	changed := make(chan struct{}, 1)
	w, err := NewWatcher(dir, func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	writeWatcherFile(t, path, strings.Replace(defaultHarness, "Check the requested outcome", "Inspect the artifact", 1))
	select {
	case <-changed:
	case <-time.After(4 * time.Second):
		t.Fatal("no HARNESS.md event")
	}
	if err := l.Reload(); err != nil {
		t.Fatal(err)
	}
	got := BuildPrompt(l, nil, PromptOptions{})
	if !strings.Contains(got, "Inspect the artifact") || strings.Contains(got, "Check the requested outcome") {
		t.Fatal("prompt did not pick up edit")
	}
}
