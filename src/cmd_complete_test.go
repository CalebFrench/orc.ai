package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/CalebFrench/task"
)

// completeFixtures is a throwaway repository with a mailbox shaped like a
// loaded config: a repository at docker.workDir with a buildable go module in
// src (so the post-merge check has something real to check), worktrees under
// git.worktreeDir, and a ticket in blocked/ for the id the test names. The
// git identity an in-test merge commit needs is set on the process, the way
// commitIn sets it for its own commits: a container has no machine identity.
func completeFixtures(t *testing.T, id string) *OrcAiConfig {
	t.Helper()

	repo := t.TempDir()
	worktrees := filepath.Join(t.TempDir(), "wt")
	gitRepo(t, repo)
	goModuleIn(t, repo)

	// The mailbox is the harness's; the rest of the config is the gitCfg's.
	mb, _, _, _ := newMailbox(t)
	cfg := gitCfg(t, repo, worktrees)
	cfg.Mailbox = mb.Mailbox
	cfg.Mailbox.TaskExt = []string{task.MarkdownSuffix}

	for _, kv := range [][2]string{
		{"GIT_AUTHOR_NAME", "orc"}, {"GIT_AUTHOR_EMAIL", "orc@example.com"},
		{"GIT_COMMITTER_NAME", "orc"}, {"GIT_COMMITTER_EMAIL", "orc@example.com"},
	} {
		t.Setenv(kv[0], kv[1])
	}

	writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: id, Agent: "coder"}, "# the work\n")
	return cfg
}

// goModuleIn puts a buildable go module in the repository's src directory and
// commits it: go.mod, a main package, and a test that passes. It is what the
// post-merge check checks in the throwaway repositories, in miniature.
func goModuleIn(t *testing.T, repo string) {
	t.Helper()

	src := filepath.Join(repo, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod":       "module orc.test\n\ngo 1.24\n",
		"main.go":      "package main\n\nfunc Add(a, b int) int { return a + b }\n\nfunc main() {}\n",
		"main_test.go": "package main\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(1, 2) != 3 {\n\t\tt.Fatal(\"Add(1, 2) != 3\")\n\t}\n}\n",
	}
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(src, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := gitEnv()
	for _, args := range [][]string{{"-C", repo, "add", "src"}, {"-C", repo, "commit", "-m", "go module", "src"}} {
		cmd := exec.Command("git", args...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
}

// TestCompleteMergesAndCleansUp is the whole success path against a throwaway
// repository: a branch that merges cleanly lands a merge commit on main, the
// ticket moves to complete/, and the worktree and the branch are gone.
func TestCompleteMergesAndCleansUp(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	const id = "merge-me-1a4b3c4d"
	cfg := completeFixtures(t, id)

	// Leave work on the branch the way a run does.
	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte("the work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "add the feature")

	var out bytes.Buffer
	code, err := completeTask(cfg, "merge-me*", &out) // by a pattern, the way every other task command resolves now
	if err != nil || code != 0 {
		t.Fatalf("completeTask: code %d, err %v; want success", code, err)
	}

	// The merge commit is on main: two parents, naming the ticket, and the
	// branch's file is in main's tree.
	repo := cfg.Docker.WorkDir
	subject, err := git(repo, "log", "-1", "--format=%s")
	if err != nil {
		t.Fatalf("git log: %v", err)
	}
	if !strings.Contains(subject, id) {
		t.Errorf("merge commit subject = %q, want it to name %s", subject, id)
	}
	parents, err := git(repo, "rev-list", "--parents", "-n", "1", "main")
	if err != nil {
		t.Fatalf("git rev-list: %v", err)
	}
	if n := len(strings.Fields(parents)); n != 3 {
		t.Errorf("merge commit has %d fields, want a commit and two parents: %q", n, parents)
	}
	if b, err := os.ReadFile(filepath.Join(repo, "feature.txt")); err != nil || string(b) != "the work\n" {
		t.Errorf("feature.txt in main = %q (%v), want the branch's work", b, err)
	}

	// The cleanup ran: no worktree, no branch, no registration behind either.
	if isDir(wt) {
		t.Errorf("worktree %s still exists", wt)
	}
	if b := branchOut(t, repo, id); b != "" {
		t.Errorf("branch %s still exists: %q", id, b)
	}
	if held, err := git(repo, "worktree", "list"); err != nil || strings.Count(held, "\n") != 0 {
		t.Errorf("worktree list = %q (%v), want only the main checkout", held, err)
	}

	// The ticket moved, and says where its work went.
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)); !os.IsNotExist(err) {
		t.Errorf("ticket still in blocked/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Complete, id+task.MarkdownSuffix)); err != nil {
		t.Errorf("ticket missing from complete/: %v", err)
	}
	for _, want := range []string{"merged branch " + id, "moved to " + cfg.Mailbox.Complete} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output should contain %q:\n%s", want, out.String())
		}
	}
}

// TestCompleteConflictLeavesEverything is the refusal: a branch that conflicts
// leaves main at its old commit with no merge in progress, the ticket in
// blocked/, the worktree and the branch intact, and the conflicted file named.
func TestCompleteConflictLeavesEverything(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	const id = "clash-9c8b7a6f"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir

	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "README.md"), []byte("the branch's words\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "branch edit")

	// main edits the same line after the branch was cut: the merge cannot apply.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("main's words\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, repo, "main edit")
	before, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}

	var out bytes.Buffer
	code, err := completeTask(cfg, id, &out)
	if code == 0 || err == nil {
		t.Fatalf("completeTask: code %d, err %v; want a refusal", code, err)
	}
	if !strings.Contains(err.Error(), "README.md") {
		t.Errorf("err = %v, want the conflicted file named", err)
	}

	// main is exactly what it was, and no merge is in progress.
	after, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}
	if after != before {
		t.Errorf("main = %s, want %s, the commit it had before the merge", after, before)
	}
	if _, err := git(repo, "rev-parse", "-q", "--verify", "MERGE_HEAD"); err == nil {
		t.Error("a merge is still in progress; the abort did not run")
	}
	if files, err := dirtyFiles(repo); err != nil || len(files) != 0 {
		t.Errorf("main's checkout = %v (%v), want it clean and aborted", files, err)
	}

	// Nothing removed: the branch and the worktree are still the only copy.
	if b := branchOut(t, repo, id); b != id {
		t.Errorf("branch %s = %q, want it still there", id, b)
	}
	if !isDir(wt) {
		t.Errorf("worktree %s was removed; a conflict removes nothing", wt)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)); err != nil {
		t.Errorf("ticket left blocked/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Complete, id+task.MarkdownSuffix)); !os.IsNotExist(err) {
		t.Errorf("refused ticket landed in complete/: %v", err)
	}
}

