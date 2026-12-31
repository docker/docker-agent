package files

import (
	"encoding/json"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"
	"uuid"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/fsnotify/fsnotify"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
)

const (
	watchScheme = "ahp-resource-watch:"
	// watchBatch gathers bursts of changes into one action.
	watchBatch = 50 * time.Millisecond
	// unwatchedGrace releases a watch nobody subscribed to.
	unwatchedGrace = time.Minute
)

type patternList struct {
	Items []string `json:"items"`
}

func (f *Files) createResourceWatch(p ahptypes.CreateResourceWatchParams) (ahptypes.CreateResourceWatchResult, error) {
	root, err := wire.FilePath(p.Uri)
	if err != nil {
		return ahptypes.CreateResourceWatchResult{}, protocol.InvalidParams("%v", err)
	}
	if _, err := os.Stat(root); err != nil {
		return ahptypes.CreateResourceWatchResult{}, fsError(p.Uri, err)
	}
	var includes, excludes patternList
	for raw, list := range map[*json.RawMessage]*patternList{p.Includes: &includes, p.Excludes: &excludes} {
		if raw != nil && json.Unmarshal(*raw, list) != nil {
			return ahptypes.CreateResourceWatchResult{}, protocol.InvalidParams("patterns are { items: [...] }")
		}
	}
	for _, pattern := range append(includes.Items, excludes.Items...) {
		if !doublestar.ValidatePattern(pattern) {
			return ahptypes.CreateResourceWatchResult{}, protocol.InvalidParams("invalid pattern %q", pattern)
		}
	}

	uri := watchScheme + "/" + uuid.NewV4().String()
	state := &ahptypes.ResourceWatchState{Root: p.Uri, Recursive: p.Recursive != nil && *p.Recursive, Includes: p.Includes, Excludes: p.Excludes}
	w, err := startWatcher(root, state.Recursive, includes.Items, excludes.Items, func(changes []ahptypes.ResourceChange) {
		raw, err := json.Marshal(struct {
			Items []ahptypes.ResourceChange `json:"items"`
		}{changes})
		if err != nil {
			return
		}
		f.hub.Dispatch(uri, ahptypes.StateAction{Value: &ahptypes.ResourceWatchChangedAction{
			Type: ahptypes.ActionTypeResourceWatchChanged, Changes: raw,
		}})
	})
	if err != nil {
		return ahptypes.CreateResourceWatchResult{}, fsError(p.Uri, err)
	}
	f.hub.Do(func(tx *protocol.Tx) { err = tx.AddUnique(uri, &watchChannel{state: state, watcher: w}) })
	if err != nil {
		w.close()
		return ahptypes.CreateResourceWatchResult{}, err
	}
	time.AfterFunc(unwatchedGrace, func() { f.hub.ReleaseUnwatched(uri) })
	return ahptypes.CreateResourceWatchResult{Channel: uri}, nil
}

// watchChannel is a resource watch, released with its last subscriber.
type watchChannel struct {
	state   *ahptypes.ResourceWatchState
	watcher *watcher
}

func (c *watchChannel) Snapshot() ahptypes.SnapshotState {
	return ahptypes.SnapshotState{ResourceWatch: c.state}
}

// Reduce reports every change as applied: changes are events, which the
// state does not keep.
func (c *watchChannel) Reduce(action ahptypes.StateAction) ahp.ReduceOutcome {
	if outcome := ahp.ApplyActionToResourceWatch(c.state, action); outcome != ahp.ReduceOutcomeNoOp {
		return outcome
	}
	return ahp.ReduceOutcomeApplied
}

func (c *watchChannel) Release() { c.watcher.close() }

// watcher reports the changes under a file or directory.
type watcher struct {
	fs   *fsnotify.Watcher
	root string
	// file is set when root is a file, watched through its directory: a
	// save that renames over it would end a watch of the file itself.
	file      string
	recursive bool
	includes  []string
	excludes  []string
	emit      func([]ahptypes.ResourceChange)
	done      chan struct{}
}

func startWatcher(root string, recursive bool, includes, excludes []string, emit func([]ahptypes.ResourceChange)) (*watcher, error) {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w := &watcher{fs: fsw, root: root, recursive: recursive, includes: includes, excludes: excludes, emit: emit, done: make(chan struct{})}
	dir := root
	if info, err := os.Stat(root); err == nil && !info.IsDir() {
		w.file, w.recursive, dir = root, false, filepath.Dir(root)
	}
	if err := w.add(dir); err != nil {
		_ = fsw.Close()
		return nil, err
	}
	go w.run()
	return w, nil
}

