// These tests are the `project` command: the dispatch, the exit codes, and what each verb
// prints. The list behind them - server.projects in the machine's config - is what
// project_test.go tests, one function at a time; here the question is what a shell or an
// agent's script sees, which is only answerable through run and the streams it writes to.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A project whose own config will not load is listed anyway: this command's business is
// the list, and a broken config is the server's to report once it is watching the
// project. What it costs is the default mailbox and a line on stderr saying why.
func TestProjectAddListsAProjectWhoseConfigWillNotLoad(t *testing.T) {
	projectTestMachine(t, "")
	dir := newProjectDir(t, t.TempDir(), "broken")
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"),
		[]byte("agent:\n  max: too many\n"), 0o644); err != nil {
		t.Fatalf("write the project's config: %v", err)
	}

	code, stdout, stderr := runCommand(t, "project", "add", dir)
	if code != 0 {
		t.Fatalf("`project add` over a broken config = %d, want 0. stdout %q stderr %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "watching "+dir) {
		t.Errorf("stdout = %q, want the project listed among it", stdout)
	}
	if !strings.Contains(stderr, "config") || !strings.Contains(stderr, "default mailbox") {
		t.Errorf("stderr = %q, want it to say the config was refused and the defaults used", stderr)
	}
	for _, sub := range []string{"blocked", "active", "complete"} {
		if got := filepath.Join(dir, "tickets", sub); !isDir(got) {
			t.Errorf("the default mailbox directory %s was not made", got)
		}
	}
}

// The three commands through the dispatch, since the exit code is what a shell and an
// agent's script see: usage answers 2, a working list answers 0, and a refusal answers 1.
func TestProjectCommandsExitCodes(t *testing.T) {
	projectTestMachine(t, "")
	dir := newProjectDir(t, t.TempDir(), "proj")
	writeProjectConfigFile(t, dir)

	if code, _, stderr := runCommand(t, "project"); code != 2 || !strings.Contains(stderr, "orc.ai project add") {
		t.Errorf("`project` with nothing after it = %d, want 2 with the usage: %q", code, firstLine(stderr))
	}
	if code, _, stderr := runCommand(t, "project", "nosuchverb"); code != 2 || !strings.Contains(stderr, `unknown command "nosuchverb"`) {
		t.Errorf("an unknown project verb = %d, want 2 naming it: %q", code, firstLine(stderr))
	}
	if code, stdout, _ := runCommand(t, "project", "help"); code != 0 || !strings.Contains(stdout, "orc.ai project add <path>") {
		t.Errorf("`project help` = %d, want 0 and the usage on stdout: %q", code, firstLine(stdout))
	}

	code, stdout, stderr := runCommand(t, "project", "add", dir)
	if code != 0 {
		t.Fatalf("`project add` = %d, want 0. stdout %q stderr %q", code, stdout, stderr)
	}
	for _, want := range []string{"watching " + dir, filepath.Join(dir, "tickets", "active")} {
		if !strings.Contains(stdout, want) {
			t.Errorf("`project add` printed %q, want %q among it", stdout, want)
		}
	}

	// The same line again is a refusal, and it ends 1.
	if code, _, stderr := runCommand(t, "project", "add", dir); code != 1 || !strings.Contains(stderr, "already listed") {
		t.Errorf("a repeated `project add` = %d, want 1 and the reason: %q", code, firstLine(stderr))
	}

	code, stdout, stderr = runCommand(t, "project", "list")
	if code != 0 || stdout != dir+"\n" {
		t.Errorf("`project list` = %d and %q, want 0 and the path alone, unmarked: it has a config and nothing on the list to share it with. stderr %q",
			code, stdout, stderr)
	}

	code, stdout, stderr = runCommand(t, "project", "remove", dir)
	if code != 0 || !strings.Contains(stdout, dir) {
		t.Errorf("`project remove` = %d and %q, want 0 and the dropped path. stderr %q", code, stdout, stderr)
	}
	if code, _, stderr := runCommand(t, "project", "remove", dir); code != 1 || !strings.Contains(stderr, "not listed") {
		t.Errorf("a `project remove` of what is already gone = %d, want 1 and the reason: %q", code, firstLine(stderr))
	}
}

