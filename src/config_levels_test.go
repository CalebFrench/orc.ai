package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The split between the two levels the config is written at.
//
// Six settings belong to the process, because a process can only have one of each: the
// port it listens on, the projects it watches, the ring those projects may be opened
// from, the cap on the containers up on the machine, how it renders a log and how often
// it scans. Everything else is about a tree, a mailbox or an agent, and belongs to a
// project - where the machine's value is the default and the project's own value, if it
// writes one, wins for its own runs.
//
// The tests here are the two halves of that: the six refused in a project's file and
// read from the machine's, and the project's settings inherited, then overridden one at
// a time.

// Each of the six settings a process can only have one of is refused in a project's
// file, with the setting and the file both named: a second opinion on the port, the cap
// or the cadence would be obeyed by nobody or by everybody, and a value that is read by
// nobody and left in the file by hand is worse than a file that says so and does not
// load.
func TestServerSettingsAreRefusedInAProjectConfig(t *testing.T) {
	for _, tc := range []struct {
		setting string
		text    string
	}{
		{"server.port", "server:\n  port: 9010\n"},
		{"server.projects", "server:\n  projects: [/srv/another-project]\n"},
		{"server.projectsRoots", "server:\n  projectsRoots: [/srv/projects]\n"},
		{"agent.max", "agent:\n  max: 8\n"},
		{"agent.showEvents", "agent:\n  showEvents: true\n"},
		{"mailbox.poll", "mailbox:\n  poll: 2s\n"},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // a machine that sets nothing
			writeLocal(t, tc.text)

			_, err := loadConfig("")
			if err == nil {
				t.Fatalf("loadConfig: err = nil, want %s refused in a project's file", tc.setting)
			}
			// The setting, the file that wrote it, and where it belongs instead.
			for _, want := range []string{tc.setting, "./config.yaml", "project's config", "the machine's config is where that belongs"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want it to say %q", err, want)
				}
			}
		})
	}
}

// The same six, read from the machine's file, which is the one that may say them - and
// the file a refusal sends the person to.
func TestServerSettingsAreReadFromTheMachinesFile(t *testing.T) {
	writeGlobal(t, `
server:
  port: 9100
  projects:
    - /srv/one/config.yaml
    - /srv/two/config.yaml
  projectsRoots:
    - /srv/projects
agent:
  max: 8
  showEvents: true
mailbox:
  poll: 3s
`)
	t.Chdir(t.TempDir()) // and a project with no file of its own

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.Server.Port != 9100 {
		t.Errorf("server.port = %d, want the machine's 9100", cfg.Server.Port)
	}
	if got := strings.Join(cfg.Server.Projects, " "); got != "/srv/one/config.yaml /srv/two/config.yaml" {
		t.Errorf("server.projects = %q, want the machine's two", got)
	}
	if got := strings.Join(cfg.Server.ProjectsRoots, " "); got != "/srv/projects" {
		t.Errorf("server.projectsRoots = %q, want the machine's one", got)
	}
	if cfg.Agent.Max != 8 {
		t.Errorf("agent.max = %d, want the machine's 8", cfg.Agent.Max)
	}
	if !cfg.Agent.ShowEvents {
		t.Errorf("agent.showEvents = false, want the machine's true")
	}
	if cfg.Mailbox.Poll != 3*time.Second {
		t.Errorf("mailbox.poll = %s, want the machine's 3s", cfg.Mailbox.Poll)
	}
}

// server.projects is a field of the machine's config and an empty list until it is
// written. This is the test that says the key is legal rather than an unknown one a
// layer is refused for; `orc.ai project`, in cmd_project.go, is what writes it, and the
// server that watches the list it holds is a later ticket.
func TestServerProjectsIsAnEmptyListUntilTheMachineWritesOne(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if len(cfg.Server.Projects) != 0 {
		t.Errorf("server.projects = %v, want the empty list", cfg.Server.Projects)
	}

	// And a machine's file that writes it is read, not refused as an unknown key.
	writeGlobal(t, "server:\n  projects: [/srv/one/config.yaml]\n")
	cfg, err = loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if got := strings.Join(cfg.Server.Projects, " "); got != "/srv/one/config.yaml" {
		t.Errorf("server.projects = %q, want the one the machine wrote", got)
	}
}

