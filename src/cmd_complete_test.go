package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
	"github.com/moby/moby/api/types/mount"
)

// completeFixtures is a throwaway repository with a mailbox shaped like a
// loaded config: a repository at docker.workDir with a buildable go module in
// src (so a project check has something of a tree to look at), worktrees under
// git.worktreeDir, and a ticket in blocked/ for the id the test names. The git
// identity an in-test merge commit needs is set on the process, the way
// commitIn sets it for its own commits: a container has no machine identity.
//
// The completion's check is the project's own script, and it runs in a
// container, and this repository's tests have no docker daemon - so the
// fixtures stand one in (see checkDaemon) and give the project a checks.run
// that passes. A test that wants another answer, or wants to see the container
// that was asked for, installs a stand-in of its own with fakeCheck and reads
// what happened off it.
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

	// A project that has written its check, in the file a refusal would name.
	cfg.Docker.Image = "orc-ai-test"
	cfg.Checks.Run = "exit 0"
	cfg.projectFile = filepath.Join(repo, "config.yaml")
	newCheckDaemon().install(t)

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
// commits it: go.mod, a main package, and a test that passes. It is a project's
// tree in miniature - enough of one for a check to find a repository rather
// than an empty directory, and for a branch to land a file in.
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

// The daemon a completion's check runs against. There is none in these tests,
// so one is stood in, the way fakeMachine stands in the daemon a run's
// container is made by: the two calls a completion makes are answered - the
// pre-merge probe of the image, and the container itself.
//
// It is not a stub that walks over the spec. The script arrives as the spec's
// entrypoint and arguments, and they are run for real by the host's shell, in
// the directory the repository mount names, with the environment the spec
// carries - so a test that says the project's script decides the completion
// says it of a script that ran, somewhere, and came back with an exit code.
//
// The one thing a stand-in cannot do is make the kernel refuse a write to a
// directory this process already owns: read-only is a bind mount's to enforce,
// and there is no mount here. A test that needs that answer supplies it with
// `answer`, and writes it out of the mount entry the spec carries - so the
// property under test, whether the repository is mounted read-only, is the
// thing that decides what happens.
type checkDaemon struct {
	mu sync.Mutex

	// specs is every container the completion asked for, in the order it asked,
	// and probed every image the pre-merge probe named.
	specs  []docker.ContainerSpec
	probed []string

	// probeErr is the daemon's answer to the probe: name it the daemon out of
	// reach, or the image missing, and the completion refuses before the merge.
	// runErr is the daemon refusing the container itself - it is not made, and
	// nothing is running it.
	probeErr error
	runErr   error

	// answer, when set, stands in for the script: what the container prints and
	// what it exits with, given the spec it was made from.
	answer func(spec docker.ContainerSpec) (string, int64)
}

func newCheckDaemon() *checkDaemon {
	return &checkDaemon{}
}

// install puts the stand-in where the completion looks for the daemon, and puts
// the real calls back when the test ends. The fixtures install one that passes;
// a test that wants the handle installs its own over the top with fakeCheck.
func (d *checkDaemon) install(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not installed, and the stand-in runs the project's script with it")
	}
	ready, run := imageReady, runContainer
	imageReady = func(_ context.Context, image string) error {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.probed = append(d.probed, image)
		return d.probeErr
	}
	runContainer = func(_ context.Context, spec docker.ContainerSpec, stdout, stderr io.Writer) (int64, error) {
		d.mu.Lock()
		d.specs = append(d.specs, spec)
		answer, refused := d.answer, d.runErr
		d.mu.Unlock()
		if refused != nil {
			return -1, refused
		}
		if answer != nil {
			out, code := answer(spec)
			io.WriteString(stdout, out)
			return code, nil
		}
		return d.runScript(spec, stdout, stderr)
	}
	t.Cleanup(func() { imageReady, runContainer = ready, run })
}