// `-h` is answered by the usage, once. The flag package prints it by the time Parse
// returns, so a verb that printed it again said the same thing twice on two streams; the
// verbs that already take flags answer this way, and so do these. `project help` is the
// verb that prints it on stdout, which is where an intentional answer goes.
func TestProjectHelpFlagIsTheUsageOnce(t *testing.T) {
	projectTestMachine(t, "")

	for _, verb := range []string{"add", "remove", "list"} {
		code, stdout, stderr := runCommand(t, "project", verb, "-h")
		if code != 0 {
			t.Errorf("`project %s -h` = %d, want 0: asking for the usage is an answer, not a usage error. stderr %q",
				verb, code, firstLine(stderr))
		}
		if strings.Count(stderr, "Usage:") != 1 {
			t.Errorf("`project %s -h` stderr holds %d usages, want the one the flag package printed:\n%s",
				verb, strings.Count(stderr, "Usage:"), stderr)
		}
		if !strings.Contains(stderr, "orc.ai project add <path>") {
			t.Errorf("`project %s -h` stderr is not the project usage: %q", verb, stderr)
		}
		if stdout != "" {
			t.Errorf("`project %s -h` printed %q on stdout as well: the flag package has the usage already, and a second copy on a second stream is what a script has to filter out",
				verb, stdout)
		}
	}

	code, stdout, stderr := runCommand(t, "project", "help")
	if code != 0 || !strings.Contains(stdout, "orc.ai project add <path>") {
		t.Fatalf("`project help` = %d, want 0 and the usage on stdout: %q", code, firstLine(stderr))
	}
	if strings.Count(stdout, "Usage:") != 1 {
		t.Errorf("`project help` printed the usage %d times, want once:\n%s", strings.Count(stdout, "Usage:"), stdout)
	}
	if stderr != "" {
		t.Errorf("`project help` complained on stderr: %q", stderr)
	}
}

// A command line with the wrong number of paths is a wrong command line, and says so the
// way the other commands do: the verb, the reason, the usage after it, and 2 for the shell.
// None of them reach the machine, which is the point of ending before the work.
func TestProjectArgumentCountsAreUsageErrors(t *testing.T) {
	projectTestMachine(t, "")
	dir := newProjectDir(t, t.TempDir(), "proj")

	cases := []struct {
		name   string
		args   []string
		reason string
	}{
		{"add with nothing after it", []string{"project", "add"}, "orc.ai project add: needs one path"},
		{"add with a blank path", []string{"project", "add", "   "}, "orc.ai project add: needs one path"},
		{"add with two paths", []string{"project", "add", dir, dir}, "orc.ai project add: needs one path"},
		{"remove with nothing after it", []string{"project", "remove"}, "orc.ai project remove: needs one path"},
		{"remove with two paths", []string{"project", "remove", dir, dir}, "orc.ai project remove: needs one path"},
		{"list with a path after it", []string{"project", "list", dir}, "orc.ai project list: takes no arguments"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runCommand(t, tc.args...)
			if code != 2 {
				t.Errorf("%s = %d, want 2. stdout %q stderr %q", tc.name, code, stdout, firstLine(stderr))
			}
			if !strings.Contains(stderr, tc.reason) {
				t.Errorf("%s said %q, want %q among it", tc.name, firstLine(stderr), tc.reason)
			}
			if !strings.Contains(stderr, "Usage:") {
				t.Errorf("%s gave a reason without the usage after it: %q", tc.name, stderr)
			}
			if stdout != "" {
				t.Errorf("%s printed %q on stdout, want the whole answer on stderr", tc.name, stdout)
			}
		})
	}

	// An unknown flag is the same kind of wrong, and comes from the flag package.
	if code, _, stderr := runCommand(t, "project", "add", "--nope"); code != 2 ||
		!strings.Contains(stderr, "flag provided but not defined") {
		t.Errorf("`project add --nope` = %d, want 2 and the flag package's word: %q", code, firstLine(stderr))
	}

	// And the machine is the machine it was handed: nothing was listed by any of them.
	if got, err := listedProjects(); err != nil || len(got) != 0 {
		t.Errorf("server.projects = %q (%v) after the wrong command lines, want nothing listed", got, err)
	}
	if isDir(filepath.Join(dir, "tickets")) {
		t.Errorf("%s got a mailbox from a command line that never named it as a job", dir)
	}
}

