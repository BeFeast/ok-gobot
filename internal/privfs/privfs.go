// Package privfs creates and checks owner-only directories for bot-private
// runtime state (temp media, inboxes, backups).
package privfs

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

// DirMode and FileMode are the modes for bot-private directories and files.
const (
	DirMode  fs.FileMode = 0o700
	FileMode fs.FileMode = 0o600
)

// EnsureDir creates path (and missing parents) with mode 0700 and then checks
// the final directory: it must be a real directory (not a symlink), owned by
// the current user, with no group or other permission bits. A directory that
// another local user pre-created under a fixed name is refused instead of
// being reused. One of our own left at a wider mode by an older release is
// narrowed to 0700.
func EnsureDir(path string) error {
	if err := os.MkdirAll(path, DirMode); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil && info.IsDir() && info.Mode()&fs.ModeSymlink == 0 &&
		ownedByCurrentUser(info) && info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(path, DirMode); err != nil {
			return fmt.Errorf("narrow private directory %s to 0700: %w", path, err)
		}
	}
	return CheckDir(path)
}

// CheckDir verifies that path is an owner-only directory owned by the current
// user, without creating anything.
func CheckDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("refusing private directory %s: it is a symlink", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("refusing private directory %s: not a directory", path)
	}
	if !ownedByCurrentUser(info) {
		return fmt.Errorf("refusing private directory %s: not owned by the current user", path)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("refusing private directory %s: mode %#o has group or other bits (expected 0700)", path, perm)
	}
	return nil
}

// UserTempPath names a directory under the system temp directory for the
// effective user. Call EnsureDir before writing to it.
func UserTempPath(name string) string {
	return filepath.Join(os.TempDir(), name+"-"+strconv.Itoa(os.Geteuid()))
}

// TightenFile restricts an owned regular file with group/other access to 0600.
// Missing files, symlinks and files owned by another user are skipped.
func TightenFile(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !needsTightening(info) {
		return nil
	}

	f, err := openForModeChange(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, current) || !needsTightening(current) {
		return nil
	}
	return f.Chmod(FileMode)
}

func needsTightening(info fs.FileInfo) bool {
	return info.Mode().IsRegular() && info.Mode().Perm()&0o077 != 0 && ownedByCurrentUser(info)
}