// One table answers which level owns a setting, and the merge asks it for every key a
// layer sets. The server's are exact leaves, so nothing below a name the file invents is
// one of them - an agent's own max included, which is a project's number even though the
// machine's cap sits above it.
func TestSettingLevelOfClassifiesEachSetting(t *testing.T) {
	for _, tc := range []struct {
		path string
		want configLevel
	}{
		{"server.port", serverLevel},
		{"server.projects", serverLevel},
		// The operator endpoint's two, for the same shape of reason as the port: one
		// process binds one operator socket, and the key behind it opens every project,
		// so neither is a setting one project's file owns.
		{"server.operatorPort", serverLevel},
		{"server.operatorTokenFile", serverLevel},
		{"agent.max", serverLevel},
		{"agent.showEvents", serverLevel},
		{"mailbox.poll", serverLevel},

		{"docker.image", projectLevel},
		{"docker.workDir", projectLevel},
		{"docker.agentDir", projectLevel},
		{"docker.modelBaseURL", projectLevel},
		{"docker.mounts", projectLevel},
		{"git.worktreeDir", projectLevel},
		{"agent.logDir", projectLevel},
		{"agent.preamble", projectLevel},
		{"agent.showThinking", projectLevel},
		{"agent.maxHops", projectLevel},
		{"agent.decision", projectLevel},
		{"agent.decision.model", projectLevel},
		{"agents.coder", projectLevel},
		{"agents.coder.model", projectLevel},
		{"agents.coder.max", projectLevel},
		{"agents.coder.mounts", projectLevel},
		{"mailbox.blocked", projectLevel},
		{"mailbox.active", projectLevel},
		{"mailbox.complete", projectLevel},
		{"mailbox.taskExt", projectLevel},

		// An agent's name is part of its path, so a name spelled like a setting is
		// still one of that project's agents.
		{"agents.max", projectLevel},
		{"agents.poll.model", projectLevel},
	} {
		if got := settingLevel(tc.path); got != tc.want {
			t.Errorf("settingLevel(%q) = %s, want %s", tc.path, got, tc.want)
		}
	}
}