// `project list` is the file, one path per line and nothing else, so a shell can read it a
// line at a time: no header, no column, no marker on the project whose mailbox is missing.
// A machine that lists none answers one line that is not a path rather than the silence of
// a command that broke, and ends 0 either way.
func TestProjectListCommandIsOnePathPerLine(t *testing.T) {
	root := t.TempDir()
	first := newProjectDir(t, root, "first")
	second := newProjectDir(t, root, "second")
	for _, dir := range []string{first, second} {
		writeProjectConfigFile(t, dir)
	}
	cfgPath := projectTestMachine(t, fmt.Sprintf("server:\n  projects:\n    - %s\n    - %s\n", first, second))
	third := newProjectDir(t, t.TempDir(), "third")
	writeProjectConfigFile(t, third)

	code, stdout, stderr := runCommand(t, "project", "list")
	if code != 0 {
		t.Fatalf("`project list` = %d, want 0. stderr %q", code, firstLine(stderr))
	}
	if want := first + "\n" + second + "\n"; stdout != want {
		t.Errorf("`project list` = %q, want the two paths of the file as their own lines:\n%s", stdout, want)
	}

	// A path added to the file goes on the end of the lines, since that is where the file
	// put it.
	if _, err := addProject(third); err != nil {
		t.Fatalf("addProject: %v", err)
	}
	code, stdout, stderr = runCommand(t, "project", "list")
	if code != 0 {
		t.Fatalf("`project list` after an add = %d, want 0. stderr %q", code, firstLine(stderr))
	}
	if want := first + "\n" + second + "\n" + third + "\n"; stdout != want {
		t.Errorf("`project list` = %q, want:\n%s", stdout, want)
	}
	// Reading the list is not editing it: the file still holds what it held, path for path,
	// with no mark and no fault written into it for a project that cannot be served.
	after := readMachineConfig(t, cfgPath)
	if !strings.Contains(after, "  projects:\n    - "+first+"\n") {
		t.Errorf("the file a `project list` read is:\n%s", after)
	}
	if strings.Contains(after, invalidMark) {
		t.Errorf("a `project list` wrote a mark into the machine's file:\n%s", after)
	}

	// And a machine that lists none says so, ends 0, and prints that one line on stdout.
	projectTestMachine(t, "")
	code, stdout, stderr = runCommand(t, "project", "list")
	if code != 0 {
		t.Errorf("`project list` on a machine with nothing listed = %d, want 0: an empty list is an answer. stderr %q",
			code, firstLine(stderr))
	}
	if strings.Contains(stdout, "\n") && strings.Count(stdout, "\n") != 1 {
		t.Errorf("`project list` of nothing printed %q, want the one line saying there is nothing", stdout)
	}
	if !strings.Contains(stdout, "no projects are listed") {
		t.Errorf("`project list` of nothing printed %q, want it said in words rather than nothing at all", stdout)
	}
}