// TestCompleteRefusesDirtyWorktree is the other before-the-merge refusal: an
// uncommitted change in the working copy is named and left alone, and the
// merge never runs.
func TestCompleteRefusesDirtyWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	const id = "dirty-tree-00112233"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir

	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "note.txt"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}

	var out bytes.Buffer
	code, err := completeTask(cfg, id, &out)
	if code == 0 || err == nil {
		t.Fatalf("completeTask: code %d, err %v; want a refusal", code, err)
	}
	if !strings.Contains(err.Error(), "note.txt") {
		t.Errorf("err = %v, want the uncommitted file named", err)
	}

	if after, _ := git(repo, "rev-parse", "main"); after != before {
		t.Errorf("main moved from %s to %s; nothing may be merged before the check", before, after)
	}
	if b, err := os.ReadFile(filepath.Join(wt, "note.txt")); err != nil || string(b) != "uncommitted\n" {
		t.Errorf("the uncommitted edit was touched: %q (%v)", b, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)); err != nil {
		t.Errorf("ticket left blocked/: %v", err)
	}
}

// TestCompleteRefusesDirtyMain is the refusal for main's own checkout: the
// files are named, and the merge never runs.
func TestCompleteRefusesDirtyMain(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	const id = "dirty-main-44556677"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir

	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte("the work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "the work")
	if err := os.WriteFile(filepath.Join(repo, "scratch.txt"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}

	var out bytes.Buffer
	code, err := completeTask(cfg, id, &out)
	if code == 0 || err == nil {
		t.Fatalf("completeTask: code %d, err %v; want a refusal", code, err)
	}
	if !strings.Contains(err.Error(), "scratch.txt") {
		t.Errorf("err = %v, want the uncommitted file named", err)
	}
	if after, _ := git(repo, "rev-parse", "main"); after != before {
		t.Errorf("main moved from %s to %s; a dirty main is refused before the merge", before, after)
	}
	if b, err := os.ReadFile(filepath.Join(repo, "scratch.txt")); err != nil || string(b) != "mine\n" {
		t.Errorf("main's uncommitted work was touched: %q (%v)", b, err)
	}
}

// TestCompleteAlreadyInMain is the completion without a merge: the branch is
// already in main, so the ticket moves and says so, and no second merge commit
// is made.
func TestCompleteAlreadyInMain(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	const id = "already-8899aabb"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir

	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte("the work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "the work")

	// The work landed in main by some other hand.
	if _, err := gitRun(repo, "merge", "--no-ff", "-m", "Merge branch '"+id+"'", id); err != nil {
		t.Fatalf("setup merge: %v", err)
	}
	headBefore, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}
	mergesBefore, err := git(repo, "rev-list", "--merges", "--count", "main")
	if err != nil {
		t.Fatalf("rev-list --merges: %v", err)
	}

	var out bytes.Buffer
	code, err := completeTask(cfg, id, &out)
	if err != nil || code != 0 {
		t.Fatalf("completeTask: code %d, err %v; want success", code, err)
	}
	if headAfter, _ := git(repo, "rev-parse", "main"); headAfter != headBefore {
		t.Errorf("main moved from %s to %s; no merge was to be made", headBefore, headAfter)
	}
	if mergesAfter, _ := git(repo, "rev-list", "--merges", "--count", "main"); mergesAfter != mergesBefore {
		t.Errorf("merge commits = %s, want %s: no second merge commit", mergesAfter, mergesBefore)
	}
	if !strings.Contains(out.String(), "already in main") {
		t.Errorf("output should say the branch was already in main:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Complete, id+task.MarkdownSuffix)); err != nil {
		t.Errorf("ticket missing from complete/: %v", err)
	}
	if isDir(wt) {
		t.Errorf("worktree %s still exists", wt)
	}
	if b := branchOut(t, repo, id); b != "" {
		t.Errorf("branch %s still exists: %q", id, b)
	}
}

// TestCompleteRefusesWithoutBranch is the ticket whose work was never
// committed: no branch exists, and the refusal names it.
func TestCompleteRefusesWithoutBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	const id = "never-ran-ccbbedef"
	cfg := completeFixtures(t, id)

	var out bytes.Buffer
	code, err := completeTask(cfg, id, &out)
	if code == 0 || err == nil {
		t.Fatalf("completeTask: code %d, err %v; want a refusal", code, err)
	}
	if !strings.Contains(err.Error(), id) {
		t.Errorf("err = %v, want the ticket and its branch named", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)); err != nil {
		t.Errorf("ticket left blocked/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Complete, id+task.MarkdownSuffix)); !os.IsNotExist(err) {
		t.Errorf("refused ticket landed in complete/: %v", err)
	}
}

// TestCompleteResetsRedMain is the refusal one step later: the merge lands,
// the merged main fails its checks, and main is reset to the commit it had
// before the merge - nothing removed, the ticket still in blocked/.
func TestCompleteResetsRedMain(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	const id = "red-main-aa00bb11"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir

	// The branch lands a failing test: go build, vet and gofmt all pass, and
	// the suite is what refuses.
	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	bad := filepath.Join(wt, "src", "bad_test.go")
	if err := os.WriteFile(bad, []byte("package main\n\nimport \"testing\"\n\nfunc TestBad(t *testing.T) {\n\tt.Fatal(\"intentionally red\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "a failing test")
	before, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}

	var out bytes.Buffer
	code, err := completeTask(cfg, id, &out)
	if code == 0 || err == nil {
		t.Fatalf("completeTask: code %d, err %v; want a refusal", code, err)
	}
	if !strings.Contains(err.Error(), "TestBad") && !strings.Contains(err.Error(), "intentionally red") {
		t.Errorf("err = %v, want the failure printed", err)
	}

	// main is back at the pre-merge commit, with none of the branch's work in it.
	if after, _ := git(repo, "rev-parse", "main"); after != before {
		t.Errorf("main = %s, want %s, the commit it had before the merge", after, before)
	}
	if files, err := dirtyFiles(repo); err != nil || len(files) != 0 {
		t.Errorf("main's checkout = %v (%v), want it clean after the reset", files, err)
	}
	if _, err := os.Stat(filepath.Join(repo, "src", "bad_test.go")); !os.IsNotExist(err) {
		t.Errorf("the branch's failing test is still in main: %v", err)
	}

	// Nothing removed, the ticket still where it was.
	if b := branchOut(t, repo, id); b != id {
		t.Errorf("branch %s = %q, want it still there; it still holds the work", id, b)
	}
	if !isDir(wt) {
		t.Errorf("worktree %s was removed; a red main removes nothing", wt)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)); err != nil {
		t.Errorf("ticket left blocked/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Complete, id+task.MarkdownSuffix)); !os.IsNotExist(err) {
		t.Errorf("refused ticket landed in complete/: %v", err)
	}
}

// TestCompleteRefusesUnformattedMain is the same refusal for the gofmt check:
// a file that builds and passes its tests but is not gofmt clean still lands
// a red main, and the file is named.
func TestCompleteRefusesUnformattedMain(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	const id = "ugly-ffeeddcc"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir

	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	ugly := filepath.Join(wt, "src", "ugly.go")
	if err := os.WriteFile(ugly, []byte("package main\n\nfunc Ugly() int {\n    return 1\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "unformatted")
	before, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}

	var out bytes.Buffer
	code, err := completeTask(cfg, id, &out)
	if code == 0 || err == nil {
		t.Fatalf("completeTask: code %d, err %v; want a refusal", code, err)
	}
	if !strings.Contains(err.Error(), "ugly.go") {
		t.Errorf("err = %v, want the unformatted file named", err)
	}
	if after, _ := git(repo, "rev-parse", "main"); after != before {
		t.Errorf("main = %s, want %s, the commit it had before the merge", after, before)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)); err != nil {
		t.Errorf("ticket left blocked/: %v", err)
	}
}

// The lock on main, and the tests for it. More than one thing can write main at
// the same moment: a workflow that finishes a ticket and completes it without a
// person, a person who runs `orc.ai complete` in a terminal, two tickets ready
// at once. The cases that matter are these: two completions at once, one of
// them waiting; the waiting line naming who holds the lock; a lock file left
// behind by a process that died holding it, and one left behind by a refusal
// partway through the sequence, neither of which keeps anyone out.

// mainLockHeld asks the kernel whether the lock on repo's main is held, with a
// non-blocking LOCK_EX on a descriptor of its own: EWOULDBLOCK is a yes. A file
// that is merely there answers no, which is the whole design in one question -
// the flock is the lock, and the file is only where it is written.
func mainLockHeld(t *testing.T, repo string) bool {
	t.Helper()

	path := mainLockPath(repo)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("opening %s: %v", path, err)
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK)
	}
	// Free, so hand back what the probe just took: the probe must never be the
	// thing a completion has to wait for.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("unlocking %s: %v", path, err)
	}
	return false
}

// holdMainLock takes repo's lock on main from the test process itself and
// writes the identity a waiter should see named in its log line. An flock is
// held by an open file description, not by a process, so this blocks anything
// else that asks for the lock - including another goroutine of this test. It
// answers a release func; releasing twice is harmless, and the cleanup
// releases if the test forgets.
func holdMainLock(t *testing.T, repo string, pid int, cmd string) func() {
	t.Helper()

	path := mainLockPath(repo)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("opening %s: %v", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		t.Fatalf("%s is already held by something else: %v", path, err)
	}
	if _, err := fmt.Fprintf(f, "pid=%d\ncmd=%s\n", pid, cmd); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}

	var once sync.Once
	release := func() {
		once.Do(func() {
			_ = f.Truncate(0)
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})
	}
	t.Cleanup(release)
	return release
}

