package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

var watchMD = []string{".md"}
var watchMDAndTask = []string{".md", ".task"}

func writeWatched(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// The backlog scan claims whatever it finds, so it may only ever see task files:
// a state suffix is one of ours, an unknown extension is somebody else's, and a
// directory that holds nothing but somebody else's files reports nothing.
func TestBacklogOnlyReportsTaskFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"deploy-1ae4cd69.md",
		"deploy-1ae4cd69.md.draft",
		"deploy-1ae4cd69.md.wip",
		"deploy-1ae4cd69.md.frozen",
		"deploy-1ae4cd69.md.log",
		"notes.txt",
		".orc.lock",
		"#deploy.md#",
		"deploy.md.swp",
	} {
		writeWatched(t, dir, name)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeWatched(t, filepath.Join(dir, "sub"), "sub-1ae4cd69.md")

	var got []string
	if err := Backlog(dir, Options{Ext: watchMD}, func(path string) { got = append(got, filepath.Base(path)) }); err != nil {
		t.Fatalf("Backlog: %v", err)
	}
	want := []string{"deploy-1ae4cd69.md", "sub-1ae4cd69.md"}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("Backlog reported %v, want %v", got, want)
	}

	// Reporting must not have touched anything: every file, ours and not, is
	// still exactly where it was.
	for _, name := range []string{"deploy-1ae4cd69.md", "notes.txt", ".orc.lock", "#deploy.md#", "deploy.md.swp"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s should still be where it was: %v", name, err)
		}
	}
}

// A second extension, once configured, is reported by the backlog; the default
// list alone is not enough to claim it.
func TestBacklogReportsASecondExtension(t *testing.T) {
	dir := t.TempDir()
	writeWatched(t, dir, "build-1ae4cd69.task")

	seen := func(exts []string) []string {
		var got []string
		if err := Backlog(dir, Options{Ext: exts}, func(path string) { got = append(got, filepath.Base(path)) }); err != nil {
			t.Fatalf("Backlog: %v", err)
		}
		return got
	}

	if got := seen(watchMDAndTask); len(got) != 1 || got[0] != "build-1ae4cd69.task" {
		t.Errorf("Backlog with [.md, .task] reported %v, want the .task file", got)
	}
	if got := seen(watchMD); len(got) != 0 {
		t.Errorf("Backlog with the default list reported %v, want nothing", got)
	}
}

// A missing root is not an error: a mailbox that has never been written to has
// an empty backlog, nothing more.
func TestBacklogToleratesAMissingRoot(t *testing.T) {
	if err := Backlog(filepath.Join(t.TempDir(), "nope"), Options{Ext: watchMD}, func(string) {
		t.Error("a missing root should report nothing")
	}); err != nil {
		t.Errorf("Backlog: %v", err)
	}
}

// The watch path makes the same decision the backlog does: a task file settles
// and is reported, and the foreign files that arrive around it are never
// mentioned and stay exactly where they are.
func TestWatchIgnoresForeignFiles(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var seen []string
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(ready)
		done <- Watch(ctx, dir, Options{Debounce: 25 * time.Millisecond, Ext: watchMD}, func(path string) {
			mu.Lock()
			seen = append(seen, filepath.Base(path))
			mu.Unlock()
		})
	}()
	<-ready

	writeWatched(t, dir, "notes.txt")
	writeWatched(t, dir, "deploy.md.swp")
	writeWatched(t, dir, "job-1ae4cd69.md")

	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		found := slices.Contains(seen, "job-1ae4cd69.md")
		mu.Unlock()
		if found {
			break
		}
		select {
		case err := <-done:
			mu.Lock()
			got := slices.Clone(seen)
			mu.Unlock()
			t.Fatalf("Watch returned early: %v; seen so far: %v", err, got)
		default:
		}
		if time.Now().After(deadline) {
			mu.Lock()
			got := slices.Clone(seen)
			mu.Unlock()
			t.Fatalf("job-1ae4cd69.md was never reported; seen so far: %v", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Watch = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Watch did not return after cancel")
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(seen, []string{"job-1ae4cd69.md"}) {
		t.Errorf("Watch reported %v, want only job-1ae4cd69.md", seen)
	}
	for _, name := range []string{"notes.txt", "deploy.md.swp"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s should still be where it was: %v", name, err)
		}
	}
}
