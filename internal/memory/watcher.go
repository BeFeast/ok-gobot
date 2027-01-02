package memory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

const (
	defaultWatcherDebounceDelay = 500 * time.Millisecond
)

var trackedMemoryExtensions = map[string]struct{}{
	".md":   {},
	".qmd":  {},
	".txt":  {},
	".yaml": {},
}

var ignoredMemoryDirectories = map[string]struct{}{
	".git":         {},
	"node_modules": {},
}

// FileChangedEvent is emitted by Watcher when a tracked file changes, or with
// Dir set when a watched directory was renamed, moved or deleted: its files
// get no events of their own.
type FileChangedEvent struct {
	Path         string
	RelativePath string
	Op           fsnotify.Op
	Dir          bool
}

type pendingFileEvent struct {
	op    fsnotify.Op
	dir   bool
	timer *time.Timer
}

// Watcher watches a full workspace tree for memory-source file changes.
type Watcher struct {
	rootPath string
	watcher  *fsnotify.Watcher
	debounce time.Duration

	events chan FileChangedEvent
	errors chan error
	stopCh chan struct{}

	mu       sync.Mutex
	pending  map[string]*pendingFileEvent
	watched  map[string]struct{}
	resync   *time.Timer
	stopOnce sync.Once
}

// NewWatcher creates a recursive filesystem watcher for the workspace.
func NewWatcher(rootPath string) (*Watcher, error) {
	if strings.TrimSpace(rootPath) == "" {
		return nil, fmt.Errorf("root path is empty")
	}

	absRoot, err := filepath.Abs(rootPath)
	if err != nil {
		return nil, fmt.Errorf("resolve root path: %w", err)
	}

	fsWatcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("create fsnotify watcher: %w", err)
	}

	w := &Watcher{
		rootPath: filepath.Clean(absRoot),
		watcher:  fsWatcher,
		debounce: defaultWatcherDebounceDelay,
		events:   make(chan FileChangedEvent, 256),
		errors:   make(chan error, 32),
		stopCh:   make(chan struct{}),
		pending:  make(map[string]*pendingFileEvent),
		watched:  make(map[string]struct{}),
	}

	if err := w.addRecursive(w.rootPath, false); err != nil {
		_ = fsWatcher.Close()
		return nil, err
	}

	go w.loop()
	return w, nil
}

// Events returns the stream of debounced file-change events.
func (w *Watcher) Events() <-chan FileChangedEvent {
	return w.events
}

// Errors returns asynchronous watcher errors.
func (w *Watcher) Errors() <-chan error {
	return w.errors
}

// Stop stops the watcher and releases resources.
func (w *Watcher) Stop() {
	if w == nil {
		return
	}

	w.stopOnce.Do(func() {
		close(w.stopCh)

		w.mu.Lock()
		for key, pending := range w.pending {
			if pending != nil && pending.timer != nil {
				pending.timer.Stop()
			}
			delete(w.pending, key)
		}
		if w.resync != nil {
			w.resync.Stop()
		}
		w.mu.Unlock()

		_ = w.watcher.Close()
	})
}

func (w *Watcher) loop() {
	for {
		select {
		case <-w.stopCh:
			return
		case event, ok := <-w.watcher.Events:
			if !ok {
				return
			}
			w.handleEvent(event)
		case err, ok := <-w.watcher.Errors:
			if !ok {
				return
			}
			w.reportError(err)
		}
	}
}

func (w *Watcher) handleEvent(event fsnotify.Event) {
	if event.Op&fsnotify.Create == fsnotify.Create {
		info, err := os.Stat(event.Name)
		if err == nil && info.IsDir() && !isIgnoredMemoryPath(w.rootPath, event.Name) {
			w.reportError(w.addRecursive(event.Name, true))
			return
		}
	}
	if event.Op&(fsnotify.Rename|fsnotify.Remove) != 0 && w.forgetDirectory(event.Name) {
		if event.Op&fsnotify.Rename != 0 {
			w.scheduleResync()
		}
		w.debounceEvent(event.Name, event.Op, true)
		return
	}

	if !isTrackedMemoryEvent(w.rootPath, event.Name, event.Op) {
		return
	}
	w.debounceEvent(event.Name, event.Op, false)
}

func (w *Watcher) debounceEvent(path string, op fsnotify.Op, dir bool) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return
	}
	absPath = filepath.Clean(absPath)

	w.mu.Lock()
	defer w.mu.Unlock()

	if pending := w.pending[absPath]; pending != nil {
		pending.op |= op
		pending.dir = pending.dir || dir
		if pending.timer != nil {
			pending.timer.Reset(w.debounce)
		}
		return
	}

	pending := &pendingFileEvent{
		op:  op,
		dir: dir,
	}
	pending.timer = time.AfterFunc(w.debounce, func() {
		w.emit(absPath)
	})
	w.pending[absPath] = pending
}

