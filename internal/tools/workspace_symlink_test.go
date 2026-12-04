package tools

import (
	"os"
	"path/filepath"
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
	roots := []string{root}
	if isPathInRoots(filepath.Join(root, "link", "newdir", "file.txt"), roots) {
		t.Error("filesystem_roots accepted a path that escapes through a symlink")
	}
	if !isPathInRoots(filepath.Join(root, "newdir", "file.txt"), roots) {
		t.Error("filesystem_roots rejected a plain new path inside the root")
	}
	assertOutsideEmpty(t, outside)
}
