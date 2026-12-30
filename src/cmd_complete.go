// This file is the `complete` subcommand: the three git commands and a rename
// that finish a ticket by hand, done in one step and refused together when
// any one of them does not hold. Git on the host, the same way the worktrees
// are cut, and nothing is ever pushed. The one thing here that does not run
// on the host is the check of the merged tree: that is the project's own
// script, in a container of its own - see projectCheck below.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
	"github.com/moby/moby/api/types/mount"
)

const completeUsage = `Usage:
  orc.ai complete [-C dir] [-config file] <id>
  orc.ai complete help

Finish a blocked ticket from its branch: merge the branch into main with a
merge commit naming the ticket, check the merged main, move the ticket to
the mailbox's complete directory, then remove the worktree and delete the
branch. git on the host, the same way the worktrees are cut; nothing is
pushed, and nothing about a run is touched - no ticket frozen, no history
entry, no container.

  <id>  the task name, its full id, or its filename, as long as it is unique
        among the blocked tasks of the project the command is about - the
        directory it was run in, or the one -C names. <project>:<id> names
        another project's ticket; a bare one is never looked for outside the
        project, and the merge lands in that project's repository.

A failure is a refusal that removes nothing:

  - a merge that conflicts is aborted; main is exactly what it was, the
    ticket stays in blocked/, and the files that conflicted are named
  - a worktree with uncommitted changes is refused before anything is
    merged, and the files are named: the cleanup deletes the working copy,
    and an uncommitted edit would not survive a command that reports success
  - a dirty main is refused for the same reason, and one more: the reset a
    failed check performs is a reset --hard
  - a project that declares no checks.run is refused before anything is
    merged, with the setting and the file it belongs in named
  - a check that cannot run - no docker daemon answering, no image to run
    it in - is refused before anything is merged, with the daemon's reason
  - a merged main that fails the project's own check is reset to the commit it
    had before the merge; nothing is removed and the ticket stays in blocked/,
    and the whole of the check's output is in the refusal

The check is the project's, not this program's. checks.run in the project's
config.yaml is a shell script, run after the merge in a container made from
checks.image - or from docker.image when that is unset - with the repository
mounted read-only at /work and its caches under /tmp, so the script starts at
the repository's root and has nowhere to write but /tmp. Its exit code is the
answer. Nothing is built, formatted or tested by the command itself, and the
host needs no toolchain for any of it: a project that has not written
checks.run cannot be completed.

A branch that is already in main moves the ticket without a second merge
commit and says so; a ticket with no branch - work that was never committed
- is refused and named. Only the cleanup can fail after the ticket has
moved, and when it does the command names what it left behind.

Completions are serialized. The whole sequence - resolving, the dirty checks,
the merge, the checks after it, the reset when they fail, the move and the
cleanup - runs under one lock, held on <repo>/.git/orc-main.lock, and a
completion that arrives while another holds it waits its turn instead of
refusing; the wait is logged, with who holds the lock. The lock is an flock,
so it goes away with the process that held it - a completion that is killed
blocks nothing, and no stale lock file is ever anyone's to delete. It orders
what orc.ai does to main. A person merging by hand in the same checkout is
outside it, and nothing here could stop them; they are doing their own
completion, and the checks for that are the ones they type.

Exit codes:
  0  the ticket is complete: merged, checked, moved, cleaned up
  1  refused, or the cleanup left something behind (which is named)
  2  usage

Flags:
  -C path       the project directory (default: the working directory)
  -config path  the machine's config file - the server's port, cap and list of
                projects (default ~/.config/orc.ai/config.yaml)
`

