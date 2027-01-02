package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// SourceRoot maps stored source names back to files: a name is LabelPrefix
// followed by the slash-separated path below Path.
type SourceRoot struct {
	Path        string
	LabelPrefix string
}

// ManagedRoot is the SourceRoot of the built-in workspace memory.
func ManagedRoot(rootPath string) SourceRoot {
	if abs, err := filepath.Abs(rootPath); err == nil {
		rootPath = abs
	}
	return SourceRoot{Path: rootPath}
}

// base is the directory that has to be available before a missing source can
// count as deleted. memory/ may be a mount or a symlink of its own.
func (r SourceRoot) base(source string) string {
	if r.LabelPrefix == "" && strings.HasPrefix(source, "memory/") {
		return filepath.Join(r.Path, "memory")
	}
	return r.Path
}

// Unreachable reports whether a source has no file although nothing shows that
// it was deleted: indexing it now would drop its rows.
func (r SourceRoot) Unreachable(source ManagedSource) bool {
	_, err := os.Stat(source.Path)
	return isGone(err) && (behindBrokenLink(source.Path) || !hasVisibleEntries(r.base(source.RelativePath)))
}

// Root is the SourceRoot of an extra-path collection.
func (e ExtraPath) Root() SourceRoot {
	return SourceRoot{Path: e.Path, LabelPrefix: ExtraSourcePrefix + e.Name + "/"}
}

// RemoveDeletedSources drops the indexed files of root that are gone from
// disk, for example because they were deleted while the bot was not running.
// It sends no requests.
//
// Embedding a collection again can take days, so files that may only be out of
// reach keep their rows: those of an empty or missing root (or memory/
// directory), as an unmounted one looks, all files of a collection when none is
// left, and those behind a broken symlink. An unmounted directory deeper inside
// a collection is not recognised.
func (i *Indexer) RemoveDeletedSources(ctx context.Context, root SourceRoot) (int, error) {
	if root.LabelPrefix != "" {
		return i.removeDeleted(ctx, root, root.LabelPrefix, true)
	}
	notes, err := i.removeDeleted(ctx, root, "memory/", true)
	main, mainErr := i.removeDeleted(ctx, root, "MEMORY.md", false)
	return notes + main, errors.Join(err, mainErr)
}

// RemoveDeletedDirectory does the same for one directory below root.
func (i *Indexer) RemoveDeletedDirectory(ctx context.Context, root SourceRoot, dir string) (int, error) {
	rel, err := filepath.Rel(root.Path, dir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return 0, err
	}
	rel = filepath.ToSlash(rel)
	if root.LabelPrefix == "" && rel != "memory" && !strings.HasPrefix(rel, "memory/") {
		return 0, nil
	}
	return i.removeDeleted(ctx, root, root.LabelPrefix+rel+"/", false)
}

// removeDeleted checks the source called name or, when name ends in a slash,
// everything below it. With keepLast set, it removes nothing when no file is
// left. The base directory is checked after the files were found missing.
func (i *Indexer) removeDeleted(ctx context.Context, root SourceRoot, name string, keepLast bool) (int, error) {
	if i == nil || i.store == nil {
		return 0, fmt.Errorf("indexer is not fully configured")
	}
	stored, err := i.storedSources(ctx, name)
	if err != nil {
		return 0, err
	}
	var missing []ManagedSource
	for _, source := range stored {
		path := filepath.Join(root.Path, filepath.FromSlash(strings.TrimPrefix(source, root.LabelPrefix)))
		if _, err := os.Stat(path); isGone(err) && !behindBrokenLink(path) {
			missing = append(missing, ManagedSource{Path: path, RelativePath: source})
		}
	}
	if len(missing) == 0 || keepLast && len(missing) == len(stored) || !hasVisibleEntries(root.base(name)) {
		return 0, nil
	}

	removed := 0
	var errs []error
	for _, source := range missing {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		// Reads the file again, so a note that is back keeps its rows.
		if _, err := i.saveFile(ctx, source.Path, source.RelativePath, nil); err != nil {
			errs = append(errs, fmt.Errorf("remove %s from index: %w", source.RelativePath, err))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// isGone reports whether err means that nothing exists under a path, also when
// one of its directories has been replaced by a file.
func isGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// behindBrokenLink reports whether the nearest existing part of path is a
// symlink without a target.
func behindBrokenLink(path string) bool {
	for {
		if _, err := os.Lstat(path); err == nil {
			_, err = os.Stat(path)
			return err != nil
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

func hasVisibleEntries(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && slices.ContainsFunc(entries, func(e os.DirEntry) bool {
		return !strings.HasPrefix(e.Name(), ".")
	})
}

// storedSources lists the indexed source named name or, when name ends in a
// slash, all sources below it. "0" is the character after "/".
func (i *Indexer) storedSources(ctx context.Context, name string) ([]string, error) {
	query, args := `SELECT DISTINCT source_file FROM memory_chunks WHERE source_file = ?`, []any{name}
	if dir, ok := strings.CutSuffix(name, "/"); ok {
		query, args = `SELECT DISTINCT source_file FROM memory_chunks WHERE source_file > ? AND source_file < ?`, []any{name, dir + "0"}
	}
	rows, err := i.store.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list indexed sources: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var source string
		if err := rows.Scan(&source); err != nil {
			return nil, fmt.Errorf("scan indexed source: %w", err)
		}
		out = append(out, source)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list indexed sources: %w", err)
	}
	return out, nil
}
