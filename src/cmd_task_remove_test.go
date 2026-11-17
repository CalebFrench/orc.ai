// The tests for `task remove`: a ticket and everything that belongs to it -
// its log directory, its worktree and its branch - off the disk together, or a
// refusal that says why and leaves all of it where it was.
//
// The git side is real: throwaway repositories from gitRepo, worktrees cut by
// worktreeFor, git's own refusals from git itself. What is not real is a
// container: the in-flight refusal is read off the name, which is where the
// watcher and the cancel read it too.
package main

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CalebFrench/task"
)

// removeFixtures is a mailbox with a git side: a repository at docker.workDir,
// worktrees under git.worktreeDir, a log root at agent.logDir, and a plain
// ticket in blocked/ for the id the test names. Unlike complete's fixtures
// there is no go module in the tree: remove merges nothing and checks nothing.
func removeFixtures(t *testing.T, id string) *OrcAiConfig {
	t.Helper()

	repo := t.TempDir()
	gitRepo(t, repo)

	mb, _, _, _ := newMailbox(t)
	cfg := gitCfg(t, repo, filepath.Join(t.TempDir(), "wt"))
	cfg.Mailbox = mb.Mailbox
	cfg.Mailbox.TaskExt = []string{task.MarkdownSuffix}
	cfg.Agent.LogDir = filepath.Join(t.TempDir(), "logs")

	// The identity a worktree's HEAD reflog and a branch's commit are written
	// with: a container has no machine identity to read.
	for _, kv := range [][2]string{
		{"GIT_AUTHOR_NAME", "orc"}, {"GIT_AUTHOR_EMAIL", "orc@example.com"},
		{"GIT_COMMITTER_NAME", "orc"}, {"GIT_COMMITTER_EMAIL", "orc@example.com"},
	} {
		t.Setenv(kv[0], kv[1])
	}

	writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: id, Agent: "coder"}, "# the work\n")
	return cfg
}

// runRanTheWork leaves what a run leaves behind for the task in cfg: a worktree
// on a branch named for the id, with a commit in it, and a log directory with
// one log in it. The branch is not merged into main, which is the case remove
// exists for: the work is not wanted, and nobody is going to.
func runRanTheWork(t *testing.T, cfg *OrcAiConfig, id string) (worktree, logDir string) {
	t.Helper()

	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte("the work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "add the feature")

	logDir = taskLogDir(cfg, id)
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "coder-0123456789ab.log"), []byte("the run\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return wt, logDir
}

// answerWith is the one answer a person at a terminal types.
func answerWith(answer string) io.Reader { return strings.NewReader(answer + "\n") }

// watchingReader records that anything read from it, and answers EOF: the way
// a stdin with nothing on it answers. A force removal that read from it is a
// removal that asked a question it was told not to ask.
type watchingReader struct{ read bool }

func (w *watchingReader) Read([]byte) (int, error) { w.read = true; return 0, io.EOF }

// assertStillThere is the assertion every refusal leans on: the thing is still there,
// exactly as it was, because a remove that refuses removes nothing.
func assertStillThere(t *testing.T, path string, what string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Errorf("%s at %s is gone: %v", what, path, err)
	}
}

// TestRemoveBlockedTicketWithNothingOfItsOwn is the smallest case: a ticket in
// blocked/ that has never run, with no worktree, no branch and no log
// directory. It goes, and the report says the one thing that went - a log root
// with no directory under it is not an error and is not mentioned.
func TestRemoveBlockedTicketWithNothingOfItsOwn(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "away-1a4b3c4d"
	cfg := removeFixtures(t, id)
	file := filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)

	var out bytes.Buffer
	code, err := removeTask(cfg, "away*", false, answerWith("y"), &out)
	if code != 0 || err != nil {
		t.Fatalf("removeTask: code %d, err %v; want success", code, err)
	}
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the ticket is still at %s: %v", file, err)
	}

	got := out.String()
	if !strings.Contains(got, "ticket "+file+" removed") {
		t.Errorf("output should name the ticket removed:\n%s", got)
	}
	for _, not := range []string{"worktree ", "branch ", "logs "} {
		if strings.Contains(got, not) {
			t.Errorf("output should not mention %q when there was none to remove:\n%s", not, got)
		}
	}
}