// runComplete is the top-level "complete" subcommand: the one a person runs
// when a ticket's branch is the finished work, in place of a hand merge, a
// hope about conflicts and a hand move.
func runComplete(args []string) {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, completeUsage)
		os.Exit(2)
	}
	if args[0] == "help" {
		fmt.Print(completeUsage)
		return
	}

	fs := flag.NewFlagSet("orc.ai complete", flag.ExitOnError)
	machineFile, projectDir := projectFlags(fs)
	fs.Usage = func() { fmt.Fprint(os.Stderr, completeUsage) }
	fs.Parse(args)
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "orc.ai complete: needs a task reference")
		fs.Usage()
		os.Exit(2)
	}

	// The project decides which repository main is in, which is the one thing about a
	// completion nobody wants guessed at.
	sel, err := selectProject(*machineFile, *projectDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai complete: %v\n", err)
		os.Exit(2)
	}
	proj, ref, err := sel.refProject(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai complete: %v\n", err)
		os.Exit(2)
	}
	cfg := proj.cfg

	code, err := completeTask(cfg, ref, os.Stdout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai complete: %v\n", err)
	}
	os.Exit(code)
}

// completeTask finishes the ticket ref points at: it merges the ticket's
// branch into main, checks the merged main, moves the ticket to the mailbox's
// complete directory, and takes the worktree and the branch away. The branch
// and the worktree are found from the ticket's id, the way every worktree is
// cut, not from a config guess.
//
// Every step that can go wrong refuses rather than half-happens, and a
// refusal removes nothing - no worktree, no branch, no move - because while
// the merge has not landed, the branch is the only copy of the ticket's
// changes. Only the cleanup runs after the move, so only it can fail with the
// ticket already gone; then it names what it left behind rather than pass it
// over in silence.
//
// All of it happens with the lock on main held, so that two completions - a
// workflow and a person, or two tickets ready at once - run one after the
// other rather than one over the other. Which repository to lock is the one
// thing worked out beforehand: it comes from the config, not from the ticket,
// and reading it touches nothing.
func completeTask(cfg *OrcAiConfig, ref string, out io.Writer) (int, error) {
	repo, err := repoRoot(cfg.Docker.WorkDir)
	if err != nil {
		return 1, err
	}

	var code int
	if err := withMainLock(repo, func() error {
		var lerr error
		code, lerr = completeTaskLocked(cfg, repo, ref, out)
		return lerr
	}); err != nil {
		return 1, err
	}
	return code, nil
}