// add watches path, and with recursion every directory under it.
func (w *watcher) add(path string) error {
	if err := w.fs.Add(path); err != nil {
		return err
	}
	if !w.recursive {
		return nil
	}
	return filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == path || !d.IsDir() {
			return nil
		}
		if w.excluded(p) {
			return filepath.SkipDir
		}
		if err := w.fs.Add(p); err != nil {
			slog.Debug("Not watching a directory", "path", p, "error", err)
		}
		return nil
	})
}

func (w *watcher) run() {
	pending := make(map[string]ahptypes.ResourceChangeType)
	var order []string
	var flush <-chan time.Time
	record := func(name string, kind ahptypes.ResourceChangeType) {
		if !w.included(name) {
			return
		}
		if prev, seen := pending[name]; !seen {
			order = append(order, name)
		} else if prev == ahptypes.ResourceChangeTypeAdded && kind == ahptypes.ResourceChangeTypeUpdated {
			// Still new to the subscriber.
			kind = prev
		}
		pending[name] = kind
		if flush == nil {
			flush = time.After(watchBatch)
		}
	}
	for {
		select {
		case <-w.done:
			return
		case err, ok := <-w.fs.Errors:
			if !ok {
				return
			}
			slog.Debug("Resource watch error", "root", w.root, "error", err)
		case e, ok := <-w.fs.Events:
			if !ok {
				return
			}
			if w.file != "" && e.Name != w.file {
				continue
			}
			kind, report := changeType(e.Op)
			if !report || w.excluded(e.Name) {
				continue
			}
			record(e.Name, kind)
			// Whatever the includes: what a new directory holds may match them.
			if kind == ahptypes.ResourceChangeTypeAdded && w.recursive {
				if info, err := os.Stat(e.Name); err == nil && info.IsDir() {
					_ = w.add(e.Name)
					// What it held before it was watched raised no event.
					w.contents(e.Name, func(name string) { record(name, ahptypes.ResourceChangeTypeAdded) })
				}
			}
		case <-flush:
			changes := make([]ahptypes.ResourceChange, 0, len(order))
			for _, name := range order {
				changes = append(changes, ahptypes.ResourceChange{Uri: wire.FileURI(name), Type: pending[name]})
			}
			w.emit(changes)
			pending, order, flush = make(map[string]ahptypes.ResourceChangeType), nil, nil
		}
	}
}

// contents calls found with what a directory holds, exclusions left out.
func (w *watcher) contents(dir string, found func(string)) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil || p == dir:
			return nil
		case w.excluded(p):
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		found(p)
		return nil
	})
}

func changeType(op fsnotify.Op) (ahptypes.ResourceChangeType, bool) {
	switch {
	case op.Has(fsnotify.Create):
		return ahptypes.ResourceChangeTypeAdded, true
	case op.Has(fsnotify.Remove), op.Has(fsnotify.Rename):
		return ahptypes.ResourceChangeTypeDeleted, true
	case op.Has(fsnotify.Write):
		return ahptypes.ResourceChangeTypeUpdated, true
	}
	return "", false
}

// included reports whether the includes, if any, match a changed path.
func (w *watcher) included(path string) bool {
	if len(w.includes) == 0 {
		return true
	}
	rel := w.relative(path)
	for _, pattern := range w.includes {
		if ok, _ := doublestar.Match(pattern, rel); ok {
			return true
		}
	}
	return false
}

// excluded reports whether an exclude matches a path. A pattern for what a
// directory holds, such as "dir/**", matches the directory too.
func (w *watcher) excluded(path string) bool {
	rel := w.relative(path)
	for _, pattern := range w.excludes {
		if ok, _ := doublestar.Match(pattern, rel); ok {
			return true
		}
	}
	return false
}

func (w *watcher) relative(path string) string {
	rel, err := filepath.Rel(w.root, path)
	if err != nil {
		return filepath.ToSlash(path)
	}
	return filepath.ToSlash(rel)
}

func (w *watcher) close() {
	close(w.done)
	_ = w.fs.Close()
}