// fakeCheck installs a stand-in the test can talk to: it replaces the one the
// fixtures installed for the length of the test, and hands back the record of
// what the completion asked the daemon for.
func fakeCheck(t *testing.T) *checkDaemon {
	t.Helper()
	d := newCheckDaemon()
	d.install(t)
	return d
}

// runScript is the container as far as the host can be one: the spec's
// entrypoint and arguments, run in the directory its repository mount names,
// with the spec's environment plus a PATH so the script's own tools resolve.
// What it prints and what it exits with are the answers the completion gets.
func (d *checkDaemon) runScript(spec docker.ContainerSpec, stdout, stderr io.Writer) (int64, error) {
	if len(spec.Entrypoint) == 0 {
		return -1, errors.New("the check's container names no entrypoint, and the stand-in runs the program the spec names")
	}
	m := mountAt(spec, checkWorkDir)
	if m.Target != checkWorkDir {
		return -1, fmt.Errorf("the check's container mounts nothing at %s", checkWorkDir)
	}
	cmd := exec.Command(spec.Entrypoint[0], append(spec.Entrypoint[1:], spec.Cmd...)...)
	cmd.Dir = m.Source
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, spec.Env...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return int64(exit.ExitCode()), nil
		}
		return -1, err
	}
	return 0, nil
}

// underTmp says whether a path is /tmp or below it, which is where a check's
// scratch has to be: the tree it is judging is mounted read-only.
func underTmp(p string) bool { return p == "/tmp" || strings.HasPrefix(p, "/tmp/") }

// mountAt is the entry a spec mounts at a target, and the zero mount when it
// mounts nothing there - a mount entry rather than a bool, because what a test
// wants to know is the source, the mode and the target together.
func mountAt(spec docker.ContainerSpec, target string) mount.Mount {
	for _, m := range spec.Mounts {
		if m.Target == target {
			return m
		}
	}
	return mount.Mount{}
}

// specEnv is what a spec sets one variable to, and "" when it does not set it.
func specEnv(spec docker.ContainerSpec, name string) string {
	for _, kv := range spec.Env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			return v
		}
	}
	return ""
}

