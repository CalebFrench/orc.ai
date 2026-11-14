// The one step between a reference and a task file: what it refuses, and what
// it says when it does.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CalebFrench/task"
)

// resolveTestCfg is a mailbox with one task in it: the long name the ticket
// uses as its example, so the refusals can be read against it.
func resolveTestCfg(t *testing.T) *OrcAiConfig {
	t.Helper()
	t.Chdir(t.TempDir())
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	return cfg
}

const resolveExampleID = "task-names-allow-only-safe-characters-d2e11bf5"

// writePlainTask writes a plain <id>.md into dir with the id in its
// frontmatter, so name and id say the same thing.
func writePlainTask(t *testing.T, dir, id string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := task.Encode(task.Header{ID: id, Agent: "human", Priority: 5}, []byte("# "+id+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".md"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A reference that names no task says where the resolver looked, and names the
// reference that would have matched when one exists - so the next attempt can
// type it.
func TestResolveOneRefusesANoMatchWithTheReferenceThatWouldHaveMatched(t *testing.T) {
	cfg := resolveTestCfg(t)
	writePlainTask(t, cfg.Mailbox.Blocked, resolveExampleID)

	_, err := resolveOne([]string{cfg.Mailbox.Blocked}, "d2e11bf5", cfg.Mailbox.TaskExt)
	if err == nil {
		t.Fatal("a hex tail by itself must not match")
	}
	s := err.Error()
	if !strings.Contains(s, `no task matches "d2e11bf5"`) {
		t.Errorf("err = %q; want the no-match said", s)
	}
	if !strings.Contains(s, cfg.Mailbox.Blocked) {
		t.Errorf("err = %q; want where it looked", s)
	}
	if !strings.Contains(s, "*d2e11bf5* matches "+resolveExampleID) {
		t.Errorf("err = %q; want the reference that would have matched", s)
	}

	// Nothing to suggest: no wrapping of this ref finds a task.
	_, err = resolveOne([]string{cfg.Mailbox.Blocked}, "nope", cfg.Mailbox.TaskExt)
	if err == nil || strings.Contains(err.Error(), "*nope*") {
		t.Errorf("err = %v; want a no-match with no suggestion", err)
	}
}

// A reference that names several tasks is refused with the full id of each on
// its own line: the refusal lists, it does not choose.
func TestResolveOneRefusesSeveralMatchesByListingThem(t *testing.T) {
	cfg := resolveTestCfg(t)
	writePlainTask(t, cfg.Mailbox.Blocked, "fix-1a4b3c4d")
	writePlainTask(t, cfg.Mailbox.Blocked, "fix-2b5c6d7e")

	_, err := resolveOne([]string{cfg.Mailbox.Blocked}, "fix*", cfg.Mailbox.TaskExt)
	if err == nil {
		t.Fatal("a pattern that matches two tasks must be refused")
	}
	s := err.Error()
	if !strings.Contains(s, "multiple tasks match") {
		t.Errorf("err = %q; want the several-match refusal", s)
	}
	// One full id per line, both of them, so the next attempt can copy one.
	for _, id := range []string{"fix-1a4b3c4d", "fix-2b5c6d7e"} {
		if !strings.Contains(s, "\n  "+id) {
			t.Errorf("err = %q; want %s on its own line", s, id)
		}
	}
	if !strings.HasSuffix(s, "  fix-2b5c6d7e") {
		t.Errorf("err = %q; want the last id to end the list", s)
	}

	// * alone matches everything: refused the same way, with every id listed.
	_, err = resolveOne([]string{cfg.Mailbox.Blocked}, "*", cfg.Mailbox.TaskExt)
	if err == nil {
		t.Fatal("* alone matches every task and must be refused")
	}
}

// A path separator is refused before any matching, as the old resolver did.
func TestResolveOneRefusesAPathSeparator(t *testing.T) {
	cfg := resolveTestCfg(t)
	writePlainTask(t, cfg.Mailbox.Blocked, resolveExampleID)

	_, err := resolveOne([]string{cfg.Mailbox.Blocked}, "tickets/blocked/"+resolveExampleID, cfg.Mailbox.TaskExt)
	if err == nil || !strings.Contains(err.Error(), "path separator") {
		t.Errorf("err = %v; want the path separator refused", err)
	}
}

// The one the commands act on: the match carries the directory, the file and
// the id the follow keys on.
func TestResolveOneHandsBackTheMatch(t *testing.T) {
	cfg := resolveTestCfg(t)
	writePlainTask(t, cfg.Mailbox.Blocked, resolveExampleID)

	m, err := resolveOne([]string{cfg.Mailbox.Blocked}, "*d2e11bf5*", cfg.Mailbox.TaskExt)
	if err != nil {
		t.Fatalf("resolveOne: %v", err)
	}
	if m.Dir != cfg.Mailbox.Blocked || m.Path != filepath.Join(cfg.Mailbox.Blocked, resolveExampleID+".md") || m.ID != resolveExampleID {
		t.Errorf("match = %+v, want the blocked file and its id", m)
	}
}
