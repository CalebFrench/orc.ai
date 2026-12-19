// This file holds the small helpers that belong to no domain in particular.
package main

import (
	"os"
	"path/filepath"
)

// isDir reports whether path is there and a directory. Everything else - missing, a plain
// file, a symlink to nothing, a permission error - answers no, which is the only question
// the callers ask: whether a tree is present, not why it is not.
func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

// writeFileAtomically publishes body at path: written whole to a name nobody reads, then
// renamed onto the one everybody does. The directory is made first, since a config lives
// in one that a first run creates.
//
// A plain os.WriteFile would truncate the file before it wrote, so a write that fails
// partway - a full disk, a body that will not encode - takes the old contents with it, and
// a reader that looks while it is going on can see half of a file. The config this writes
// is one another process reads whole at a start of its own, which is the same reason the
// mailbox moves a task by rename rather than writing it into its new bucket.
//
// path is a file, not a link: a rename replaces the name it is given, so handing this a
// symlink would replace the link with a regular file and leave whatever it pointed at
// behind. That is why machineConfig resolves its own target before calling.
func writeFileAtomically(path, body string, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	// The rename below takes the temp file out of the directory; this is for every
	// path that did not get that far, so a failure leaves nothing loose.
	defer os.Remove(name)

	if _, err := tmp.WriteString(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// The temp file is created 0600 and the config it becomes is a readable one, so
	// the bits are set from the file being replaced - or 0644 where there was none.
	if err := os.Chmod(name, mode); err != nil {
		return err
	}
	return os.Rename(name, path)
}
