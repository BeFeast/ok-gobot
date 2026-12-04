package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// resolveExistingPrefix resolves symlinks in the longest existing ancestor of
// p and appends the components that do not exist yet. Unlike resolving only
// the target or its parent, it also covers link/newdir/file where link points
// elsewhere and newdir does not exist. It fails closed: a dangling symlink on
// the way, or any error other than "does not exist", is an error.
func resolveExistingPrefix(p string) (string, error) {
	cur := filepath.Clean(p)
	var missing []string // components below cur, innermost first
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			parts := make([]string, 0, len(missing)+1)
			parts = append(parts, resolved)
			for i := len(missing) - 1; i >= 0; i-- {
				parts = append(parts, missing[i])
			}
			return filepath.Join(parts...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		// cur may exist as a name whose target is missing (a dangling
		// symlink): creating through it would land wherever it points.
		if _, lerr := os.Lstat(cur); lerr == nil {
			return "", fmt.Errorf("%s is a dangling symlink", cur)
		} else if !errors.Is(lerr, fs.ErrNotExist) {
			return "", lerr
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p), nil
		}
		missing = append(missing, filepath.Base(cur))
		cur = parent
	}
}

// pathWithin reports whether p equals root or lies below it (lexically).
func pathWithin(p, root string) bool {
	if p == root {
		return true
	}
	if !strings.HasSuffix(root, string(os.PathSeparator)) {
		root += string(os.PathSeparator)
	}
	return strings.HasPrefix(p, root)
}

// writeFileInRoot writes data to fullPath, which must lie inside base, through
// an os.Root opened at base. Missing directories are created inside the root.
// os.Root rejects any path that escapes base through a symlink at open time,
// so there is no gap between the containment check and the write.
func writeFileInRoot(base, fullPath string, data []byte, dirPerm, filePerm fs.FileMode) error {
	cleanBase := filepath.Clean(base)
	rel, err := filepath.Rel(cleanBase, filepath.Clean(fullPath))
	if err != nil {
		return err
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("path %q is outside %q", fullPath, base)
	}
	if err := os.MkdirAll(cleanBase, dirPerm); err != nil {
		return err
	}
	root, err := os.OpenRoot(cleanBase)
	if err != nil {
		return err
	}
	defer root.Close()
	if dir := filepath.Dir(rel); dir != "." {
		if err := root.MkdirAll(dir, dirPerm); err != nil {
			return err
		}
	}
	return root.WriteFile(rel, data, filePerm)
}