// TestCompleteMergesAndCleansUp is the whole success path against a throwaway
// repository: a branch that merges cleanly lands a merge commit on main, the
// ticket moves to complete/, and the worktree and the branch are gone.
func TestCompleteMergesAndCleansUp(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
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

// TestCompleteResetsRedMain is the refusal one step later: the merge lands, the
// project's own check says no, and main is reset to the commit it had before
// the merge - nothing removed, the ticket still in blocked/. The whole of the
// script's output is in the refusal, because the answer to a red main is every
// failure it reported, not the first line of them.
func TestCompleteResetsRedMain(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "red-main-aa00bb11"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir

	// The project's check, run by the stand-in daemon in the merged tree. It looks
	// for the branch's file, so it only finds it because the merge landed first,
	// and it writes on both streams, because a suite writes on both streams.
	cfg.Checks.Run = "if test -f src/bad_test.go; then\n" +
		"  echo '--- FAIL: TestBad'\n" +
		"  echo 'intentionally red' >&2\n" +
		"  echo 'FAIL'\n" +
		"  exit 1\n" +
		"fi\n"

	// The branch lands a failing test, which is the one thing the check above
	// looks for.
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
	for _, want := range []string{"--- FAIL: TestBad", "intentionally red", "FAIL", "exit 1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want the refusal to carry %q: every line the check wrote is in it, not the first\n%s", err, want, err.Error())
		}
	}
	// The top line says a red check. A check that never ran is the other refusal,
	// and saying it here would send a person to the daemon with a perfectly
	// reachable one.
	if head, _, _ := strings.Cut(err.Error(), ";"); !strings.Contains(head, "fails its checks") ||
		strings.Contains(err.Error(), "never checked at all") {
		t.Errorf("err = %v, want the first line to say a check that said no, not one that could not run", err)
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

// leaveWorkOnBranch cuts the ticket's worktree and commits one file to it,
// which is what a run leaves behind and what a completion needs before it has
// anything to merge. It hands back the worktree, for a test that goes on to
// look at it.
func leaveWorkOnBranch(t *testing.T, cfg *OrcAiConfig, id, name string) string {
	t.Helper()

	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, name), []byte("the work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "the work")
	return wt
}

// TestCompleteRunsTheProjectsCheckOnTheMergedMain is the shape of the gate: the
// project's own script, in a container made from the project's image, with the
// merged repository mounted read-only at the work directory and its caches
// under /tmp - and the script's exit code as the answer. The script passes only
// on the merged tree, so a completion that passes is evidence the check ran
// against the merge.
func TestCompleteRunsTheProjectsCheckOnTheMergedMain(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "checked-11223344"
	cfg := completeFixtures(t, id)
	leaveWorkOnBranch(t, cfg, id, "feature.txt")

	// Neither file is where a check would find it before the merge: feature.txt is
	// the branch's, and src/main.go is what says the tree is the repository rather
	// than an empty directory the container was dropped into.
	cfg.Checks.Run = "test -f feature.txt\ntest -f src/main.go\n"

	d := fakeCheck(t)
	var out bytes.Buffer
	if code, err := completeTask(cfg, id, &out); err != nil || code != 0 {
		t.Fatalf("completeTask: code %d, err %v; want a completion that passes its own check", code, err)
	}

	// checks.image is unset, so the image is the project's docker.image - and the
	// probe that ran before the merge asked about that one and nothing else.
	if len(d.probed) != 1 || d.probed[0] != "orc-ai-test" {
		t.Errorf("the image probe asked about %v, want one call about orc-ai-test", d.probed)
	}
	if len(d.specs) != 1 {
		t.Fatalf("the completion asked for %d containers, want one", len(d.specs))
	}
	spec := d.specs[0]
	if spec.Image != "orc-ai-test" {
		t.Errorf("image = %q, want the project's docker.image", spec.Image)
	}
	if spec.WorkDir != "/work" {
		t.Errorf("work dir = %q, want the script to start at /work", spec.WorkDir)
	}

	// The tree is the repository the merge landed in, and it is read-only: the
	// check judges the tree and cannot join in writing it.
	root, err := repoRoot(cfg.Docker.WorkDir)
	if err != nil {
		t.Fatalf("repoRoot: %v", err)
	}
	m := mountAt(spec, "/work")
	if m.Target != "/work" || m.Source != root {
		t.Errorf("the container mounts %q at %q, want the repository at %s", m.Source, m.Target, root)
	}
	if !m.ReadOnly {
		t.Error("the repository is mounted writable: a check must not be able to change the tree it is judging")
	}

	// The script is what runs, and said out loud: the image's entrypoint is pi, so
	// the container names the program itself and hands the script over as its
	// argument, with -e so the first command of it that fails ends the script.
	if len(spec.Entrypoint) != 1 || spec.Entrypoint[0] != "sh" {
		t.Errorf("entrypoint = %v, want [sh]: the image's entrypoint is pi, and this runs a script", spec.Entrypoint)
	}
	if len(spec.Cmd) != 3 || spec.Cmd[0] != "-e" || spec.Cmd[1] != "-c" || spec.Cmd[2] != cfg.Checks.Run {
		t.Errorf("cmd = %v, want [-e -c <the project's script>]", spec.Cmd)
	}

	// And the caches, which have to be somewhere a read-only tree is not.
	for _, name := range []string{"GOCACHE", "TMPDIR"} {
		if v := specEnv(spec, name); !underTmp(v) {
			t.Errorf("%s = %q, want it under /tmp: the tree cannot hold what the check writes", name, v)
		}
	}
}

// TestCompleteChecksImageIsTheImageTheCheckRunsIn is the other half of the
// setting: a project whose check needs a toolchain its agent image does not
// carry names that image, and the completion asks the daemon about it, and only
// about it.
func TestCompleteChecksImageIsTheImageTheCheckRunsIn(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "other-image-5566aabb"
	cfg := completeFixtures(t, id)
	leaveWorkOnBranch(t, cfg, id, "feature.txt")
	cfg.Checks.Image = "python:3.13"

	d := fakeCheck(t)
	var out bytes.Buffer
	if code, err := completeTask(cfg, id, &out); err != nil || code != 0 {
		t.Fatalf("completeTask: code %d, err %v; want success", code, err)
	}
	if len(d.probed) != 1 || d.probed[0] != "python:3.13" {
		t.Errorf("the image probe asked about %v, want one call about python:3.13", d.probed)
	}
	if len(d.specs) != 1 || d.specs[0].Image != "python:3.13" {
		t.Errorf("the containers asked for = %v, want one made from python:3.13", d.specs)
	}
}

// TestCompleteRefusesAProjectWithNoChecks is the refusal for a project that has
// not written checks.run. It comes before the merge, it names the setting and
// the file the setting belongs in, and it asks the daemon for nothing: a
// completion that has no check has no business starting a container either. An
// empty checks.run is refused the same way, because running no checks is a
// decision a person writes down as one.
func TestCompleteRefusesAProjectWithNoChecks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "unchecked-99aabbcc"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir
	leaveWorkOnBranch(t, cfg, id, "feature.txt")
	before, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}

	for _, written := range []struct{ name, run string }{
		{"unset", ""},
		{"empty", "  \n\t\n"},
	} {
		cfg.Checks.Run = written.run
		d := fakeCheck(t)

		var out bytes.Buffer
		code, err := completeTask(cfg, id, &out)
		if code == 0 || err == nil {
			t.Fatalf("%s checks.run: completeTask code %d, err %v; want a refusal", written.name, code, err)
		}
		for _, want := range []string{"checks.run", cfg.projectFile} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s checks.run: err = %v, want it to name %q", written.name, err, want)
			}
		}
		// Before the merge, which is the point: main is where it was, the ticket is
		// still blocked, and nothing was asked of the daemon.
		if after, _ := git(repo, "rev-parse", "main"); after != before {
			t.Errorf("%s checks.run: main moved from %s to %s; the refusal is meant to come first", written.name, before, after)
		}
		if len(d.specs) != 0 || len(d.probed) != 0 {
			t.Errorf("%s checks.run: asked the daemon for %d containers and %d probes; want neither",
				written.name, len(d.specs), len(d.probed))
		}
		if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)); err != nil {
			t.Errorf("%s checks.run: ticket left blocked/: %v", written.name, err)
		}
		if _, err := os.Stat(filepath.Join(cfg.Mailbox.Complete, id+task.MarkdownSuffix)); !os.IsNotExist(err) {
			t.Errorf("%s checks.run: unchecked ticket landed in complete/: %v", written.name, err)
		}
	}
}

