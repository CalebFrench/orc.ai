package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestWorkModeMount checks what containerSpec does with the /work source it is
// handed: mounted read-only for a read-only agent, writable for a rw one, and from
// wherever the caller said. Which source that is - the task's worktree, always - is
// workSourceFor's decision, and TestWorkSourceFor tests it there rather than
// recomputing it here, which would only prove the test agrees with itself.
func TestWorkModeMount(t *testing.T) {
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.Docker.WorkDir = t.TempDir()
	worktree := t.TempDir()

	for _, tc := range []struct {
		mode         string
		wantMode     string // what validateAgents settles it to
		source       string // what the caller hands containerSpec
		wantReadOnly bool
	}{
		// The source is the same tree for every mode; the mode decides only the mount.
		{"", WorkModeReadOnly, worktree, true},
		{WorkModeReadOnly, WorkModeReadOnly, worktree, true},
		{WorkModeReadWrite, WorkModeReadWrite, worktree, false},
	} {
		cfg.Agents = map[string]AgentSpec{
			"coder": {Provider: "p", Model: "m", WorkMode: tc.mode},
		}
		if err := cfg.validateAgents(); err != nil {
			t.Fatalf("workMode %q: %v", tc.mode, err)
		}

		agent := cfg.Agents["coder"]
		if agent.WorkMode != tc.wantMode {
			t.Errorf("workMode %q settled to %q, want %q", tc.mode, agent.WorkMode, tc.wantMode)
		}

		spec, err := containerSpec(cfg, agent, "a1b2c3d4e5f6", "fix-thing-1a4b3c4d", tc.source, "prompt")
		if err != nil {
			t.Fatalf("containerSpec: %v", err)
		}

		var found bool
		for _, m := range spec.Mounts {
			if m.Target != "/work" {
				continue
			}
			found = true
			if m.ReadOnly != tc.wantReadOnly {
				t.Errorf("workMode %q: /work ReadOnly = %v, want %v", tc.mode, m.ReadOnly, tc.wantReadOnly)
			}
			if m.Source != tc.source {
				t.Errorf("workMode %q: /work comes from %q, want %q", tc.mode, m.Source, tc.source)
			}
		}
		if !found {
			t.Errorf("workMode %q: no /work in the mounts", tc.mode)
		}
	}
}

// TestWorkSourceFor is the decision a mount then reflects: every agent gets the task's
// worktree, read-only or not, so a review reads the tree the coder wrote in - and the run
// needs a repository to cut it from, whatever the agent's mode.
func TestWorkSourceFor(t *testing.T) {
	const id = "fix-thing-1a4b3c4d"
	agent := AgentSpec{Provider: "p", Model: "m", WorkMode: WorkModeReadOnly}

	repo := t.TempDir()
	gitRepo(t, repo)
	cfg := gitCfg(t, repo, filepath.Join(t.TempDir(), "worktrees"))

	got, err := workSourceFor(cfg, agent, id)
	if err != nil {
		t.Fatalf("read-only workSourceFor: %v", err)
	}
	if want := filepath.Join(cfg.Git.WorktreeDir, id); got != want {
		t.Errorf("read-only /work = %q, want the task's worktree %q", got, want)
	}
	if !isDir(got) {
		t.Errorf("a read-only run left no worktree at %s", got)
	}

	// The second run of the ticket finds what the first one made, and the mode makes no
	// difference to that.
	agent.WorkMode = WorkModeReadWrite
	again, err := workSourceFor(cfg, agent, id)
	if err != nil {
		t.Fatalf("writable workSourceFor: %v", err)
	}
	if again != got {
		t.Errorf("the same ticket got two trees: %q and %q", got, again)
	}

	// No repository: git's own answer, and no worktree directory left behind.
	cfg = gitCfg(t, t.TempDir(), filepath.Join(t.TempDir(), "worktrees"))
	got, err = workSourceFor(cfg, agent, id)
	if err == nil {
		t.Fatalf("workSourceFor with no repository = %q, want an error", got)
	}
	if !strings.Contains(err.Error(), "no git repository") {
		t.Errorf("error = %v, want it to say there is no git repository", err)
	}
	if isDir(cfg.Git.WorktreeDir) {
		t.Errorf("a run that did not start made %s", cfg.Git.WorktreeDir)
	}
}