// TestRemoveTaskWithWorktreeBranchAndLogs is the task that ran: the ticket, its
// worktree, its branch and its log directory all go, and each one is named on
// the way out. The branch holds a commit main has never seen, and it goes too -
// this is the command for work nobody wants.
func TestRemoveTaskWithWorktreeBranchAndLogs(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "not-wanted-1a4b3c4d"
	cfg := removeFixtures(t, id)
	repo := cfg.Docker.WorkDir
	wt, logDir := runRanTheWork(t, cfg, id)

	// The branch really is unmerged, so what follows is a test of deleting
	// unmerged work and not of a branch git would have given up anyway.
	if _, err := gitRun(repo, "merge-base", "--is-ancestor", id, "main"); err == nil {
		t.Fatalf("branch %s is already in main; the fixture should leave it unmerged", id)
	}

	var out bytes.Buffer
	code, err := removeTask(cfg, id, false, answerWith("y"), &out)
	if code != 0 || err != nil {
		t.Fatalf("removeTask: code %d, err %v; want success", code, err)
	}

	if isDir(wt) {
		t.Errorf("the worktree %s is still there", wt)
	}
	if b := branchOut(t, repo, id); b != "" {
		t.Errorf("branch %s is still there: %q", id, b)
	}
	if _, err := os.Stat(logDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the log directory %s is still there: %v", logDir, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the ticket is still in blocked/")
	}
	// No worktree registration left behind, either: a stale one holds the path
	// against the next task that wants it.
	if held, err := git(repo, "worktree", "list"); err != nil || strings.Count(held, "\n") != 0 {
		t.Errorf("worktree list = %q (%v), want only the main checkout", held, err)
	}

	got := out.String()
	for _, want := range []string{
		"worktree " + wt + " removed",
		"branch " + id + " deleted",
		"logs " + logDir + " removed",
		"ticket " + filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix) + " removed",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output should contain %q:\n%s", want, got)
		}
	}
}

// TestRemoveRefusesATaskInFlight is the refusal a remove never forces through:
// a .wip name means a container may be writing to the ticket, and stopping that
// container is task cancel's job, not this command's. The message names the run
// and points at the command to run instead, and nothing at all is removed.
func TestRemoveRefusesATaskInFlight(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "in-flight-1a4b3c4d"
	cfg := removeFixtures(t, id)
	repo := cfg.Docker.WorkDir
	wt, logDir := runRanTheWork(t, cfg, id)

	// The name a run wears: <id>.<run>.md.wip, moved to the active directory -
	// one ticket, one id, in one directory, the way a claim leaves it.
	run, err := task.NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	plain, err := moveTask(filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix), cfg.Mailbox.Active, cfg.Mailbox.TaskExt)
	if err != nil {
		t.Fatalf("moveTask: %v", err)
	}
	wip := strings.TrimSuffix(plain, task.MarkdownSuffix) + "." + run + task.MarkdownSuffix + task.WIPSuffix
	if err := os.Rename(plain, wip); err != nil {
		t.Fatal(err)
	}

	for _, force := range []bool{false, true} {
		var out bytes.Buffer
		code, err := removeTask(cfg, id, force, answerWith("y"), &out)
		if code == 0 || err == nil {
			t.Fatalf("removeTask (force %v): code %d, err %v; want the refusal", force, code, err)
		}
		msg := err.Error()
		for _, want := range []string{"task cancel " + id, run, id} {
			if !strings.Contains(msg, want) {
				t.Errorf("refusal (force %v) should contain %q:\n%s", force, want, msg)
			}
		}

		// Nothing removed: the ticket, the tree, the branch and the logs are
		// all exactly where they were.
		assertStillThere(t, wip, "the running ticket")
		if !isDir(wt) {
			t.Errorf("the worktree %s was touched by a refusal", wt)
		}
		if b := branchOut(t, repo, id); b == "" {
			t.Errorf("branch %s is gone; a refusal removes nothing", id)
		}
		if _, err := os.Stat(logDir); err != nil {
			t.Errorf("the log directory was touched: %v", err)
		}
	}
}

