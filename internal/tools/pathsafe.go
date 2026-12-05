package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"ok-gobot/internal/untrusted"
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

// openCanonicalRoot pins each component of a canonical directory path. Opening
// a subdirectory can follow a relative symlink within its parent, so compare the
// opened directory with the one observed by Lstat before using it as a boundary.
func openCanonicalRoot(path string, create bool) (*os.Root, error) {
	volume := filepath.VolumeName(path) + string(os.PathSeparator)
	root, err := os.OpenRoot(volume)
	if err != nil {
		return nil, err
	}
	for _, name := range strings.Split(strings.TrimPrefix(path, volume), string(os.PathSeparator)) {
		if name == "" {
			continue
		}
		next, err := openRootComponent(root, name, create)
		root.Close()
		if err != nil {
			return nil, err
		}
		root = next
	}
	return root, nil
}

func openRootComponent(parent *os.Root, name string, create bool) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) && create {
		if err := parent.Mkdir(name, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		info, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("root component %q is not a directory", name)
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, fmt.Errorf("root component %q changed while opening", name)
	}
	return root, nil
}

// openWorkspacePath anchors operations at the intersection of the workspace and
// filesystem policy. Resolve in-root symlinks to handle absolute link targets,
// then use only the relative resolved path under the opened root.
func openWorkspacePath(ctx context.Context, tool, base, path string, create bool) (*os.Root, string, error) {
	return openWorkspaceTarget(ctx, tool, base, path, create, false)
}

func openWorkspaceWritePath(ctx context.Context, tool, base, path string, create bool) (*os.Root, string, error) {
	return openWorkspaceTarget(ctx, tool, base, path, create, untrusted.Seen(ctx))
}

func openWorkspaceTarget(ctx context.Context, tool, base, path string, create, protectPrompt bool) (*os.Root, string, error) {
	fullPath := path
	if !filepath.IsAbs(path) && base != "" {
		fullPath = filepath.Join(base, path)
	}
	fullPath, err := filepath.Abs(fullPath)
	if err != nil {
		return nil, "", err
	}

	if base == "" {
		base = filepath.VolumeName(fullPath) + string(os.PathSeparator)
	}
	base, err = filepath.Abs(base)
	if err != nil {
		return nil, "", err
	}
	if !pathWithin(fullPath, base) {
		return nil, "", fmt.Errorf("path %q is outside allowed directory %q", path, base)
	}
	resolvedBase, err := resolveExistingPrefix(base)
	if err != nil {
		return nil, "", err
	}
	resolvedPath, err := resolveExistingPrefix(fullPath)
	if err != nil {
		return nil, "", fmt.Errorf("path %q cannot be resolved safely: %w", path, err)
	}
	if !pathWithin(resolvedPath, resolvedBase) {
		return nil, "", fmt.Errorf("path %q resolves outside allowed directory %q (symlink escape)", path, base)
	}
	if protectPrompt && protectedPromptPath(base, fullPath, resolvedBase, resolvedPath) {
		return nil, "", promptWriteDenial(tool)
	}

	boundary, err := filesystemBoundary(ctx, tool, base, resolvedBase, resolvedPath)
	if err != nil {
		return nil, "", err
	}
	rel, err := filepath.Rel(boundary, resolvedPath)
	if err != nil {
		return nil, "", err
	}
	root, err := openCanonicalRoot(boundary, create)
	return root, rel, err
}

func writeRootFile(root *os.Root, rel string, data []byte) error {
	if err := root.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
		return err
	}
	return root.WriteFile(rel, data, 0o644)
}
