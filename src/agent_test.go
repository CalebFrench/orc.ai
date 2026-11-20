package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/CalebFrench/task"
	"github.com/moby/moby/api/types/mount"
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
	repo := t.TempDir()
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

		spec, err := containerSpec(cfg, agent, "a1b2c3d4e5f6", "fix-thing-1a4b3c4d", repo, tc.source, "prompt")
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
// worktree, read-only or not, so a review reads the tree the coder wrote in - and the
// repository it sits in, which every run mounts. Either mode needs a repository to cut the
// tree from, so either one without one gets git's reason instead of a tree.
func TestWorkSourceFor(t *testing.T) {
	const id = "fix-thing-1a4b3c4d"
	repo := t.TempDir()
	gitRepo(t, repo)

	agent := AgentSpec{Provider: "p", Model: "m", WorkMode: WorkModeReadOnly}
	cfg := gitCfg(t, repo, filepath.Join(t.TempDir(), "worktrees"))

	gotRepo, got, err := workSourceFor(cfg, agent, id)
	if err != nil {
		t.Fatalf("read-only workSourceFor: %v", err)
	}
	if gotRepo != repo {
		t.Errorf("read-only repository = %q, want %q", gotRepo, repo)
	}
	if want := filepath.Join(cfg.Git.WorktreeDir, id); got != want {
		t.Errorf("read-only /work = %q, want the task's worktree %q", got, want)
	}
	if !isDir(got) {
		t.Errorf("a read-only run left no worktree at %s", got)
	}

	// The second run of the ticket finds what the first one made, and the mode makes no
	// difference to which tree that is.
	agent.WorkMode = WorkModeReadWrite
	againRepo, again, err := workSourceFor(cfg, agent, id)
	if err != nil {
		t.Fatalf("writable workSourceFor: %v", err)
	}
	if againRepo != repo {
		t.Errorf("writable repository = %q, want %q", againRepo, repo)
	}
	if again != got {
		t.Errorf("the same ticket got two trees: %q and %q", got, again)
	}

	// No repository: git's own answer for a writable agent, and no worktree
	// directory left behind. A read-only agent gets the same refusal, because
	// every run needs the repository its git directory comes from.
	cfg = gitCfg(t, t.TempDir(), filepath.Join(t.TempDir(), "worktrees"))
	for _, mode := range []string{WorkModeReadOnly, WorkModeReadWrite} {
		agent.WorkMode = mode
		if _, _, err := workSourceFor(cfg, agent, id); err == nil {
			t.Fatalf("workSourceFor(%s) with no repository = nil, want an error", mode)
		} else if !strings.Contains(err.Error(), "no git repository") {
			t.Errorf("workSourceFor(%s) error = %v, want it to say there is no git repository", mode, err)
		}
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

	// Planning is where a tree is asked for now, so this is where a ticket with no
	// repository behind it stops - before a slot, before the claim is leaned on.
	if _, ok := planRun(cfg, agent, run, wip, nil); ok {
		t.Errorf("a task whose branch has no repository was planned anyway")
	}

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

// TestRunAgentRefusesAHandDroppedIDThatIsNoBranch is the file that never went
// through task new: somebody dropped ...md in the mailbox, whose stem is .., and
// before the guard that name was joined into git.worktreeDir, found to be a
// directory - the parent of the worktrees root - and mounted at /work for a run
// nobody chose. Now the run stops on the id: the ticket is back in blocked with a
// line a person can act on, nothing above the worktrees root was made or changed,
// and no branch was attempted.
func TestAHandDroppedIDThatIsNoBranchIsRefusedBeforeTheClaim(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	repo := t.TempDir()
	gitRepo(t, repo) // a repository really is there: the id is what stops this run
	cfg.Docker.WorkDir = repo
	above := t.TempDir()
	cfg.Git.WorktreeDir = filepath.Join(above, "wt")
	cfg.Agent.LogDir = filepath.Join(t.TempDir(), "logs")
	cfg.Agents = map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", WorkMode: WorkModeReadWrite},
	}
	if err := cfg.validateAgents(); err != nil {
		t.Fatalf("validateAgents: %v", err)
	}
	agent := cfg.Agents["coder"]

	const run = "a1b2c3d4e5f6"
	for _, dir := range []string{cfg.Mailbox.Active, cfg.Mailbox.Blocked} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	text := "---\nid: ..\nagent: coder\n---\n\n## Dropped in by hand\n"
	// The name is the whole problem: ...md is the file, and its stem - the id -
	// is the two dots that walk a joined path out of the worktrees root.
	hand := filepath.Join(cfg.Mailbox.Active, ".."+task.MarkdownSuffix)
	if err := os.WriteFile(hand, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(above, "someone-elses-project.txt"), []byte("do not mount me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := dirNames(t, above)
	logDirParent := filepath.Dir(cfg.Agent.LogDir)
	beforeLogs := dirNames(t, logDirParent)

	oldLog := log.Writer()
	var out safeBuffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(oldLog) })

	// The plan is what fails now, before the ticket is claimed and before any slot is
	// asked for - which is the point of planning a run instead of starting one and
	// finding out partway.
	if _, ok := planRun(cfg, agent, run, hand, nil); ok {
		t.Errorf("a task whose id walks out of the worktrees root was planned anyway")
	}

	// The line a person reads, naming the id and the reason rather than only the
	// fact that nothing ran.
	if got := out.String(); !strings.Contains(got, ".. is not a branch or a path component") {
		t.Errorf("log = %q, want it to say why the run stopped", got)
	}
	// The ticket is back where a person will find it, with its own bytes.
	back := filepath.Join(cfg.Mailbox.Blocked, ".."+task.MarkdownSuffix)
	got, err := os.ReadFile(back)
	if err != nil {
		t.Fatalf("the ticket did not come back to %s: %v", back, err)
	}
	if string(got) != text {
		t.Errorf("%s = %q, want the task as it was dropped in: %q", back, got, text)
	}
	if _, err := os.Stat(hand); !os.IsNotExist(err) {
		t.Errorf("%s is still in the active mailbox, want it moved out", hand)
	}
	// No tree, no tree directory, and nothing else made beside it: the parent of
	// the worktrees root is what a run of .. would have been given as /work, and it
	// is as it was.
	if isDir(cfg.Git.WorktreeDir) {
		t.Errorf("a refused run made the worktrees root %s", cfg.Git.WorktreeDir)
	}
	if after := dirNames(t, above); !slices.Equal(before, after) {
		t.Errorf("%s changed: before %v, after %v", above, before, after)
	}
	if after := dirNames(t, logDirParent); !slices.Equal(beforeLogs, after) {
		t.Errorf("%s changed: before %v, after %v", logDirParent, beforeLogs, after)
	}
	// No branch attempted: the repository still has one branch, the one it came with.
	if branches := branchList(t, repo); branches != "main" {
		t.Errorf("branches = %q, want only main", branches)
	}
}

// TestRelativeMountSourcesLiveInTheRunTree is the point of resolving late: `./docs` means the
// docs in the tree this run was given, wherever that tree is, and a relative source that is not
// there stops the run instead of mounting a path that does not exist.
func TestRelativeMountSourcesLiveInTheRunTree(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	cfg := &OrcAiConfig{}
	cfg.Docker.Mounts = mountListOf(Mount{Source: "./docs", Target: "/docs"})

	one := t.TempDir()
	if err := os.MkdirAll(filepath.Join(one, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	agent := AgentSpec{Name: "review", WorkMode: WorkModeReadOnly}

	got, err := mountsFor(cfg, agent, one)
	if err != nil {
		t.Fatalf("mountsFor: %v", err)
	}
	var found bool
	for _, m := range got {
		if m.Target != "/docs" {
			continue
		}
		found = true
		if want := filepath.Join(one, "docs"); m.Source != want {
			t.Errorf("/docs comes from %q, want it in this run's tree: %q", m.Source, want)
		}
	}
	if !found {
		t.Fatalf("no /docs in %+v", got)
	}

	// Another run, another tree: the same config points somewhere else, which is the
	// whole reason it is not resolved at load.
	two := t.TempDir()
	if err := os.MkdirAll(filepath.Join(two, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err = mountsFor(cfg, agent, two)
	if err != nil {
		t.Fatalf("mountsFor in a second tree: %v", err)
	}
	for _, m := range got {
		if m.Target == "/docs" && m.Source != filepath.Join(two, "docs") {
			t.Errorf("/docs comes from %q, want %q", m.Source, filepath.Join(two, "docs"))
		}
	}

	// Not in the tree: the run does not start, and the error says which source.
	cfg.Docker.Mounts = mountListOf(Mount{Source: "./nowhere", Target: "/nowhere"})
	if _, err := mountsFor(cfg, agent, one); err == nil {
		t.Fatal("mountsFor with a source missing from the tree = nil, want an error")
	} else if !strings.Contains(err.Error(), "./nowhere") {
		t.Errorf("error = %v, want it naming the source", err)
	}
}

// mounted says where a target comes from and whether it is read-only, which is
// the whole of what a mount decision is.
type mounted struct {
	typ      mount.Type // zero value means a bind, which is what most entries are
	source   string
	readOnly bool
}

// TestMountsFor is the merge the container's mounts come out of: the automatic
// /work entry first, then docker.mounts, which every agent gets, then the agent's
// own, each replacing what it meets at its target whole - source and mode, not
// field by field. The result is asserted as a set, seen and leftovers, as in
// TestContainerSpecIdentityAndPiState, so a dropped or a duplicated mount fails
// here rather than at container creation.
func TestMountsFor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		common []Mount
		agent  AgentSpec
		source string
		want   map[string]mounted
	}{
		{
			// A tmpfs has no source and is writable by construction: it is how a run is
			// given somewhere to write without any host path becoming writable.
			name:   "a tmpfs from docker.mounts is in every container",
			common: []Mount{{Type: mountTypeTmpfs, Target: "/tmp/.pi/agent"}},
			agent:  AgentSpec{Name: "review", WorkMode: WorkModeReadOnly},
			source: "/workdir",
			want: map[string]mounted{
				"/work":          {source: "/workdir", readOnly: true},
				"/tmp/.pi/agent": {typ: mount.TypeTmpfs},
			},
		},
		{
			// The agent's own entry replaces a common one at the same target, tmpfs or
			// bind, because a target holds one mount and the later entry is the answer.
			name:   "an agent's tmpfs replaces a common bind at that target",
			common: []Mount{{Source: "/host-dir", Target: "/tmp/.pi/agent"}},
			agent: AgentSpec{
				Name:     "coder",
				WorkMode: WorkModeReadWrite,
				Mounts:   mountListOf(Mount{Type: mountTypeTmpfs, Target: "/tmp/.pi/agent"}),
			},
			source: "/worktree",
			want: map[string]mounted{
				"/work":          {source: "/worktree", readOnly: false},
				"/tmp/.pi/agent": {typ: mount.TypeTmpfs},
			},
		},
		{
			name:   "no mounts anywhere",
			agent:  AgentSpec{Name: "review", WorkMode: WorkModeReadOnly},
			source: "/workdir",
			want: map[string]mounted{
				"/work": {source: "/workdir", readOnly: true},
			},
		},
		{
			name:   "a writable agent's /work is the caller's source, writable",
			agent:  AgentSpec{Name: "coder", WorkMode: WorkModeReadWrite},
			source: "/worktree",
			want: map[string]mounted{
				"/work": {source: "/worktree", readOnly: false},
			},
		},
		{
			// A mount at /work replaces the automatic entry, source and mode alike,
			// and without a mode of its own it is read-only: a config that mentions
			// /work cannot make it writable by omission.
			name:   "a common mount at /work replaces the automatic entry",
			common: []Mount{{Source: "/elsewhere", Target: "/work"}},
			agent:  AgentSpec{Name: "coder", WorkMode: WorkModeReadWrite},
			source: "/worktree",
			want: map[string]mounted{
				"/work": {source: "/elsewhere", readOnly: true},
			},
		},
		{
			name:   "the agent's own entry replaces a common one whole, rw included",
			common: []Mount{{Source: "/shared", Target: "/shared", Mode: "rw"}},
			agent: AgentSpec{
				Name:     "coder",
				WorkMode: WorkModeReadOnly,
				Mounts:   mountListOf(Mount{Source: "/shared-mine", Target: "/shared"}),
			},
			source: "/workdir",
			want: map[string]mounted{
				"/work":   {source: "/workdir", readOnly: true},
				"/shared": {source: "/shared-mine", readOnly: true},
			},
		},
		{
			name: "common mounts and the agent's own together",
			common: []Mount{
				{Source: "/common", Target: "/common"},
				{Source: "/agent-dir", Target: "/tmp/.pi/agent"},
				{Source: "/auth", Target: "/tmp/.pi/agent/auth.json", Mode: "rw"},
			},
			agent: AgentSpec{
				Name:     "coder",
				WorkMode: WorkModeReadWrite,
				Mounts:   mountListOf(Mount{Source: "/docs", Target: "/docs"}),
			},
			source: "/worktree",
			want: map[string]mounted{
				"/work":                    {source: "/worktree", readOnly: false},
				"/common":                  {source: "/common", readOnly: true},
				"/tmp/.pi/agent":           {source: "/agent-dir", readOnly: true},
				"/tmp/.pi/agent/auth.json": {source: "/auth", readOnly: false},
				"/docs":                    {source: "/docs", readOnly: true},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &OrcAiConfig{}
			cfg.Docker.Mounts = mountListOf(tc.common...)
			got, err := mountsFor(cfg, tc.agent, tc.source)
			if err != nil {
				t.Fatalf("mountsFor: %v", err)
			}

			// The count as well as the set: a duplicate target would pass the set and
			// still be a container Docker refuses to create.
			if len(got) != len(tc.want) {
				t.Fatalf("got %d mounts, want %d: %+v", len(got), len(tc.want), got)
			}
			seen := map[string]bool{}
			for _, m := range got {
				if seen[m.Target] {
					t.Fatalf("two mounts at %s", m.Target)
				}
				seen[m.Target] = true
				w, ok := tc.want[m.Target]
				if !ok {
					t.Errorf("unexpected mount at %s from %s", m.Target, m.Source)
					continue
				}
				if w.typ == mount.TypeTmpfs {
					if m.Type != mount.TypeTmpfs || m.Source != "" {
						t.Errorf("%s is %s from %q, want a tmpfs with no source", m.Target, m.Type, m.Source)
					}
					continue // nothing else to compare: no source, and writable by nature
				}
				if m.Type != mount.TypeBind {
					t.Errorf("%s Type = %s, want bind", m.Target, m.Type)
				}
				if w.typ != "" && w.typ != m.Type {
					t.Errorf("%s Type = %s, want %s", m.Target, m.Type, w.typ)
				}
				if m.Source != w.source {
					t.Errorf("%s comes from %q, want %q", m.Target, m.Source, w.source)
				}
				if m.ReadOnly != w.readOnly {
					t.Errorf("%s ReadOnly = %v, want %v", m.Target, m.ReadOnly, w.readOnly)
				}
			}
			for target, w := range tc.want {
				if !seen[target] {
					t.Errorf("no mount at %s, want it from %q read-only %v", target, w.source, w.readOnly)
				}
			}
		})
	}
}

// TestContainerSpecIdentityAndPiState checks the container's identity and its
// filesystem: it runs as the host's user, so a file it writes is the repository
// owner's rather than root's, with HOME=/tmp, where that user can keep a go build
// cache. The mounts are exactly the configured list - the automatic /work entry
// and what the config declares - and nothing sets PI_CODING_AGENT_DIR: the
// directory the config mounts at /tmp/.pi/agent is pi's own default under that
// HOME, and pi finds it without help.
func TestContainerSpecIdentityAndPiState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	home := os.Getenv("HOME")

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.Docker.WorkDir = t.TempDir()

	agentDir := t.TempDir()
	auth := filepath.Join(home, ".pi", "agent", "auth.json")
	docs := t.TempDir()
	// The whole filesystem a container gets, as the config says it, in the place
	// pi looks under HOME=/tmp.
	cfg.Docker.Mounts = mountListOf(
		Mount{Source: agentDir, Target: "/tmp/.pi/agent"},
		Mount{Source: auth, Target: "/tmp/.pi/agent/auth.json"},
	)
	cfg.Agents = map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", WorkMode: WorkModeReadWrite,
			Mounts: mountListOf(Mount{Source: docs, Target: "/docs"})},
	}
	if err := cfg.validateAgents(); err != nil {
		t.Fatalf("validateAgents: %v", err)
	}
	agent := cfg.Agents["coder"]

	repo := t.TempDir()
	workSource := t.TempDir()
	spec, err := containerSpec(cfg, agent, "a1b2c3d4e5f6", "fix-thing-1a4b3c4d", repo, workSource, "prompt")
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
	// The git pair: every run gets GIT_WORK_TREE=/work and a GIT_DIR that points
	// at the mounted git directory - the worktree's own metadata when the agent
	// is writable, the repository's own when it is not.
	if envs["GIT_WORK_TREE"] != "/work" {
		t.Errorf("GIT_WORK_TREE = %q, want /work", envs["GIT_WORK_TREE"])
	}
	if want := "/repo.git/worktrees/fix-thing-1a4b3c4d"; envs["GIT_DIR"] != want {
		t.Errorf("GIT_DIR = %q, want %q for a writable agent", envs["GIT_DIR"], want)
	}

	want := map[string]mounted{
		"/work":                    {source: workSource, readOnly: false},
		"/repo.git":                {source: filepath.Join(repo, ".git"), readOnly: true},
		"/tmp/.pi/agent":           {source: agentDir, readOnly: true},
		"/tmp/.pi/agent/auth.json": {source: auth, readOnly: true},
		"/docs":                    {source: docs, readOnly: true},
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

// TestContainerSpecGitDir covers the flag that makes the git directory's mount
// writable: read-only on every run by default, read-write for the one agent that
// sets gitDir, and nobody else's - write access to the repository's git directory
// is not a decision the other agents inherit.
func TestContainerSpecGitDir(t *testing.T) {
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	repo := t.TempDir()
	workSource := t.TempDir()

	for _, tc := range []struct {
		name         string
		agent        AgentSpec
		wantReadOnly bool
	}{
		{"no flag", AgentSpec{Provider: "p", Model: "m", WorkMode: WorkModeReadOnly}, true},
		{"flag on a read-only agent", AgentSpec{Provider: "p", Model: "m", GitDir: true}, false},
		{"flag on a writable agent", AgentSpec{Provider: "p", Model: "m", WorkMode: WorkModeReadWrite, GitDir: true}, false},
	} {
		spec, err := containerSpec(cfg, tc.agent, "a1b2c3d4e5f6", "fix-thing-1a4b3c4d", repo, workSource, "prompt")
		if err != nil {
			t.Fatalf("%s: containerSpec: %v", tc.name, err)
		}
		var found bool
		for _, m := range spec.Mounts {
			if m.Target != "/repo.git" {
				continue
			}
			found = true
			if m.Source != filepath.Join(repo, ".git") {
				t.Errorf("%s: /repo.git comes from %q, want %q", tc.name, m.Source, filepath.Join(repo, ".git"))
			}
			if m.ReadOnly != tc.wantReadOnly {
				t.Errorf("%s: /repo.git ReadOnly = %v, want %v", tc.name, m.ReadOnly, tc.wantReadOnly)
			}
		}
		if !found {
			t.Errorf("%s: no /repo.git in the mounts", tc.name)
		}
	}
}

// TestContainerSpecGitEnv checks the variables every run gets: GIT_WORK_TREE
// always, GIT_DIR at the worktree's own metadata when the agent is writable and
// at the repository's own otherwise, and the commit identity from git.authorName
// and git.authorEmail when set - all four GIT_AUTHOR_* and GIT_COMMITTER_* - and
// none of it when neither is set, where git is left to its own devices.
func TestContainerSpecGitEnv(t *testing.T) {
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	repo := t.TempDir()
	id := "fix-thing-1a4b3c4d"

	for _, tc := range []struct {
		name       string
		agent      AgentSpec
		wantGitDir string
		author     string // git.authorName to set, empty for none
		email      string // git.authorEmail to set, empty for none
	}{
		{"read-only agent", AgentSpec{Provider: "p", Model: "m"}, "/repo.git/worktrees/" + id, "", ""},
		{"writable agent", AgentSpec{Provider: "p", Model: "m", WorkMode: WorkModeReadWrite}, "/repo.git/worktrees/" + id, "", ""},
		{"with an identity", AgentSpec{Provider: "p", Model: "m", WorkMode: WorkModeReadWrite}, "/repo.git/worktrees/" + id, "orc.ai agent", "agent@localhost"},
	} {
		cfg.Git.AuthorName, cfg.Git.AuthorEmail = tc.author, tc.email
		spec, err := containerSpec(cfg, tc.agent, "a1b2c3d4e5f6", id, repo, t.TempDir(), "prompt")
		if err != nil {
			t.Fatalf("%s: containerSpec: %v", tc.name, err)
		}
		envs := map[string]string{}
		for _, e := range spec.Env {
			for i, c := range e {
				if c == '=' {
					envs[e[:i]] = e[i+1:]
				}
			}
		}
		if envs["GIT_WORK_TREE"] != "/work" {
			t.Errorf("%s: GIT_WORK_TREE = %q, want /work", tc.name, envs["GIT_WORK_TREE"])
		}
		if envs["GIT_DIR"] != tc.wantGitDir {
			t.Errorf("%s: GIT_DIR = %q, want %q", tc.name, envs["GIT_DIR"], tc.wantGitDir)
		}
		for k, want := range map[string]string{
			"GIT_AUTHOR_NAME":     tc.author,
			"GIT_AUTHOR_EMAIL":    tc.email,
			"GIT_COMMITTER_NAME":  tc.author,
			"GIT_COMMITTER_EMAIL": tc.email,
		} {
			if envs[k] != want {
				t.Errorf("%s: %s = %q, want %q", tc.name, k, envs[k], want)
			}
		}
	}
}

// TestGitEnvWorksInAWorktree runs the git the container would run, with the
// environment containerSpec answers and the container's paths mapped onto the
// host: /work is the worktree's path, /repo.git the repository's git directory.
// It proves the pair is a working pair - status, diff, add and commit all
// answer, with no not-a-repository - the commit is made under the identity the
// config gave, and it lands on the worktree's own branch: the main checkout and
// the other worktrees' trees, branches and indexes are left as they were.
func TestGitEnvWorksInAWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := t.TempDir()
	gitRepo(t, repo)
	cfg := gitCfg(t, repo, filepath.Join(t.TempDir(), "wt"))
	cfg.Git.AuthorName = "orc.ai agent"
	cfg.Git.AuthorEmail = "agent@localhost"
	cfg.Agents = map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", WorkMode: WorkModeReadWrite, GitDir: true},
	}
	if err := cfg.validateAgents(); err != nil {
		t.Fatalf("validateAgents: %v", err)
	}
	agent := cfg.Agents["coder"]

	const id, other, run = "fix-thing-1a4b3c4d", "another-ticket-99887766", "a1b2c3d4e5f6"
	srcRepo, worktree, err := workSourceFor(cfg, agent, id)
	if err != nil {
		t.Fatalf("workSourceFor: %v", err)
	}
	otherTree, err := worktreeFor(cfg, other)
	if err != nil {
		t.Fatalf("worktreeFor the other ticket: %v", err)
	}

	spec, err := containerSpec(cfg, agent, run, id, srcRepo, worktree, "prompt")
	if err != nil {
		t.Fatalf("containerSpec: %v", err)
	}

	// The spec's environment, with the container's paths mapped onto the host, and
	// the machine's own git settings excluded, so the identity can only come from
	// the four variables: that is the condition HOME=/tmp and no .gitconfig put
	// the container in.
	env := map[string]string{
		"GIT_WORK_TREE":       worktree,
		"GIT_DIR":             filepath.Join(repo, ".git", "worktrees", id),
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_CONFIG_NOSYSTEM": "1",
	}
	for _, e := range spec.Env {
		for i, c := range e {
			if c == '=' {
				k, v := e[:i], e[i+1:]
				if k != "GIT_WORK_TREE" && k != "GIT_DIR" {
					env[k] = v
				}
			}
		}
	}
	envList := make([]string, 0, len(env))
	for k, v := range env {
		envList = append(envList, k+"="+v)
	}

	gitIn := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = envList
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// Where main stands before the run touches anything.
	mainBefore, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}

	// status answers in the tree the agent sees, and diff and add work against the
	// worktree's own index.
	gitIn(worktree, "status")
	if err := os.WriteFile(filepath.Join(worktree, "work.txt"), []byte("the work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(worktree, "add", "work.txt")
	if out := gitIn(worktree, "status", "--porcelain"); out != "A  work.txt" {
		t.Errorf("status after add = %q, want the staged file and nothing else", out)
	}
	if out := gitIn(worktree, "diff", "--cached"); !strings.Contains(out, "work.txt") {
		t.Errorf("diff --cached = %q, want the staged file", out)
	}

	// The commit is made under the identity the config gave, author and committer
	// both, with no machine identity to fall back on.
	gitIn(worktree, "commit", "-m", "the work")
	want := "orc.ai agent agent@localhost orc.ai agent agent@localhost"
	if out := gitIn(worktree, "log", "-1", "--format=%an %ae %cn %ce"); out != want {
		t.Errorf("commit identity = %q, want %q", out, want)
	}

	// The branch is the worktree's own: it moved with the commit, and the main
	// checkout's branch did not.
	mainAfter, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}
	if mainBefore != mainAfter {
		t.Errorf("main moved from %s to %s, want it left as it was", mainBefore, mainAfter)
	}
	if branch, err := git(repo, "rev-parse", "refs/heads/"+id); err != nil || branch != gitIn(worktree, "rev-parse", "HEAD") {
		t.Errorf("branch %s = %q (%v), want the worktree's HEAD", id, branch, err)
	}

	// The other worktree felt nothing: its tree has no file, its index staged
	// nothing, its branch did not move. Its own variables point at its own
	// corner of the git directory, the way the second container's would.
	otherEnv := make([]string, 0, len(envList)+2)
	for _, e := range envList {
		if k := e[:strings.IndexByte(e, '=')]; k == "GIT_WORK_TREE" || k == "GIT_DIR" {
			continue // a second definition would not override the first
		}
		otherEnv = append(otherEnv, e)
	}
	otherEnv = append(otherEnv, "GIT_WORK_TREE="+otherTree, "GIT_DIR="+filepath.Join(repo, ".git", "worktrees", other))
	otherGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = otherTree
		cmd.Env = otherEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if out := otherGit("status", "--porcelain"); out != "" {
		t.Errorf("the other worktree's status = %q, want it clean", out)
	}
	if _, err := os.Stat(filepath.Join(otherTree, "work.txt")); !os.IsNotExist(err) {
		t.Errorf("the other worktree holds work.txt, want nothing of this task's work there")
	}
	if b, err := git(repo, "rev-parse", "refs/heads/"+other); err != nil || b != otherGit("rev-parse", "HEAD") {
		t.Errorf("branch %s = %q (%v), want the other worktree's HEAD, moved by nothing", other, b, err)
	}
}