// completeTaskLocked is the completion itself, run by completeTask with the
// lock on main held. Nothing in it may run outside that lock: read on its
// own, the dirty check, the merge, the checks, the reset, the move and the
// cleanup are each safe, and a second caller interleaved between two of them
// makes a race of the whole - it reads a main that is merged but a ticket
// that has not moved, or it runs its own merge into the middle of someone
// else's.
func completeTaskLocked(cfg *OrcAiConfig, repo, ref string, out io.Writer) (int, error) {
	exts := cfg.Mailbox.TaskExt
	match, err := resolveOne([]string{cfg.Mailbox.Blocked}, ref, exts)
	if err != nil {
		return 1, err
	}
	from, id := match.Path, match.ID
	switch {
	case strings.HasSuffix(from, task.DraftSuffix):
		return 1, fmt.Errorf("%s is still a draft; nothing has run, so there is nothing to complete", filepath.Base(from))
	case strings.HasSuffix(from, task.WIPSuffix):
		return 1, fmt.Errorf("%s is running; stop it first", id)
	}

	// The branch is the work. A ticket with no branch had no run that
	// committed anything, and there is nothing to merge - a refusal to name,
	// not a guess about where its work might be. It is also the guard that
	// keeps a hand-dropped ticket's id from being joined into a path below:
	// an id git will not take as a ref name has no branch, so it is refused
	// here, before wtDir names it under the worktrees root. The resolver
	// refuses only the reference "..", so a person who names the dropped file
	// itself - ...md - or takes the one blocked task with * does get an id of
	// .. this far, and the branch check is what stops them.
	haveBranch, err := branchExists(repo, id)
	if err != nil {
		return 1, err
	}
	if !haveBranch {
		return 1, fmt.Errorf("ticket %s has no work to merge: branch %s does not exist; its work was never committed", id, id)
	}

	// main is merged in its own checkout, the repository's main worktree. It
	// must be checked out there and clean: the merge writes to it, and the
	// reset a failed check performs is a reset --hard, which would take
	// uncommitted work in main with it.
	checkedOut, err := git(repo, "branch", "--show-current")
	if err != nil {
		return 1, err
	}
	if checkedOut != "main" {
		return 1, fmt.Errorf("main is not checked out in %s: that checkout is on %q; check main out there before completing", repo, checkedOut)
	}
	if files, err := dirtyFiles(repo); err != nil {
		return 1, err
	} else if len(files) > 0 {
		return 1, fmt.Errorf("main's checkout at %s is dirty: %s; commit or discard them before completing %s", repo, strings.Join(files, ", "), id)
	}

	// The worktree is checked too, and before anything is merged: the merge
	// brings the branch's commits into main, and the cleanup then deletes the
	// working copy, so an uncommitted edit would be destroyed by a command
	// that reports success.
	wtRoot, err := worktreeRoot(cfg)
	if err != nil {
		return 1, err
	}
	wtDir := filepath.Join(wtRoot, id)
	hasWorktree := isDir(wtDir)
	if hasWorktree {
		if files, err := dirtyFiles(wtDir); err != nil {
			return 1, err
		} else if len(files) > 0 {
			return 1, fmt.Errorf("the worktree at %s has uncommitted changes: %s; commit or discard them before completing %s", wtDir, strings.Join(files, ", "), id)
		}
	}

	// The project's check is read, and the daemon is asked about the image,
	// before the merge rather than at the moment of running it. Both of those
	// can fail, and a completion that cannot check the tree must not merge first
	// and shrug afterwards: refused here, nothing has happened yet, so the
	// refusal removes nothing because there is nothing to remove.
	check, err := resolveChecks(cfg)
	if err != nil {
		return 1, err
	}
	if err := check.reachable(); err != nil {
		return 1, fmt.Errorf("the project's check cannot run, so nothing is merged: %v", err)
	}

	preMerge, err := git(repo, "rev-parse", "HEAD")
	if err != nil {
		return 1, err
	}

	merged, mergedAt, err := mergeBranchIntoMain(repo, id, preMerge)
	if err != nil {
		return 1, err
	}
	if !merged {
		fmt.Fprintf(out, "orc.ai complete: branch %s is already in main; no merge commit\n", id)
	}

	// The merged main is checked by the project's own script before the ticket
	// moves: a merge that lands a red main is the same kind of refusal as a
	// conflict, one step later. The reset is to the pre-merge commit - nothing
	// has been pushed, and the branch still holds the work - and nothing else is
	// removed. The whole of the script's output goes into the refusal, so the
	// answer to a red main is every failure the script reported rather than the
	// first of them.
	if err := check.run(repo); err != nil {
		// A red tree and a check that never ran have the same outcome - main goes
		// back - and a different first line, because the two send a person to two
		// different places: one to the suite, one to the daemon.
		why, said := "the merged main fails its checks", "The failures were"
		var notRun checkNotRun
		if errors.As(err, &notRun) {
			why, said = "the merged main was never checked at all", "The reason was"
		}
		if _, rerr := gitRun(repo, "reset", "--hard", preMerge); rerr != nil {
			return 1, mergeLeftInMain{fmt.Errorf("%s, and resetting main to %s failed: %v; %s:\n%s", why, preMerge, rerr, said, err)}
		}
		return 1, mainRolledBack{fmt.Errorf("%s; main was reset to %s, nothing was removed, and the ticket stays in blocked/. %s:\n%s", why, preMerge, said, err)}
	}

	to, err := moveTask(from, cfg.Mailbox.Complete, exts)
	if err != nil {
		// Marked, because the sentence says main is merged and an unmarked error on
		// this surface reads as "not merged": the work is in main, and only the
		// ticket's rename failed. A caller choosing its first line off the marker -
		// which is what the operator's `complete` does - must not pick that.
		return 1, ticketLeftInBlocked{fmt.Errorf("main is merged at %s, but the ticket could not move to %s: %v", mergedAt, cfg.Mailbox.Complete, err)}
	}
	if merged {
		fmt.Fprintf(out, "orc.ai complete: merged branch %s into main at %s\n", id, mergedAt)
	}
	fmt.Fprintf(out, "orc.ai complete: ticket %s moved to %s\n", id, to)

	// The cleanup is the completion's own: the work is in main and the ticket
	// and its logs are the record, so the working copy and the merged branch
	// are gone with the run. The move has happened by this point, so a failure
	// here is named - with the path it left - rather than passed over. It is the
	// same three steps task remove takes: removeTaskWorktree,
	// pruneTaskWorktrees and deleteTaskBranch, in that order, with each refusal
	// named. One removal path in the codebase rather than two that drift.
	code := 0
	if isDir(wtDir) {
		if rerr := removeTaskWorktree(repo, wtDir, false); rerr != nil {
			fmt.Fprintf(out, "orc.ai complete: the worktree at %s was not removed: %v; the ticket has already moved to %s\n", wtDir, rerr, to)
			code = 1
		} else {
			fmt.Fprintf(out, "orc.ai complete: worktree %s removed\n", wtDir)
		}
	}
	// Forget registrations whose directories are gone - a hand-deleted tree -
	// so the branch deletion below is not refused for a tree that is not there.
	if err := pruneTaskWorktrees(repo); err != nil {
		fmt.Fprintf(out, "orc.ai complete: git worktree prune: %v\n", err)
		code = 1
	}
	if err := deleteTaskBranch(repo, id, false); err != nil {
		// -d is git's own refusal for a branch that is not fully merged, which
		// cannot happen here for a merged branch; whatever it is, it is named.
		fmt.Fprintf(out, "orc.ai complete: branch %s was not deleted: %v; the work is in main and the ticket has moved to %s\n", id, err, to)
		code = 1
	} else {
		fmt.Fprintf(out, "orc.ai complete: branch %s deleted\n", id)
	}
	return code, nil
}

