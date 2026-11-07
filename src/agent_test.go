package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/mount"
)

// TestWorkModeMount checks what containerSpec does with the /work source it is
// handed: mounted read-only for a read-only agent, writable for a rw one, and from
// wherever the caller said. Which source that is - worktree or configured directory
// - is workSourceFor's decision, and TestWorkSourceFor tests it there rather than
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
		{"", WorkModeReadOnly, cfg.Docker.WorkDir, true},
		{WorkModeReadOnly, WorkModeReadOnly, cfg.Docker.WorkDir, true},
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

// TestWorkSourceFor is the decision a mount then reflects: a read-only agent gets
// the configured directory and creates nothing anywhere, a writable one gets the
// task's worktree, and a writable agent with no repository gets git's reason rather
// than a tree - the failure that keeps its run from starting.
func TestWorkSourceFor(t *testing.T) {
	const id = "fix-thing-1a4b3c4d"
	agent := AgentSpec{Provider: "p", Model: "m", WorkMode: WorkModeReadOnly}

	cfg := &OrcAiConfig{}
	cfg.Docker.WorkDir = t.TempDir()
	cfg.Git.WorktreeDir = filepath.Join(t.TempDir(), "worktrees")

	got, err := workSourceFor(cfg, agent, id)
	if err != nil {
		t.Fatalf("read-only workSourceFor: %v", err)
	}
	if got != cfg.Docker.WorkDir {
		t.Errorf("read-only /work = %q, want %q", got, cfg.Docker.WorkDir)
	}
	if isDir(cfg.Git.WorktreeDir) {
		t.Errorf("a read-only run made %s", cfg.Git.WorktreeDir)
	}

	repo := t.TempDir()
	gitRepo(t, repo)
	cfg = gitCfg(t, repo, filepath.Join(t.TempDir(), "worktrees"))
	agent.WorkMode = WorkModeReadWrite

	got, err = workSourceFor(cfg, agent, id)
	if err != nil {
		t.Fatalf("writable workSourceFor: %v", err)
	}
	if want := filepath.Join(cfg.Git.WorktreeDir, id); got != want {
		t.Errorf("writable /work = %q, want %q", got, want)
	}
	if !isDir(got) {
		t.Fatalf("the worktree at %s was not made", got)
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

// TestRelativeMountSourcesLiveInTheRunTree is the point of resolving late: `./docs` means the
// docs in the tree this run was given, wherever that tree is, and a relative source that is not
// there stops the run instead of mounting a path that does not exist.
func TestRelativeMountSourcesLiveInTheRunTree(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	cfg := &OrcAiConfig{}
	cfg.Docker.Mounts = []Mount{{Source: "./docs", Target: "/docs"}}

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
	cfg.Docker.Mounts = []Mount{{Source: "./nowhere", Target: "/nowhere"}}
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
				Mounts:   []Mount{{Type: mountTypeTmpfs, Target: "/tmp/.pi/agent"}},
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
				Mounts:   []Mount{{Source: "/shared-mine", Target: "/shared"}},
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
				Mounts:   []Mount{{Source: "/docs", Target: "/docs"}},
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
			cfg.Docker.Mounts = tc.common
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
	cfg.Docker.Mounts = []Mount{
		{Source: agentDir, Target: "/tmp/.pi/agent"},
		{Source: auth, Target: "/tmp/.pi/agent/auth.json"},
	}
	cfg.Agents = map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", WorkMode: WorkModeReadWrite,
			Mounts: []Mount{{Source: docs, Target: "/docs"}}},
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
	if envs["PI_CODING_AGENT_DIR"] != "" {
		t.Errorf("PI_CODING_AGENT_DIR = %q, want it unset: pi's default directory is what we mount into", envs["PI_CODING_AGENT_DIR"])
	}
	// Not Docker's own answer, which is "/" for a numeric user with no passwd entry
	// and which makes the go build cache impossible.
	if envs["HOME"] != "/tmp" {
		t.Errorf("HOME = %q, want /tmp", envs["HOME"])
	}

	want := map[string]mounted{
		"/work":                    {source: workSource, readOnly: false},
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
