package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestObsidianToolKeepsExplicitExtensionsAndSupportsSearch(t *testing.T) {
	vault := t.TempDir()
	tool := NewObsidianTool(vault)

	if err := tool.WriteNote("routing/config.yaml", "routes:\n  ai: AI/Resources/Topics"); err != nil {
		t.Fatalf("WriteNote yaml: %v", err)
	}
	if _, err := os.Stat(filepath.Join(vault, "routing", "config.yaml")); err != nil {
		t.Fatalf("explicit extension was not preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(vault, "routing", "config.yaml.md")); !os.IsNotExist(err) {
		t.Fatalf("unexpected .md suffix file: %v", err)
	}
	yamlData, err := os.ReadFile(filepath.Join(vault, "routing", "config.yaml"))
	if err != nil {
		t.Fatalf("read yaml: %v", err)
	}
	if string(yamlData) != "routes:\n  ai: AI/Resources/Topics" {
		t.Fatalf("yaml content was rewritten: %q", yamlData)
	}

	if err := tool.WriteNote("Topics/agent-memory", "Agent memory notes"); err != nil {
		t.Fatalf("WriteNote markdown: %v", err)
	}
	result, err := tool.Execute(context.Background(), "search", "Agent memory")
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if !strings.Contains(filepath.ToSlash(result), "Topics/agent-memory") {
		t.Fatalf("search result = %q", result)
	}
}

func TestObsidianToolRequiresExplicitVault(t *testing.T) {
	tool := NewObsidianTool("")
	if _, err := tool.ReadNote("note"); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("ReadNote error = %v", err)
	}
}

func TestLoadFromConfigRegistersOnlyConfiguredObsidianVault(t *testing.T) {
	workspace := t.TempDir()
	registry, err := LoadFromConfigWithOptions(workspace, &ToolsConfig{})
	if err != nil {
		t.Fatalf("LoadFromConfigWithOptions: %v", err)
	}
	if _, ok := registry.Get("obsidian"); ok {
		t.Fatal("obsidian tool registered without explicit vault")
	}

	vault := t.TempDir()
	registry, err = LoadFromConfigWithOptions(workspace, &ToolsConfig{ObsidianVaultDir: vault})
	if err != nil {
		t.Fatalf("LoadFromConfigWithOptions configured: %v", err)
	}
	registered, ok := registry.Get("obsidian")
	if !ok {
		t.Fatal("obsidian tool was not registered")
	}
	tool, ok := registered.(*ObsidianTool)
	if !ok || tool.VaultPath != vault {
		t.Fatalf("registered tool = %#v", registered)
	}
}

func TestObsidianExecuteJSON(t *testing.T) {
	dir := t.TempDir()
	o := NewObsidianTool(dir)
	ctx := context.Background()

	// write with named params — the exact call shape that failed 13x on 2026-08-21
	out, err := o.ExecuteJSON(ctx, map[string]string{
		"operation": "write",
		"path":      "notes/test.md",
		"content":   "# Hello\n\nmulti word content, no positional mangling",
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if !strings.Contains(out, "notes/test.md") {
		t.Errorf("write ack missing path: %q", out)
	}

	got, err := o.ExecuteJSON(ctx, map[string]string{"operation": "read", "path": "notes/test.md"})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(got, "multi word content") {
		t.Errorf("read content wrong: %q", got)
	}

	// alias params must work too (command/query)
	if _, err := o.ExecuteJSON(ctx, map[string]string{"command": "search", "query": "Hello"}); err != nil {
		t.Fatalf("search via aliases: %v", err)
	}

	// missing operation → actionable error, not usage soup
	if _, err := o.ExecuteJSON(ctx, map[string]string{"path": "x.md"}); err == nil {
		t.Error("expected error without operation")
	}
}

func TestObsidianWriteRefusesNewTopLevelFolderInFixedLayoutVault(t *testing.T) {
	vault := t.TempDir()
	for _, dir := range []string{"@Schema", "inbox", "state"} {
		if err := os.MkdirAll(filepath.Join(vault, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(vault, "@Schema", "layout.yaml"), []byte("version: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tool := NewObsidianTool(vault)

	for _, path := range []string{"AI/Resources/Topics/repo-list.md", "/Dev/Resources/Research/x"} {
		err := tool.WriteNote(path, "body")
		if err == nil || !strings.Contains(err.Error(), "fixed layout") {
			t.Fatalf("WriteNote(%q) err = %v, want fixed-layout refusal", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(vault, "AI")); !os.IsNotExist(err) {
		t.Fatalf("refused write still created a folder: %v", err)
	}

	for _, path := range []string{"inbox/repo-list.md", "state/ai/common/repo-list.md"} {
		if err := tool.WriteNote(path, "body"); err != nil {
			t.Fatalf("WriteNote(%q): %v", path, err)
		}
	}
}
