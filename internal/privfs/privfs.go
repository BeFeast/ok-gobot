// Package privfs creates and checks owner-only directories for bot-private
// runtime state (temp media, inboxes, backups).
package privfs

import (
	"fmt"
	"io/fs"
	"os"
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

// TightenFile sets an existing file to owner-only (0600). Missing files are
// ignored, so callers can pass optional paths such as SQLite sidecars.
func TightenFile(path string) error {
	err := os.Chmod(path, FileMode)
	if err != nil && os.IsNotExist(err) {
		return nil
	}
	return err
}
