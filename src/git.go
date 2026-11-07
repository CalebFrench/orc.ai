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
// Everything that can fail fails before a worktree is made - the repository
// lookup, the branch check and the prune all exit without making a tree - so a
// run that does not start leaves no half-made worktree behind.
func worktreeFor(cfg *OrcAiConfig, id string) (string, error) {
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
