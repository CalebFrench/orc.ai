package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The git commands here run on the host, against the main checkout, and they
// never chdir: -C points each one at its repository, so the server's working
// directory is what it was when it started. The host's git, not the container's,
// makes the worktrees the containers work in: a container gets the repository's
// git directory mounted at /repo.git and the GIT_DIR and GIT_WORK_TREE that
// point into it, and the git it runs from there on is the container's business.

// worktreeRoot is the directory worktrees are created under: git.worktreeDir when it is
// set, and otherwise a sibling of the repository named <repo folder name>-wt. A sibling of
// the repository and not of docker.workDir, because docker.workDir may point inside the
// repository, and a worktree made there would turn up in the checkout's own git status.
func worktreeRoot(cfg *OrcAiConfig) (string, error) {
	if cfg.Git.WorktreeDir != "" {
		return cfg.Git.WorktreeDir, nil
	}
	repo, err := repoRoot(cfg.Docker.WorkDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(repo), filepath.Base(repo)+"-wt"), nil
}

// repoRoot is the git repository workDir sits in. The lookup and the check are
// one command: --show-toplevel exits non-zero when there is no repository, so a
// run with no repository fails with git's own answer in the log rather than on a
// worktree that cannot be made.
func repoRoot(workDir string) (string, error) {
	root, err := git(workDir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("no git repository at %s: %v", workDir, err)
	}
	return root, nil
}

// safeTaskID checks the two things a task id is used for on the host - one
// directory name and one branch name - and returns it unchanged when it can be
// both. worktreeFor, runLogPath and renameTask are its three callers, and each
// asks before the id is joined into anything. In worktreeFor it is the first
// statement of all, ahead of the isDir that answers from the filesystem, and that
// order is the whole point: joined onto the worktrees root, an id of two dots names
// the directory above it, that directory really exists, and the early return would
// hand it back as the run's tree, which the run then mounts at /work.
//
// The first two ask about an id read off a task file, before it becomes a path.
// renameTask asks about an id a person is asking for, which is the same question
// pointed the other way: nothing has been read, and what is on its way is a
// `git branch -m` and a worktree directory named for the answer. A name this helper
// refuses is a ticket that renames into a state the pipeline will not run and that
// `task remove` reads as a flag, so the rename asks it before its first write
// rather than leaving the next run to say so.
//
// The rule is one path component - no separator, and not the two names that mean
// another directory, "." and ".." - and a branch name. git decides the second
// half, as branchNameOK explains, because a translation of git's rules drifts the
// day git changes one and then refuses names git is happy with or lets through
// ones it is not. Two kinds of name are refused here before the question is put
// to it. They are not a third rule of the kind that sentence rules out but the
// two names on which the two spellings of that question disagree: `git
// check-ref-format --branch` refuses a leading dash and HEAD, and the
// `refs/heads/<name>` spelling asked there takes both. A dash is trouble with
// the argument rather than with ref syntax - `git worktree add -b -x` dies on an
// unknown switch before git looks at the name, which is the end of every
// -<letter> id, and only a bare - or -- gets git's own "not a valid branch
// name" - and -- gets it with HEAD in the sentence rather than the name the
// task was given. HEAD on its own is legal as refs/heads/HEAD while being no
// branch git names, so a run given it dies saying something about HEAD and
// nothing about the task it was named for. Both refusals restate git's verdict
// on purpose; what keeps them out of the copy this rule avoids is that they are
// those two names and no others, and TestSafeTaskIDSaysWhatTheBranchFlagSays
// compares the spellings name by name so the pair cannot grow.
//
// The case it covers is the file that arrives in the mailbox without going
// through task new - copied in, written by hand, dropped by another program: it
// carries whatever stem its name gives, and task.Slug only ever checked a name a
// person typed.
//
// A task that resolves and cannot run is a real state, not a contradiction: the
// resolver answers what the mailbox holds, which is a question about a file, and
// this answers whether a run can be built on the name, which is a question about a
// directory and a branch. Reading such a ticket stays possible - list shows it, `id`
// prints it, and a person can move it out of the way - and only the run refuses.
// Hiding it from the resolver would lose the ticket, and loosening this to run it
// would mount or name whatever its name says.
//
// The error names the id and says why in terms a person can act on. It is the
// line the watcher logs as the ticket goes back to the blocked directory; the
// ticket itself is moved unchanged, as on every failure that happens before a
// container starts. A refusal nobody can act on - "the run stopped", with no name
// and no reason - is the failure this check exists to prevent, so it is written
// as carefully as the check itself.
func safeTaskID(id string) (string, error) {
	// One directory name. Base answers the separators - a/b, ./a and a/ all come
	// back shorter than they went in - and the dots are the two names a Join
	// cannot tell from an ordinary one because they mean another directory.
	if id == "" || id == "." || id == ".." || filepath.Base(id) != id {
		return "", fmt.Errorf("%s is not a branch or a path component: it is not one directory name", id)
	}
	// The two kinds of name the question below cannot see: a leading dash, which is
	// an option error before git looks at the name at all (`git worktree add -b -x`
	// says unknown switch), and HEAD, which git answers with a sentence about HEAD
	// and nothing about the task whose name it is. safeTaskID's doc says why these
	// two stay here even though the rule above is that git decides.
	if strings.HasPrefix(id, "-") {
		return "", fmt.Errorf("%s is not a branch or a path component: git would read a name beginning with a dash as an option", id)
	}
	if id == "HEAD" {
		return "", fmt.Errorf("%s is not a branch or a path component: git will not name a branch HEAD", id)
	}
	if err := branchNameOK(id); err != nil {
		return "", fmt.Errorf("%s is not a branch or a path component: %v", id, err)
	}
	return id, nil
}

