package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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

func TestObsidianReadOnlyRefusesWrites(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes", "kept.md"), []byte("# Kept\n\nalpha beta"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := NewObsidianTool(dir)
	o.ReadOnly = true
	ctx := context.Background()

	if _, err := o.ExecuteJSON(ctx, map[string]string{"operation": "write", "path": "notes/new.md", "content": "x"}); !errors.Is(err, ErrObsidianReadOnly) {
		t.Fatalf("JSON write: got %v, want ErrObsidianReadOnly", err)
	}
	if _, err := o.Execute(ctx, "write", "notes/kept.md", "overwrite"); !errors.Is(err, ErrObsidianReadOnly) {
		t.Fatalf("positional write: got %v, want ErrObsidianReadOnly", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "notes", "new.md")); !os.IsNotExist(err) {
		t.Fatalf("read-only write created a file: %v", err)
	}
	got, err := o.ExecuteJSON(ctx, map[string]string{"operation": "read", "path": "notes/kept.md"})
	if err != nil || !strings.Contains(got, "alpha beta") {
		t.Fatalf("read after refused overwrite: %q, %v", got, err)
	}
	if _, err := o.ExecuteJSON(ctx, map[string]string{"operation": "list", "path": "notes"}); err != nil {
		t.Fatalf("list: %v", err)
	}

	props := o.GetSchema()["properties"].(map[string]interface{})
	enum := props["operation"].(map[string]interface{})["enum"].([]string)
	for _, op := range enum {
		if op == "write" {
			t.Fatalf("read-only schema still offers write: %v", enum)
		}
	}
	if !strings.Contains(o.Description(), "read-only") {
		t.Errorf("description does not say read-only: %q", o.Description())
	}
}

func TestObsidianSchema(t *testing.T) {
	for _, tt := range []struct {
		name     string
		readOnly bool
		ops      []string
	}{
		{name: "read-write", ops: []string{"read", "write", "list", "search"}},
		{name: "read-only", readOnly: true, ops: []string{"read", "list", "search"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tool := &ObsidianTool{ReadOnly: tt.readOnly}
			schema := tool.GetSchema()
			if schema["type"] != "object" {
				t.Fatalf("schema type = %v, want object", schema["type"])
			}
			if required := schema["required"].([]string); !slices.Equal(required, []string{"operation"}) {
				t.Errorf("required = %v, want [operation]", required)
			}
			props := schema["properties"].(map[string]interface{})
			op := props["operation"].(map[string]interface{})
			if enum := op["enum"].([]string); op["type"] != "string" || !slices.Equal(enum, tt.ops) {
				t.Errorf("operation = %v, want string enum %v", op, tt.ops)
			}

			path := props["path"].(map[string]interface{})
			desc := path["description"].(string)
			if path["type"] != "string" || !strings.Contains(desc, "required for read") ||
				!strings.Contains(desc, "Optional directory path for list") || !strings.Contains(desc, "lists the vault root") ||
				strings.Contains(desc, "and write") == tt.readOnly {
				t.Errorf("path = %v, want note requirements and list root default", path)
			}

			if tt.readOnly {
				if _, ok := props["content"]; ok {
					t.Errorf("read-only schema offers content: %v", props["content"])
				}
			} else {
				content := props["content"].(map[string]interface{})
				if content["type"] != "string" || !strings.Contains(content["description"].(string), "required for write") {
					t.Errorf("content = %v, want string required for write", content)
				}
			}

			term := props["term"].(map[string]interface{})
			if term["type"] != "string" || !strings.Contains(term["description"].(string), "required for search") {
				t.Errorf("term = %v, want string required for search", term)
			}
			limit := props["limit"].(map[string]interface{})
			if limit["type"] != "integer" || limit["minimum"] != 1 || limit["default"] != DefaultVaultSearchLimit ||
				!strings.Contains(limit["description"].(string), "Optional") {
				t.Errorf("limit = %v, want an optional positive integer with a default", limit)
			}
		})
	}
}