// deadPID answers a pid that no longer exists: a program run to the end and
// reaped, so its pid is free. That is what a completion that was killed leaves
// in the lock file - a name with nothing behind it.
func deadPID(t *testing.T) int {
	t.Helper()

	name, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no true(1) to run and reap for a pid that is gone")
	}
	cmd := exec.Command(name)
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return cmd.Process.Pid
}

// captureCompletionLog points the log at a buffer the test can read while the
// goroutine it is watching writes to it, and puts the old writer back. The
// completion logs from whichever goroutine runs it, so the plain
// bytes.Buffer the workflow tests use would race here.
func captureCompletionLog(t *testing.T) *safeBuffer {
	t.Helper()

	buf := &safeBuffer{}
	old := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return buf
}

// logged reports whether one line of the capture carries every one of wants.
func logged(buf *safeBuffer, wants ...string) bool {
	for _, line := range strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n") {
		all := true
		for _, want := range wants {
			if !strings.Contains(line, want) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

// completionResult is a completion's answer, gathered where it ran so the test
// that started it can read it without touching a buffer another goroutine
// still owns.
type completionResult struct {
	code int
	err  error
	out  string
}

// completeInBackground is completeTask on a goroutine of its own, which is how
// two completions get started together.
func completeInBackground(cfg *OrcAiConfig, ref string, ch chan<- completionResult) {
	var out bytes.Buffer
	code, err := completeTask(cfg, ref, &out)
	ch <- completionResult{code: code, err: err, out: out.String()}
}

// awaitCompletion is one background completion's answer, with a deadline so a
// completion that never comes back fails the test rather than hanging the
// suite. The deadline is generous: a completion runs the merged main's build,
// vet and tests, and a machine running the whole suite is not an idle one.
func awaitCompletion(t *testing.T, ch <-chan completionResult, what string) completionResult {
	t.Helper()

	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Minute):
		t.Fatalf("timed out waiting for %s", what)
		return completionResult{}
	}
}

