package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The source a project actually writes a base for. models.json is what the server asks the
// router for and writes into docker.agentDir as it starts, so it belongs to the checkout and
// sits on no branch: a run's tree is a branch's copy of the repository, and this file is not
// in it. Measured from the tree, a mount of it is a claim about a file that cannot exist on
// any branch, and the run stops before it starts - which is the bug the setting exists to let
// a project say its way out of.
//
// The tests keep the real spelling, source and target alike, so a case that passes here passes
// for the config this repository writes rather than only for a shape invented here.
const (
	generatedRel    = "orc-agent/models.json"
	generatedSource = "./" + generatedRel
	generatedTarget = "/tmp/.pi/agent/models.json"
)

// TestMountBaseWorktreeIsTheDefault is the half of the setting that must not move: every mount
// list written before the word existed means the tree this run was cut into, whether the base
// is left out or spelled out, and the checkout is never consulted for it.
func TestMountBaseWorktreeIsTheDefault(t *testing.T) {
	for _, base := range []string{"", mountBaseWorktree} {
		name := "the base left out"
		if base != "" {
			name = "the base spelled as " + base
		}
		t.Run(name, func(t *testing.T) {
			set, repo, worktree := ticketMounts(t, ticketRun{
				// Only the tree holds it: a base that means the tree has to find it there
				// with the checkout empty of it, so where the container's copy came from
				// can only be one of the two.
				tree:  []string{generatedRel},
				agent: AgentSpec{WorkMode: WorkModeReadOnly},
				own:   []Mount{{Source: generatedSource, Target: generatedTarget, Base: base}},
			})

			assertMounts(t, set, map[string]mounted{
				"/work":         bind(worktree, true),
				"/repo.git":     bind(filepath.Join(repo, ".git"), true),
				generatedTarget: bind(filepath.Join(worktree, generatedRel), true),
			})
		})
	}
}

// TestMountBaseProjectIsTheCheckoutTheConfigWasReadFrom is the setting's whole purpose:
// docker.workDir, which is the project's own directory once -C or server.projects has named
// one, and therefore the directory the server wrote the generated file into.
func TestMountBaseProjectIsTheCheckoutTheConfigWasReadFrom(t *testing.T) {
	projectEntry := func() []Mount {
		return []Mount{{Source: generatedSource, Target: generatedTarget, Base: mountBaseProject}}
	}

	t.Run("with the name in the checkout alone", func(t *testing.T) {
		set, repo, worktree := ticketMounts(t, ticketRun{
			repoTree: []string{generatedRel},
			agent:    AgentSpec{WorkMode: WorkModeReadOnly},
			common:   func(string) []Mount { return projectEntry() },
		})

		assertMounts(t, set, map[string]mounted{
			"/work":         bind(worktree, true),
			"/repo.git":     bind(filepath.Join(repo, ".git"), true),
			generatedTarget: bind(filepath.Join(repo, generatedRel), true),
		})
	})

	// The case the bug hides. Worktree and checkout are two copies of one repository, so the
	// same name can be in both, and which one the container is given is the whole of what base
	// answers. It is the checkout, on purpose: a branch's own copy is not the catalog this
	// machine's router answered with, and mounting one over the other is the difference between
	// a run that sees today's models and one that sees the file as it was committed.
	t.Run("with the name in both trees the checkout wins", func(t *testing.T) {
		set, repo, worktree := ticketMounts(t, ticketRun{
			tree:     []string{generatedRel},
			repoTree: []string{generatedRel},
			agent:    AgentSpec{WorkMode: WorkModeReadOnly},
			common:   func(string) []Mount { return projectEntry() },
		})

		got := set[generatedTarget]
		if got.source == filepath.Join(worktree, generatedRel) {
			t.Errorf("%s comes from the run's tree (%s), want the checkout (%s)",
				generatedTarget, got.source, filepath.Join(repo, generatedRel))
		}
		if want := bind(filepath.Join(repo, generatedRel), true); got != want {
			t.Errorf("%s = %+v, want %+v", generatedTarget, got, want)
		}
	})

	// The two lists are resolved by the same call and mean the same thing: an agent's own entry
	// hangs under the checkout exactly as docker.mounts' does.
	t.Run("in an agent's own list", func(t *testing.T) {
		set, repo, _ := ticketMounts(t, ticketRun{
			repoTree: []string{generatedRel},
			agent:    AgentSpec{WorkMode: WorkModeReadOnly},
			own:      projectEntry(),
		})

		if want := bind(filepath.Join(repo, generatedRel), true); set[generatedTarget] != want {
			t.Errorf("%s = %+v, want %+v", generatedTarget, set[generatedTarget], want)
		}
	})
}

