package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/mount"
)

// The three ticket directories as a run's tree checks them out, and as the
// container sees them under a mount of that tree.
const (
	ticketsBlocked  = "tickets/blocked"
	ticketsActive   = "tickets/active"
	ticketsComplete = "tickets/complete"
)

// allTickets is the whole mailbox as the tree holds it, and containerTickets the
// same three directories as the container sees them below a /work mount, in the same
// order.
var (
	allTickets       = []string{ticketsBlocked, ticketsActive, ticketsComplete}
	containerTickets = []string{"/work/" + ticketsBlocked, "/work/" + ticketsActive, "/work/" + ticketsComplete}
)

// bind is a bind mount in the expectations these cases compare against. Every entry
// they talk about is one - the automatic /work, a configured bind, a guard - so the
// type is written here once rather than on every line of every case.
func bind(source string, readOnly bool) mounted {
	return mounted{typ: mount.TypeBind, source: source, readOnly: readOnly}
}

// ticketRun is one planned run: what the worktree and the repository hold, the agent
// whose workMode makes /work writable or not, and the two configured mount lists.
type ticketRun struct {
	tree     []string // what the worktree holds, relative to it
	repoTree []string // what the repository holds, relative to it
	agent    AgentSpec
	own      []Mount // agents.<name>.mounts

	// common builds docker.mounts once the run's repository exists: a mount of that
	// repository is one of the cases, and its path is the helper's to hand out.
	common func(repo string) []Mount

	// mailbox moves the three directories off the repository's own tickets/, for the
	// case whose mailbox sits where no run's tree can.
	mailbox func(repo string) (blocked, active, complete string)
}

