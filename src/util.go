// This file holds the small helpers that belong to no domain in particular.
package main

import "os"

// isDir reports whether path is there and a directory. Everything else - missing, a plain
// file, a symlink to nothing, a permission error - answers no, which is the only question
// the callers ask: whether a tree is present, not why it is not.
func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}