// TestCompleteTwoTicketsAtOnceWaitsItsTurnAndBothLand is the collision the
// lock exists for: two tickets ready at the same moment, both completions
// started together, and main written by one and then by the other. Both
// succeed, each lands exactly one merge commit naming its own ticket, and the
// one that had to wait says in the log that it waited. Without the lock the
// second is the failure the ticket names: git refusing on .git/index.lock, or
// a main that is merged and a ticket that has not moved.
func TestCompleteTwoTicketsAtOnceWaitsItsTurnAndBothLand(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	const first, second = "first-in-11112222", "second-in-33334444"
	cfg := completeFixtures(t, first)
	repo := cfg.Docker.WorkDir
	writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: second, Agent: "coder"}, "# the other work\n")

	// Both tickets carry work, so both completions have a merge to make.
	for _, id := range []string{first, second} {
		wt, err := worktreeFor(cfg, id)
		if err != nil {
			t.Fatalf("worktreeFor %s: %v", id, err)
		}
		if err := os.WriteFile(filepath.Join(wt, id+".txt"), []byte("the work of "+id+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		commitIn(t, wt, "the work of "+id)
	}

	mergesOf := func() string {
		t.Helper()
		count, err := git(repo, "rev-list", "--merges", "--count", "main")
		if err != nil {
			t.Fatalf("git rev-list --merges: %v", err)
		}
		return count
	}

	logs := captureCompletionLog(t)
	firstDone, secondDone := make(chan completionResult, 1), make(chan completionResult, 1)
	go completeInBackground(cfg, first, firstDone)

	// The second starts only once the first is known to hold the lock, so the
	// wait this asserts on is the wait it is about rather than a coin toss of
	// scheduling.
	eventually(t, 10*time.Second, "the first completion to take main's lock",
		func() bool { return mainLockHeld(t, repo) })
	go completeInBackground(cfg, second, secondDone)

	r1, r2 := awaitCompletion(t, firstDone, "the first completion"), awaitCompletion(t, secondDone, "the second completion")
	if r1.code != 0 || r1.err != nil {
		t.Fatalf("completing %s: code %d, err %v; want success", first, r1.code, r1.err)
	}
	if r2.code != 0 || r2.err != nil {
		t.Fatalf("completing %s: code %d, err %v; want success", second, r2.code, r2.err)
	}

	// The waiter said so, and then got on with it.
	if !logged(logs, "waiting for main's lock", filepath.Join(".git", mainLockName)) {
		t.Errorf("the waiting line should name what it waits for and where the lock is:\n%s", logs.String())
	}
	if !logged(logs, "have main's lock") {
		t.Errorf("a completion that waited should say it got the lock:\n%s", logs.String())
	}

	// One merge commit per ticket, each naming the ticket it brought in, and no
	// other way for main to have moved.
	if got := mergesOf(); got != "2" {
		t.Errorf("main has %s merge commits, want exactly 2 - one per ticket", got)
	}
	subjects, err := git(repo, "log", "--merges", "--format=%s")
	if err != nil {
		t.Fatalf("git log --merges: %v", err)
	}
	for _, id := range []string{first, second} {
		if n := strings.Count(subjects, id); n != 1 {
			t.Errorf("merge subjects name %s %d times, want once:\n%s", id, n, subjects)
		}
	}
	for _, id := range []string{first, second} {
		if _, err := os.Stat(filepath.Join(repo, id+".txt")); err != nil {
			t.Errorf("%s's work is not in main: %v", id, err)
		}
		if _, err := os.Stat(filepath.Join(cfg.Mailbox.Complete, id+task.MarkdownSuffix)); err != nil {
			t.Errorf("ticket %s missing from complete/: %v", id, err)
		}
		if b := branchOut(t, repo, id); b != "" {
			t.Errorf("branch %s still exists: %q", id, b)
		}
	}

	// And main's checkout is clean: the lock file lives in .git, where git
	// neither sees it nor lets it be committed.
	if files, err := dirtyFiles(repo); err != nil || len(files) != 0 {
		t.Errorf("main's checkout = %v (%v), want it clean with the lock file in .git", files, err)
	}
	if mainLockHeld(t, repo) {
		t.Error("the lock is still held once both completions are done")
	}
}

// TestCompleteSameTicketTwiceMergesItOnce is the same collision with one
// ticket: two completions of it started together. The lock makes the second
// wait for the whole of the first, so it never reads a main that is merged and
// a ticket that has not moved - by the time it resolves the reference, the
// ticket is in complete/ and the answer is a refusal that says so. Exactly one
// merge commit exists, and neither caller tripped over git's own lock.
func TestCompleteSameTicketTwiceMergesItOnce(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	const id = "twice-run-4455aabb"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir

	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "one-copy.txt"), []byte("the work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "the work")

	logs := captureCompletionLog(t)
	a, b := make(chan completionResult, 1), make(chan completionResult, 1)
	go completeInBackground(cfg, id, a)
	eventually(t, 10*time.Second, "the first completion to take main's lock",
		func() bool { return mainLockHeld(t, repo) })
	go completeInBackground(cfg, id, b)

	r1, r2 := awaitCompletion(t, a, "the first completion"), awaitCompletion(t, b, "the second completion")
	ok, refused := 0, 0
	for _, r := range []completionResult{r1, r2} {
		switch {
		case r.code == 0 && r.err == nil:
			ok++
		case r.err != nil && strings.Contains(r.err.Error(), "no task matches"):
			refused++
			if strings.Contains(r.err.Error(), "index.lock") {
				t.Errorf("the loser was refused by git's own lock, not by the ticket having moved: %v", r.err)
			}
		default:
			t.Errorf("completion answered code %d, err %v; want the merge or the refusal that the ticket has moved", r.code, r.err)
		}
	}
	if ok != 1 || refused != 1 {
		t.Errorf("%d completions succeeded and %d were refused for the ticket having moved; want 1 and 1", ok, refused)
	}

	if count, err := git(repo, "rev-list", "--merges", "--count", "main"); err != nil || count != "1" {
		t.Errorf("main has %s merge commits (%v), want exactly one", count, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Complete, id+task.MarkdownSuffix)); err != nil {
		t.Errorf("the ticket is not in complete/: %v", err)
	}
	if files, err := dirtyFiles(repo); err != nil || len(files) != 0 {
		t.Errorf("main's checkout = %v (%v), want it clean", files, err)
	}
	if mainLockHeld(t, repo) {
		t.Error("the lock is still held once both completions are done")
	}
	if !logged(logs, "waiting for main's lock") {
		t.Errorf("the completion that waited should have said so:\n%s", logs.String())
	}
}

// TestCompleteWaitingNamesTheHolderInTheLog is the visibility half of waiting:
// the line says it is waiting, for what, and who is in the way - the pid and
// command the holder wrote into the lock file when it took it. While the lock
// is held by another, the completion has done nothing at all: main has not
// moved and the ticket has not moved, and the lock file is not a dirty file.
func TestCompleteWaitingNamesTheHolderInTheLog(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	const id = "wait-me-0a1b2c3d"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir

	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte("the work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "the work")

	const holderCmd = "orc.ai complete someone-elses-ticket"
	release := holdMainLock(t, repo, 424242, holderCmd)
	before, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}

	logs := captureCompletionLog(t)
	done := make(chan completionResult, 1)
	go completeInBackground(cfg, id, done)

	eventually(t, 10*time.Second, "the waiting line naming the holder", func() bool {
		return logged(logs, "waiting for main's lock", "424242", holderCmd)
	})

	// Waiting is waiting: nothing of the completion has happened yet.
	if head, _ := git(repo, "rev-parse", "main"); head != before {
		t.Errorf("main moved from %s to %s while the lock was held by another", before, head)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)); err != nil {
		t.Errorf("the ticket moved while the completion was still waiting: %v", err)
	}
	// The lock file sits in .git, so a completion in progress cannot make main
	// look dirty to the next one.
	if files, err := dirtyFiles(repo); err != nil || len(files) != 0 {
		t.Errorf("main's checkout = %v (%v), want clean with the lock file there", files, err)
	}

	release()
	r := awaitCompletion(t, done, "the completion to go on once the lock is free")
	if r.code != 0 || r.err != nil {
		t.Fatalf("after the holder let go: code %d, err %v; want success", r.code, r.err)
	}
	if head, _ := git(repo, "rev-parse", "main"); head == before {
		t.Error("the completion never merged once it had the lock")
	}
	if !logged(logs, "have main's lock") {
		t.Errorf("the log should say the wait ended:\n%s", logs.String())
	}
}

