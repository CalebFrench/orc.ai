// Package watcher reports files as they arrive in a directory tree, once each,
// after they have stopped changing.
package watcher

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/CalebFrench/task"
	"github.com/fsnotify/fsnotify"
)

// Skip reports whether path is ineligible for a run, which is decided purely by
// suffix: .wip (an agent has it), .draft (a person still has it), .frozen
// (mid-transfer into the watched directory) and .log (a run's own output) never
// start anything. Directories are not part of the decision - the caller decides
// which single directory to watch.
func Skip(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case task.WIPSuffix, task.DraftSuffix, task.FrozenSuffix, task.LogSuffix:
		return true
	}
	return false
}

// Options tunes arrival detection.
type Options struct {
	// Debounce is how long a file must stay unchanged before it counts as
	// arrived, so a slow copy or a burst of events fires exactly once.
	// Defaults to 500ms.
	Debounce time.Duration
}

// Watch reports files appearing under root until ctx is cancelled. Every
// directory below root is watched, including ones created after the watch
// starts. It blocks; fn runs on the caller's goroutine and should not block for
// long.
func Watch(ctx context.Context, root string, opts Options, fn func(path string)) error {
	if opts.Debounce <= 0 {
		opts.Debounce = 500 * time.Millisecond
	}

	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}

	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer w.Close()

	if err := addTree(w, root); err != nil {
		return err
	}

	// path -> when it last changed; fired once it has been quiet for Debounce.
	changed := map[string]time.Time{}

	tick := time.NewTicker(max(opts.Debounce/4, 25*time.Millisecond))
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case ev, ok := <-w.Events:
			if !ok {
				return nil
			}
			switch {
			case ev.Op.Has(fsnotify.Create) && isDir(ev.Name):
				// A new subdirectory: start watching it too.
				if err := w.Add(ev.Name); err != nil && !errors.Is(err, fs.ErrNotExist) {
					log.Printf("watch: %v", err)
				}
			case ev.Op.Has(fsnotify.Create | fsnotify.Rename | fsnotify.Write):
				if !Skip(ev.Name) {
					changed[ev.Name] = time.Now()
				}
			}

		case err, ok := <-w.Errors:
			if !ok {
				return nil
			}
			log.Printf("watch: %v", err)

		case now := <-tick.C:
			for path, last := range changed {
				if now.Sub(last) < opts.Debounce {
					continue
				}
				delete(changed, path)
				if _, err := os.Stat(path); err != nil {
					continue // gone before it settled
				}
				fn(path)
			}
		}
	}
}

// Backlog reports the files already sitting in root, oldest first, using the
// same eligibility rules as Watch, including files in subdirectories. A missing
// root is not an error.
func Backlog(root string, fn func(path string)) error {
	type found struct {
		path string
		mod  time.Time
	}
	var files []found

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		if Skip(path) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		files = append(files, found{path, info.ModTime()})
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	slices.SortFunc(files, func(a, b found) int { return a.mod.Compare(b.mod) })
	for _, f := range files {
		fn(f.path)
	}
	return nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// addTree watches root and every subdirectory below it.
func addTree(w *fsnotify.Watcher, root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if err := w.Add(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Printf("watch: %v", err)
		}
		return nil
	})
}