func TestObsidianListDefaultsToVaultRoot(t *testing.T) {
	vault := t.TempDir()
	tool := NewObsidianTool(vault)
	for _, path := range []string{"root.md", "notes/nested.md", "settings.yaml"} {
		if err := tool.WriteNote(path, "sample content"); err != nil {
			t.Fatal(err)
		}
	}

	ctx := context.Background()
	const wantRoot = "Notes in vault root:\n\n📁 notes/\n📝 root\n"
	for _, tt := range []struct {
		name   string
		args   []string
		params map[string]string
		want   string
	}{
		{"omitted path", []string{"list"}, map[string]string{"operation": "list"}, wantRoot},
		{"empty path", []string{"list", ""}, map[string]string{"operation": "list", "path": ""}, wantRoot},
		{"blank path", []string{"list", " \t"}, map[string]string{"operation": "list", "path": " \t"}, wantRoot},
		{"explicit root", []string{"list", "."}, map[string]string{"operation": "list", "path": "."}, wantRoot},
		{"subdirectory", []string{"list", "notes"}, map[string]string{"operation": "list", "path": "notes"}, "Notes in notes:\n\n📝 nested\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tool.Execute(ctx, tt.args...)
			if err != nil || got != tt.want {
				t.Errorf("Execute = %q, %v, want %q", got, err, tt.want)
			}
			got, err = tool.ExecuteJSON(ctx, tt.params)
			if err != nil || got != tt.want {
				t.Errorf("ExecuteJSON = %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}

func TestObsidianArgumentErrors(t *testing.T) {
	tool := NewObsidianTool(t.TempDir())
	ctx := context.Background()

	const (
		operationRequired = "obsidian: 'operation' is required; choose read, write, list, search"
		readPathRequired  = "obsidian read: 'path' is required; provide a vault-relative note path"
		writePathRequired = "obsidian write: 'path' is required; provide a vault-relative note path"
		contentRequired   = "obsidian write: 'content' is required; provide the full note text"
		termRequired      = "obsidian search: 'term' is required; provide a non-empty search query"
	)

	for _, tt := range []struct {
		name   string
		args   []string
		params map[string]string
		want   string
	}{
		{"missing operation", nil, nil, operationRequired},
		{"blank operation", []string{"  "}, map[string]string{"operation": "  "}, operationRequired},
		{"unknown operation", []string{"delete"}, map[string]string{"command": "delete"}, `obsidian: unknown operation "delete"; choose read, write, list, search`},
		{"missing read path", []string{"read"}, map[string]string{"operation": "read"}, readPathRequired},
		{"empty read path", []string{"read", ""}, map[string]string{"operation": "read", "path": ""}, readPathRequired},
		{"missing write path", []string{"write"}, map[string]string{"operation": "write"}, writePathRequired},
		{"blank write path", []string{"write", " ", "text"}, map[string]string{"operation": "write", "path": " ", "content": "text"}, writePathRequired},
		{"missing write content", []string{"write", "note.md"}, map[string]string{"operation": "write", "path": "note.md"}, contentRequired},
		{"blank write content", []string{"write", "note.md", " \n"}, map[string]string{"operation": "write", "path": "note.md", "content": " \n"}, contentRequired},
		{"missing search term", []string{"search"}, map[string]string{"operation": "search"}, termRequired},
		{"blank search term", []string{"search", " \t"}, map[string]string{"operation": "search", "query": " \t"}, termRequired},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := tool.Execute(ctx, tt.args...); err == nil || err.Error() != tt.want {
				t.Errorf("Execute error = %v, want %q", err, tt.want)
			}
			if _, err := tool.ExecuteJSON(ctx, tt.params); err == nil || err.Error() != tt.want {
				t.Errorf("ExecuteJSON error = %v, want %q", err, tt.want)
			}
		})
	}

	if _, err := tool.Execute(ctx, "search", "one", "two"); err == nil || err.Error() != "obsidian search: pass 'term' as a single argument" {
		t.Errorf("extra positional argument error = %v", err)
	}
	for _, limit := range []string{"many", "1.5", "0", "-1"} {
		_, err := tool.ExecuteJSON(ctx, map[string]string{"operation": "search", "term": "example", "limit": limit})
		if err == nil || !strings.Contains(err.Error(), "invalid 'limit'") || !strings.Contains(err.Error(), "positive integer") {
			t.Errorf("limit %q error = %v, want positive integer guidance", limit, err)
		}
	}
	if _, err := tool.ExecuteJSON(ctx, map[string]string{"operation": "list", "folder": "notes"}); err == nil ||
		err.Error() != `obsidian list: unknown argument "folder"; use operation, path, term, limit, content` {
		t.Errorf("unknown argument error = %v", err)
	}

	tool.ReadOnly = true
	if _, err := tool.Execute(ctx, "delete"); err == nil || err.Error() != `obsidian: unknown operation "delete"; choose read, list, search` {
		t.Errorf("read-only unknown operation error = %v", err)
	}
	if _, err := tool.Execute(ctx, "write"); !errors.Is(err, ErrObsidianReadOnly) {
		t.Errorf("read-only incomplete write error = %v, want ErrObsidianReadOnly", err)
	}
}