// branchNameOK asks git whether name could be a branch, and answers with git's own
// verdict rather than a translation of it.
//
// It asks about `refs/heads/<name>` rather than the `--branch <name>` spelling the
// ticket names, for two reasons measured on git 2.54, both of them about where the
// process happens to stand.
//
// One: --branch answers about a name and the repository around it together, so its
// verdict moves. In a repository whose reflog names a previous branch
// `--branch @{-1}` exits 0 and prints that branch, and a directory that is no
// one's repository refuses the same name. Neither answer is one a run can use,
// because `git worktree add -b @{-1}` never leaves a branch called `@{-1}` behind:
// where the branch it resolved to is still there the add fails saying so, and where
// that branch has been deleted the add succeeds and puts the tree on it, so the run
// commits to a branch no ticket is named for and complete reports afterwards that
// the ticket's branch does not exist.
//
// Two: --branch answers about an ordinary name in a directory that is no one's
// repository, but not from every directory. With GIT_DIR unset and the process
// standing where its own .git pointer does not resolve - which is what /work is
// inside an agent container, the pointer naming a host path the container cannot
// see - `--branch fix-thing-1a4b3c4d` dies saying `fatal: not a git repository:
// (null)` with exit 128, and a guard built on it would refuse every id standing
// there, the good ones included, with a message about git. A full ref name asks
// nothing of a repository: one verdict in a repository, outside one, under that
// pointer, under a GIT_DIR pointing at nothing, upstream configured or not.
//
// worktreeFor runs wherever the shell stood when orc.ai was typed and runLogPath
// wherever the watcher stands, so the verdict has to be the one that holds in all
// of those. A name with a slash in it never gets here: two path components were
// refused above. See TestBranchShorthandIsNeverABranchNamedForTheTask for the first
// reason, TestSafeTaskIDAnswersWhereGitCannotResolveItsRepository for the second,
// and TestSafeTaskIDAnswersTheSameWhereverTheWatcherStands for the invariance. A
// reader who tries --branch in a shell gets a plain answer for an ordinary name in
// nearly every place they will stand, which proves nothing: the unresolvable
// pointer above is the one state measured here where it dies, and an agent
// container of this project answers even there, because the container exports
// GIT_DIR over the pointer. --branch's verdict travels with the directory it is
// asked in; a full ref name's does not.
//
// An invalid ref is refused in silence - exit 1, no words - so the reason is ours
// to say, and it names the command a person can run to read the rule for
// themselves. Any other failure is git not managing to answer rather than git
// saying no, and is reported as that: a git that will not start at all is a
// larger problem than its task names, and should be named as one.
//
// It runs git directly rather than through gitRun because gitRun takes the
// repository it points -C at, and this command is about a name, not a repository
// - the one the run will use is not looked up until later.
func branchNameOK(name string) error {
	ref := "refs/heads/" + name
	out, err := exec.Command("git", "check-ref-format", ref).CombinedOutput()
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return fmt.Errorf("cannot ask git whether %s is a branch: %v", name, err)
	}
	if words := strings.TrimSpace(string(out)); words != "" && exit.ExitCode() != 1 {
		// Not the plain "no" of an invalid ref: say what git actually said.
		return fmt.Errorf("git could not check it (check-ref-format %s: %s)", ref, firstLine(words))
	}
	return fmt.Errorf("git check-ref-format does not accept it as %s", ref)
}

