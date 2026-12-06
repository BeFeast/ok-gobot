package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// symlinkWorkspace returns a workspace root containing link -> outside.
func symlinkWorkspace(t *testing.T) (root, outside string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "root")
	outside = filepath.Join(base, "outside")
	for _, d := range []string{root, outside} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	return root, outside
}

func assertOutsideEmpty(t *testing.T, outside string) {
	t.Helper()
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("files were created outside the root: %v", entries)
	}
}

func TestFileToolWriteRejectsSymlinkIntoMissingDirs(t *testing.T) {
	root, outside := symlinkWorkspace(t)
	ft := &FileTool{BasePath: root}
	for _, p := range []string{"link/file.txt", "link/newdir/file.txt", "link/a/b/file.txt"} {
		if err := ft.Write(p, "x"); err == nil {
			t.Errorf("Write(%q) succeeded through a symlink out of the workspace", p)
		}
	}
	assertOutsideEmpty(t, outside)
}

func TestFileToolWriteRejectsDanglingSymlink(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(base, "missing")
	if err := os.Symlink(missing, filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}
	ft := &FileTool{BasePath: root}
	if err := ft.Write("dangling/newdir/file.txt", "x"); err == nil {
		t.Error("Write through a dangling symlink succeeded")
	}
	if _, err := os.Lstat(missing); err == nil {
		t.Error("the dangling symlink target was created")
	}
}

func TestFileToolWriteStillCreatesNestedDirs(t *testing.T) {
	root := t.TempDir()
	ft := &FileTool{BasePath: root}
	if err := ft.Write("a/b/c.txt", "hello"); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "a", "b", "c.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("read back = %q, %v", got, err)
	}
}

func TestObsidianWriteNoteRejectsSymlinkIntoMissingDirs(t *testing.T) {
	root, outside := symlinkWorkspace(t)
	o := NewObsidianTool(root)
	if err := o.WriteNote("link/newdir/file.txt", "x"); err == nil {
		t.Error("WriteNote succeeded through a symlink out of the vault")
	}
	assertOutsideEmpty(t, outside)
}

func TestIsPathInRootsResolvesSymlinks(t *testing.T) {
	root, outside := symlinkWorkspace(t)
	roots := resolveFilesystemRoots([]string{root})
	if isPathInRoots(filepath.Join(root, "link", "newdir", "file.txt"), roots) {
		t.Error("filesystem_roots accepted a path that escapes through a symlink")
	}
	if !isPathInRoots(filepath.Join(root, "newdir", "file.txt"), roots) {
		t.Error("filesystem_roots rejected a plain new path inside the root")
	}
	assertOutsideEmpty(t, outside)
}