// ticketMounts plans one run and answers the whole container filesystem it gets,
// keyed by container path, along with the repository and the worktree it was planned
// from - a guard's source is spelled against those two.
//
// The mailbox is the repository's own tickets/, which is the layout this is all about:
// the same three directories at the same depth below the repository root as below
// /work, so the worktree holds a copy of each one its branch checked out.
//
// The agent is named, given a provider and a model, and put through validateAgents,
// so a case that names no workMode means the read-only default the loader settles to
// rather than a spec no run would be started from.
func ticketMounts(t *testing.T, in ticketRun) (map[string]mounted, string, string) {
	t.Helper()

	repo := t.TempDir()
	worktree := t.TempDir()
	for _, at := range []struct {
		root string
		rels []string
	}{{worktree, in.tree}, {repo, in.repoTree}} {
		for _, rel := range at.rels {
			if err := os.MkdirAll(filepath.Join(at.root, rel), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}

	cfg := &OrcAiConfig{}
	cfg.Docker.WorkDir = repo
	cfg.Mailbox.Blocked = filepath.Join(repo, "tickets", "blocked")
	cfg.Mailbox.Active = filepath.Join(repo, "tickets", "active")
	cfg.Mailbox.Complete = filepath.Join(repo, "tickets", "complete")
	if in.mailbox != nil {
		cfg.Mailbox.Blocked, cfg.Mailbox.Active, cfg.Mailbox.Complete = in.mailbox(repo)
	}

	agent := in.agent
	agent.Name = "coder"
	agent.Provider, agent.Model = "p", "m"
	// Both lists are written here as plain entries, so both arrive untagged: a case
	// that wanted !override or !reset would say so in a config file, and none of these
	// is about what one layer does to the lists below it.
	agent.Mounts = mountListOf(in.own...)
	if in.common != nil {
		cfg.Docker.Mounts = mountListOf(in.common(repo)...)
	}
	cfg.Agents = map[string]AgentSpec{"coder": agent}
	if err := cfg.validateAgents(); err != nil {
		t.Fatalf("validateAgents: %v", err)
	}

	spec, err := containerSpec(cfg, cfg.Agents["coder"], "a1b2c3d4e5f6", "fix-thing-1a4b3c4d", repo, worktree, "prompt")
	if err != nil {
		t.Fatalf("containerSpec: %v", err)
	}

	set := map[string]mounted{}
	for _, m := range spec.Mounts {
		if _, dup := set[m.Target]; dup {
			t.Fatalf("two mounts at %s: a container Docker refuses to create", m.Target)
		}
		set[m.Target] = mounted{typ: m.Type, source: m.Source, readOnly: m.ReadOnly}
	}
	return set, repo, worktree
}

// assertMounts compares the whole container filesystem both ways: every expectation
// matched, and nothing else mounted. A directory that should have been closed is a
// missing entry, and a guard added where none belongs is exactly as wrong as one
// that was not.
func assertMounts(t *testing.T, got, want map[string]mounted) {
	t.Helper()
	for target, w := range want {
		g, ok := got[target]
		if !ok {
			t.Errorf("no mount at %s, want %+v", target, w)
			continue
		}
		if g != w {
			t.Errorf("%s = %+v, want %+v", target, g, w)
		}
	}
	for target, g := range got {
		if _, ok := want[target]; !ok {
			t.Errorf("unexpected mount at %s: %+v", target, g)
		}
	}
}

// TestTicketDirectoriesGetReadOnlyMounts is the protection itself: a writable /work
// whose tree holds a ticket directory gets that directory back read-only over itself,
// sourced from the same tree, and gets nothing at all where nothing was exposed.
func TestTicketDirectoriesGetReadOnlyMounts(t *testing.T) {
	t.Run("a writable /work closes each ticket directory its tree holds", func(t *testing.T) {
		set, repo, worktree := ticketMounts(t, ticketRun{
			tree:  allTickets,
			agent: AgentSpec{WorkMode: WorkModeReadWrite},
		})

		want := map[string]mounted{
			"/work":     bind(worktree, false),
			"/repo.git": bind(filepath.Join(repo, ".git"), true),
		}
		for i, rel := range allTickets {
			want[containerTickets[i]] = bind(filepath.Join(worktree, rel), true)
		}
		assertMounts(t, set, want)
	})

	// The whole set is the assertion here, not the absence of a guard: with nothing
	// writable above them the container's mounts are the ones it had before this
	// existed, and an extra read-only mount would be a change nobody asked for.
	t.Run("a read-only /work gets nothing new", func(t *testing.T) {
		set, repo, worktree := ticketMounts(t, ticketRun{
			tree:  allTickets,
			agent: AgentSpec{WorkMode: WorkModeReadOnly},
		})

		assertMounts(t, set, map[string]mounted{
			"/work":     bind(worktree, true),
			"/repo.git": bind(filepath.Join(repo, ".git"), true),
		})
	})

	t.Run("a tree without the directories gets nothing new", func(t *testing.T) {
		// The repository has a tickets/ and the run's tree does not: the guard asks
		// the mount, not the repository, and nothing is made in the tree to mount.
		set, repo, worktree := ticketMounts(t, ticketRun{
			repoTree: allTickets,
			agent:    AgentSpec{WorkMode: WorkModeReadWrite},
		})

		assertMounts(t, set, map[string]mounted{
			"/work":     bind(worktree, false),
			"/repo.git": bind(filepath.Join(repo, ".git"), true),
		})
		for _, target := range containerTickets {
			if _, err := os.Stat(filepath.Join(worktree, strings.TrimPrefix(target, "/work/"))); !os.IsNotExist(err) {
				t.Errorf("%s was created in the worktree to be mounted over", target)
			}
		}
	})

	// One directory present mounts that one and no other: the three are asked about
	// separately, so a tree that has checked out blocked alone loses only blocked.
	t.Run("the three directories are handled independently", func(t *testing.T) {
		set, repo, worktree := ticketMounts(t, ticketRun{
			tree:     []string{ticketsBlocked},
			repoTree: allTickets, // the repository's own copies exist; the worktree's do not
			agent:    AgentSpec{WorkMode: WorkModeReadWrite},
		})

		assertMounts(t, set, map[string]mounted{
			"/work":                   bind(worktree, false),
			"/repo.git":               bind(filepath.Join(repo, ".git"), true),
			"/work/" + ticketsBlocked: bind(filepath.Join(worktree, ticketsBlocked), true),
		})
	})

	// A mailbox outside the repository is outside every tree, so no mount of a tree
	// can leave it writable and no run gets a guard for it.
	t.Run("a mailbox outside the repository gets nothing", func(t *testing.T) {
		elsewhere := t.TempDir()
		set, repo, worktree := ticketMounts(t, ticketRun{
			tree:  allTickets,
			agent: AgentSpec{WorkMode: WorkModeReadWrite},
			mailbox: func(string) (string, string, string) {
				return filepath.Join(elsewhere, "blocked"),
					filepath.Join(elsewhere, "active"),
					filepath.Join(elsewhere, "complete")
			},
		})

		assertMounts(t, set, map[string]mounted{
			"/work":     bind(worktree, false),
			"/repo.git": bind(filepath.Join(repo, ".git"), true),
		})
	})

	// t.TempDir paths from different subtests cannot be shared, so the two cases
	// below build their own configured mount source inside themselves.
	t.Run("a configured writable mount at that path stands as configured", func(t *testing.T) {
		host := t.TempDir()
		target := "/work/" + ticketsBlocked

		set, repo, worktree := ticketMounts(t, ticketRun{
			tree:   allTickets,
			agent:  AgentSpec{WorkMode: WorkModeReadWrite},
			common: func(string) []Mount { return []Mount{{Source: host, Target: target, Mode: WorkModeReadWrite}} },
		})

		// The other two are still the worktree's own and still get closed: what was
		// written down is only an answer for the path it names.
		assertMounts(t, set, map[string]mounted{
			"/work":                    bind(worktree, false),
			"/repo.git":                bind(filepath.Join(repo, ".git"), true),
			target:                     bind(host, false),
			"/work/" + ticketsActive:   bind(filepath.Join(worktree, ticketsActive), true),
			"/work/" + ticketsComplete: bind(filepath.Join(worktree, ticketsComplete), true),
		})
	})

	t.Run("a configured read-only mount at that path stands as configured", func(t *testing.T) {
		host := t.TempDir()
		target := "/work/" + ticketsComplete

		set, repo, worktree := ticketMounts(t, ticketRun{
			tree:  allTickets,
			agent: AgentSpec{WorkMode: WorkModeReadWrite},
			own:   []Mount{{Source: host, Target: target}},
		})

		// Read-only already, and still that host rather than the worktree's copy:
		// what was written down is the answer, in both directions.
		assertMounts(t, set, map[string]mounted{
			"/work":                   bind(worktree, false),
			"/repo.git":               bind(filepath.Join(repo, ".git"), true),
			target:                    bind(host, true),
			"/work/" + ticketsBlocked: bind(filepath.Join(worktree, ticketsBlocked), true),
			"/work/" + ticketsActive:  bind(filepath.Join(worktree, ticketsActive), true),
		})
	})
}

// TestTicketGuardsFollowTheWritableMount is why the check is made over the mounts
// rather than over workMode: workMode names /work and nothing else, so an agent that
// was handed the repository read-write by a configured mount gets the same
// protection for the tickets inside it - and /work, read-only, gets nothing.
func TestTicketGuardsFollowTheWritableMount(t *testing.T) {
	t.Run("a writable mount of the repository closes the tickets it exposes", func(t *testing.T) {
		set, repo, worktree := ticketMounts(t, ticketRun{
			tree:     allTickets,
			repoTree: allTickets,
			agent:    AgentSpec{WorkMode: WorkModeReadOnly},
			common: func(r string) []Mount {
				return []Mount{{Source: r, Target: "/repo", Mode: WorkModeReadWrite}}
			},
		})

		assertMounts(t, set, map[string]mounted{
			"/work":                    bind(worktree, true),
			"/repo.git":                bind(filepath.Join(repo, ".git"), true),
			"/repo":                    bind(repo, false),
			"/repo/" + ticketsBlocked:  bind(filepath.Join(repo, ticketsBlocked), true),
			"/repo/" + ticketsActive:   bind(filepath.Join(repo, ticketsActive), true),
			"/repo/" + ticketsComplete: bind(filepath.Join(repo, ticketsComplete), true),
		})
	})

	// Two writable mounts can reach the same directory by two paths, and closing one
	// of them while the other stays open would leave the directory writable. Each
	// gets its own guard, sourced from the mount it is seen through.
	t.Run("every writable mount that exposes it is closed", func(t *testing.T) {
		set, repo, worktree := ticketMounts(t, ticketRun{
			tree:     allTickets,
			repoTree: allTickets,
			agent:    AgentSpec{WorkMode: WorkModeReadWrite},
			common: func(r string) []Mount {
				return []Mount{{Source: r, Target: "/repo", Mode: WorkModeReadWrite}}
			},
		})

		want := map[string]mounted{
			"/work":     bind(worktree, false),
			"/repo.git": bind(filepath.Join(repo, ".git"), true),
			"/repo":     bind(repo, false),
		}
		for i, rel := range allTickets {
			want[containerTickets[i]] = bind(filepath.Join(worktree, rel), true)
			want["/repo/"+rel] = bind(filepath.Join(repo, rel), true)
		}
		assertMounts(t, set, want)
	})
}

// TestTicketGuardIsLoggedOncePerMount says what a person reads when a run's
// container comes out different from the config's list: one line per directory
// closed, naming the directory and the writable mount that would otherwise have left
// it writable, and nothing at all when nothing was added.
func TestTicketGuardIsLoggedOncePerMount(t *testing.T) {
	capture := func(t *testing.T, in ticketRun) string {
		t.Helper()
		old := log.Writer()
		var out bytes.Buffer
		log.SetOutput(&out)
		t.Cleanup(func() { log.SetOutput(old) })

		ticketMounts(t, in)
		return out.String()
	}

	t.Run("each directory added is said once", func(t *testing.T) {
		got := capture(t, ticketRun{
			tree:  []string{ticketsBlocked, ticketsActive},
			agent: AgentSpec{WorkMode: WorkModeReadWrite},
		})

		lines := strings.Split(strings.TrimSpace(got), "\n")
		if len(lines) != 2 {
			t.Fatalf("got %d lines for two directories, want 2:\n%s", len(lines), got)
		}
		// Each line names the directory it closed and the writable mount that would
		// otherwise have left it writable, which is the whole of what a person needs
		// to know about a container that came out differently from the config.
		for _, rel := range []string{ticketsBlocked, ticketsActive} {
			target := "/work/" + rel
			var said []string
			for _, line := range lines {
				if strings.Contains(line, target) {
					said = append(said, line)
				}
			}
			if len(said) != 1 {
				t.Errorf("%s: %d lines say anything about it, want 1:\n%s", target, len(said), got)
				continue
			}
			if line := said[0]; !strings.Contains(line, "read-only") || !strings.Contains(line, "which /work") {
				t.Errorf("line %q does not say it is read-only at %s, with the writable /work named behind it", line, target)
			}
		}
	})

	t.Run("nothing is said when nothing is added", func(t *testing.T) {
		for name, in := range map[string]ticketRun{
			"read-only /work":          {tree: allTickets, agent: AgentSpec{WorkMode: WorkModeReadOnly}},
			"tickets outside the tree": {agent: AgentSpec{WorkMode: WorkModeReadWrite}},
		} {
			if got := capture(t, in); got != "" {
				t.Errorf("%s: logged %q, want nothing", name, got)
			}
		}
	})
}