// TestAPlanReasonIsSaidOncePerTicketAndReason is planFailures on its own: the reason a
// ticket could not be planned is said once for that ticket, once more when it changes, and
// once for each other ticket the same reason stops - which is the pair of things a "last
// reason said" cannot both do.
func TestAPlanReasonIsSaidOncePerTicketAndReason(t *testing.T) {
	out := watchLog(t)
	f := newPlanFailures()
	const head, other = "plan-head-1a4b3c4d", "plan-other-2b5c4d5e"
	boom := fmt.Errorf("agent.promptTemplate: no such field")

	f.say(head, boom)
	f.say(head, boom)
	if got := linesWith(out, "agent.promptTemplate"); len(got) != 1 {
		t.Fatalf("one reason for one ticket was said %d times, want once:\n%s", len(got), out.String())
	}

	// The same reason stopping a second ticket is a line of its own: the condition is one
	// thing, the tickets it costs are several.
	f.say(other, boom)
	if got := linesWith(out, "agent.promptTemplate"); len(got) != 2 {
		t.Errorf("lines = %d after a second ticket hit the same reason, want two:\n%s", len(got), out.String())
	}

	// A reason that changes is news about the ticket it changed for.
	f.say(head, fmt.Errorf("agent.promptTemplate: a different breakage"))
	if got := linesWith(out, head); len(got) != 2 {
		t.Errorf("lines naming %s = %d, want its two reasons:\n%s", head, len(got), out.String())
	}

	// Forgetting is what a plan that works does, so a breakage that comes back later is
	// said again rather than swallowed as the one already in the log.
	f.forget(head)
	f.say(head, fmt.Errorf("agent.promptTemplate: a different breakage"))
	if got := linesWith(out, head); len(got) != 3 {
		t.Errorf("lines naming %s after it was forgotten = %d, want three:\n%s", head, len(got), out.String())
	}

	// A reporter that is not there says every reason as it comes, which is what a caller
	// that makes one plan and does not poll wants.
	var none *planFailures
	none.say("plan-once-3c6d5e6f", boom)
	if got := linesWith(out, "plan-once-3c6d5e6f"); len(got) != 1 {
		t.Errorf("a one-shot plan's reason was said %d times, want once:\n%s", len(got), out.String())
	}
	none.say("plan-once-3c6d5e6f", boom)
	if got := linesWith(out, "plan-once-3c6d5e6f"); len(got) != 2 {
		t.Errorf("a one-shot plan said nothing the second time round, where every reason is news:\n%s",
			out.String())
	}
}