// TestCompleteTakesALockFileLeftByADeadProcess is the killed completion: it
// left the lock file behind, naming a pid that is gone. Nobody deletes it -
// the lock is the flock and the kernel dropped it when that process ended - so
// the next completion walks straight in, writes itself into the same file, and
// never has a reason to wait.
func TestCompleteTakesALockFileLeftByADeadProcess(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	const id = "stale-lock-99aabbcc"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir

	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte("the work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "the work")

	path := mainLockPath(repo)
	dead := deadPID(t)
	stale := fmt.Sprintf("pid=%d\ncmd=orc.ai complete killed-halfway\n", dead)
	if err := os.WriteFile(path, []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}
	if mainLockHeld(t, repo) {
		t.Fatalf("%s holds the lock with no process behind it: the lock would be a file, not an flock", path)
	}

	logs := captureCompletionLog(t)
	started := time.Now()
	var out bytes.Buffer
	code, err := completeTask(cfg, id, &out)
	if code != 0 || err != nil {
		t.Fatalf("completeTask over a dead holder's file: code %d, err %v; want success", code, err)
	}
	if logged(logs, "waiting") {
		t.Errorf("a lock file no one holds should make no one wait:\n%s", logs.String())
	}
	if time.Since(started) > time.Minute {
		t.Errorf("completing took %s over a lock file no one holds", time.Since(started))
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the completion removed the lock file rather than taking it: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Complete, id+task.MarkdownSuffix)); err != nil {
		t.Errorf("the ticket is not in complete/: %v", err)
	}
}