// TestRunAgentSendsAnUntreeableTaskBack covers the criterion that no test did: a
// writable agent whose worktree cannot be made does not start, and the ticket leaves
// the queue - it comes back to the blocked directory without its run stamp, the reason
// in the log and the task's own bytes untouched - instead of being run against a tree
// it was never given.
func TestRunAgentSendsAnUntreeableTaskBack(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.Docker.WorkDir = t.TempDir() // a directory with no repository in it
	cfg.Git.WorktreeDir = filepath.Join(t.TempDir(), "worktrees")
	cfg.Agents = map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", WorkMode: WorkModeReadWrite},
	}
	if err := cfg.validateAgents(); err != nil {
		t.Fatalf("validateAgents: %v", err)
	}
	agent := cfg.Agents["coder"]

	const id, run = "fix-thing-1a4b3c4d", "a1b2c3d4e5f6"
	for _, dir := range []string{cfg.Mailbox.Active, cfg.Mailbox.Blocked} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	file := "---\nid: " + id + "\nagent: coder\n---\n\n## Fix it\n"
	wip := filepath.Join(cfg.Mailbox.Active, id+"."+run+".md.wip")
	if err := os.WriteFile(wip, []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}

	runAgent(context.Background(), cfg, agent, run, newSubmissions(), wip)

	if _, err := os.Stat(wip); !os.IsNotExist(err) {
		t.Errorf("%s is still in the active mailbox, want it moved out", wip)
	}
	back := filepath.Join(cfg.Mailbox.Blocked, id+".md")
	got, err := os.ReadFile(back)
	if err != nil {
		t.Fatalf("the ticket did not come back to %s: %v", back, err)
	}
	if string(got) != file {
		t.Errorf("%s = %q, want the task as it was: %q", back, got, file)
	}
	if isDir(cfg.Git.WorktreeDir) {
		t.Errorf("a run that did not start made %s", cfg.Git.WorktreeDir)
	}
}

// mounted says where a target comes from and whether it is read-only, which is
// the whole of what a mount decision is.
type mounted struct {
	source   string
	readOnly bool
}

// TestContainerSpecIdentityAndPiState checks the two changes that came together:
// the container runs as the host's user, so a file it writes is the repository
// owner's rather than root's, and pi's state therefore cannot live in /root/.pi,
// which that user cannot write. PI_CODING_AGENT_DIR points pi at a directory the
// user owns, and the three files pi reads sit under it, read-only.
func TestContainerSpecIdentityAndPiState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	home := os.Getenv("HOME")

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.Docker.WorkDir = t.TempDir()
	cfg.Docker.MCPConfig = filepath.Join(home, "mcp.json")
	cfg.Docker.ModelsConfig = filepath.Join(home, "models.json")
	cfg.Agents = map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", WorkMode: WorkModeReadWrite},
	}
	if err := cfg.validateAgents(); err != nil {
		t.Fatalf("validateAgents: %v", err)
	}
	agent := cfg.Agents["coder"]

	workSource := t.TempDir()
	spec, err := containerSpec(cfg, agent, "a1b2c3d4e5f6", "fix-thing-1a4b3c4d", workSource, "prompt")
	if err != nil {
		t.Fatalf("containerSpec: %v", err)
	}

	if want := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()); spec.User != want {
		t.Errorf("User = %q, want %q", spec.User, want)
	}

	envs := map[string]string{}
	for _, e := range spec.Env {
		for i, c := range e {
			if c == '=' {
				envs[e[:i]] = e[i+1:]
			}
		}
	}
	if envs["ORC_RUN"] != "a1b2c3d4e5f6" {
		t.Errorf("ORC_RUN = %q, want the run id", envs["ORC_RUN"])
	}
	// A run neither keeps a session nor waits for a trust answer: without both flags pi
	// writes into its agent directory at start-up and dies when that is read-only.
	for _, flag := range []string{"--no-session", "--approve"} {
		if !slices.Contains(spec.Cmd, flag) {
			t.Errorf("Cmd = %q, want it to carry %s", spec.Cmd, flag)
		}
	}
	if envs["PI_CODING_AGENT_DIR"] != "" {
		t.Errorf("PI_CODING_AGENT_DIR = %q, want it unset: pi's default directory is what we mount into", envs["PI_CODING_AGENT_DIR"])
	}
	// Not Docker's own answer, which is "/" for a numeric user with no passwd entry
	// and which makes the go build cache impossible.
	if envs["HOME"] != "/tmp" {
		t.Errorf("HOME = %q, want /tmp", envs["HOME"])
	}

	want := map[string]mounted{
		"/work": {source: workSource, readOnly: false},
		filepath.Join(containerAgentDir, "auth.json"):   {source: filepath.Join(home, ".pi", "agent", "auth.json"), readOnly: true},
		filepath.Join(containerAgentDir, "mcp.json"):    {source: cfg.Docker.MCPConfig, readOnly: true},
		filepath.Join(containerAgentDir, "models.json"): {source: cfg.Docker.ModelsConfig, readOnly: true},
	}
	// The set is what is asserted, not just the members: a mount that is absent
	// never appears in spec.Mounts to be checked, and a dropped /pi or a /work that
	// quietly turned read-only are the failures worth failing for. So each
	// expectation is marked seen and the leftovers are the missing mounts.
	seen := map[string]bool{}
	for _, m := range spec.Mounts {
		w, ok := want[m.Target]
		if !ok {
			t.Errorf("unexpected mount at %s from %s", m.Target, m.Source)
			continue
		}
		seen[m.Target] = true
		if m.Source != w.source {
			t.Errorf("%s comes from %q, want %q", m.Target, m.Source, w.source)
		}
		if m.ReadOnly != w.readOnly {
			t.Errorf("%s ReadOnly = %v, want %v", m.Target, m.ReadOnly, w.readOnly)
		}
	}
	for target, w := range want {
		if !seen[target] {
			t.Errorf("no mount at %s, want it from %q read-only %v", target, w.source, w.readOnly)
		}
	}
}
