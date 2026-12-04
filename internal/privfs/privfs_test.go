//go:build unix

package privfs

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

func TestEnsureDirCreatesOwnerOnly(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)

	dir := filepath.Join(t.TempDir(), "a", "b")
	if err := EnsureDir(dir); err != nil {
		t.Fatalf("EnsureDir: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("mode = %#o, want 0700", got)
	}
}

// A directory of our own left 0755/0777 by an older release is narrowed, not
// refused, so existing installs keep their inbox. CheckDir alone still refuses.
func TestEnsureDirNarrowsOwnOpenDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "inbox")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := CheckDir(dir); err == nil {
		t.Fatal("CheckDir accepted a 0777 directory")
	}
	if err := EnsureDir(dir); err != nil {
		t.Fatalf("EnsureDir on our own 0777 directory: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("mode after EnsureDir = %#o, want 0700", got)
	}
}

func TestEnsureDirRefusesSymlink(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(link); err == nil {
		t.Fatal("EnsureDir accepted a symlink")
	}
}

func TestTightenFileIgnoresMissing(t *testing.T) {
	if err := TightenFile(filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Fatalf("TightenFile(missing) = %v", err)
	}
}

func TestUserTempPathIncludesEffectiveUID(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	for _, name := range []string{"okgobot-images", "okgobot-inline-images", "okgobot-media"} {
		want := filepath.Join(dir, name+"-"+strconv.Itoa(os.Geteuid()))
		if got := UserTempPath(name); got != want {
			t.Errorf("UserTempPath(%q) = %q; want %q", name, got, want)
		}
	}
}