// The two halves of the next test: the env the child reads, and the test it
// runs. Running the test binary again is the only way to get a holder that
// really dies, which is what the flock is released by.
const (
	lockHelperFileEnv = "ORC_MAIN_LOCK_HELPER_FILE"
	lockHelperCmdEnv  = "ORC_MAIN_LOCK_HELPER_CMD"
)

// TestMainLockHolderHelper is the child half of
// TestCompleteLockGoesWithTheProcessThatHeldIt: with its env set it takes the
// lock on the file named, records itself as the holder, prints ready, and
// stays holding it until it is killed. Run on its own, it does nothing.
func TestMainLockHolderHelper(t *testing.T) {
	path := os.Getenv(lockHelperFileEnv)
	if path == "" {
		t.Skip("the child half of TestCompleteLockGoesWithTheProcessThatHeldIt")
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stdout, "helper:", err)
		return
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		fmt.Fprintln(os.Stdout, "helper:", err)
		return
	}
	fmt.Fprintf(f, "pid=%d\ncmd=%s\n", os.Getpid(), os.Getenv(lockHelperCmdEnv))
	fmt.Println("ready")

	// Held until killed. A timer keeps the runtime from calling an idle
	// goroutine a deadlock; the parent ends this one with a signal.
	for {
		time.Sleep(time.Second)
	}
}

