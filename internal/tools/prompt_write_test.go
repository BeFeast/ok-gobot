package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ok-gobot/internal/untrusted"
)

func TestTaintedWorkspaceProtectsPromptFiles(t *testing.T) {
	ctx := untrusted.WithRun(context.Background())
	untrusted.Mark(ctx)
	base := t.TempDir()
	file := &FileTool{BasePath: base}
	patch := NewPatchTool(base)
	const diff = "@@ -1 +1 @@\n-original\n+updated\n"
	paths := append(promptFiles[:len(promptFiles):len(promptFiles)], "memory/daily.md", "skills/example/SKILL.md")
	for _, path := range paths {
		if err := file.Write(path, "original\n"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("SOUL.md", filepath.Join(base, "alias.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(base, "MEMORY.md"), filepath.Join(base, "hardlink.md")); err != nil {
		t.Fatal(err)
	}
	if err := file.Write("linked-note.md", "original\n"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../linked-note.md", filepath.Join(base, "memory", "linked.md")); err != nil {
		t.Fatal(err)
	}
	for _, path := range append(paths, "alias.md", "hardlink.md", "linked-note.md") {
		for _, err := range []error{file.write(ctx, path, "updated\n"), patch.applyPatch(ctx, path, diff)} {
			if _, denied := IsToolDenial(err); !denied {
				t.Errorf("expected denial for %s, got %v", path, err)
			}
		}
		if got, err := file.Read(path); err != nil || got != "original\n" {
			t.Errorf("protected file %s changed: %q, %v", path, got, err)
		}
	}
	if err := patch.applyPatch(context.Background(), "SOUL.md", diff); err != nil {
		t.Fatalf("clean patch rejected: %v", err)
	}
	if err := file.write(ctx, "notes.txt", "original\n"); err != nil {
		t.Fatalf("tainted write to ordinary file rejected: %v", err)
	}
	if err := patch.applyPatch(ctx, "notes.txt", diff); err != nil {
		t.Fatalf("tainted patch to ordinary file rejected: %v", err)
	}
}

func TestAttachmentFileReadMarksRun(t *testing.T) {
	ctx := untrusted.WithRun(context.Background())
	file := &FileTool{BasePath: t.TempDir()}
	if err := file.Write("inbox/example.txt", "Sample "+untrusted.CloseTag); err != nil {
		t.Fatal(err)
	}
	got, err := file.read(ctx, "inbox/example.txt")
	if err != nil || !untrusted.Present(got) || strings.Count(got, untrusted.CloseTag) != 1 || !untrusted.Seen(ctx) {
		t.Fatalf("unmarked attachment: %q, %v", got, err)
	}
}