// The lock on main. Everything that writes main - the merge and the checks
// around it, the reset a failed check performs, the ticket move and the
// cleanup - takes this one lock, and it waits rather than refusing: two
// completions colliding is routine, not an error. A workflow can finish a
// ticket and complete it without a person, and two reviews of one ticket can
// both approve and hand it to commit, whose next is complete; meanwhile a
// person runs `orc.ai complete` in a terminal, or two tickets are ready at
// the same moment.
//
// Git does not queue those. `git merge` takes .git/index.lock and the refs it
// writes, and when it cannot it fails with "Unable to create
// '.git/index.lock': File exists" - a refusal, not a wait - and those locks
// are per checkout and per ref, so they do not span the sequence that matters
// here. A second completion either lost the race and parked its ticket or,
// worse, read a state between two steps: main merged and the ticket not yet
// moved. One lock, held for the whole sequence, is what makes the second
// completion wait instead.
//
// The lock is an flock on an open descriptor, not a file whose existence means
// locked. The kernel drops an flock when the process holding it ends - by
// return, by a failure inside the sequence, by SIGINT, by anything - so a
// killed completion never leaves a lock that someone has to delete by hand.
// The file stays behind; that is not what holds the lock, and the next caller
// takes it the moment the previous holder is gone.
//
// The limitation, stated where a reader will look for it: this orders orc.ai's
// own operations against each other. It cannot stop a person running
// `git merge` by hand in the same checkout while one of these sequences is
// running, and it does not try to - a hand merge is the person doing their own
// completion, and the checks they would want are the ones they type. Nor does
// it travel: a second machine, or a CI that merges into the same repository,
// would need a lock in the remote rather than in the .git directory.

// mainLockName is the lock's file, and it lives inside the repository's .git
// directory for two reasons: git never reports its own directory as a dirty
// file, so a completion in progress cannot make main look dirty, and nothing
// in .git can be committed.
const mainLockName = "orc-main.lock"