// TestCompleteLockGoesWithTheProcessThatHeldIt is why no stale lock is ever
// anyone's to delete: the lock is an flock on an open descriptor, and the
// kernel lets go when the process ends - SIGKILL, or the SIGINT of a person at
// a terminal who decides this completion has taken long enough. The file stays
// behind with the dead holder's name in it; the next caller takes the lock
// anyway, immediately.
func TestCompleteLockGoesWithTheProcessThatHeldIt(t *testing.T) {
	for _, sig := range []struct {
		name string
		sig  syscall.Signal
	}{
		{"SIGKILL", syscall.SIGKILL},
		{"SIGINT", syscall.SIGINT},
	} {
		t.Run(sig.name, func(t *testing.T) {
			// Only the .git directory is needed to hold the lock, so the test
			// makes one rather than a whole repository: what is being killed is a
			// lock holder, not a merge.
			repo := t.TempDir()
			if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
			path := mainLockPath(repo)
			const holderCmd = "orc.ai complete killed-halfway-11223344"

			// A helper process, holding the lock and named in the file.
			cmd := exec.Command(os.Args[0], "-test.run=TestMainLockHolderHelper", "-test.timeout=60s")
			cmd.Env = append(os.Environ(), lockHelperFileEnv+"="+path, lockHelperCmdEnv+"="+holderCmd)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatalf("StdoutPipe: %v", err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatalf("starting the holder: %v", err)
			}
			t.Cleanup(func() {
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				_ = cmd.Wait()
			})

			ready := make(chan bool, 1)
			go func() {
				scanner := bufio.NewScanner(stdout)
				for scanner.Scan() {
					if strings.Contains(scanner.Text(), "ready") {
						ready <- true
						return
					}
				}
				ready <- false
			}()
			select {
			case ok := <-ready:
				if !ok {
					t.Fatal("the holder process went away before it said it had the lock")
				}
			case <-time.After(time.Minute):
				t.Fatal("the holder process never said it had the lock")
			}
			if !mainLockHeld(t, repo) {
				t.Fatal("the kernel does not see the lock the helper process holds")
			}

			// It dies holding it. Nothing about the completion is graceful
			// here, which is the point: no deferred release runs on SIGKILL.
			if err := cmd.Process.Signal(sig.sig); err != nil {
				t.Fatalf("signalling the holder with %s: %v", sig.name, err)
			}
			// The holder's own answer is a signalled exit, which is what was asked
			// for. What matters is that Wait comes back: the process is gone, and
			// that is the event that lets the lock go.
			if err := cmd.Wait(); err != nil {
				var exit *exec.ExitError
				if !errors.As(err, &exit) {
					t.Errorf("waiting for the %s'd holder: %v", sig.name, err)
				}
			}

			// The file is still there, still naming it, and the lock is free.
			contents, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading %s after the holder died: %v", path, err)
			}
			if !strings.Contains(string(contents), holderCmd) {
				t.Errorf("the lock file left behind = %q, want it still naming %q", contents, holderCmd)
			}
			if mainLockHeld(t, repo) {
				t.Errorf("the lock is still held after the holder died of %s", sig.name)
			}

			// The next caller walks in and writes itself into the same file.
			var held []byte
			if err := withMainLock(repo, func() error {
				held, _ = os.ReadFile(path)
				if !mainLockHeld(t, repo) {
					t.Error("inside the critical section, the lock does not look held")
				}
				return nil
			}); err != nil {
				t.Fatalf("withMainLock after the holder died: %v", err)
			}
			if !strings.Contains(string(held), fmt.Sprintf("pid=%d", os.Getpid())) {
				t.Errorf("the lock file while held = %q, want this process named in it", held)
			}
			if !strings.Contains(string(held), "cmd=") {
				t.Errorf("the lock file while held = %q, want the command named in it too", held)
			}
			if contents, err := os.ReadFile(path); err != nil || len(contents) != 0 {
				t.Errorf("the lock file after release = %q (%v), want it emptied", contents, err)
			}
		})
	}
}