// TestCompleteRefusesWhenTheImageCannotBeReached is the other pre-merge
// refusal: the project wrote its check, but the daemon cannot be reached or has
// no image to run it in. The reason is the daemon's own, it comes before the
// merge, and nothing lands.
func TestCompleteRefusesWhenTheImageCannotBeReached(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "no-daemon-12131415"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir
	leaveWorkOnBranch(t, cfg, id, "feature.txt")
	before, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}

	d := fakeCheck(t)
	d.probeErr = errors.New("the docker daemon cannot be reached: Cannot connect to the Docker daemon at unix:///var/run/docker.sock")

	var out bytes.Buffer
	code, err := completeTask(cfg, id, &out)
	if code == 0 || err == nil {
		t.Fatalf("completeTask: code %d, err %v; want a refusal", code, err)
	}
	if !strings.Contains(err.Error(), "Cannot connect to the Docker daemon") {
		t.Errorf("err = %v, want the daemon's own reason in it", err)
	}
	if after, _ := git(repo, "rev-parse", "main"); after != before {
		t.Errorf("main moved from %s to %s; a completion that cannot check must not merge first", before, after)
	}
	if len(d.specs) != 0 {
		t.Errorf("the completion asked for %d containers; the probe refused first", len(d.specs))
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)); err != nil {
		t.Errorf("ticket left blocked/: %v", err)
	}
}

