package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitEnv is the environment every test commit is made with: an author and a
// committer, so git needs no machine identity and reads none. It drops the
// ambient GIT_DIR, GIT_WORK_TREE and GIT_INDEX_FILE as well: a test run inside
// an agent container inherits those variables, and git with them would operate
// against the container's read-only repository rather than the throwaway one
// the test is building. TestMain unsets the same three for the whole binary;
// this is belt and braces for the commands that get an explicit environment.
func gitEnv() []string {
	env := make([]string, 0, len(os.Environ()))
	for _, e := range os.Environ() {
		if k := e[:strings.IndexByte(e, '=')]; k == "GIT_DIR" || k == "GIT_WORK_TREE" || k == "GIT_INDEX_FILE" {
			continue
		}
		env = append(env, e)
	}
	return append(env,
		"GIT_AUTHOR_NAME=orc", "GIT_AUTHOR_EMAIL=orc@example.com",
		"GIT_COMMITTER_NAME=orc", "GIT_COMMITTER_EMAIL=orc@example.com")
}

// gitRepo makes a throwaway repository at dir with one commit, so a test has
// something to cut a worktree from. It signs its own commits, so no machine
// identity is needed or read.
func gitRepo(t *testing.T, dir string) {
	t.Helper()

	env := gitEnv()
	commit := func(msg, file, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"-C", dir, "add", file},
			{"-C", dir, "commit", "-m", msg, file},
		} {
			cmd := exec.Command("git", args...)
			cmd.Env = env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
			}
		}
	}

	cmd := exec.Command("git", "-c", "init.defaultBranch=main", "init", dir)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	commit("first", "README.md", "a project\n")
}

// gitCfg is a config shaped like a loaded one: a repository at docker.workDir and
// worktrees under git.workDir.
func gitCfg(t *testing.T, repo, worktrees string) *OrcAiConfig {
	t.Helper()
	cfg := &OrcAiConfig{}
	cfg.Docker.WorkDir = repo
	cfg.Git.WorktreeDir = worktrees
	return cfg
}

// branchOut is what `git branch --list id` says, with the "+ " git puts in front
// of a branch that is checked out in a worktree removed, so the test can count
// the branch and nothing else.
func branchOut(t *testing.T, repo, id string) string {
	t.Helper()
	out, err := git(repo, "branch", "--list", id)
	if err != nil {
		t.Fatalf("git branch --list %s: %v", id, err)
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(out), "+ "))
}

// commitIn commits what is in dir, the worktree, under the same identity as
// gitRepo. It exists so a test can leave work on a branch the way a run does.
func commitIn(t *testing.T, dir, msg string) {
	t.Helper()
	env := gitEnv()
	for _, args := range [][]string{{"-C", dir, "add", "-A"}, {"-C", dir, "commit", "-m", msg}} {
		cmd := exec.Command("git", args...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s in %s: %v: %s", args[2], dir, err, out)
		}
	}
}