// mainLockPath is where the lock on repo's main lives.
func mainLockPath(repo string) string {
	return filepath.Join(repo, ".git", mainLockName)
}

// withMainLock runs do with the repository's lock on main held exclusively,
// and releases it when do returns - whatever do answers, so a refusal inside
// the sequence never leaves the lock behind.
//
// Taking it blocks while someone else holds it, which is the behaviour rather
// than an error path: these merges take seconds, and a caller that waited for
// them is a completion that finished. While it waits, it says so in the log,
// naming who holds the lock; the holder wrote its own pid and command into the
// file when it took the lock, and empties it when it lets go.
func withMainLock(repo string, do func() error) error {
	path := mainLockPath(repo)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return fmt.Errorf("opening the lock on main at %s: %w", path, err)
	}
	defer f.Close()

	if err := flockMain(f, path); err != nil {
		return err
	}
	// Held now. The identity is a courtesy to whoever waits next, so a file that
	// will not take it is worth a log line and nothing more: refusing a
	// completion because a note could not be written would be the worse trade.
	if err := writeMainLockHolder(f); err != nil {
		log.Printf("complete: could not record the holder of %s: %v", path, err)
	}
	defer releaseMainLock(f)

	return do()
}

// flockMain takes the lock held on f exclusively, waiting for it. The try is
// non-blocking so that the ordinary case - nobody else completing - costs no
// log line, and only a real collision says anything. Once it has to wait, it
// blocks in flock and nothing else: no deadline, no retry, no refusal.
func flockMain(f *os.File, path string) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		return fmt.Errorf("locking main at %s: %w", path, err)
	}

	log.Printf("complete: waiting for main's lock at %s for the merge, the checks, the ticket move and the cleanup: %s",
		path, mainLockHolderWords(f))
	waited := time.Now()
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err == nil {
			break
		}
		// EINTR is a signal arriving mid-wait; the lock is not taken yet, so the
		// wait simply goes on. Anything else is a broken descriptor.
		if !errors.Is(err, syscall.EINTR) {
			return fmt.Errorf("locking main at %s: %w", path, err)
		}
	}
	log.Printf("complete: have main's lock at %s after waiting %s", path, time.Since(waited).Round(time.Millisecond))
	return nil
}

// writeMainLockHolder records who took the lock, so the next caller's waiting
// line can name them. Truncated first: the file outlives every holder, and a
// stale name in it is worse than none.
func writeMainLockHolder(f *os.File) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err := fmt.Fprintf(f, "pid=%d\ncmd=%s\n", os.Getpid(), strings.Join(os.Args, " "))
	return err
}

// releaseMainLock lets the lock go: the file is emptied of the holder first,
// then the flock is dropped, then the descriptor closes on the deferred Close.
// Emptying before unlocking is the order that matters - after it, whoever
// took the lock has already written themselves into the file.
func releaseMainLock(f *os.File) {
	if err := f.Truncate(0); err != nil {
		log.Printf("complete: could not clear the holder of %s: %v", f.Name(), err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		log.Printf("complete: could not unlock main at %s: %v", f.Name(), err)
	}
}

// mainLockHolderWords is who the lock file names, for the log line of whoever
// is waiting. The file says nothing about whether that process still lives - it
// does not have to, since the lock is the flock and not the file - so the words
// report what was written and no more, and an empty file says only that the
// holder has not named itself.
func mainLockHolderWords(f *os.File) string {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "held by a completion that has not named itself"
	}
	contents, err := io.ReadAll(f)
	if err != nil {
		return "held by a completion that has not named itself"
	}
	pid, cmd := parseMainLockHolder(string(contents))
	switch {
	case pid == "" && cmd == "":
		return "held by a completion that has not named itself"
	case cmd == "":
		return fmt.Sprintf("held by pid %s", pid)
	case pid == "":
		return fmt.Sprintf("held by %s", cmd)
	}
	return fmt.Sprintf("held by pid %s running %s", pid, cmd)
}