func TestFilesystemRootsThroughSymlink(t *testing.T) {
	workspace := t.TempDir()
	current := filepath.Join(workspace, "current")
	release := filepath.Join(workspace, "releases", "v2")
	for _, dir := range []string{release, filepath.Join(workspace, "sibling")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("note\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join("releases", "v2"), current); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "sibling", "note.txt"), filepath.Join(release, "escape.txt")); err != nil {
		t.Fatal(err)
	}

	registry := NewRegistry()
	registry.Register(&FileTool{BasePath: workspace})
	guarded := ApplyPolicy(registry, &CapabilityPolicy{FilesystemRoots: []string{current}})
	ctx := context.Background()
	for _, path := range []string{"current/note.txt", filepath.Join(current, "note.txt"), filepath.Join(release, "note.txt")} {
		if got, err := guarded.Execute(ctx, "file", "read", path); err != nil || got != "note\n" {
			t.Errorf("read %q = %q, %v; want note", path, got, err)
		}
	}
	for _, path := range []string{"current/escape.txt", filepath.Join(current, "escape.txt")} {
		_, err := guarded.Execute(ctx, "file", "read", path)
		if denial, ok := IsToolDenial(err); !ok || denial.Family != "filesystem" {
			t.Errorf("read %q returned %v; want filesystem denial", path, err)
		}
	}

	// A broken configured root must not become an unrestricted policy.
	broken := filepath.Join(workspace, "broken")
	if err := os.Symlink("missing", broken); err != nil {
		t.Fatal(err)
	}
	guarded = ApplyPolicy(registry, &CapabilityPolicy{FilesystemRoots: []string{broken}})
	for _, path := range []string{"current/note.txt", filepath.Join(current, "note.txt")} {
		_, err := guarded.Execute(ctx, "file", "read", path)
		if denial, ok := IsToolDenial(err); !ok || denial.Family != "filesystem" {
			t.Errorf("read %q with a broken root returned %v; want filesystem denial", path, err)
		}
	}
}

func TestObsidianReadOnlyUsesFinalNotePathInsideVault(t *testing.T) {
	vault, outside := symlinkWorkspace(t)
	const query = "unique-private-content"
	privateNote := filepath.Join(outside, "private.md")
	if err := os.WriteFile(privateNote, []byte(query), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "outside", "private.md"), filepath.Join(vault, "linked.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, "local.md"), []byte(query), 0o600); err != nil {
		t.Fatal(err)
	}

	tool := NewObsidianTool(vault)
	tool.ReadOnly = true
	for _, path := range []string{"linked", "linked.md", "link/private"} {
		if got, err := tool.ReadNote(path); err == nil || got != "" {
			t.Errorf("ReadNote(%q) = %q, %v; want denial", path, got, err)
		}
	}
	if got, err := tool.ReadNote("local"); err != nil || got != query {
		t.Fatalf("ReadNote(local) = %q, %v", got, err)
	}
	result, err := tool.SearchNotes(context.Background(), query, 10)
	if err != nil {
		t.Fatal(err)
	}
	if notes := result.Notes(); len(notes) != 1 || notes[0] != "local" {
		t.Fatalf("search notes = %v; want only local", notes)
	}
}

func TestFileToolWritesThroughAbsoluteInRootSymlink(t *testing.T) {
	workspace := t.TempDir()
	target := filepath.Join(workspace, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(workspace, "link")); err != nil {
		t.Fatal(err)
	}
	tool := &FileTool{BasePath: workspace}
	if err := tool.Write("link/newdir/file.txt", "hello"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(target, "newdir", "file.txt")); err != nil || string(got) != "hello" {
		t.Fatalf("new file = %q, %v", got, err)
	}
}

func TestRootedFileReadAfterPathReplacement(t *testing.T) {
	workspace, outside := symlinkWorkspace(t)
	for _, dir := range []string{workspace, outside} {
		if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("original"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, path, err := openWorkspacePath(context.Background(), "file", workspace, "note.txt", false)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Remove(filepath.Join(workspace, "note.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "note.txt"), filepath.Join(workspace, "note.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := root.ReadFile(path); err == nil {
		t.Fatal("rooted read accepted a symlink that replaced the validated file")
	}
}

func TestWorkspaceWritesAfterPathReplacement(t *testing.T) {
	const diff = "@@ -1 +1 @@\n-old\n+new\n"
	for _, toolName := range []string{"file", "patch"} {
		t.Run(toolName, func(t *testing.T) {
			workspace, outside := symlinkWorkspace(t)
			for _, dir := range []string{workspace, outside} {
				if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("old\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			called := false
			swap := func(_ *os.Root, _ string) error {
				t.Helper()
				called = true
				path := filepath.Join(workspace, "SKILL.md")
				if err := os.Rename(path, filepath.Join(workspace, "original.md")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(outside, "SKILL.md"), path); err != nil {
					t.Fatal(err)
				}
				return nil
			}

			switch toolName {
			case "file":
				tool := &FileTool{BasePath: workspace, VersionSaveFunc: swap}
				if err := tool.Write("SKILL.md", "new\n"); err == nil {
					t.Fatal("file write accepted the replaced path")
				}
			case "patch":
				tool := &PatchTool{BasePath: workspace, VersionSaveFunc: swap}
				if _, err := tool.Execute(context.Background(), "SKILL.md", diff); err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(filepath.Join(workspace, "original.md"))
				if err != nil || string(got) != "new\n" {
					t.Fatalf("patched file = %q, %v", got, err)
				}
			}

			got, err := os.ReadFile(filepath.Join(outside, "SKILL.md"))
			if !called || err != nil || string(got) != "old\n" {
				t.Fatalf("hook called = %v, outside file = %q, %v", called, got, err)
			}
		})
	}
}

func TestFilesystemRootScopesRelativeFilePatchAndGrep(t *testing.T) {
	workspace := t.TempDir()
	for _, dir := range []string{"allowed", "sibling"} {
		if err := os.Mkdir(filepath.Join(workspace, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workspace, dir, "note.txt"), []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join("..", "sibling", "note.txt"), filepath.Join(workspace, "allowed", "link.txt")); err != nil {
		t.Fatal(err)
	}
	registry := NewRegistry()
	registry.Register(&FileTool{BasePath: workspace})
	registry.Register(NewPatchTool(workspace))
	registry.Register(NewSearchFileTool(workspace))
	guarded := ApplyPolicy(registry, &CapabilityPolicy{FilesystemRoots: []string{filepath.Join(workspace, "allowed")}})
	ctx := context.Background()

	for _, call := range [][]string{
		{"file", "read", "sibling/note.txt"},
		{"file", "write", "sibling/new.txt", "outside"},
		{"file", "read", "allowed/link.txt"},
		{"grep", "old", "sibling"},
		{"grep", "old"},
	} {
		if _, err := guarded.Execute(ctx, call[0], call[1:]...); err == nil {
			t.Errorf("%v succeeded outside the policy root", call)
		} else if denial, ok := IsToolDenial(err); !ok || denial.Family != "filesystem" {
			t.Errorf("%v returned %v; want filesystem denial", call, err)
		}
	}

	patch, _ := guarded.Get("patch")
	patchJSON := patch.(jsonExecutor)
	const diff = "@@ -1 +1 @@\n-old\n+updated\n"
	if _, err := patchJSON.ExecuteJSON(ctx, map[string]string{"path": "sibling/note.txt", "content": diff}); err == nil {
		t.Fatal("patch succeeded outside the policy root")
	}
	if _, err := patchJSON.ExecuteJSON(ctx, map[string]string{"path": "allowed/note.txt", "content": diff}); err != nil {
		t.Fatal(err)
	}
	grep, _ := guarded.Get("grep")
	got, err := grep.(jsonExecutor).ExecuteJSON(ctx, map[string]string{"pattern": "old|updated", "directory": "allowed"})
	if err != nil || !strings.Contains(got, "allowed/note.txt") || strings.Contains(got, "link.txt") {
		t.Fatalf("grep allowed = %q, %v; want only allowed/note.txt", got, err)
	}
	if got, err := guarded.Execute(ctx, "file", "read", "allowed/note.txt"); err != nil || got != "updated\n" {
		t.Fatalf("read allowed = %q, %v", got, err)
	}
	if err := os.Rename(filepath.Join(workspace, "allowed"), filepath.Join(workspace, "old-allowed")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sibling", filepath.Join(workspace, "allowed")); err != nil {
		t.Fatal(err)
	}
	if _, err := guarded.Execute(ctx, "file", "read", "allowed/note.txt"); err == nil {
		t.Fatal("a symlink replacing the policy root broadened access")
	}

}