// TestCompleteResetsMainWhenTheCheckCannotRun is the same refusal one step
// later: the probe answered, the merge landed, and the container itself was
// refused. An unchecked merge is not a completed one, so main goes back the way
// it did when the check ran and said no - and the refusal says the check could
// not run, which is a different errand from a red suite.
func TestCompleteResetsMainWhenTheCheckCannotRun(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "no-container-16171819"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir
	leaveWorkOnBranch(t, cfg, id, "feature.txt")
	before, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}

	d := fakeCheck(t)
	d.runErr = errors.New("No such image: orc-ai-test")

	var out bytes.Buffer
	code, err := completeTask(cfg, id, &out)
	if code == 0 || err == nil {
		t.Fatalf("completeTask: code %d, err %v; want a refusal", code, err)
	}
	if !strings.Contains(err.Error(), "could not run") || !strings.Contains(err.Error(), "No such image") {
		t.Errorf("err = %v, want the check named as what could not run, with the daemon's reason", err)
	}
	// And it says so on the first line, where a person reads it: "fails its
	// checks" would send them hunting for a red suite that is not red.
	if head, _, _ := strings.Cut(err.Error(), ";"); !strings.Contains(head, "never checked at all") {
		t.Errorf("err = %v, want the first line to say the merge was never checked", err)
	}
	if after, _ := git(repo, "rev-parse", "main"); after != before {
		t.Errorf("main = %s, want %s: an unchecked merge is not a completion", after, before)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)); err != nil {
		t.Errorf("ticket left blocked/: %v", err)
	}
}

// TestCompleteCheckWritesNothingToTheTree is why nothing takes back what a
// check leaves any more: the tree is mounted read-only, so a check that writes
// has nowhere to write, and the caches the spec points under /tmp are where its
// scratch goes instead.
//
// The stand-in cannot make the kernel refuse a write to a directory this
// process owns - only a bind mount can do that - so it answers the write out of
// the spec's own mount entry. What that leaves a real test is the setting: make
// the mount writable and the artifact lands in the repository, the tree comes
// back dirty, and this fails.
func TestCompleteCheckWritesNothingToTheTree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const id = "scratch-ccbbeeef"
	cfg := completeFixtures(t, id)
	repo := cfg.Docker.WorkDir
	leaveWorkOnBranch(t, cfg, id, "feature.txt")

	const artifact = "check-artifact.txt"
	d := fakeCheck(t)
	d.answer = func(spec docker.ContainerSpec) (string, int64) {
		var b strings.Builder

		// A check that writes into the tree gets what a read-only bind answers.
		m := mountAt(spec, "/work")
		p := filepath.Join(m.Source, artifact)
		if !m.ReadOnly {
			if err := os.WriteFile(p, []byte("written by the check\n"), 0o644); err != nil {
				return fmt.Sprintf("writing %s: %v\n", p, err), 1
			}
			fmt.Fprintf(&b, "wrote %s\n", p)
		} else {
			fmt.Fprintf(&b, "writing %s: read-only file system\n", p)
		}

		// And the caches it was given: the spec's own values have to be under /tmp,
		// which is the claim, and the file they point at is written under the test's
		// temp dir instead of the host's - the stand-in runs on this host, and the
		// host's /tmp is not this test's to fill or to leave files in.
		for _, name := range []string{"GOCACHE", "TMPDIR"} {
			dir := specEnv(spec, name)
			if !underTmp(dir) {
				return fmt.Sprintf("%s = %q, want a path under /tmp: the tree the check judges is read-only\n", name, dir), 1
			}
			scratch := filepath.Join(t.TempDir(), name)
			f := filepath.Join(scratch, "cache.txt")
			if err := os.MkdirAll(scratch, 0o755); err != nil {
				return fmt.Sprintf("mkdir %s: %v\n", scratch, err), 1
			}
			if err := os.WriteFile(f, []byte("cache\n"), 0o644); err != nil {
				return fmt.Sprintf("writing %s: %v\n", f, err), 1
			}
			fmt.Fprintf(&b, "cached %s\n", f)
		}
		return b.String(), 0
	}

	var out bytes.Buffer
	code, err := completeTask(cfg, id, &out)
	if err != nil || code != 0 {
		t.Fatalf("completeTask: code %d, err %v; a check that could not write is still a passing check", code, err)
	}
	if files, err := dirtyFiles(repo); err != nil || len(files) != 0 {
		t.Errorf("main's checkout = %v (%v), want it clean: the check could not write into the tree", files, err)
	}
	if _, err := os.Stat(filepath.Join(repo, artifact)); !os.IsNotExist(err) {
		t.Errorf("the check's artifact is in the repository at %s: %v", artifact, err)
	}
}

