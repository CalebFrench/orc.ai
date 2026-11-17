package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/CalebFrench/task"
)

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
	if held := worktreeRegistrations(t, repo); len(held) != 2 || !held[main] || !held[want] {
		t.Errorf("worktree registrations = %v, want %s and %s and nothing else", held, main, want)
	}

	// One entry per ticket that has ever run, not one in total: a second ticket gets its
	// own directory and its own branch, and the first one keeps what it had.
	other, err := worktreeFor(cfg, "another-ticket-99887766")
	if err != nil {
		t.Fatalf("worktreeFor a second ticket: %v", err)
	}
	if held := worktreeRegistrations(t, repo); len(held) != 3 || !held[main] || !held[want] || !held[other] {
		t.Errorf("worktree registrations = %v, want %s, %s and %s", held, main, want, other)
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

// notABranchOrPath is the id table: every one of these is a name a file dropped
// into the mailbox could carry, and none of them is both one directory name and a
// branch. The phrase is the one a person reads in the watcher's log as the ticket
// goes back to blocked/, so it is what the assertions check rather than merely
// that an error came back.
//
// Git is the authority for the half it decides, so the table records what git says
// rather than what a rule written here would say: `don't-1a2b3c4d` is refused by
// nothing, since a bare apostrophe is allowed in a branch name, and the
// hand-dropped name in the ticket fails on its space and not on its apostrophe.
//
// The two @{-1} forms are the ones the chosen spelling of check-ref-format refuses
// and the `--branch` spelling may not, standing where a repository can resolve
// them; see TestBranchShorthandIsNeverABranchNamedForTheTask. The dash and HEAD
// forms are the other way round - a legal ref name and no branch - and
// TestSafeTaskIDSaysWhatTheBranchFlagSays is what keeps those two rules here in
// step with git.
var notABranchOrPath = []struct{ id, why string }{
	{"..", "a file named ...md stems to this, and Join makes it the parent"},
	{".", "a file named ..md, and Join makes it the directory itself"},
	{"a:b", "git: a ref name may not carry a colon"},
	{"a..b", "git: a ref name may not carry .."},
	{"one agent's run-9d970c36", "git: a ref name may not carry a space, which is what the hand-dropped one agent's run-9d970c36.md has"},
	{"-leading-dash", "git reads a leading dash as an option and refuses it"},
	{"...md.wip", "the all-dot id in its in-flight form: no ref component begins with a dot"},
	{"...md.frozen", "the all-dot id while it is being edited, and the same refusal"},
	{"HEAD", "git: a legal ref name and no branch name, so no tree to build on"},
	{"@{-1}", "the branch you were on before, which only a repository's reflog can turn into a name - and no branch may be named for it"},
	{"@{upstream}", "a remote-tracking shorthand, which resolves or not according to config and is no name of its own"},
	{"a/b", "two path components, not one"},
	{"", "nothing at all to name a directory with"},
}

func TestSafeTaskID(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	for _, tc := range notABranchOrPath {
		got, err := safeTaskID(tc.id)
		if err == nil {
			t.Errorf("safeTaskID(%q) = %q, nil; want it refused (%s)", tc.id, got, tc.why)
			continue
		}
		if got != "" {
			t.Errorf("safeTaskID(%q) = %q, want no id back beside the error", tc.id, got)
		}
		if want := tc.id + " " + wantPhrase; !strings.Contains(err.Error(), want) {
			t.Errorf("safeTaskID(%q) error = %v, want it to say %q", tc.id, err, want)
		}
		// Naming the id alone would leave a person guessing which half failed.
		if rest := strings.TrimSpace(strings.Replace(err.Error(), wantPhrase, "", 1)); rest == "" {
			t.Errorf("safeTaskID(%q) error = %v, want a reason beside %q", tc.id, err, wantPhrase)
		}
	}

	// What task new mints still works, unchanged: no lowercasing, no trimming,
	// nothing rewritten on the way through the check.
	for _, id := range []string{"fix-thing-1a4b3c4d", "a_b-C7", "don't-1a2b3c4d"} {
		got, err := safeTaskID(id)
		if err != nil || got != id {
			t.Errorf("safeTaskID(%q) = %q, %v; want it back as it stands", id, got, err)
		}
	}
}

// The phrase every refusal is built on, named once so a test cannot pass on a
// message that stopped short of a reason.
const wantPhrase = "is not a branch or a path component"

// firstLine is what a refusal passes on from git, so a test says which of git's
// lines a person ends up reading: the fatal, never the option list after it.
func TestFirstLineKeepsGitSFirstLine(t *testing.T) {
	if got := firstLine("fatal: hmm\nusage: git check-ref-format [...]"); got != "fatal: hmm" {
		t.Errorf("firstLine = %q, want %q", got, "fatal: hmm")
	}
	if got := firstLine("one line"); got != "one line" {
		t.Errorf("firstLine = %q, want it back as it stands", got)
	}
}

// TestWorktreeForRefusesAnIDThatIsNotABranchOrAPath is the mount of a directory
// nobody chose, stopped. The worktrees root is a directory whose parent exists and
// holds something of value, which is the shape of the failure: with an id of ..,
// filepath.Join(root, "..") names that parent, isDir answers yes, and worktreeFor
// returns it without asking git anything - so the check has to come before that
// early return, which is where it sits.
func TestWorktreeForRefusesAnIDThatIsNotABranchOrAPath(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := t.TempDir()
	gitRepo(t, repo)
	above := t.TempDir() // what a run of .. would be given as /work
	worktrees := filepath.Join(above, "wt")
	cfg := gitCfg(t, repo, worktrees)

	// Something of value next door, so "nothing was made or changed up there" is
	// a fact a test can see rather than an absence it hopes for.
	if err := os.WriteFile(filepath.Join(above, "someone-elses-project.txt"), []byte("do not mount me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := dirNames(t, above)
	mainTree, err := repoRoot(repo)
	if err != nil {
		t.Fatalf("repoRoot: %v", err)
	}

	for _, tc := range notABranchOrPath {
		// No error and no directory, together: the one the ticket names was a path
		// and no error at all, and the path it gave was above - the parent of the
		// worktrees root, whose directory really is there, which is why isDir
		// answered for it. Every id is reported, not just the first.
		got, err := worktreeFor(cfg, tc.id)
		if err == nil || got != "" {
			t.Errorf("worktreeFor(%q) = %q, %v; want it refused with no directory, above all not %s (%s)",
				tc.id, got, err, above, tc.why)
			continue
		}
		if want := tc.id + " " + wantPhrase; !strings.Contains(err.Error(), want) {
			t.Errorf("worktreeFor(%q) error = %v, want it to say %q", tc.id, err, want)
		}
	}

	// No directory was created: not the worktrees root, and nothing beside it.
	if isDir(worktrees) {
		t.Errorf("a refused id made the worktrees root %s", worktrees)
	}
	if after := dirNames(t, above); !slices.Equal(before, after) {
		t.Errorf("%s changed: before %v, after %v", above, before, after)
	}
	// No branch was attempted, and no worktree registered: the repository is as
	// gitRepo left it, main and nothing else.
	if out := branchList(t, repo); out != "main" {
		t.Errorf("branches = %q, want only main", out)
	}
	if held := worktreeRegistrations(t, repo); len(held) != 1 || !held[mainTree] {
		t.Errorf("worktree registrations = %v, want only the main checkout at %s", held, mainTree)
	}
}

// TestWorktreeForAndRunLogPathForAValidIDAreUnchanged is the other half of the
// guard: an id that was always fine gets the same tree, the same branch and the
// same log file as before it existed.
func TestWorktreeForAndRunLogPathForAValidIDAreUnchanged(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := t.TempDir()
	gitRepo(t, repo)
	worktrees := filepath.Join(t.TempDir(), "wt")
	cfg := gitCfg(t, repo, worktrees)
	cfg.Agent.LogDir = filepath.Join(t.TempDir(), "logs")

	const id, agent, run = "fix-thing-1a4b3c4d", "coder", "a1b2c3d4e5f6"

	got, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if want := filepath.Join(worktrees, id); got != want {
		t.Errorf("worktreeFor = %q, want %q", got, want)
	}
	if out := branchOut(t, repo, id); out != id {
		t.Errorf("branch %s = %q, want it made as it always was", id, out)
	}
	if b, err := os.ReadFile(filepath.Join(got, "README.md")); err != nil || string(b) != "a project\n" {
		t.Fatalf("the worktree holds %q (%v), want the repository's tree", b, err)
	}

	logPath, err := runLogPath(cfg, id, agent, run)
	if err != nil {
		t.Fatalf("runLogPath: %v", err)
	}
	if want := filepath.Join(cfg.Agent.LogDir, id, agent+"-"+run+task.LogSuffix); logPath != want {
		t.Errorf("runLogPath = %q, want %q", logPath, want)
	}
}

// TestResolveStillReadsATaskThatNoRunCanTake keeps the two acts apart. Reading a
// ticket by its full id and running it are different questions, and the guard is
// on the way to running only: the hand-dropped file resolves, lists and reads,
// while a run of it stops with a reason. Loosening the check to keep such a task
// running, or hiding it from the resolver, would both be wrong, and this test is
// the note that says so.
func TestResolveStillReadsATaskThatNoRunCanTake(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	const id = "one agent's run-9d970c36"
	path := filepath.Join(dir, id+task.MarkdownSuffix)
	if err := os.WriteFile(path, []byte("---\nid: "+id+"\nagent: coder\n---\n\n## Read me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	exts := []string{task.MarkdownSuffix}

	matches, err := task.Resolve([]string{dir}, id, exts)
	if err != nil || len(matches) != 1 || matches[0].ID != id || matches[0].Path != path {
		t.Fatalf("Resolve = %+v, %v; want the hand-dropped task", matches, err)
	}
	if _, err := safeTaskID(id); err == nil {
		t.Errorf("safeTaskID(%q) = nil; want a run of it refused even though it resolves", id)
	}
}

// TestSafeTaskIDAnswersTheSameWhereverTheWatcherStands is the property that made
// branchNameOK ask git about refs/heads/<name> rather than the `--branch <name>`
// that resolves branch shorthands: a refusal has to mean the same thing wherever
// it was asked, because worktreeFor runs wherever the shell stood when orc.ai was
// typed and runLogPath runs wherever the watcher stands. The three places here are
// a plain directory, a repository with a reflog naming a previous branch, and a
// plain directory carrying a GIT_DIR that points at nothing. The verdict is what
// is compared, not the wording.
func TestSafeTaskIDAnswersTheSameWhereverTheWatcherStands(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	plain := t.TempDir()
	repo := t.TempDir()
	gitRepo(t, repo)
	checkoutRound(t, repo) // reflog: moved from side to main, so @{-1} has an answer here

	ids := []string{"main", "fix-thing-1a2b3c4d", "don't-1a2b3c4d"}
	for _, tc := range notABranchOrPath {
		ids = append(ids, tc.id)
	}
	ids = append(ids, "@{1}", "@{u}", "@{upstream}")

	verdicts := func() map[string]string {
		seen := make(map[string]string, len(ids))
		for _, id := range ids {
			seen[id] = "accepted"
			if _, err := safeTaskID(id); err != nil {
				seen[id] = "refused"
			}
		}
		return seen
	}

	t.Chdir(plain)
	atPlain := verdicts()

	t.Chdir(repo)
	atRepo := verdicts()

	bogus := t.TempDir()
	t.Setenv("GIT_DIR", filepath.Join(bogus, "no-such-repository.git"))
	t.Chdir(bogus)
	underBogusGitDir := verdicts()

	for _, id := range ids {
		if atRepo[id] != atPlain[id] || underBogusGitDir[id] != atPlain[id] {
			t.Errorf("safeTaskID(%q) says %s in a plain directory, %s inside a repository with a reflog and %s under a GIT_DIR pointing at nothing; a refusal must mean the same thing wherever the watcher stands",
				id, atPlain[id], atRepo[id], underBogusGitDir[id])
		}
	}
	// So the comparison above cannot pass by every id landing on one answer: the
	// shorthand is refused in all three places and an ordinary id accepted in all
	// three.
	if atPlain["@{-1}"] != "refused" || atPlain["fix-thing-1a2b3c4d"] != "accepted" {
		t.Errorf("verdicts in a plain directory = %v, want @{-1} refused and fix-thing-1a4b3c4d accepted", atPlain)
	}
}

// TestSafeTaskIDAnswersWhereGitCannotResolveItsRepository is the other reason
// branchNameOK asks about a full ref name: the `--branch` spelling the ticket names
// answers about an ordinary name in a plain directory, but not from a directory it
// cannot make sense of, and a guard built on it stops every run standing there. The
// directory here is the shape of /work inside an agent container - a .git pointer
// naming a path that is not there - and git 2.54 answers `--branch` from it with
// `fatal: not a git repository: (null)` and exit 128, while the full ref name asked
// in the same place answers normally. The assertion is the one that holds whatever
// git does with the flag: an ordinary id is still accepted, because a guard that
// cannot ask its question must not answer it with a refusal.
func TestSafeTaskIDAnswersWhereGitCannotResolveItsRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /nowhere/orc.ai/.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	if _, err := git(dir, "rev-parse", "--git-dir"); err == nil {
		t.Fatalf("%s resolves as a repository after all, so the state this test needs cannot be built here", dir)
	}

	const id = "fix-thing-1a4b3c4d"
	accepted, said := branchFlagSays(t, dir, id)
	t.Logf("git check-ref-format --branch %s standing there: %s (%s)", id, yesNo(accepted), said)

	if got, err := safeTaskID(id); err != nil || got != id {
		t.Errorf("safeTaskID(%q) = %q, %v standing where git cannot resolve its repository; want an ordinary id accepted, since a guard that cannot ask must not refuse every run", id, got, err)
	}
	// And the refusal half of the job still works there: two dots are no branch
	// whether or not git can find a repository around the question.
	if _, err := safeTaskID(".."); err == nil {
		t.Errorf(`safeTaskID("..") = nil standing there; want it refused`)
	}
}

// TestSafeTaskIDSaysWhatTheBranchFlagSays is the check that keeps the two rules
// written in Go - a leading dash and HEAD - from drifting into a copy of git's
// rules of the kind this guard is meant to avoid. Outside any repository, where
// --branch resolves nothing, safeTaskID is to refuse an id exactly when
// `git check-ref-format --branch` refuses it, which is the whole of the departure
// branchNameOK explains: the two names that half of git refuses and
// `refs/heads/<name>` accepts, no more and no fewer. A disagreement is worth
// reading either way: git refusing what is accepted here means the guard is too
// loose, and git accepting what is refused here means the rule is over-strict and
// the dash or HEAD case has to be looked at again.
//
// Every name here is one path component, because the other half of the rule is the
// ticket's own and git has no opinion on it: --branch takes feature/x, and a
// component is what <worktreeDir>/<id> needs. The temp directory is checked to
// hold no repository first, since the comparison means "outside one" and an
// ambient GIT_DIR would quietly move the shorthands in it.
//
// The two halves are not asked from the same place, which is the point of the
// check rather than an oversight: the flag is asked in that temp directory,
// outside any repository, and the guard is asked from the test process's own
// directory - the package directory, a real worktree on the host and one whose
// git pointer does not resolve inside an agent container. They can only be
// compared because refs/heads/<name> answers the same from either, the claim
// TestSafeTaskIDAnswersTheSameWhereverTheWatcherStands pins.
func TestSafeTaskIDSaysWhatTheBranchFlagSays(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	plain := t.TempDir()
	if _, err := git(plain, "rev-parse", "--git-dir"); err == nil {
		t.Skipf("%s is in a git repository, so --branch asked there resolves shorthands", plain)
	}

	names := []string{
		// The family the dash rule covers, and the one name HEAD: git's ref rules
		// take all of these and its branch rules do not.
		"-x", "--x", "-", "--", "HEAD",
		// Names git takes either way, so the comparison cannot pass by every name
		// landing on the same answer.
		"head", "@", "x.lock", ".hidden", "ref@{20200101}", "café-1a2b3c4d", `a\b`,
		"*?[^", "don't", `a"b`, "a$b", "+x", "%x", "#", "a{", "x@y", "a\tb",
		"fix-thing-1a4b3c4d", "a_b-C7", "don't-1a2b3c4d",
		// Shorthands, which --branch refuses by name where it cannot resolve them.
		"@{1}", "@{u}", "@{upstream}", "@{-1}",
	}
	for _, tc := range notABranchOrPath {
		if tc.id != "a/b" { // the one id here that is two components
			names = append(names, tc.id)
		}
	}

	for _, name := range names {
		accepted, said := branchFlagSays(t, plain, name)
		_, err := safeTaskID(name)
		if (err == nil) != accepted {
			t.Errorf("safeTaskID(%q) says %v (%v) and git check-ref-format --branch, asked outside a repository, says %v (%s); the two are to agree on every one-component name",
				name, err == nil, err, accepted, said)
		}
	}
}

// TestBranchShorthandIsNeverABranchNamedForTheTask measures the premise
// branchNameOK states rather than leaving it as prose: `--branch <name>` answers
// for the repository it stands in, and where it says yes to a shorthand the run it
// approves does not end up with a branch named for the ticket. git 2.54 was put in
// both the states a repository can be in for @{-1}, and they differ:
//
//	the previous branch is still there  --branch says yes, and worktree add fails
//	                                    saying that branch already exists
//	the previous branch was deleted   --branch says yes, and worktree add succeeds
//	                                    and puts the worktree on that branch
//
// What it never does is leave a branch called @{-1}, which is the one thing a run
// needs the name for: worktreeFor names the branch after the task, the next run
// finds the tree by it, and complete looks the ticket up by it. So the assertion
// is the invariant - no ref by that name appears in either state - and the rest is
// logged rather than pinned. Should a later git make a branch literally named for
// the shorthand, the name really would be runnable and the rule in safeTaskID
// should be revisited rather than this test deleted.
func TestBranchShorthandIsNeverABranchNamedForTheTask(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const shorthand, previous = "@{-1}", "side"
	plain := t.TempDir()
	repo := t.TempDir()
	gitRepo(t, repo)
	checkoutRound(t, repo) // reflog: moved from side to main, so @{-1} has an answer here

	resolvedInRepo, saidInRepo := branchFlagSays(t, repo, shorthand)
	resolvedInPlain, saidInPlain := branchFlagSays(t, plain, shorthand)
	t.Logf("git check-ref-format --branch %s: in the repository %s (%s), in a plain directory %s (%s)",
		shorthand, yesNo(resolvedInRepo), saidInRepo, yesNo(resolvedInPlain), saidInPlain)

	if _, err := safeTaskID(shorthand); err == nil {
		t.Errorf("safeTaskID(%q) = nil standing in a repository whose reflog resolves it; want it refused", shorthand)
	}
	if !resolvedInRepo {
		return // this git refuses the shorthand by name, so the two spellings agree here
	}

	// The two states, in order: the branch the shorthand resolves to, then not.
	for _, dropResolved := range []bool{false, true} {
		if dropResolved {
			if _, err := git(repo, "branch", "-D", previous); err != nil {
				t.Fatalf("git branch -D %s: %v", previous, err)
			}
		}
		// The path worktreeFor would have used, shorthand braces and all.
		dir := filepath.Join(t.TempDir(), shorthand)
		// git's own words are in the error when the add fails, and in out when it does
		// not, which is the difference between the two states worth reading here.
		out, err := git(repo, "worktree", "add", dir, "-b", shorthand)
		t.Logf("previous branch deleted=%v: git worktree add %s -b %s: err=%v out=%q; branches now %q",
			dropResolved, dir, shorthand, err, firstLine(out), branchList(t, repo))
		if err == nil && !isDir(dir) {
			t.Errorf("worktree add -b %q reported success and left no tree at %s", shorthand, dir)
		}
		if _, err := gitRun(repo, "show-ref", "--verify", "--quiet", "refs/heads/"+shorthand); err == nil {
			t.Errorf("git worktree add -b %q left refs/heads/%s behind (previous branch deleted=%v), so the name does name a branch after all and refusing it here is wrong: revisit the rule and this test together", shorthand, shorthand, dropResolved)
		}
	}
}

// checkoutRound leaves dir back on the branch it started on with a previous branch
// in its reflog, which is what gives @{-1} an answer to resolve. gitRepo commits
// once and has no such entry.
func checkoutRound(t *testing.T, dir string) {
	t.Helper()
	env := gitEnv()
	for _, args := range [][]string{{"-C", dir, "checkout", "-b", "side"}, {"-C", dir, "checkout", "main"}} {
		cmd := exec.Command("git", args...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s in %s: %v: %s", strings.Join(args, " "), dir, err, out)
		}
	}
}

// branchFlagSays is the ticket's own spelling of the check - git check-ref-format
// --branch <name>, run from dir - as whether git said yes and the one line it had
// to say about it.
func branchFlagSays(t *testing.T, dir, name string) (bool, string) {
	t.Helper()
	cmd := exec.Command("git", "check-ref-format", "--branch", name)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	words := strings.TrimSpace(string(out))
	return err == nil, firstLine(words)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// dirNames lists a directory's entries in ReadDir's order, so a test can say it
// was left exactly as it was.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// branchList is every branch of repo, space separated and in git's order, with the
// marker git puts before the checked-out one dropped: a test wants the names.
func branchList(t *testing.T, repo string) string {
	t.Helper()
	out, err := git(repo, "branch", "--list")
	if err != nil {
		t.Fatalf("git branch --list: %v", err)
	}
	var names []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		if line[0] == '*' || line[0] == '+' { // git's markers for the current branch and one in another worktree
			line = strings.TrimSpace(line[1:])
		}
		names = append(names, line)
	}
	return strings.Join(names, " ")
}

// worktreeRegistrations is what git holds as worktrees of repo, by path: the
// first field of each row of `git worktree list`.
func worktreeRegistrations(t *testing.T, repo string) map[string]bool {
	t.Helper()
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
	return held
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