// TestWorktreeForCases runs the three cases in worktreeFor's order: a brand-new
// ticket, a second run that finds the first run's tree, and a run that finds only
// the branch. A branch is created once, wherever it is found again.
func TestWorktreeForCases(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := t.TempDir()
	worktrees := filepath.Join(t.TempDir(), "wt")
	gitRepo(t, repo)
	cfg := gitCfg(t, repo, worktrees)
	id := "fix-thing-1a4b3c4d"
	want := filepath.Join(worktrees, id)

	// Case 3: neither directory nor branch exists; -b creates the branch at HEAD.
	dir, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("first worktreeFor: %v", err)
	}
	if dir != want {
		t.Fatalf("worktreeFor = %q, want %q", dir, want)
	}
	if out := branchOut(t, repo, id); out != id {
		t.Fatalf("branch %s: %q, want it to exist exactly once", id, out)
	}
	// And it is the main checkout's tree, not a copy of nowhere: the first commit's
	// file is in it.
	if b, err := os.ReadFile(filepath.Join(dir, "README.md")); err != nil || !strings.Contains(string(b), "a project") {
		t.Fatalf("worktree holds %q (%v), want the repository's tree", b, err)
	}

	// The second run of the ticket changes something and commits it to its branch.
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("first run's work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, dir, "first run")

	// Case 1: the directory is already there, use it, and the second run sees what
	// the first one did.
	dir2, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("second worktreeFor: %v", err)
	}
	if dir2 != want {
		t.Fatalf("second worktreeFor = %q, want the same %q", dir2, want)
	}
	if _, err := os.Stat(filepath.Join(dir2, "note.txt")); err != nil {
		t.Fatalf("second run's tree is missing the first run's file: %v", err)
	}

	// Case 2: the branch exists but the directory does not - delete the directory
	// by hand, the way a person would - and worktree add without -b picks the
	// branch up where it was left.
	if err := os.RemoveAll(want); err != nil {
		t.Fatal(err)
	}
	dir3, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("third worktreeFor: %v", err)
	}
	if dir3 != want {
		t.Fatalf("third worktreeFor = %q, want %q", dir3, want)
	}
	if b, err := os.ReadFile(filepath.Join(dir3, "note.txt")); err != nil || string(b) != "first run's work\n" {
		t.Fatalf("branch was not picked up where left: %q (%v)", b, err)
	}
	// One branch, still: the recreation did not make a second one, and git
	// registers the worktree again, one entry per ticket that has ever run.
	if out := branchOut(t, repo, id); out != id {
		t.Fatalf("branch %s: %q, want it to exist exactly once", id, out)
	}
	// Two registrations and no more: git's own name for the main checkout, and
	// this ticket's directory. Naming the paths says what a count of lines only
	// implies, and survives git changing how it prints a row.
	main, err := repoRoot(repo)
	if err != nil {
		t.Fatalf("repoRoot: %v", err)
	}
	out, err := git(repo, "worktree", "list")
	if err != nil {
		t.Fatalf("git worktree list: %v", err)
	}
	held := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 {
			held[fields[0]] = true
		}
	}
	if len(held) != 2 || !held[main] || !held[want] {
		t.Errorf("worktree list = %q, want %s and %s and nothing else", out, main, want)
	}

	// One entry per ticket that has ever run, not one in total: a second ticket gets its
	// own directory and its own branch, and the first one keeps what it had.
	other, err := worktreeFor(cfg, "another-ticket-99887766")
	if err != nil {
		t.Fatalf("worktreeFor a second ticket: %v", err)
	}
	out, err = git(repo, "worktree", "list")
	if err != nil {
		t.Fatalf("git worktree list: %v", err)
	}
	held = map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 {
			held[fields[0]] = true
		}
	}
	if len(held) != 3 || !held[main] || !held[want] || !held[other] {
		t.Errorf("worktree list = %q, want %s, %s and %s", out, main, want, other)
	}
}

// TestWorktreeForWithoutRepository checks the run that does not start: no
// repository at docker.workDir means no worktree, the error says why, and nothing
// half-made is left behind.
func TestWorktreeForWithoutRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	plain := t.TempDir() // a directory, and nothing that is a repository
	worktrees := filepath.Join(t.TempDir(), "wt")
	cfg := gitCfg(t, plain, worktrees)
	id := "fix-thing-1a4b3c4d"

	_, err := worktreeFor(cfg, id)
	if err == nil {
		t.Fatal("worktreeFor with no repository: err = nil, want it to say there is no repository")
	}
	if !strings.Contains(err.Error(), "no git repository") {
		t.Errorf("err = %v, want it to say there is no repository", err)
	}
	// No half-made worktree: the ticket's directory was never made, and the
	// worktrees root was never made either.
	if _, err := os.Stat(filepath.Join(worktrees, id)); !os.IsNotExist(err) {
		t.Errorf("%s exists (%v), want nothing left behind", filepath.Join(worktrees, id), err)
	}
	if _, err := os.Stat(worktrees); !os.IsNotExist(err) {
		t.Errorf("%s exists (%v), want nothing left behind", worktrees, err)
	}
}

// TestWorktreeForReusesAnExistingDirectory covers case 1's reason for being: the
// check is of the directory rather than a question to git, so a tree a person
// moved or git lost registration of is still the tree a second run gets.
func TestWorktreeForReusesAnExistingDirectory(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := t.TempDir()
	worktrees := filepath.Join(t.TempDir(), "wt")
	gitRepo(t, repo)
	cfg := gitCfg(t, repo, worktrees)
	id := "fix-thing-1a4b3c4d"

	dir := filepath.Join(worktrees, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kept.txt"), []byte("here\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor over an existing directory: %v", err)
	}
	if got != dir {
		t.Fatalf("worktreeFor = %q, want the directory that was already there", got)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "kept.txt")); err != nil || string(b) != "here\n" {
		t.Fatalf("existing directory was touched: %q (%v)", b, err)
	}
	// And nothing was added to the repository on the way: no branch by that name.
	if out := branchOut(t, repo, id); out != "" {
		t.Errorf("branch %s appeared: %q", id, out)
	}
}

// TestRepoRoot is the lookup and the check in one command: the toplevel comes
// back for a directory inside a repository, whatever the depth, and a non-zero
// exit for a directory that is not in one.
func TestRepoRoot(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := t.TempDir()
	gitRepo(t, repo)
	inner := filepath.Join(repo, "src", "deep")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := repoRoot(inner)
	if err != nil {
		t.Fatalf("repoRoot(%s): %v", inner, err)
	}
	if want, _ := filepath.Abs(repo); got != want {
		t.Errorf("repoRoot = %q, want %q", got, want)
	}

	plain := t.TempDir()
	if _, err := repoRoot(plain); err == nil || !strings.Contains(err.Error(), "no git repository") {
		t.Errorf("repoRoot(%s) = %v, want a no-repository error", plain, err)
	}
}