// What `add` prints is the path it listed and the directories it had to make - or the words
// saying it had to make none, which is a different message from an empty list of them and a
// different one again from silence.
func TestProjectAddSaysWhatItMadeAndThatItMadeNothing(t *testing.T) {
	projectTestMachine(t, "")
	root := t.TempDir()

	fresh := newProjectDir(t, root, "fresh")
	writeProjectConfigFile(t, fresh)
	code, stdout, stderr := runCommand(t, "project", "add", fresh)
	if code != 0 {
		t.Fatalf("`project add` = %d, want 0. stdout %q stderr %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "watching "+fresh) {
		t.Errorf("stdout = %q, want the path it listed among it", stdout)
	}
	for _, sub := range []string{"blocked", "active", "complete"} {
		made := filepath.Join(fresh, "tickets", sub)
		if !strings.Contains(stdout, "created "+made) {
			t.Errorf("stdout = %q, want the directory it made named as created: %s", stdout, made)
		}
	}
	if strings.Contains(stdout, "created nothing") {
		t.Errorf("stdout = %q, which says it made nothing when it made three directories", stdout)
	}

	// A project whose mailbox is already there, with a task standing in it: the list is the
	// only thing that changed, and the output says that rather than printing nothing about
	// what it did.
	whole := newProjectDir(t, root, "whole")
	writeProjectConfigFile(t, whole)
	if err := os.MkdirAll(filepath.Join(whole, "tickets", "blocked", "42-do-it"), 0o755); err != nil {
		t.Fatalf("mkdir the task: %v", err)
	}
	for _, sub := range []string{"active", "complete"} {
		if err := os.MkdirAll(filepath.Join(whole, "tickets", sub), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", sub, err)
		}
	}
	before := treeSnapshot(t, whole)

	code, stdout, stderr = runCommand(t, "project", "add", whole)
	if code != 0 {
		t.Fatalf("`project add` over a full mailbox = %d, want 0. stdout %q stderr %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "created nothing") {
		t.Errorf("`project add` over a full mailbox printed %q, want the absence said in words", stdout)
	}
	if strings.Contains(stdout, filepath.Join(whole, "tickets")) {
		t.Errorf("`project add` claimed a directory of %s as its own work: %q", whole, stdout)
	}
	if after := treeSnapshot(t, whole); after != before {
		t.Errorf("an add over a full mailbox changed it:\nbefore:\n%s\nafter:\n%s", before, after)
	}

	// Both are listed, the order the machine was told them in.
	code, stdout, stderr = runCommand(t, "project", "list")
	if code != 0 || stdout != fresh+"\n"+whole+"\n" {
		t.Errorf("`project list` = %d and %q, want the two paths in the order they were added. stderr %q",
			code, stdout, firstLine(stderr))
	}
}

// `project remove` says the path it dropped and says what it left, in the same breath: the
// person asking has to be able to tell "the entry is gone" from "the project is gone", and
// the second is not what this command does.
func TestProjectRemoveSaysThePathAndWhatItLeft(t *testing.T) {
	projectTestMachine(t, "")
	dir := newProjectDir(t, t.TempDir(), "proj")
	if _, err := addProject(dir); err != nil {
		t.Fatalf("addProject: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "tickets", "blocked", "7-go"), 0o755); err != nil {
		t.Fatalf("mkdir the task: %v", err)
	}
	before := treeSnapshot(t, dir)

	code, stdout, stderr := runCommand(t, "project", "remove", dir)
	if code != 0 {
		t.Fatalf("`project remove` = %d, want 0. stdout %q stderr %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "no longer watching "+dir) {
		t.Errorf("stdout = %q, want the dropped path named as no longer watched", stdout)
	}
	for _, word := range []string{"mailbox", "tickets", "worktrees", "branches", "logs"} {
		if !strings.Contains(stdout, word) {
			t.Errorf("stdout = %q, want it to say what was left alone, including the %s", stdout, word)
		}
	}
	// The words and the tree agree: the task and the mailbox are where they were.
	if after := treeSnapshot(t, dir); after != before {
		t.Errorf("`project remove` changed the project:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if got, err := listedProjects(); err != nil || len(got) != 0 {
		t.Errorf("server.projects = %q (%v), want nothing listed", got, err)
	}
}