// parseMainLockHolder reads back what writeMainLockHolder wrote. Anything it
// does not recognize is left out rather than guessed at: this is a log line,
// not a check.
func parseMainLockHolder(contents string) (pid, cmd string) {
	for _, line := range strings.Split(contents, "\n") {
		if v, ok := strings.CutPrefix(line, "pid="); ok {
			pid = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "cmd="); ok {
			cmd = strings.TrimSpace(v)
		}
	}
	return pid, cmd
}

// mergeBranchIntoMain merges branch into main in the repository's main worktree
// with git merge --no-ff and a merge commit naming the branch, so the graph
// shows what came in and when. It answers where main is afterwards, and
// whether a merge commit was made at all: a branch that is already in main is
// not merged a second time.
//
// A conflict is a refusal, not a half-merge: the merge is aborted, main is
// exactly what it was, and the files that conflicted are named.
func mergeBranchIntoMain(repo, branch, preMerge string) (bool, string, error) {
	// exit 0 is "already in main": no second merge commit. Exit 1 is "not an
	// ancestor": the branch has commits of its own, and the merge may run.
	// Anything else is git unable to answer, and it is reported as one.
	_, isAncestorErr := gitRun(repo, "merge-base", "--is-ancestor", branch, "main")
	var exit gitExit
	switch {
	case isAncestorErr == nil:
		return false, preMerge, nil
	case errors.As(isAncestorErr, &exit) && exit.code == 1:
	default:
		return false, "", isAncestorErr
	}

	if _, err := gitRun(repo, "merge", "--no-ff", "-m", "Merge branch '"+branch+"'", branch); err != nil {
		files, uerr := git(repo, "diff", "--name-only", "--diff-filter=U")
		if uerr == nil && files != "" {
			// A real conflict: unmerged paths exist, so a merge is in progress
			// and the abort is what puts the checkout back.
			if _, aerr := gitRun(repo, "merge", "--abort"); aerr != nil {
				return false, "", fmt.Errorf("merging %s into main conflicted in %s, and the merge could not be aborted: %v", branch, files, aerr)
			}
			return false, "", fmt.Errorf("merging %s into main conflicted in %s; the merge was aborted, main is still at %s, and the ticket stays in blocked/", branch, files, preMerge)
		}
		return false, "", err
	}

	mergedAt, err := git(repo, "rev-parse", "HEAD")
	if err != nil {
		return false, "", err
	}
	return true, mergedAt, nil
}

// The check a completion runs is the project's own.
//
// What used to be hardcoded here - go build, go vet, gofmt -l, go test - was
// this repository's build standing inside the orchestrator, and it gave every
// other project one of two wrong answers: a red main because `go` is not
// installed, or a green one because something called `go` happened to exist.
// The setting is the project's now, and so is the toolchain: the script runs
// in a container made from the project's image, which is why the host needs
// no toolchain of its own to finish a ticket.
//
// Three moments, in this order:
//
//   - resolveChecks reads checks.run and checks.image, and refuses a project
//     that has written neither. Nothing has been merged when it refuses.
//   - reachable asks the daemon, still before the merge, whether it can be
//     reached and whether it holds the image.
//   - run is the container itself, on the merged tree. Its exit code is the
//     answer, and its whole output is what a refusal says.
//
// The tree is mounted read-only and the caches under /tmp are the only place
// the script may write. That is why nothing here snapshots the tree and
// nothing here takes back what the check left: a script that cannot write
// into the repository leaves nothing to take back, and what it does write
// lands under /tmp, gone with the container.
type projectCheck struct {
	// script is checks.run, exactly as the project wrote it, run as one sh
	// script.
	script string
	// image is checks.image, or docker.image when that is unset.
	image string
}

// checkWorkDir is where the merged repository is mounted for the check and
// where the script starts: the same target an agent's tree is mounted at, so
// a project's check and its agents see a tree at one path.
const checkWorkDir = "/work"

