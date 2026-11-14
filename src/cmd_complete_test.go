package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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

	cfg := gitCfg(t, repo, worktrees)
	cfg.Mailbox.Blocked = filepath.Join(t.TempDir(), "blocked")
	cfg.Mailbox.Complete = filepath.Join(t.TempDir(), "complete")
	cfg.Mailbox.TaskExt = []string{task.MarkdownSuffix}

	for _, kv := range [][2]string{
		{"GIT_AUTHOR_NAME", "orc"}, {"GIT_AUTHOR_EMAIL", "orc@example.com"},
		{"GIT_COMMITTER_NAME", "orc"}, {"GIT_COMMITTER_EMAIL", "orc@example.com"},
	} {
		t.Setenv(kv[0], kv[1])
	}

	if err := os.MkdirAll(cfg.Mailbox.Blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)
	if err := os.WriteFile(path, []byte("---\nid: "+id+"\nagent: coder\n---\n# the work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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