// TestRemoveRefusesAFrozenTicket is the second shape of in flight: a .frozen
// name means the ticket is mid-claim - a run on its way in - or mid-edit, and
// either way something may be about to write to it. The same refusal, pointing
// at the same command, with -f no help at all.
func TestRemoveRefusesAFrozenTicket(t *testing.T) {
	const id = "frozen-1a4b3c4d"
	cfg, _, blocked, _ := newMailbox(t)
	cfg.Mailbox.TaskExt = []string{task.MarkdownSuffix}
	frozen := filepath.Join(blocked, id+task.MarkdownSuffix+task.FrozenSuffix)
	if err := os.WriteFile(frozen, []byte("---\nid: "+id+"\nagent: coder\n---\nHalf claimed.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	code, err := removeTask(cfg, id, true, &watchingReader{}, &out)
	if code == 0 || err == nil {
		t.Fatalf("removeTask -f: code %d, err %v; want the refusal", code, err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "task cancel "+id) {
		t.Errorf("the refusal should point at task cancel:\n%s", msg)
	}
	// Frozen with no run id in the name is an edit, not a claim, and cancel has
	// nothing to stop for it: the refusal says which of the two it is and what
	// else to wait for, rather than only naming a command.
	if !strings.Contains(msg, "frozen") || !strings.Contains(msg, "let the edit finish") {
		t.Errorf("the refusal should name the freeze and the edit it may be:\n%s", msg)
	}
	assertStillThere(t, frozen, "the frozen ticket")
}

// TestRemoveDraft is the ticket written by mistake: nothing runs behind a draft
// and nothing of git's hangs off it, so it is removable without -f - the one
// case where the question is the only thing between the id and the deletion.
func TestRemoveDraft(t *testing.T) {
	const id = "mistake-1a4b3c4d"
	cfg, _, blocked, _ := newMailbox(t)
	cfg.Mailbox.TaskExt = []string{task.MarkdownSuffix}

	draft := filepath.Join(blocked, id+task.MarkdownSuffix+task.DraftSuffix)
	if err := os.WriteFile(draft, []byte("---\nid: "+id+"\nagent: human\n---\nWritten by mistake.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	code, err := removeTask(cfg, id, false, answerWith("yes"), &out)
	if code != 0 || err != nil {
		t.Fatalf("removeTask: code %d, err %v; want the draft removed", code, err)
	}
	if _, err := os.Stat(draft); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the draft is still at %s: %v", draft, err)
	}
	// The question named the ticket it was about to take.
	if got := out.String(); !strings.Contains(got, "remove task "+id) || !strings.Contains(got, draft) {
		t.Errorf("the question should name the task and its file:\n%s", got)
	}
}

// TestRemoveRefusesACompletedTicketAndTakesItWithForce is the record of work
// that is in main: refused on its own, with -f when the person has said they
// mean it.
func TestRemoveRefusesACompletedTicketAndTakesItWithForce(t *testing.T) {
	const id = "done-1a4b3c4d"
	cfg, _, _, complete := newMailbox(t)
	cfg.Mailbox.TaskExt = []string{task.MarkdownSuffix}
	file := writeTask(t, complete, task.Header{ID: id, Agent: "coder"}, "# finished\n")

	var out bytes.Buffer
	code, err := removeTask(cfg, id, false, answerWith("y"), &out)
	if code == 0 || err == nil {
		t.Fatalf("removeTask: code %d, err %v; want the refusal", code, err)
	}
	if msg := err.Error(); !strings.Contains(msg, "-f") || !strings.Contains(msg, complete) {
		t.Errorf("the refusal should say -f is the way past it and name the directory:\n%s", msg)
	}
	assertStillThere(t, file, "the completed ticket")

	code, err = removeTask(cfg, id, true, &watchingReader{}, &out)
	if code != 0 || err != nil {
		t.Fatalf("removeTask -f: code %d, err %v; want success", code, err)
	}
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("with -f the ticket should be gone: %v", err)
	}
}

// TestRemoveRefusesDirtyWorktreeAndTakesItWithForce is the one thing a task's
// directory is ever the only copy of: an uncommitted edit. The refusal names the
// file; -f takes the tree, the branch and the ticket with the edit still in it.
func TestRemoveRefusesDirtyWorktreeAndTakesItWithForce(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "dirty-1a4b3c4d"
	cfg := removeFixtures(t, id)
	repo := cfg.Docker.WorkDir
	wt, logDir := runRanTheWork(t, cfg, id)
	if err := os.WriteFile(filepath.Join(wt, "note.txt"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)

	var out bytes.Buffer
	code, err := removeTask(cfg, id, false, answerWith("y"), &out)
	if code == 0 || err == nil {
		t.Fatalf("removeTask: code %d, err %v; want the refusal", code, err)
	}
	if msg := err.Error(); !strings.Contains(msg, "note.txt") || !strings.Contains(msg, "-f") {
		t.Errorf("the refusal should name the uncommitted file and offer -f:\n%s", msg)
	}
	if !isDir(wt) {
		t.Errorf("the worktree was removed by a refusal")
	}
	if b := branchOut(t, repo, id); b == "" {
		t.Errorf("branch %s is gone; a refusal removes nothing", id)
	}
	if _, err := os.Stat(logDir); err != nil {
		t.Errorf("the log directory was touched: %v", err)
	}
	assertStillThere(t, file, "the ticket")

	// -f: the work goes with the edit in it, which is what -f is for.
	code, err = removeTask(cfg, id, true, &watchingReader{}, &out)
	if code != 0 || err != nil {
		t.Fatalf("removeTask -f: code %d, err %v; want success", code, err)
	}
	if isDir(wt) {
		t.Errorf("the worktree %s is still there", wt)
	}
	if b := branchOut(t, repo, id); b != "" {
		t.Errorf("branch %s is still there: %q", id, b)
	}
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the ticket is still there: %v", err)
	}
}

// TestRemoveStopsWhenTheWorktreeCannotBeTaken is the obstruction git puts up
// for itself: a locked worktree, which git worktree remove will not take away
// however the command is asked. The command stops there, with the ticket, the
// branch and the logs all still in place, so clearing the lock and running it
// again finishes the job.
func TestRemoveStopsWhenTheWorktreeCannotBeTaken(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "locked-1a4b3c4d"
	cfg := removeFixtures(t, id)
	repo := cfg.Docker.WorkDir
	wt, logDir := runRanTheWork(t, cfg, id)
	if _, err := gitRun(repo, "worktree", "lock", wt); err != nil {
		t.Fatalf("worktree lock: %v", err)
	}
	file := filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)

	// Both ways it is asked - the question answered yes, and -f - the tree
	// stays: a plain removal cannot take a locked worktree, and neither can -f,
	// which is git's single --force and not the twice a lock needs.
	var out bytes.Buffer
	for _, force := range []bool{false, true} {
		in := io.Reader(answerWith("y"))
		if force {
			in = &watchingReader{}
		}
		code, err := removeTask(cfg, id, force, in, &out)
		if code == 0 || err == nil {
			t.Fatalf("removeTask (force %v): code %d, err %v; want the stop", force, code, err)
		}
		if msg := err.Error(); !strings.Contains(msg, wt) || !strings.Contains(msg, file) {
			t.Errorf("the stop should name the worktree and the ticket left behind (force %v):\n%s", force, msg)
		}
		if !isDir(wt) {
			t.Errorf("the locked worktree %s is gone", wt)
		}
		assertStillThere(t, file, "the ticket")
		if b := branchOut(t, repo, id); b == "" {
			t.Errorf("branch %s is gone after the worktree refused; nothing is half-deleted", id)
		}
		if _, err := os.Stat(logDir); err != nil {
			t.Errorf("the log directory is gone after the worktree refused: %v", err)
		}
	}

	// Clear the obstruction and the same command, run again, finishes the job:
	// the ticket was still there to find, which is the order's whole point.
	if _, err := gitRun(repo, "worktree", "unlock", wt); err != nil {
		t.Fatalf("worktree unlock: %v", err)
	}
	if code, err := removeTask(cfg, id, true, &watchingReader{}, &out); code != 0 || err != nil {
		t.Fatalf("removeTask after the unlock: code %d, err %v; want success", code, err)
	}
	if isDir(wt) || branchOut(t, repo, id) != "" {
		t.Errorf("the second removal did not finish: worktree %v, branch %q", isDir(wt), branchOut(t, repo, id))
	}
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the second removal left the ticket: %v", err)
	}
	if _, err := os.Stat(logDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the second removal left the log directory: %v", err)
	}
}

// TestRemoveRefusesAReferenceThatIsNotOneTask is the resolver's two answers,
// from the command that most needs them: nothing matched, and more than one
// matched, listed. A remove never picks a winner.
func TestRemoveRefusesAReferenceThatIsNotOneTask(t *testing.T) {
	const one, two = "twin-1111aaaa", "twin-2222bbbb"
	cfg, _, blocked, _ := newMailbox(t)
	cfg.Mailbox.TaskExt = []string{task.MarkdownSuffix}
	first := writeTask(t, blocked, task.Header{ID: one, Agent: "coder"}, "# one\n")
	second := writeTask(t, blocked, task.Header{ID: two, Agent: "coder"}, "# two\n")

	t.Run("a reference that matches nothing is an error naming it", func(t *testing.T) {
		var out bytes.Buffer
		code, err := removeTask(cfg, "no-such-99999999", false, answerWith("y"), &out)
		if code == 0 || err == nil {
			t.Fatalf("removeTask: code %d, err %v; want an error", code, err)
		}
		if msg := err.Error(); !strings.Contains(msg, "no-such-99999999") {
			t.Errorf("the error should name the reference:\n%s", msg)
		}
		assertStillThere(t, first, "the first ticket")
		assertStillThere(t, second, "the second ticket")
	})

	t.Run("a reference that matches two is refused with both ids", func(t *testing.T) {
		var out bytes.Buffer
		code, err := removeTask(cfg, "twin-*", false, answerWith("y"), &out)
		if code == 0 || err == nil {
			t.Fatalf("removeTask: code %d, err %v; want the refusal", code, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "multiple") || !strings.Contains(msg, one) || !strings.Contains(msg, two) {
			t.Errorf("the refusal should say multiple and list both ids:\n%s", msg)
		}
		assertStillThere(t, first, "the first ticket")
		assertStillThere(t, second, "the second ticket")
	})

	t.Run("a bare prefix and a bare hex tail match nothing", func(t *testing.T) {
		for _, ref := range []string{"twin", "1111aaaa"} {
			var out bytes.Buffer
			if code, err := removeTask(cfg, ref, true, &watchingReader{}, &out); code == 0 || err == nil {
				t.Errorf("removeTask(%q): code %d, err %v; want no match", ref, code, err)
			}
			assertStillThere(t, first, "the first ticket")
			assertStillThere(t, second, "the second ticket")
		}
	})
}

// TestRemoveAsksOnceAndForceDoesNot is the two forms of the command: without
// -f it asks once, naming the task and everything that will go with it, and a
// yes is what removes it; -f asks nothing, of a stdin or of anyone.
func TestRemoveAsksOnceAndForceDoesNot(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "ask-me-1a4b3c4d"

	setUp := func(t *testing.T) (*OrcAiConfig, string, string) {
		t.Helper()
		cfg := removeFixtures(t, id)
		wt, logDir := runRanTheWork(t, cfg, id)
		return cfg, wt, logDir
	}

	t.Run("a yes removes it, after naming every thing that goes", func(t *testing.T) {
		cfg, wt, logDir := setUp(t)
		file := filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)

		var out bytes.Buffer
		if code, err := removeTask(cfg, id, false, answerWith("y"), &out); code != 0 || err != nil {
			t.Fatalf("removeTask: code %d, err %v; want success", code, err)
		}
		got := out.String()
		for _, want := range []string{"remove task " + id, file, wt, "branch   " + id, logDir} {
			if !strings.Contains(got, want) {
				t.Errorf("the question should name %q:\n%s", want, got)
			}
		}
		if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the ticket is still there after a yes")
		}
	})

	t.Run("a no removes nothing", func(t *testing.T) {
		cfg, wt, logDir := setUp(t)
		file := filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)

		var out bytes.Buffer
		code, err := removeTask(cfg, id, false, answerWith("n"), &out)
		if code == 0 || err == nil {
			t.Fatalf("removeTask: code %d, err %v; want the refusal", code, err)
		}
		assertStillThere(t, file, "the ticket")
		if !isDir(wt) {
			t.Errorf("the worktree is gone after a no")
		}
		if _, err := os.Stat(logDir); err != nil {
			t.Errorf("the log directory is gone after a no: %v", err)
		}
	})

	t.Run("an answer that never arrives removes nothing, and says -f", func(t *testing.T) {
		cfg, _, _ := setUp(t)
		file := filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)

		var out bytes.Buffer
		code, err := removeTask(cfg, id, false, &watchingReader{}, &out)
		if code == 0 || err == nil {
			t.Fatalf("removeTask: code %d, err %v; want the refusal", code, err)
		}
		if msg := err.Error(); !strings.Contains(msg, "-f") {
			t.Errorf("a missing answer should point at -f:\n%s", msg)
		}
		assertStillThere(t, file, "the ticket")
	})

	t.Run("-f asks nothing at all", func(t *testing.T) {
		cfg, _, _ := setUp(t)
		file := filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)
		stdin := &watchingReader{}

		var out bytes.Buffer
		if code, err := removeTask(cfg, id, true, stdin, &out); code != 0 || err != nil {
			t.Fatalf("removeTask -f: code %d, err %v; want success", code, err)
		}
		if stdin.read {
			t.Error("-f read from its input: a forced remove asks no question")
		}
		if strings.Contains(out.String(), "remove task ") {
			t.Errorf("-f printed a question:\n%s", out.String())
		}
		if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the ticket is still there: %v", err)
		}
	})
}