// checkProbeTimeout bounds the pre-merge look at the daemon. The check itself
// gets as long as the project's script takes, which is the project's decision
// rather than this one's; the probe is one request, and a daemon that will
// not answer it is refused rather than waited on.
const checkProbeTimeout = 10 * time.Second

// imageReady is the pre-merge probe, a package variable the way every other
// daemon call in this package is, so a test can put the daemon out of reach
// without its fixtures having to be refused one.
var imageReady = docker.ImageReady

// resolveChecks is the project's check read off its config, and the refusal
// for a project that has not written one. There is no default: an unset
// checks.run is not a project that wants no checks, it is a project that has
// not said, and completing it would be a merge reporting success on nothing
// at all. The refusal names the setting and the file it belongs in, because
// "write it there" is the only advice a person can follow from a refusal -
// and an empty checks.run is refused in the same words, since running no
// checks is a decision a person writes down as one and an empty string is not
// that sentence.
//
// The image is settled here too: checks.image, or docker.image when that is
// unset, and a refusal when neither is left to name - because the daemon's
// answer to an empty image is `no image` with nothing after it, which tells a
// person nothing they can act on.
func resolveChecks(cfg *OrcAiConfig) (projectCheck, error) {
	// The file a refusal points at: the project's own config.yaml, or - for a
	// load that had none - the words for the file that should hold it.
	file := cfg.projectFile
	if file == "" {
		file = "the project's config.yaml"
	}
	if strings.TrimSpace(cfg.Checks.Run) == "" {
		return projectCheck{}, fmt.Errorf("checks.run is not written in %s, or it is written empty, which is refused the same way - so the merged main has nothing to be checked against and nothing will be merged. Write the script there, beside docker.workDir - checks: {run: ...} - and say what this project does to decide its tree is sound: running no checks is a decision a person writes down as one, and nothing written is not that sentence", file)
	}
	image := strings.TrimSpace(cfg.Checks.Image)
	if image == "" {
		image = strings.TrimSpace(cfg.Docker.Image)
	}
	if image == "" {
		return projectCheck{}, fmt.Errorf("the project's check has no image to run in: checks.image is empty in %s and so is the docker.image it falls back on. Name one of them", file)
	}
	return projectCheck{script: cfg.Checks.Run, image: image}, nil
}

// reachable is the pre-merge question: whether the daemon answers at all, and
// whether it holds the image the check's container is to be made from. It is
// asked before the merge because the alternative is worse by a wide margin -
// a completion that merges, then finds it has no way to check what it merged,
// leaving a person to choose between an unchecked main and an undo.
func (c projectCheck) reachable() error {
	ctx, cancel := context.WithTimeout(context.Background(), checkProbeTimeout)
	defer cancel()
	return imageReady(ctx, c.image)
}

// containerSpec is the check's container: the project's image, the merged
// repository read-only at /work, the script as the whole of what runs, and
// the caches the script needs under /tmp.
//
// The entrypoint is said out loud because the image's entrypoint is pi. Cmd
// on its own would be arguments to pi - a run rather than a check - so the
// container names the program it runs and leaves Cmd to be its arguments: sh
// -e -c, so the first command of the script that fails ends the script and
// the completion with it.
func (c projectCheck) containerSpec(repo string) docker.ContainerSpec {
	return docker.ContainerSpec{
		Image:      c.image,
		Entrypoint: []string{"sh"},
		Cmd:        []string{"-e", "-c", c.script},
		WorkDir:    checkWorkDir,
		// HOME is /tmp for the reason an agent's is: the container runs as the
		// host's uid, which has no passwd entry in the image, so Docker answers "/"
		// and nothing is writable there. Every cache the script's tools keep lands
		// under /tmp with the build cache, and goes with the container.
		Env: []string{
			"HOME=" + containerHome,
			"GOCACHE=" + containerHome + "/go-build",
			"TMPDIR=" + containerHome,
		},
		// The repository as the merge left it, and nothing the check can do to it.
		Mounts: []mount.Mount{{
			Type:     mount.TypeBind,
			Source:   repo,
			Target:   checkWorkDir,
			ReadOnly: true,
		}},
		User: fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		// No managed-by labels. A check container is not a run: the machine's cap
		// is counted from containers carrying them, so a labelled check would hold
		// a slot no gate reserved for it and make another container wait on a check
		// that ends in seconds.
	}
}