// TestDefaultGitWorkDir checks the default and the override: unset means a sibling
// of docker.workDir named <repo folder name>-wt, and a written value stands.
// branchExists has to tell three answers apart: the branch is there, the branch is not,
// and git could not answer at all. Reading the third as the second is the bug this table
// is for - a repository it cannot open must not look like a repository with no branch, or
// a run would cut a branch it should have refused to touch.
func TestBranchExists(t *testing.T) {
	repo := t.TempDir()
	gitRepo(t, repo)

	if got, err := branchExists(repo, "main"); err != nil || !got {
		t.Errorf("branchExists(main) = %v, %v; want true, nil", got, err)
	}
	if got, err := branchExists(repo, "no-such-branch"); err != nil || got {
		t.Errorf("branchExists(no-such-branch) = %v, %v; want false, nil", got, err)
	}

	// A plain directory: git exits 128, and that is an error rather than "no branch".
	if got, err := branchExists(t.TempDir(), "main"); err == nil || got {
		t.Errorf("branchExists outside a repository = %v, %v; want false and an error", got, err)
	}
}

// A default git.workDir is a sibling of the repository, and stays one when docker.workDir
// points somewhere inside that repository: a worktree made inside the checkout would turn
// up in its own git status.
func TestWorktreeRoot(t *testing.T) {
	repo := t.TempDir()
	gitRepo(t, repo)

	cfg := &OrcAiConfig{}
	cfg.Docker.WorkDir = repo
	root, err := worktreeRoot(cfg)
	if err != nil {
		t.Fatalf("worktreeRoot: %v", err)
	}
	if want := filepath.Join(filepath.Dir(repo), filepath.Base(repo)+"-wt"); root != want {
		t.Errorf("worktreeRoot = %q, want %q", root, want)
	}

	inside := filepath.Join(repo, "src")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Docker.WorkDir = inside
	if root, err = worktreeRoot(cfg); err != nil {
		t.Fatalf("worktreeRoot from a subdirectory: %v", err)
	}
	if want := filepath.Join(filepath.Dir(repo), filepath.Base(repo)+"-wt"); root != want {
		t.Errorf("worktreeRoot from %s = %q, want the repository's sibling %q", inside, root, want)
	}

	// A configured one is used as it stands, and needs no repository to answer.
	cfg.Git.WorktreeDir = filepath.Join(t.TempDir(), "mine")
	cfg.Docker.WorkDir = t.TempDir()
	if root, err = worktreeRoot(cfg); err != nil || root != cfg.Git.WorktreeDir {
		t.Errorf("worktreeRoot with git.worktreeDir = %q, %v; want %q", root, err, cfg.Git.WorktreeDir)
	}
}

// TestSuitePassesUnderAmbientGitEnv is the proof that the suite does not depend
// on ambient git variables: it re-runs itself in a process carrying GIT_DIR,
// GIT_WORK_TREE and GIT_INDEX_FILE pointing at a throwaway repository the suite
// does not own - exactly the environment an agent container carries - and the
// inner run must finish green. Without the scrub in TestMain and the filtering
// in gitEnv, the inner run fails every test that touches git.
func TestSuitePassesUnderAmbientGitEnv(t *testing.T) {
	if os.Getenv("ORC_AI_TEST_AMBIENT_GIT") != "" {
		return // the inner run: its result is the outer test's to check
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}

	// A repository the suite under test does not own, with a worktree and an index
	// of its own: the container's three variables, in miniature.
	dir := t.TempDir()
	gitRepo(t, dir)

	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	cmd := exec.Command("go", "test", "-count=1", "./...")
	cmd.Dir = wd
	cmd.Env = append(os.Environ(),
		"GIT_DIR="+filepath.Join(dir, ".git"),
		"GIT_WORK_TREE="+dir,
		"GIT_INDEX_FILE="+filepath.Join(dir, ".git", "index"),
		"ORC_AI_TEST_AMBIENT_GIT=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test under ambient git variables: %v:\n%s", err, out)
	}
}

// A written git.workDir still resolves against the working directory, the way the other
// configured paths do.
func TestGitWorktreeDirFromConfig(t *testing.T) {
	local := writeLocal(t, "git:\n  worktreeDir: ../elsewhere\n")
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if want := filepath.Clean(filepath.Join(filepath.Dir(local), "../elsewhere")); cfg.Git.WorktreeDir != want {
		t.Errorf("git.worktreeDir = %q, want %q", cfg.Git.WorktreeDir, want)
	}
}