// TestRemoveReportsABranchGitRefusesToDelete is git's own refusal, reported and
// not overridden: a branch another worktree has checked out. The command does
// not reach into someone else's checkout to make the deletion work; it says
// what it could not take, names the git command that finishes the job once the
// other checkout lets go, and exits non-zero. What is asserted is this command's
// own words and git's wrapped in them, never git's phrasing: git is not pinned
// here, and the reason it gives is carried through verbatim rather than matched.
func TestRemoveReportsABranchGitRefusesToDelete(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "checked-out-1a4b3c4d"
	cfg := removeFixtures(t, id)
	repo := cfg.Docker.WorkDir

	// The branch exists and is checked out somewhere - not in the task's own
	// worktree, which is the one place this command is allowed to take it from.
	if _, err := gitRun(repo, "branch", id); err != nil {
		t.Fatalf("branch: %v", err)
	}
	elsewhere := filepath.Join(t.TempDir(), "someone-elses-checkout")
	if _, err := gitRun(repo, "worktree", "add", elsewhere, id); err != nil {
		t.Fatalf("worktree add: %v", err)
	}

	var out bytes.Buffer
	code, err := removeTask(cfg, id, false, answerWith("y"), &out)
	if err != nil {
		t.Fatalf("removeTask: %v; want a reported refusal and no error", err)
	}
	if code == 0 {
		t.Error("code = 0; a branch left behind is not a clean finish")
	}
	got := out.String()
	if !strings.Contains(got, "branch "+id+" was not deleted") {
		t.Errorf("output should name the branch it could not delete:\n%s", got)
	}
	// The ticket is about to go, and with it the only handle this command can be
	// pointed at, so the leftover's own command is named.
	if !strings.Contains(got, "git -C "+repo+" branch -D "+id) {
		t.Errorf("output should name the git command that deletes the branch left behind:\n%s", got)
	}
	if b := branchOut(t, repo, id); b == "" {
		t.Errorf("branch %s was deleted although git refused it", id)
	}
	// The ticket itself is gone: the task is out of the mailbox either way, and
	// what is left behind is the branch, named.
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the ticket should have gone with the removal")
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "README.md")); err != nil {
		t.Errorf("the other checkout was touched: %v", err)
	}
}