// TestChecksIsTheProjectsOwnSetting is the setting from the file's end, which
// is where the two halves of it are decided apart. Written, it reaches the
// completion as the script and the image it will run. Half-written - an image
// with no script - it is a container that runs nothing, and the load refuses
// it. Not written, it loads: a project can be watched, listed and asked after
// without having said how it is checked, and it is the completion that refuses,
// naming the file to write it in.
func TestChecksIsTheProjectsOwnSetting(t *testing.T) {
	// A machine that says nothing, so what this answers is the project's file and not
	// whatever the person running the test happens to have in ~/.config.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	load := func(body string) *OrcAiConfig {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatalf("loadConfig(%q): %v", body, err)
		}
		return cfg
	}

	cfg := load("docker:\n  image: orc-ai-test\nchecks:\n  run: |\n    make check\n  image: gcc:14\n")
	got, err := resolveChecks(cfg)
	if err != nil {
		t.Fatalf("resolveChecks: %v", err)
	}
	if got.script != "make check\n" {
		t.Errorf("script = %q, want the project's script as it wrote it", got.script)
	}
	if got.image != "gcc:14" {
		t.Errorf("image = %q, want checks.image", got.image)
	}

	// An image names a place to run and not what to run.
	if err := os.WriteFile(path, []byte("checks:\n  image: gcc:14\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), "checks.run") {
		t.Errorf("loadConfig of checks.image alone = %v, want a refusal naming checks.run", err)
	}

	// Nothing written loads, and is the completion's to refuse.
	cfg = load("docker:\n  image: orc-ai\n")
	if _, err := resolveChecks(cfg); err == nil {
		t.Fatal("resolveChecks of a project with no checks.run = nil, want a refusal")
	} else {
		for _, want := range []string{"checks.run", path} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want it to name %q", err, want)
			}
		}
	}

	// A script with no image anywhere is a container with no name to be made from, and an
	// explicitly empty docker.image is that absence written down rather than left out. The
	// load says so, naming the file to fix: a completion is a long way to go to find it out.
	if err := os.WriteFile(path, []byte("checks:\n  run: make check\n  image: \"\"\ndocker:\n  image: \"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), "docker.image") {
		t.Errorf("loadConfig with both images emptied = %v, want a refusal naming docker.image", err)
	}

	// The completion refuses the same absence in a config it was handed rather than read, and
	// names the two settings that could have filled it - the daemon answers an empty name with
	// `no image` and nothing after it.
	handed := &OrcAiConfig{projectFile: path}
	handed.Checks.Run = "make check\n"
	if _, err := resolveChecks(handed); err == nil {
		t.Fatal("resolveChecks with both images emptied = nil, want a refusal")
	} else {
		for _, want := range []string{"checks.image", "docker.image", path} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want it to name %q", err, want)
			}
		}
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
