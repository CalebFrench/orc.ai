// The fixtures more than one test file needs, in the order a test uses them:
// the mailbox, the task file, the deadline loop, the fakes. A fake used by one
// file alone stays in that file; a new command's test needs no more than
// newMailbox, writeTask and eventually to get started.
package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CalebFrench/task"
)

// newMailbox leaves the three mailbox directories under one fresh temp root
// and a bare config pointing at them: no server, no poll, no docker, no agent,
// and no other config set - a builder that needs more says so itself.
func newMailbox(t *testing.T) (cfg *OrcAiConfig, active, blocked, complete string) {
	t.Helper()
	root := t.TempDir()
	active = filepath.Join(root, "active")
	blocked = filepath.Join(root, "blocked")
	complete = filepath.Join(root, "complete")
	for _, dir := range []string{active, blocked, complete} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	cfg = &OrcAiConfig{}
	cfg.Mailbox.Active = active
	cfg.Mailbox.Blocked = blocked
	cfg.Mailbox.Complete = complete
	return cfg, active, blocked, complete
}

// holderOf publishes cfg as the live config of a test that never reloads. The empty
// path is the point: there is no project file for it to re-read, so a reload of this
// holder would read the defaults, which no such test asks of it. A test that does
// reload writes a config file and calls newConfigHolder with its path.
func holderOf(cfg *OrcAiConfig) *configHolder {
	return newConfigHolder("", cfg)
}

// writeTask leaves one encoded task file at <dir>/<id>.md for the header's id
// and answers its path, making dir if it is missing; it touches nothing that
// is already there and writes no other file.
func writeTask(t *testing.T, dir string, header task.Header, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	data, err := task.Encode(header, []byte(body))
	if err != nil {
		t.Fatalf("encode %s: %v", header.ID, err)
	}
	path := filepath.Join(dir, header.ID+task.MarkdownSuffix)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// planFor is the run plan a test hands runAgent, made the way the poll makes it before
// it claims anything: the tree, the prompt and the container together. A test that
// calls runAgent directly is testing the run, and a run takes a plan the way a claim
// does; a test that wants the plan to fail calls planRun itself and says so.
func planFor(t *testing.T, cfg *OrcAiConfig, agent AgentSpec, run, taskPath string) runPlan {
	t.Helper()
	plan, ok := planRun(cfg, agent, run, taskPath, nil)
	if !ok {
		t.Fatalf("no run plan for %s: the tree, the prompt or the container could not be made",
			filepath.Base(taskPath))
	}
	return plan
}

// emptyMachine stands in for the docker daemon's capacity calls for a test that is not
// testing capacity: the daemon answers, and it answers that none of our containers are
// up - whatever this server's own runs make of that, since a test's container is a
// fiction. Every fixture that runs the poll without a daemon has to install it, because
// a count the daemon will not answer is a tick skipped and a ticket left bare, which is
// what a machine that cannot be reached really means.
func emptyMachine(t *testing.T) {
	t.Helper()
	m := newFakeMachine()
	m.ignoreWhatItHolds = true
	m.install(t)
}

// eventually is the suite's only deadline loop: it polls pred until timeout and
// then fails the test naming what it waited for, changing nothing itself.
func eventually(t *testing.T, timeout time.Duration, what string, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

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

// gitRepo leaves a throwaway repository at dir with one commit, so a test has
// something to cut a worktree from; it signs its own commits, and creates no
// worktree, branch or file of its own.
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

// TestTheHarnessIsAllANewCommandTestNeeds is the proof the ticket asks for: a
// test for a new command gets started from newMailbox, writeTask and
// eventually alone. It writes a ticket into a fresh mailbox and reads it back
// through the same parse the pipeline uses - no server, no poll, no container.
func TestTheHarnessIsAllANewCommandTestNeeds(t *testing.T) {
	cfg, _, blocked, _ := newMailbox(t)
	if cfg.Mailbox.Active == "" || cfg.Mailbox.Blocked != blocked || cfg.Mailbox.Complete == "" {
		t.Fatalf("newMailbox did not point the config at the directories it made: %+v", cfg.Mailbox)
	}

	const id = "harness-proof-1a4b3c4d"
	writeTask(t, blocked, task.Header{ID: id, Agent: "human", Priority: 5}, "# "+id+"\n")

	var (
		header task.Header
		body   []byte
	)
	eventually(t, 2*time.Second, "the ticket to read back", func() bool {
		data, err := os.ReadFile(filepath.Join(blocked, id+task.MarkdownSuffix))
		if err != nil {
			return false
		}
		header, body, err = task.Parse(data)
		return err == nil
	})
	if header.ID != id || header.Agent != "human" || header.Priority != 5 {
		t.Errorf("header = %+v, want the one that was written", header)
	}
	if string(body) != "# "+id+"\n" {
		t.Errorf("body = %q, want the one that was written", body)
	}
}