// TestRemoveATreeDeletedByHand is the case the prune before the branch exists
// for: a worktree directory taken away by hand leaves its registration, and git
// refuses to delete the branch that registration has checked out. The removal
// forgets the dead registration first, so the branch goes, and then the ticket -
// a task deleted by hand is still a task someone wants gone.
func TestRemoveATreeDeletedByHand(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "hand-deleted-1a4b3c4d"
	cfg := removeFixtures(t, id)
	repo := cfg.Docker.WorkDir
	wt, logDir := runRanTheWork(t, cfg, id)
	file := filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)

	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	// The registration outlives the directory, which is what the branch deletion
	// would be refused for if the prune did not come first.
	if held, err := git(repo, "worktree", "list"); err != nil || !strings.Contains(held, wt) {
		t.Fatalf("worktree list = %q (%v); the fixture should leave the dead registration behind", held, err)
	}

	var out bytes.Buffer
	if code, err := removeTask(cfg, id, false, answerWith("y"), &out); code != 0 || err != nil {
		t.Fatalf("removeTask: code %d, err %v; want success:\n%s", code, err, out.String())
	}
	if b := branchOut(t, repo, id); b != "" {
		t.Errorf("branch %s is still there: %q", id, b)
	}
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the ticket is still at %s: %v", file, err)
	}
	if _, err := os.Stat(logDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the log directory %s is still there", logDir)
	}
	if held, err := git(repo, "worktree", "list"); err != nil || strings.Contains(held, wt) {
		t.Errorf("worktree list = %q (%v); the dead registration should be forgotten", held, err)
	}
	// Nothing was claimed about a tree that was already gone.
	if got := out.String(); strings.Contains(got, "worktree "+wt) {
		t.Errorf("output should not report removing a tree that was not there:\n%s", got)
	}
}