// TestMountBaseRefusesASourceMissingFromTheBaseItNames is what a person reads when a run does
// not start: the source, and which of the two checkouts it was looked for in. The two hold the
// same repository, so naming only the source - which is all this error could do while there was
// one base - leaves a person choosing at random between putting the file in the worktree and
// rewriting the config.
func TestMountBaseRefusesASourceMissingFromTheBaseItNames(t *testing.T) {
	// These cases want the error, so they cannot go through the run harness, which fails the
	// test on it. They make the same two directories the harness makes - a checkout, which is
	// docker.workDir and so what base project measures from, and one run's tree - and plan one
	// run through mountsFor, which is what the harness plans underneath.
	plan := func(t *testing.T, in ticketRun, entries ...Mount) (repo, worktree string, err error) {
		t.Helper()
		repo, worktree = t.TempDir(), t.TempDir()
		for _, at := range []struct {
			root string
			rels []string
		}{{repo, in.repoTree}, {worktree, in.tree}} {
			for _, rel := range at.rels {
				if mkErr := os.MkdirAll(filepath.Join(at.root, rel), 0o755); mkErr != nil {
					t.Fatal(mkErr)
				}
			}
		}

		cfg := &OrcAiConfig{}
		cfg.Docker.WorkDir = repo // the loader has made it absolute by the time a run is planned
		cfg.Docker.Mounts = mountListOf(entries...)
		_, err = mountsFor(cfg, AgentSpec{Name: "coder"}, worktree)
		return repo, worktree, err
	}

	// Held by the checkout and not the tree, with a base that means the tree: refused, and the
	// refusal says which directory it searched - and not the other one, which is where the file
	// is and where a reader would otherwise go looking.
	t.Run("the worktree base looks in the tree and says so", func(t *testing.T) {
		repo, worktree, err := plan(t, ticketRun{repoTree: []string{generatedRel}},
			Mount{Source: generatedSource, Target: generatedTarget})

		if err == nil {
			t.Fatal("a source held only by the checkout planned a container, want it refused")
		}
		if !strings.Contains(err.Error(), generatedSource) {
			t.Errorf("error = %v, want it naming the source", err)
		}
		if !strings.Contains(err.Error(), worktree) {
			t.Errorf("error = %v, want it naming the tree it looked in, %s", err, worktree)
		}
		if strings.Contains(err.Error(), repo) {
			t.Errorf("error = %v, want it naming only the tree it looked in and not the checkout %s it did not", err, repo)
		}
	})

	// The same file held by the tree and not the checkout, with a base that means the checkout.
	t.Run("the project base looks in the checkout and says so", func(t *testing.T) {
		repo, _, err := plan(t, ticketRun{tree: []string{generatedRel}},
			Mount{Source: generatedSource, Target: generatedTarget, Base: mountBaseProject})

		if err == nil {
			t.Fatal("a source held only by the run's tree planned a container, want it refused")
		}
		if !strings.Contains(err.Error(), generatedSource) {
			t.Errorf("error = %v, want it naming the source", err)
		}
		if !strings.Contains(err.Error(), repo) {
			t.Errorf("error = %v, want it naming the checkout it looked in, %s", err, repo)
		}
	})

	// A base is a directory to measure from, and an unset docker.workDir is not one. Joining
	// onto the empty string would have asked for the source relative to wherever the server
	// happened to be started, which finds a file in the wrong place rather than saying the
	// setting is missing - and this is the one refusal a sentence can fix.
	t.Run("a project base without docker.workDir", func(t *testing.T) {
		cfg := &OrcAiConfig{} // no docker.workDir at all: the case the sentence can fix
		cfg.Docker.Mounts = mountListOf(Mount{Source: generatedSource, Target: generatedTarget, Base: mountBaseProject})
		_, err := mountsFor(cfg, AgentSpec{Name: "coder"}, t.TempDir())

		if err == nil {
			t.Fatal("base project with docker.workDir unset planned a container, want it refused")
		}
		if !strings.Contains(err.Error(), "docker.workDir") {
			t.Errorf("error = %v, want it naming the setting that is unset", err)
		}
	})
}
