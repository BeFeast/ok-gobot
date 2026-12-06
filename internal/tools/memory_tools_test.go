package tools

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ok-gobot/internal/memory"
)

func TestLoadFromConfigWithOptions_RegistersMemoryV2Tools(t *testing.T) {
	tmpDir := t.TempDir()

	registry, err := LoadFromConfigWithOptions(tmpDir, &ToolsConfig{
		MemoryManager: memory.NewMemoryManager(nil, nil),
	})
	if err != nil {
		t.Fatalf("LoadFromConfigWithOptions failed: %v", err)
	}

	if _, ok := registry.Get("memory_search"); !ok {
		t.Fatal("memory_search tool is not registered")
	}
	if _, ok := registry.Get("memory_get"); !ok {
		t.Fatal("memory_get tool is not registered")
	}
	if _, ok := registry.Get("memory"); ok {
		t.Fatal("legacy memory tool should not be registered")
	}
}

func TestMemoryGetTool_ReadSectionByHeaderPath(t *testing.T) {
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "MEMORY.md")

	markdown := strings.Join([]string{
		"# Memory",
		"",
		"## Projects",
		"High-level project notes.",
		"",
		"### OK Gobot",
		"- migrate memory to v2",
		"- remove legacy save/list/forget",
		"",
		"## Personal",
		"- run 5k",
	}, "\n")

	if err := os.WriteFile(path, []byte(markdown), 0644); err != nil {
		t.Fatalf("failed to write markdown fixture: %v", err)
	}

	tool := NewMemoryGetTool(tmpDir)
	got, err := tool.Execute(context.Background(), "MEMORY.md", "Projects > OK Gobot")
	if err != nil {
		t.Fatalf("memory_get failed: %v", err)
	}

	if !strings.Contains(got, "### OK Gobot") {
		t.Fatalf("expected section heading in result, got:\n%s", got)
	}
	if strings.Contains(got, "## Personal") {
		t.Fatalf("expected section-scoped output, got:\n%s", got)
	}
}

func TestMemoryGetTool_PathTraversalBlocked(t *testing.T) {
	tmpDir := t.TempDir()

	tool := NewMemoryGetTool(tmpDir)
	if _, err := tool.Execute(context.Background(), "../outside.md"); err == nil {
		t.Fatal("expected path traversal to fail")
	}
}

func TestMemoryGetToolReadsFromOpenedSource(t *testing.T) {
	for _, source := range []string{"note.md", "extra:notes/note.md"} {
		t.Run(source, func(t *testing.T) {
			workspace, outside := symlinkWorkspace(t)
			base := workspace
			if strings.HasPrefix(source, memory.ExtraSourcePrefix) {
				base = t.TempDir()
			}
			tool := NewMemoryGetTool(workspace).WithExtraPaths([]memory.ExtraPath{{Name: "notes", Path: base}})
			path := filepath.Join(base, "note.md")
			target := filepath.Join(outside, "note.md")
			if err := os.WriteFile(path, []byte("original note"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte("outside note"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			file, err := tool.openSource(ctx, source)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if err := os.Rename(path, filepath.Join(base, "original.md")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			if got, err := io.ReadAll(file); err != nil || string(got) != "original note" {
				t.Fatalf("read from opened file = %q, %v; want original note", got, err)
			}
			if got, err := tool.Execute(ctx, source); err == nil || got != "" {
				t.Fatalf("read through escaping symlink = %q, %v; want rejection", got, err)
			}
		})
	}
}

func TestMemoryGetTool_ReadsExtraPathSource(t *testing.T) {
	soul := t.TempDir()
	vault := t.TempDir()
	if err := os.MkdirAll(filepath.Join(vault, "notes"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	body := "# Note\n\nVault content."
	if err := os.WriteFile(filepath.Join(vault, "notes", "today.md"), []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	tool := NewMemoryGetTool(soul).WithExtraPaths([]memory.ExtraPath{{
		Name:     "obsidian",
		Path:     vault,
		Patterns: []string{"**/*.md"},
		ReadOnly: true,
	}})

	got, err := tool.Execute(context.Background(), "extra:obsidian/notes/today.md")
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if !strings.Contains(got, "Vault content.") {
		t.Fatalf("unexpected body: %q", got)
	}
}

func TestMemoryGetTool_RejectsTraversalInExtraSource(t *testing.T) {
	soul := t.TempDir()
	vault := t.TempDir()

	tool := NewMemoryGetTool(soul).WithExtraPaths([]memory.ExtraPath{{
		Name: "obsidian", Path: vault, Patterns: []string{"**/*.md"}, ReadOnly: true,
	}})

	if _, err := tool.Execute(context.Background(), "extra:obsidian/../escape.md"); err == nil {
		t.Fatal("expected traversal rejection")
	}
}

func TestMemoryGetTool_UnknownExtraCollectionFails(t *testing.T) {
	soul := t.TempDir()

	tool := NewMemoryGetTool(soul) // no extras configured
	if _, err := tool.Execute(context.Background(), "extra:obsidian/notes/x.md"); err == nil {
		t.Fatal("expected unknown collection error")
	}
}

func TestMemoryGetTool_PolicyBlocksOtherUserSource(t *testing.T) {
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "memory", "users", "202", "2026-04-30.md")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("failed to create fixture dir: %v", err)
	}
	if err := os.WriteFile(path, []byte("private note"), 0644); err != nil {
		t.Fatalf("failed to write fixture: %v", err)
	}

	policy := memory.NewRecallPolicy(memory.RecallContext{UserID: 101, ChatID: 101, ChatType: "private"})
	tool := NewScopedMemoryGetTool(tmpDir, policy)
	_, err := tool.Execute(context.Background(), "memory/users/202/2026-04-30.md")
	if err == nil {
		t.Fatal("expected memory_get to deny another user's source")
	}
	if denial, ok := IsToolDenial(err); !ok || denial.Family != "memory_recall" {
		t.Fatalf("expected memory_recall denial, got %v", err)
	}
}

func TestMemoryGetTool_RedactsAllowedSource(t *testing.T) {
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "memory", "users", "101", "2026-04-30.md")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("failed to create fixture dir: %v", err)
	}
	if err := os.WriteFile(path, []byte("header\nBearer demo"), 0644); err != nil {
		t.Fatalf("failed to write fixture: %v", err)
	}

	policy := memory.NewRecallPolicy(memory.RecallContext{UserID: 101, ChatID: 101, ChatType: "private"})
	tool := NewScopedMemoryGetTool(tmpDir, policy)
	got, err := tool.Execute(context.Background(), "memory/users/101/2026-04-30.md")
	if err != nil {
		t.Fatalf("memory_get failed: %v", err)
	}
	if strings.Contains(got, "Bearer demo") || !strings.Contains(got, "Bearer ***") {
		t.Fatalf("expected redacted output, got %q", got)
	}
}