// TestRemoveStopsWhenTheLogDirectoryCannotBeTaken is the failure that comes
// after the git side has gone: a log directory nothing may delete, so the ticket
// stays and the command says what it could not take. The leftovers are the point
// - the tree and the branch are gone and the task is still findable, so clearing
// the obstruction and running the same command finishes the removal.
func TestRemoveStopsWhenTheLogDirectoryCannotBeTaken(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if os.Geteuid() == 0 {
		t.Skip("root is not refused a directory it has no write permission on")
	}
	const id = "sticky-logs-1a4b3c4d"
	cfg := removeFixtures(t, id)
	repo := cfg.Docker.WorkDir
	wt, logDir := runRanTheWork(t, cfg, id)
	file := filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)

	// The parent is what a removal has to write to to take a directory out of
	// it, so that is the directory closed - and reopened before the test ends.
	logRoot := filepath.Dir(logDir)
	if err := os.Chmod(logRoot, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(logRoot, 0o755); err != nil {
			t.Fatal(err)
		}
	})

	var out bytes.Buffer
	code, err := removeTask(cfg, id, true, &watchingReader{}, &out)
	if code == 0 || err == nil {
		t.Fatalf("removeTask -f: code %d, err %v; want the stop", code, err)
	}
	if msg := err.Error(); !strings.Contains(msg, logDir) || !strings.Contains(msg, file) {
		t.Errorf("the stop should name the log directory and the ticket left behind:\n%s", msg)
	}
	assertStillThere(t, file, "the ticket")
	assertStillThere(t, logDir, "the log directory")
	if isDir(wt) {
		t.Errorf("the worktree %s is still there", wt)
	}
	if b := branchOut(t, repo, id); b != "" {
		t.Errorf("branch %s is still there: %q", id, b)
	}

	// Open the directory again and the same command finishes: the ticket was
	// there to find, and what is left of the plan is all of it that is left.
	if err := os.Chmod(logRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if code, err := removeTask(cfg, id, true, &watchingReader{}, &out); code != 0 || err != nil {
		t.Fatalf("removeTask after the chmod: code %d, err %v; want success", code, err)
	}
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the second removal left the ticket: %v", err)
	}
	if _, err := os.Stat(logDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the second removal left the log directory: %v", err)
	}
}