func (w *Watcher) emit(absPath string) {
	w.mu.Lock()
	pending := w.pending[absPath]
	if pending == nil {
		w.mu.Unlock()
		return
	}
	op, dir := pending.op, pending.dir
	delete(w.pending, absPath)
	w.mu.Unlock()

	rel, err := filepath.Rel(w.rootPath, absPath)
	if err != nil {
		return
	}
	rel = filepath.ToSlash(rel)
	if rel == "." || strings.HasPrefix(rel, "../") {
		return
	}

	event := FileChangedEvent{
		Path:         absPath,
		RelativePath: rel,
		Op:           op,
		Dir:          dir,
	}

	select {
	case <-w.stopCh:
		return
	case w.events <- event:
	}
}

func (w *Watcher) reportError(err error) {
	if err == nil {
		return
	}
	select {
	case w.errors <- err:
	default:
	}
}

// scheduleResync repairs the watches once renames have settled. When a
// directory is renamed again before its first event is handled, inotify returns
// the watch of the old path for the new one, and dropping the former removes
// both.
func (w *Watcher) scheduleResync() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.resync != nil {
		w.resync.Reset(w.debounce)
		return
	}
	w.resync = time.AfterFunc(w.debounce, func() {
		select {
		case <-w.stopCh:
			return
		default:
		}
		active := make(map[string]struct{})
		for _, dir := range w.watcher.WatchList() {
			active[dir] = struct{}{}
		}
		w.mu.Lock()
		for dir := range w.watched {
			if _, ok := active[dir]; !ok {
				delete(w.watched, dir)
			}
		}
		w.mu.Unlock()
		w.reportError(w.addRecursive(w.rootPath, true))
	})
}

// addRecursive watches path and every directory below it. With emit set, it
// reports the files of newly watched directories: they may have changed before
// the watch was there. Directories that vanish meanwhile are skipped.
func (w *Watcher) addRecursive(path string, emit bool) error {
	added := make(map[string]struct{})
	return filepath.WalkDir(path, func(current string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if !d.IsDir() {
			if _, ok := added[filepath.Dir(current)]; ok && emit && isTrackedMemoryEvent(w.rootPath, current, fsnotify.Create) {
				w.debounceEvent(current, fsnotify.Create, false)
			}
			return nil
		}

		if current != w.rootPath && isIgnoredMemoryPath(w.rootPath, current) {
			return filepath.SkipDir
		}

		isNew, err := w.addDirectory(current)
		if isNew {
			added[current] = struct{}{}
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
}

func (w *Watcher) addDirectory(path string) (added bool, err error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false, err
	}
	absPath = filepath.Clean(absPath)

	w.mu.Lock()
	if _, exists := w.watched[absPath]; exists {
		w.mu.Unlock()
		return false, nil
	}
	w.mu.Unlock()

	if err := w.watcher.Add(absPath); err != nil {
		return false, fmt.Errorf("watch directory %s: %w", absPath, err)
	}

	w.mu.Lock()
	w.watched[absPath] = struct{}{}
	w.mu.Unlock()
	return true, nil
}

// forgetDirectory drops the watches of path and everything below it, and
// reports whether there were any. A renamed directory keeps its inotify watches
// under the old names; they must go before the new path is watched.
func (w *Watcher) forgetDirectory(path string) bool {
	path = filepath.Clean(path)
	if path == w.rootPath {
		return false
	}
	var dropped []string
	w.mu.Lock()
	for dir := range w.watched {
		if dir == path || strings.HasPrefix(dir, path+string(filepath.Separator)) {
			dropped = append(dropped, dir)
			delete(w.watched, dir)
		}
	}
	w.mu.Unlock()
	for _, dir := range dropped {
		_ = w.watcher.Remove(dir) // already gone when the directory was deleted
	}
	return len(dropped) > 0
}

func isTrackedMemoryEvent(rootPath, path string, op fsnotify.Op) bool {
	if op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename|fsnotify.Remove) == 0 {
		return false
	}
	if isIgnoredMemoryPath(rootPath, path) {
		return false
	}
	ext := strings.ToLower(filepath.Ext(path))
	_, ok := trackedMemoryExtensions[ext]
	return ok
}

func isIgnoredMemoryPath(rootPath, path string) bool {
	absRoot, err := filepath.Abs(rootPath)
	if err != nil {
		return true
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return true
	}
	absRoot = filepath.Clean(absRoot)
	absPath = filepath.Clean(absPath)

	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil {
		return true
	}
	if rel == "." {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}

	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if _, ignored := ignoredMemoryDirectories[part]; ignored {
			return true
		}
	}
	return false
}