// checkNotRun is the failure that is not a red tree: the container could not be
// made, or could not be waited on, so nothing judged the merge at all. It is a
// type rather than a sentence because the caller has to tell the two apart - the
// refusal it gives for a suite that said no and for a check that never started
// are the same reset said in two different voices.
type checkNotRun struct{ err error }

func (e checkNotRun) Error() string { return e.err.Error() }
func (e checkNotRun) Unwrap() error { return e.err }

// mainRolledBack marks the completion that merged, had the check refuse, and put main back on
// the commit it stood on before the merge. A type and not a sentence, for the reason
// checkNotRun is one: a caller whose answer is which of the two outcomes it read - the
// operator endpoint's `complete`, whose first line says merged or rolled back - must not be
// left guessing from wording a later rewording changes.
type mainRolledBack struct{ err error }

func (e mainRolledBack) Error() string { return e.err.Error() }
func (e mainRolledBack) Unwrap() error { return e.err }

// mergeLeftInMain marks the completion that merged, had the check refuse, and then failed to
// put main back. Main is holding a merge nobody checked, which is the one outcome of a
// completion a caller must be told about in its first line: "rolled back" read over this would
// send a person to trust a main that is exactly what the check said it was.
type mergeLeftInMain struct{ err error }

func (e mergeLeftInMain) Error() string { return e.err.Error() }
func (e mergeLeftInMain) Unwrap() error { return e.err }

// ticketLeftInBlocked marks the completion that merged, checked green, and then could not
// move the ticket out of blocked/. It is the one failure that comes back after a success:
// main holds the work and the rename refused, so "not merged" about it is as false as
// "merged and closed" - and a caller picking its first line off the marker rather than off
// the wording needs the two told apart by type, since the wrapped sentence is one rewording
// away from either.
type ticketLeftInBlocked struct{ err error }

func (e ticketLeftInBlocked) Error() string { return e.err.Error() }
func (e ticketLeftInBlocked) Unwrap() error { return e.err }

// run is the check: one container, the whole of its output kept, and its exit
// code answered with. A container that could not be started is the same kind
// of failure - the tree goes unchecked, so the ticket does not move - but it
// is named as what it is, because "the daemon refused" and "the suite is red"
// send a person to two different places.
func (c projectCheck) run(repo string) error {
	var out bytes.Buffer
	code, err := runContainer(context.Background(), c.containerSpec(repo), &out, &out)
	if err != nil {
		return checkNotRun{fmt.Errorf("the project's check could not run: %v", err)}
	}
	if code == 0 {
		return nil
	}
	body := strings.TrimRight(out.String(), "\n")
	if body == "" {
		body = "(the script wrote nothing)"
	}
	return fmt.Errorf("the project's check failed with exit %d:\n%s", code, body)
}

// dirtyFiles names the files that stand in the way: status --porcelain, one
// line per path with its two status characters. An empty list is a clean
// tree, and the paths are what a refusal prints.
//
// The :/ pathspec is the point: without it, status in a subdirectory of the
// repository shows only that subdirectory, and a refusal that misses a dirty
// file is worse than no refusal at all. With it, the tree is whole and the
// paths are rooted at the repository root, whatever directory the command
// was run from.
func dirtyFiles(dir string) ([]string, error) {
	root, err := repoRoot(dir)
	if err != nil {
		return nil, err
	}
	out, err := gitRun(root, "status", "--porcelain", "--", ":/")
	if err != nil {
		return nil, err
	}
	var files []string
	for _, line := range strings.Split(string(out), "\n") {
		if len(line) > 2 {
			files = append(files, strings.TrimSpace(line[2:]))
		}
	}
	return files, nil
}