// firstLine is the line of git's output a person needs, which is the first: what
// follows a usage error is the option list.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// worktreeFor makes sure a writable run's tree exists and returns its path:
// <git.worktreeDir>/<task id>, on a branch named <task id>. Three cases, in order:
//
//  1. the directory is already there, use it. That is the second run of a
//     ticket: it finds the tree and the branch the first one left behind. The
//     check is of the directory rather than a question to git, because a
//     hand-deleted directory leaves a registration behind until git worktree
//     prune, and asking git would answer yes to a tree that is not there.
//  2. the branch exists but the directory does not: worktree add without -b
//     picks the branch up where it was left, and no branch is created twice.
//  3. neither is there: -b creates the branch at HEAD of the main checkout at
//     claim time.
//
// A directory deleted by hand leaves its registration behind, and git refuses
// worktree add at a path it still holds as a worktree. So prune runs before either
// add: forgetting registrations whose directory is gone is the only way case 2 is
// reachable after a hand-deletion, and a tree that is present, and every branch,
// is left alone.
//
// Everything that can fail fails before a worktree is made - the id check, the
// repository lookup, the branch check and the prune all exit without making a tree
// - so a run that does not start leaves no half-made worktree behind. The id check
// comes first of all because an unchecked id is not a place to look for a tree: it
// names some other directory once joined, and the isDir below would answer for it.
func worktreeFor(cfg *OrcAiConfig, id string) (string, error) {
	// Checked first, before the Join below and before the isDir that answers from
	// the filesystem: an id that is not one directory name must not be joined into
	// a path to find out whether the path is there.
	id, err := safeTaskID(id)
	if err != nil {
		return "", err
	}

	root, err := worktreeRoot(cfg)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, id)
	if isDir(dir) {
		return dir, nil
	}

	repo, err := repoRoot(cfg.Docker.WorkDir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}

	exists, err := branchExists(repo, id)
	if err != nil {
		return "", err
	}
	if _, err := gitRun(repo, "worktree", "prune"); err != nil {
		return "", err
	}
	if exists {
		_, err = git(repo, "worktree", "add", dir, id)
	} else {
		_, err = git(repo, "worktree", "add", dir, "-b", id)
	}
	if err != nil {
		return "", err
	}
	return dir, nil
}

// removeTaskWorktree takes the worktree at dir away with git worktree remove
// and checks that the directory actually went: a registration git forgets
// without a tree it deleted is not the removal the caller asked for.
//
// force is git's own --force and the only forcing done here. Nothing chmods a
// directory and nothing is deleted at the filesystem level, so a worktree git
// will not give up - a locked one, which needs -f twice - comes back as the
// error it is, with the caller's ticket still where it was.
func removeTaskWorktree(repo, dir string, force bool) error {
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	if _, err := gitRun(repo, append(args, dir)...); err != nil {
		return err
	}
	if isDir(dir) {
		return fmt.Errorf("%s is still there after git worktree remove", dir)
	}
	return nil
}

// pruneTaskWorktrees forgets the worktree registrations whose directories are
// gone. It is what makes the branch deletion below reachable after a tree has
// been deleted by hand: a registration still pointing at a path that is not
// there holds its branch against deletion.
func pruneTaskWorktrees(repo string) error {
	_, err := gitRun(repo, "worktree", "prune")
	return err
}

// deleteTaskBranch deletes the branch named id, reporting git's own refusal
// rather than overriding it: a branch another worktree has checked out is
// refused, and a caller that cannot take it says so.
//
// allowUnmerged is the difference between the two callers, and names what each
// one asks git for rather than what it thinks of the branch. complete's cleanup
// has just put the branch in main, so it asks false: git's -d, the deletion that
// refuses a branch whose work is not in main yet. task remove asks true: the
// work it is told to take away is work nobody wants, merged or not, and -d
// would refuse exactly the case the command exists for. Neither is a force of
// anything beyond the merge check - git refuses the checked-out branch under
// both spellings.
func deleteTaskBranch(repo, id string, allowUnmerged bool) error {
	opt := "-d"
	if allowUnmerged {
		opt = "-D"
	}
	_, err := gitRun(repo, "branch", opt, id)
	return err
}

// branchExists asks whether <repo> has a branch named id. Exit 1 from
// --verify --quiet is "no such branch"; any other failure is real and is
// reported as one rather than read as an absence.
func branchExists(repo, id string) (bool, error) {
	_, err := gitRun(repo, "show-ref", "--verify", "--quiet", "refs/heads/"+id)
	if err == nil {
		return true, nil
	}
	var exit gitExit
	if errors.As(err, &exit) && exit.code == 1 {
		return false, nil
	}
	return false, err
}

// gitExit is a git command that finished without doing what was asked: the exit
// code with it, because a caller may need to tell "not found" from "not git",
// and git's stderr, which is where git says why.
type gitExit struct {
	args string
	code int
	out  string
}

func (e gitExit) Error() string {
	if e.out != "" {
		return "git " + e.args + ": " + e.out
	}
	return fmt.Sprintf("git %s: exit status %d", e.args, e.code)
}

// git runs git -C dir args and returns its stdout. A non-zero exit comes back
// as an error carrying git's stderr, which is where git says why a repository
// is missing or a ref is not a branch.
func git(dir string, args ...string) (string, error) {
	out, err := gitRun(dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// gitRun is git with no interest in stdout. It is the one branchExists needs,
// because what it reads is the exit code, not the words.
func gitRun(dir string, args ...string) ([]byte, error) {
	cmdArgs := make([]string, 0, len(args)+2)
	cmdArgs = append(cmdArgs, "-C", dir)
	cmdArgs = append(cmdArgs, args...)

	out, err := exec.Command("git", cmdArgs...).CombinedOutput()
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return nil, err // git itself failed to start, which is ours to say plainly
		}
		return nil, gitExit{args: strings.Join(args, " "), code: exit.ExitCode(),
			out: strings.TrimSpace(string(out))}
	}
	return out, nil
}