// TestCompleteRefusalLeavesTheLockFree is the other half of releasing: the
// sequence failed on purpose, inside the lock, and the lock goes back the same
// way a success takes it back. The completion after the refusal walks
// straight in - it does not wait for a holder that is no longer one.
func TestCompleteRefusalLeavesTheLockFree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	const id = "refuse-me-55667788"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir

	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte("the work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "the work")

	// A refusal after the lock is taken and before anything is merged: main's
	// own checkout is dirty, which is where the completion stops.
	scratch := filepath.Join(repo, "scratch.txt")
	if err := os.WriteFile(scratch, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if code, err := completeTask(cfg, id, &out); code == 0 || err == nil {
		t.Fatalf("a dirty main: code %d, err %v; want a refusal", code, err)
	}
	if mainLockHeld(t, repo) {
		t.Error("the refusal left main's lock held")
	}
	// The holder is written when the lock is taken and let go when it is
	// released, refusal included: the file names nobody once the lock is free.
	if contents, err := os.ReadFile(mainLockPath(repo)); err != nil || len(contents) != 0 {
		t.Errorf("the lock file after the refusal = %q (%v), want it emptied", contents, err)
	}

	// And the completion the refusal was standing in the way of runs through,
	// with nothing between the two but the removal of the dirty file.
	if err := os.Remove(scratch); err != nil {
		t.Fatal(err)
	}
	logs := captureCompletionLog(t)
	out.Reset()
	code, err := completeTask(cfg, id, &out)
	if code != 0 || err != nil {
		t.Fatalf("completeTask after the refusal: code %d, err %v; want success", code, err)
	}
	if logged(logs, "waiting for main's lock") {
		t.Errorf("the completion after a refusal should not have had to wait:\n%s", logs.String())
	}
	if count, err := git(repo, "rev-list", "--merges", "--count", "main"); err != nil || count != "1" {
		t.Errorf("main has %s merge commits (%v), want exactly one", count, err)
	}
}