// What the machine's file holds of a project's settings is the default every project
// inherits, whole: a project that names nothing runs on all of it, down to the mounts and
// the agents.
func TestProjectThatNamesNothingInheritsEveryMachineDefault(t *testing.T) {
	root := t.TempDir()
	writeGlobal(t, machineYamlHoldingEveryProjectSetting(root))
	t.Chdir(t.TempDir()) // a project with no config file at all

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.Docker.ModelBaseURL != "http://router.example:8192" {
		t.Errorf("docker.modelBaseURL = %q, want the machine's router", cfg.Docker.ModelBaseURL)
	}
	// The image is the exception, and it is empty rather than inherited: it names an image
	// built from a repository's own Dockerfile, which is one thing the machine cannot know
	// about a tree. See projectOnlySettings, and the refusal that reads it.
	if cfg.Docker.Image != "" {
		t.Errorf("docker.image = %q, want nothing inherited", cfg.Docker.Image)
	}
	if want := filepath.Join(root, "repo"); cfg.Docker.WorkDir != want {
		t.Errorf("docker.workDir = %q, want %q", cfg.Docker.WorkDir, want)
	}
	if want := filepath.Join(root, "agent-dir"); cfg.Docker.AgentDir != want {
		t.Errorf("docker.agentDir = %q, want %q", cfg.Docker.AgentDir, want)
	}
	if got := mountEntries(cfg.Docker.Mounts); got != root+"/shared ro" {
		t.Errorf("docker.mounts = %q, want the machine's one entry", got)
	}
	if want := filepath.Join(root, "worktrees"); cfg.Git.WorktreeDir != want {
		t.Errorf("git.worktreeDir = %q, want %q", cfg.Git.WorktreeDir, want)
	}
	if want := filepath.Join(root, "logs"); cfg.Agent.LogDir != want {
		t.Errorf("agent.logDir = %q, want %q", cfg.Agent.LogDir, want)
	}
	if cfg.Agent.MaxHops != 3 {
		t.Errorf("agent.maxHops = %d, want the machine's 3", cfg.Agent.MaxHops)
	}
	if cfg.Agent.Decision.Model != "the-machines-judge" {
		t.Errorf("agent.decision.model = %q, want the machine's judge", cfg.Agent.Decision.Model)
	}
	if got := cfg.Agents["coder"].Model; got != "the-machines-model" {
		t.Errorf("agents.coder.model = %q, want the machine's model", got)
	}
	for _, dir := range []struct {
		name string
		got  string
		want string
	}{
		{"blocked", cfg.Mailbox.Blocked, filepath.Join(root, "tickets", "blocked")},
		{"active", cfg.Mailbox.Active, filepath.Join(root, "tickets", "active")},
		{"complete", cfg.Mailbox.Complete, filepath.Join(root, "tickets", "complete")},
	} {
		if dir.got != dir.want {
			t.Errorf("mailbox.%s = %q, want %q", dir.name, dir.got, dir.want)
		}
	}
	// The server's own settings are the defaults, because the machine's file set none
	// of them and the project's file may not set any.
	if cfg.Server.Port != 8765 || cfg.Agent.Max != 4 || cfg.Mailbox.Poll != DefaultMailboxPoll {
		t.Errorf("cfg = {port %d max %d poll %s}, want the built-in defaults",
			cfg.Server.Port, cfg.Agent.Max, cfg.Mailbox.Poll)
	}
}