// TestRefusesAWorktreeWithNoRepositoryToTakeItFrom is the one thing planRemoval
// will not plan around: a tree sitting in git.worktreeDir whose repository cannot
// be asked, because it has been deleted or because docker.workDir was never set.
// Nothing but git takes a worktree away, so the command refuses with the tree
// named rather than take the ticket and leave the tree standing unaccounted for.
//
// The second case is why the tree is looked for before the repository is: git
// with an empty -C directory answers for the current one, so an unset workDir
// neither skips the tree nor prunes and branch-deletes in whatever repository the
// command happened to be run from.
func TestRefusesAWorktreeWithNoRepositoryToTakeItFrom(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "orphan-tree-1a4b3c4d"

	setUp := func(t *testing.T) (*OrcAiConfig, string) {
		t.Helper()
		cfg := removeFixtures(t, id)
		wt, _ := runRanTheWork(t, cfg, id)
		return cfg, wt
	}

	refused := func(t *testing.T, cfg *OrcAiConfig, wt, want string) {
		t.Helper()
		file := filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)

		var out bytes.Buffer
		code, err := removeTask(cfg, id, true, &watchingReader{}, &out)
		if code == 0 || err == nil {
			t.Fatalf("removeTask -f: code %d, err %v; want the refusal", code, err)
		}
		if msg := err.Error(); !strings.Contains(msg, wt) || !strings.Contains(msg, want) {
			t.Errorf("the refusal should name the tree and say %q:\n%s", want, msg)
		}
		assertStillThere(t, file, "the ticket")
		assertStillThere(t, wt, "the worktree")
	}

	t.Run("the repository has been deleted", func(t *testing.T) {
		cfg, wt := setUp(t)
		if err := os.RemoveAll(cfg.Docker.WorkDir); err != nil {
			t.Fatal(err)
		}
		refused(t, cfg, wt, "repository that cannot be found")
	})

	t.Run("no repository is configured", func(t *testing.T) {
		cfg, wt := setUp(t)
		cfg.Docker.WorkDir = ""
		refused(t, cfg, wt, "docker.workDir is unset")
	})
}