// A project that names one of its own settings uses its own for the runs it owns, and
// nothing else changes: the machine's value of every setting it left alone still stands,
// and another project's directory, which says nothing, still runs on the machine.
func TestProjectSettingInAProjectFileWinsForThatProject(t *testing.T) {
	root := t.TempDir()
	writeGlobal(t, machineYamlHoldingEveryProjectSetting(root))

	// The project's own directory, with the four settings it writes and no more.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(`
docker:
  image: the-projects-image
agent:
  logDir: ./its-own-logs
  decision:
    model: the-projects-judge
agents:
  coder:
    provider: p
    model: the-projects-model
`), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	t.Chdir(dir)
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.Docker.Image != "the-projects-image" {
		t.Errorf("docker.image = %q, want the project's image", cfg.Docker.Image)
	}
	if want := filepath.Join(dir, "its-own-logs"); cfg.Agent.LogDir != want {
		t.Errorf("agent.logDir = %q, want %q", cfg.Agent.LogDir, want)
	}
	if cfg.Agent.Decision.Model != "the-projects-judge" {
		t.Errorf("agent.decision.model = %q, want the project's judge", cfg.Agent.Decision.Model)
	}
	if got := cfg.Agents["coder"].Model; got != "the-projects-model" {
		t.Errorf("agents.coder.model = %q, want the project's model", got)
	}

	// What it did not name is still the machine's, including the block the override
	// reached into: a decision that names a model keeps the machine's whole budget.
	if cfg.Docker.ModelBaseURL != "http://router.example:8192" {
		t.Errorf("docker.modelBaseURL = %q, want the machine's router", cfg.Docker.ModelBaseURL)
	}
	if want := filepath.Join(root, "repo"); cfg.Docker.WorkDir != want {
		t.Errorf("docker.workDir = %q, want the machine's %q", cfg.Docker.WorkDir, want)
	}
	if cfg.Agent.MaxHops != 3 {
		t.Errorf("agent.maxHops = %d, want the machine's 3", cfg.Agent.MaxHops)
	}
	if got, want := cfg.Mailbox.Active, filepath.Join(root, "tickets", "active"); got != want {
		t.Errorf("mailbox.active = %q, want the machine's %q", got, want)
	}
	if ticket, result := cfg.Agent.Decision.DecisionBudget(); ticket != DefaultDecisionTicket || result != DefaultDecisionResult {
		t.Errorf("agent.decision budget = %d/%d, want the defaults beside the project's model", ticket, result)
	}

	// The next project over writes nothing, so the machine is still the whole of what
	// it inherits: the win was this project's, and only this project's.
	other := t.TempDir()
	t.Chdir(other)
	neighbor, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	// Its image, though, is nothing at all - not the machine's and not a built-in - because
	// that one setting is the project's to write and inherits from nowhere.
	if neighbor.Docker.Image != "" {
		t.Errorf("a project that says nothing has docker.image %q, want it unwritten", neighbor.Docker.Image)
	}
	if got := neighbor.Agents["coder"].Model; got != "the-machines-model" {
		t.Errorf("a project that says nothing has agents.coder.model %q, want the machine's", got)
	}
	if got := neighbor.Agent.Decision.Model; got != "the-machines-judge" {
		t.Errorf("a project that says nothing has agent.decision.model %q, want the machine's", got)
	}
}

// The other half of the split, and the half that matters more than it looks: three of a
// project's settings describe what that project *is*, so the machine's file is refused for
// writing them even as a default. Inherited, each one is a project running in a toolchain
// it never chose and checked by a script written for somebody else's tree - which is not
// hypothetical: a project on this machine built its code in another project's image for
// exactly as long as the machine's file named that image and its own said nothing.
func TestProjectOnlySettingsAreRefusedInTheMachinesFile(t *testing.T) {
	for _, tc := range []struct{ setting, text string }{
		{"docker.image", "docker:\n  image: the-machines-image\n"},
		{"checks.run", "checks:\n  run: go test ./...\n"},
		// Written with its run so what this case answers is which file may hold it, not
		// whether the pair is complete: validateChecks has its own test for that.
		{"checks.image", "checks:\n  run: go test ./...\n  image: the-machines-check-image\n"},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			global := writeGlobal(t, tc.text)
			t.Chdir(t.TempDir()) // a directory that is not a project, so nothing else is refused

			_, err := loadConfig("")
			if err == nil {
				t.Fatalf("loadConfig: err = nil, want %s refused in the machine's file", tc.setting)
			}
			// The setting, the file that wrote it, and where it belongs instead.
			for _, want := range []string{tc.setting, global, "machine's config", "each project's own config.yaml", "nothing inherits it"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want it to say %q", err, want)
				}
			}
		})
	}
}

// A project that wrote a config has to name the image its runs start from, because nothing
// else can: the value names an artifact built from that repository's Dockerfile. The
// refusal names the file to write it in, and a directory with no config.yaml is not the
// project being refused - it is not a project, and it is answered elsewhere.
func TestProjectMustNameItsOwnImage(t *testing.T) {
	t.Run("a project that wrote no image is refused", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		dir := t.TempDir()
		const file = "config.yaml"
		if err := os.WriteFile(filepath.Join(dir, file), []byte("docker:\n  workDir: .\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		t.Chdir(dir)

		_, err := loadConfig("")
		if err == nil {
			t.Fatal("loadConfig: err = nil, want a project with no docker.image refused")
		}
		for _, want := range []string{"docker.image", filepath.Join(dir, file), "nothing supplies it by default"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want it to say %q", err, want)
			}
		}
	})

	t.Run("the project's own image is the one that is read", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, "docker:\n  image: its-own-image\n")

		cfg, err := loadConfig("")
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if cfg.Docker.Image != "its-own-image" {
			t.Errorf("docker.image = %q, want the project's own", cfg.Docker.Image)
		}
	})

	// The load `serve` makes: the machine's file and no project's. It starts no container
	// of its own, so it has no image to demand, and each project it opens is asked on its
	// own account. Refusing this one would make a server unable to boot.
	t.Run("a load with no project is not refused for it", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Chdir(t.TempDir())

		cfg, err := loadConfig("")
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if cfg.Docker.Image != "" {
			t.Errorf("docker.image = %q, want the empty string a server with no project holds", cfg.Docker.Image)
		}
	})
}

// Which settings the machine's file may not write even as a default. Everything else a
// project owns stays defaultable, because a default of those says how the machine does a
// thing and every path among them is still measured against the project's own directory.
func TestProjectOnlyReasonClassifiesEachSetting(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"docker.image", true},
		{"checks.run", true},
		{"checks.image", true},

		{"docker.workDir", false},
		{"docker.agentDir", false},
		{"docker.modelBaseURL", false},
		{"docker.mounts", false},
		{"agent.logDir", false},
		{"agents.coder.model", false},
		{"mailbox.active", false},
		{"mailbox.poll", false},
		{"server.port", false}, // the server's own, refused the other way round
	} {
		if _, ok := projectOnlyReason(tc.path); ok != tc.want {
			t.Errorf("projectOnlyReason(%q) = %v, want %v", tc.path, ok, tc.want)
		}
	}
}

// machineYamlHoldingEveryProjectSetting is a machine's file that sets one value at every
// project level the machine may default, under the one directory: a project that says
// nothing has every one of them to inherit, and a test can name which one it moved. The
// image is the project setting deliberately absent, because the machine's file is refused
// for writing it and nothing inherits it: see projectOnlySettings.
func machineYamlHoldingEveryProjectSetting(root string) string {
	return fmt.Sprintf(`
docker:
  workDir: %[1]s/repo
  agentDir: %[1]s/agent-dir
  modelBaseURL: http://router.example:8192
  mounts:
    - {source: %[1]s/shared, target: /shared}

git:
  worktreeDir: %[1]s/worktrees

agent:
  logDir: %[1]s/logs
  maxHops: 3
  decision:
    model: the-machines-judge

agents:
  coder:
    provider: p
    model: the-machines-model

mailbox:
  blocked: %[1]s/tickets/blocked
  active: %[1]s/tickets/active
  complete: %[1]s/tickets/complete
`, root)
}

// The merge asks settingLevel for every key a layer sets, which needs the keys the file
// wrote rather than the keys the decoder filled in: a block that is there without a
// setting inside it sets nothing, a list is one setting, and a merge key or an alias
// names the same setting the node it points at was written beside.
func TestSettingPathsInNamesEverySettingALayerWrites(t *testing.T) {
	written, err := settingPathsIn([]byte(`
server:
  port: 9010
docker:
  mounts: &shared
    - {source: /shared, target: /shared}
agents:
  coder: &coder
    provider: p
    model: m
    mounts: *shared
  intern:
    <<: *coder
`))
	if err != nil {
		t.Fatalf("settingPathsIn: %v", err)
	}

	for _, want := range []string{
		"server.port",
		"docker.mounts",
		"agents.coder.provider",
		"agents.coder.model",
		"agents.coder.mounts",
		// The merge brings the anchored node's keys to the path it sits at, so what the
		// layer set is what landed there, not only what was written beside it.
		"agents.intern.provider",
		"agents.intern.mounts",
	} {
		if !strings.Contains(" "+strings.Join(written, " ")+" ", " "+want+" ") {
			t.Errorf("written = %v, want %q among them", written, want)
		}
	}
	// `server:` and `docker:` on their own are not settings: only what they name is.
	for _, notWanted := range []string{"server ", "docker ", "<<", "*shared"} {
		if strings.Contains(strings.Join(written, " ")+" ", notWanted) {
			t.Errorf("written = %v, want no %q among them", written, notWanted)
		}
	}

	// A file that holds nothing, or nothing but a comment, sets nothing.
	for _, empty := range []string{"", "# a machine with no preferences\n"} {
		written, err := settingPathsIn([]byte(empty))
		if err != nil || len(written) != 0 {
			t.Errorf("settingPathsIn(%q) = %v, %v: want nothing set and no error", empty, written, err)
		}
	}
}
