package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain keeps the machine's own config out of every test in the package. Without
// it, a real ~/.config/orc.ai/config.yaml would be read by every loadConfig call
// below and quietly change the values the assertions make.
//
// It also unsets the git variables an agent container carries - GIT_DIR,
// GIT_WORK_TREE and GIT_INDEX_FILE, which point the container's git at a
// read-only repository - so a test run inside one of them does not point the
// suite's own git commands at a repository the suite does not own. The suite
// must not depend on ambient git variables: every helper that builds a
// repository sets up its own environment, as gitEnv in git_test.go does.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "orc-ai-no-config")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("XDG_CONFIG_HOME", dir)
	for _, v := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		os.Unsetenv(v)
	}

	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// writeGlobal puts a file in the machine layer and returns its path.
func writeGlobal(t *testing.T, text string) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "orc.ai")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Dir(dir))
	return path
}

// mountListOf is a mount list written in Go rather than read from a config file: the
// entries, with no merge tag in front of them, which is what a list with no tag is.
func mountListOf(entries ...Mount) MountList {
	return MountList{Entries: entries}
}

// defaultProjectImage is the image every project layer the tests write names. A project
// has to name one: docker.image is its own in the strict sense, neither defaulted nor
// inherited (projectOnlySettings, validateImage), and a fixture that left it out would
// fail for a reason its test is not about.
const defaultProjectImage = "the-project-image"

// withProjectImage says that one thing on a project body that does not say it, set beside
// the `docker:` block the body already wrote when it has one. A body naming an image of
// its own comes back untouched, so the tests about the image still write what they test.
func withProjectImage(text string) string {
	if strings.Contains(text, "image:") {
		return text
	}
	if i := strings.Index(text, "docker:"); i >= 0 {
		at := i + len("docker:")
		return text[:at] + "\n  image: " + defaultProjectImage + text[at:]
	}
	return "docker:\n  image: " + defaultProjectImage + "\n" + text
}

func writeLocal(t *testing.T, text string) string {
	t.Helper()

	text = withProjectImage(text)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	t.Chdir(filepath.Dir(path))
	return path
}

// Three layers: defaults, the machine's file, the project's. Each wins key by key,
// so a project can name one field and inherit everything else.
func TestConfigLayers(t *testing.T) {
	global := writeGlobal(t, `
server:
  port: 9000
agent:
  max: 3
  preamble: from the machine
agents:
  planner:
    provider: global-provider
    model: global-model
  reviewer:
    provider: other
    model: other-model
`)

	local := writeLocal(t, `
docker:
  image: local-image
agents:
  planner:
    provider: local-provider
    model: local-model
`)

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.Server.Port != 9000 {
		t.Errorf("server.port = %d, want it inherited from %s", cfg.Server.Port, global)
	}
	if cfg.Docker.Image != "local-image" {
		t.Errorf("docker.image = %q, want it from %s", cfg.Docker.Image, local)
	}
	// 3, and not the built-in 4: a machine layer that set the same number the defaults
	// would have set proves nothing about which of the two the value came from.
	if cfg.Agent.Max != 3 || cfg.Agent.Preamble != "from the machine" {
		t.Errorf("agent = %+v, want the machine's max and preamble", cfg.Agent)
	}

	// An agent entry is replaced whole, so the project names both fields it needs.
	planner := cfg.Agents["planner"]
	if planner.Provider != "local-provider" || planner.Model != "local-model" {
		t.Errorf("planner = %+v, want the project's provider and model", planner)
	}
	// One agent in the project layer says nothing about the others: the machine's
	// reviewer is still configured, its fields untouched.
	if reviewer, ok := cfg.Agents["reviewer"]; !ok || reviewer.Model != "other-model" {
		t.Errorf("reviewer = %+v, want it left in place by the project layer", reviewer)
	}

	// Startup says which files it read, in the order they were applied.
	wantFiles := []string{global, "./config.yaml"}
	if got := strings.Join(cfg.loadedFrom, " "); got != strings.Join(wantFiles, " ") {
		t.Errorf("loadedFrom = %q, want %q", got, strings.Join(wantFiles, " "))
	}

	// Defaults still stand where no file said anything, and a relative path resolves
	// against the working directory rather than the file it came from - which is why
	// the machine's file should hold absolute paths or nothing.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if want := filepath.Join(wd, "tickets", "blocked"); cfg.Mailbox.Blocked != want {
		t.Errorf("mailbox.blocked = %q, want %q", cfg.Mailbox.Blocked, want)
	}
	if want := filepath.Join(wd, "tickets", "complete"); cfg.Mailbox.Complete != want {
		t.Errorf("mailbox.complete = %q, want %q", cfg.Mailbox.Complete, want)
	}
}

// Maps replace wholesale rather than merging field by field, which is the sharp edge
// of layering agents: overriding one field of an agent the machine defined drops the
// rest, and validation refuses the result instead of running an agent with no model.
func TestIncompleteAgentOverrideIsRefused(t *testing.T) {
	writeGlobal(t, `
agents:
  planner:
    provider: global-provider
    model: global-model
`)
	writeLocal(t, `
agents:
  planner:
    model: local-model
`)

	_, err := loadConfig("")
	if err == nil || !strings.Contains(err.Error(), "agents.planner.provider") {
		t.Errorf("err = %v, want it to say the override lost the provider", err)
	}
}

// A project raising one of its own agents' caps above the machine's is deliberate: the
// merged number is what that server runs, and the lock (see capacity.go) compares it
// against one shared count. agent.max is not one of the numbers it may raise: the cap
// holds to one count of containers on the machine, so it is the server's setting and
// TestServerSettingsAreRefusedInAProjectConfig is that refusal.
func TestProjectMayRaiseLimits(t *testing.T) {
	writeGlobal(t, `
agent:
  max: 1
agents:
  planner:
    provider: p
    model: m
    max: 1
`)
	// Raising an agent's max means naming the agent again in full, which is what maps
	// replacing wholesale costs; TestIncompleteAgentOverrideIsRefused is the other
	// side of the same rule.
	writeLocal(t, `
agents:
  planner:
    provider: p
    model: m
    max: 3
`)

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	// The machine's cap reaches the project as the number it runs on, since a project
	// has no say in it.
	if cfg.Agent.Max != 1 {
		t.Errorf("agent.max = %d, want the machine's 1: it is the server's setting", cfg.Agent.Max)
	}
	if got := cfg.Agents["planner"].Max; got != 3 {
		t.Errorf("agents.planner.max = %d, want the project's 3", got)
	}
}

func TestBothFilesAreOptional(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // nothing in it
	t.Chdir(t.TempDir())                     // and no ./config.yaml

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	// agent.max defaults to 4 and not to 1, because the number is machine-wide: a
	// machine where two projects both said nothing would run one container in total,
	// with each server waiting on the other's. See TestTheDefaultMachineCapDoesNot
	// SerialiseTheMachine for what the number means to a poll.
	// No image among the defaults, and that is the point: it names an artifact built from a
	// repository's own Dockerfile, so a default of it would be a guess about somebody else's
	// tree. See projectOnlySettings and validateImage.
	if cfg.Server.Port != 8765 || cfg.Docker.Image != "" || cfg.Agent.Max != 4 {
		t.Errorf("cfg = %+v, want the built-in defaults", cfg)
	}
	// The preamble is a default like the rest: agents get told where they are and
	// what survives the run even on a machine with no config at all.
	if cfg.Agent.Preamble != defaultPreamble {
		t.Errorf("agent.preamble = %q, want the default preamble", cfg.Agent.Preamble)
	}

	// A global file holding nothing but a comment is a layer that sets nothing, not a
	// broken document.
	global := writeGlobal(t, "# no preferences on this machine\n")
	cfg, err = loadConfig("")
	if err != nil {
		t.Fatalf("empty %s: %v", global, err)
	}
	if cfg.Server.Port != 8765 {
		t.Errorf("server.port = %d, want the default", cfg.Server.Port)
	}
}

// The machine cap is counted across every server on this machine, which is what makes
// the default worth a test of its own: a project whose config omits agent.max is now
// obeying a number its neighbours chose too, so a default of one would have it run a
// single container in the whole machine and wait on containers it did not start while it
// did. Below one means no cap, which is the reading a config that defaulted nothing can
// mean, and the reading machineMax already gives.
func TestTheDefaultMachineCapDoesNotSerialiseTheMachine(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if got := machineMax(cfg); got < 2 {
		t.Errorf("machineMax with no config at all = %d, want room for more than one container on the machine", got)
	}

	// The cap is the server's setting, so it is the machine's file that says it.
	writeGlobal(t, "agent:\n  max: 0\n")
	cfg, err = loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if got := machineMax(cfg); got != 0 {
		t.Errorf("machineMax of agent.max 0 = %d, want 0, which is no cap rather than nothing allowed", got)
	}
}

// taskExt has a default like the directories do, and entries are normalized to
// a lowercase dotted form, so [md, .TASK] and [.md, .task] mean the same thing.
func TestTaskExtDefaultsAndNormalizes(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if len(cfg.Mailbox.TaskExt) != 1 || cfg.Mailbox.TaskExt[0] != ".md" {
		t.Errorf("mailbox.taskExt = %v, want the default [.md]", cfg.Mailbox.TaskExt)
	}

	writeLocal(t, "mailbox:\n  taskExt: [md, .TASK]\n")
	cfg, err = loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if len(cfg.Mailbox.TaskExt) != 2 || cfg.Mailbox.TaskExt[0] != ".md" || cfg.Mailbox.TaskExt[1] != ".task" {
		t.Errorf("mailbox.taskExt = %v, want [.md, .task]", cfg.Mailbox.TaskExt)
	}
}

// An explicitly empty list is a mailbox that accepts no tasks at all, which is
// never what anyone means and would fail silently, so it is refused at load time.
func TestTaskExtExplicitlyEmptyIsRefused(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	writeLocal(t, "mailbox:\n  taskExt: []\n")

	_, err := loadConfig("")
	if err == nil || !strings.Contains(err.Error(), "mailbox.taskExt") {
		t.Errorf("err = %v, want it to say an empty taskExt is refused", err)
	}
}

// A file named with -config has to exist, in either layer.
func TestNamedConfigMustExist(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(t.TempDir())

	_, err := loadConfig("./nope.yaml")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("loadConfig(./nope.yaml) = %v, want a not-exist error", err)
	}
}

// Unknown keys are refused wherever they appear, so a typo surfaces instead of
// leaving an agent on the machine's model.
func TestUnknownKeyIsRefused(t *testing.T) {
	t.Run("in the machine layer", func(t *testing.T) {
		global := writeGlobal(t, "server:\n  pot: 9000\n")
		t.Chdir(t.TempDir())

		_, err := loadConfig("")
		if err == nil || !strings.Contains(err.Error(), "pot") || !strings.Contains(err.Error(), global) {
			t.Errorf("err = %v, want it naming %s and the bad key", err, global)
		}
	})

	t.Run("in the project layer", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		local := writeLocal(t, "mailbox:\n  blockedd: ./t\n")

		_, err := loadConfig("")
		// The project layer is reached as ./config.yaml, which is how the error names
		// it, rather than the absolute path the test wrote to.
		if err == nil || !strings.Contains(err.Error(), "blockedd") || !strings.Contains(err.Error(), "./config.yaml") {
			t.Errorf("err = %v, want it naming ./config.yaml (%s) and the bad key", err, local)
		}
	})
}

// XDG_CONFIG_HOME wins over ~/.config, so a machine can keep the file elsewhere and
// tests can point it at a temp directory.
func TestGlobalConfigPathFollowsXDG(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	got, err := globalConfigPath()
	if err != nil {
		t.Fatalf("globalConfigPath: %v", err)
	}
	if want := filepath.Join("/xdg", "orc.ai", "config.yaml"); got != want {
		t.Fatalf("globalConfigPath = %q, want %q", got, want)
	}

	t.Setenv("XDG_CONFIG_HOME", "")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	got, err = globalConfigPath()
	if err != nil {
		t.Fatalf("globalConfigPath: %v", err)
	}
	if want := filepath.Join(home, ".config", "orc.ai", "config.yaml"); got != want {
		t.Errorf("globalConfigPath = %q, want %q", got, want)
	}
}

// The git block carries the identity a run commits under, and gitDir is an
// agent's own flag: set on one agent, and the other's copy of the git directory
// is still read-only for all that.
func TestGitAuthorAndAgentGitDir(t *testing.T) {
	writeLocal(t, `
git:
  authorName: orc.ai agent
  authorEmail: agent@localhost
agents:
  coder:
    provider: p
    model: m
    gitDir: true
  review:
    provider: p
    model: m
`)

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.Git.AuthorName != "orc.ai agent" || cfg.Git.AuthorEmail != "agent@localhost" {
		t.Errorf("git.author = %q <%q>, want the configured identity", cfg.Git.AuthorName, cfg.Git.AuthorEmail)
	}
	if !cfg.Agents["coder"].GitDir {
		t.Errorf("coder gitDir = false, want the flag as written")
	}
	if cfg.Agents["review"].GitDir {
		t.Errorf("review gitDir = true, want the default: nobody inherits the flag")
	}
}

// An agent's workMode is read-only unless it says rw, and only those two words mean
// anything: a typo in a permission is not something to guess at.
func TestAgentWorkMode(t *testing.T) {
	writeLocal(t, `
agents:
  coder:
    provider: p
    model: m
    workMode: rw
  auditor:
    provider: p
    model: m
`)

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if !cfg.Agents["coder"].Writable() {
		t.Errorf("coder workMode = %q, want it writable", cfg.Agents["coder"].WorkMode)
	}
	if cfg.Agents["auditor"].Writable() || cfg.Agents["auditor"].WorkMode != WorkModeReadOnly {
		t.Errorf("auditor = %q, want the read-only default", cfg.Agents["auditor"].WorkMode)
	}

	writeLocal(t, `
agents:
  coder:
    provider: p
    model: m
    workMode: write
`)
	_, err = loadConfig("")
	if err == nil || !strings.Contains(err.Error(), "agents.coder.workMode") {
		t.Errorf("err = %v, want it to name the bad workMode", err)
	}
}

// An agent's timeout is a duration with a default rather than a flag: unset
// means an hour, not no timeout, and a value that is not a positive duration is
// refused at load, like a bad workMode.
func TestAgentTimeout(t *testing.T) {
	t.Run("unset is the default", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
agents:
  coder:
    provider: p
    model: m
`)
		cfg, err := loadConfig("")
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if got := cfg.Agents["coder"].RunTimeout(); got != DefaultAgentTimeout {
			t.Errorf("agents.coder.timeout = %s, want the default %s", got, DefaultAgentTimeout)
		}
	})

	t.Run("a duration is kept", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
agents:
  coder:
    provider: p
    model: m
    timeout: 1h30m
  review:
    provider: p
    model: m
    timeout: 30m
`)
		cfg, err := loadConfig("")
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if got := cfg.Agents["coder"].RunTimeout(); got != 90*time.Minute {
			t.Errorf("agents.coder.timeout = %s, want 1h30m", got)
		}
		if got := cfg.Agents["review"].RunTimeout(); got != 30*time.Minute {
			t.Errorf("agents.review.timeout = %s, want 30m", got)
		}
	})

	for name, value := range map[string]string{
		"zero":        "0s",
		"zero bare":   "0",
		"negative":    "-5m",
		"no duration": "soon",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			writeLocal(t, "agents:\n  coder:\n    provider: p\n    model: m\n    timeout: "+value+"\n")
			_, err := loadConfig("")
			if err == nil {
				t.Fatalf("timeout %s: err = nil, want it refused at load", value)
			}
			if !strings.Contains(err.Error(), value) {
				t.Errorf("timeout %s: err = %v, want it naming the value", value, err)
			}
		})
	}
}

// Mount sources resolve against docker.workDir, not the working directory the
// server was started from - deliberate, and different from mailbox.* and
// agent.logDir - so the same config names the same container however the server
// was started. The test runs from a temp directory that is not the project, so a
// source that had resolved against the working directory would point somewhere
// else.
// TestMountSourcesResolveAtTheRightTime checks the split: ~ expands and an absolute path is
// cleaned at load, while a relative one is left as written, because it means inside the tree the
// run was given and no tree exists until a task is claimed.
func TestMountSourcesResolveAtTheRightTime(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	workDir := t.TempDir()
	writeLocal(t, fmt.Sprintf(`
docker:
  workDir: %q
  mounts:
    - {source: ./orc-agent, target: /tmp/.pi/agent}
    - {source: ~/.pi/agent/auth.json, target: /tmp/.pi/agent/auth.json}
    - {source: /absolute/source, target: docs}
`, workDir))

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.Docker.Mounts.Entries[0].Source != "./orc-agent" {
		t.Errorf("relative source = %q, want it left as written for the run to resolve",
			cfg.Docker.Mounts.Entries[0].Source)
	}
	if want := filepath.Join(home, ".pi", "agent", "auth.json"); cfg.Docker.Mounts.Entries[1].Source != want {
		t.Errorf("~ source = %q, want it under the home directory: %q",
			cfg.Docker.Mounts.Entries[1].Source, want)
	}
	if cfg.Docker.Mounts.Entries[2].Source != "/absolute/source" {
		t.Errorf("absolute source = %q, want it untouched", cfg.Docker.Mounts.Entries[2].Source)
	}
	// A target is a path in the container: absolute and cleaned, a bare name under
	// the root.
	if cfg.Docker.Mounts.Entries[2].Target != "/docs" {
		t.Errorf("target = %q, want /docs", cfg.Docker.Mounts.Entries[2].Target)
	}
	// An entry without a mode settles to read-only, like an agent's workMode does, and one
	// without a base settles to the tree - the base every list written before the word
	// existed meant - so what a run measures a source from is a fact about the loaded config
	// rather than a rule the resolver has to remember.
	if cfg.Docker.Mounts.Entries[0].Mode != WorkModeReadOnly {
		t.Errorf("unset mode settled to %q, want %q", cfg.Docker.Mounts.Entries[0].Mode, WorkModeReadOnly)
	}
	for i, m := range cfg.Docker.Mounts.Entries {
		if m.Base != mountBaseWorktree {
			t.Errorf("entries[%d] base = %q, want %q: a source says nothing about where it hangs, so the loader has to say it",
				i, m.Base, mountBaseWorktree)
		}
	}
}

// What a mount list may not hold, each refused at load with the entry named: a
// mode that is not ro or rw, and two entries at the same target - the merge's
// answer for the second would be a container Docker refuses to create, so it is
// refused here rather than at container creation with Docker's reason.
func TestMountEntriesAreRefused(t *testing.T) {
	t.Run("a tmpfs with a source", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
docker:
  mounts:
    - {type: tmpfs, source: /a, target: /tmp/.pi/agent}
`)
		_, err := loadConfig("")
		if err == nil || !strings.Contains(err.Error(), "a tmpfs comes from nowhere") {
			t.Errorf("err = %v, want it refusing a tmpfs with a source", err)
		}
	})

	t.Run("a tmpfs with a mode", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
docker:
  mounts:
    - {type: tmpfs, target: /tmp/.pi/agent, mode: ro}
`)
		_, err := loadConfig("")
		if err == nil || !strings.Contains(err.Error(), "writable by definition") {
			t.Errorf("err = %v, want it refusing a mode on a tmpfs", err)
		}
	})

	t.Run("a type that is neither bind nor tmpfs", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
docker:
  mounts:
    - {type: volume, source: /a, target: /a}
`)
		_, err := loadConfig("")
		if err == nil || !strings.Contains(err.Error(), `type is "volume"`) {
			t.Errorf("err = %v, want it naming the unsupported type", err)
		}
	})

	t.Run("a mode that is not ro or rw", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
docker:
  mounts:
    - {source: /a, target: /a, mode: write}
`)
		_, err := loadConfig("")
		if err == nil || !strings.Contains(err.Error(), "docker.mounts[0].mode") {
			t.Errorf("err = %v, want it naming the bad mode", err)
		}
	})

	t.Run("the same in one agent's list", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
agents:
  coder:
    provider: p
    model: m
    mounts:
      - {source: /a, target: /a, mode: rw-}
`)
		_, err := loadConfig("")
		if err == nil || !strings.Contains(err.Error(), "agents.coder.mounts[0].mode") {
			t.Errorf("err = %v, want it naming the agent's bad mode", err)
		}
	})

	t.Run("two entries at one target in docker.mounts", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
docker:
  mounts:
    - {source: /a, target: /same}
    - {source: /b, target: /same}
`)
		_, err := loadConfig("")
		if err == nil || !strings.Contains(err.Error(), "/same") {
			t.Errorf("err = %v, want it naming the repeated target", err)
		}
	})

	t.Run("two entries at one target in one agent's list", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
agents:
  coder:
    provider: p
    model: m
    mounts:
      - {source: /a, target: /same}
      - {source: /b, target: /same}
`)
		_, err := loadConfig("")
		if err == nil || !strings.Contains(err.Error(), "/same") {
			t.Errorf("err = %v, want it naming the repeated target", err)
		}
	})

	t.Run("an empty source or target", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
docker:
  mounts:
    - {source: "", target: /a}
    - {source: /b}
`)
		_, err := loadConfig("")
		if err == nil || !strings.Contains(err.Error(), "docker.mounts") {
			t.Errorf("err = %v, want it naming the entry", err)
		}
	})

	// A base is which directory a relative source hangs under, so it is only ever a word,
	// never a path: the alternative is a second spelling of a place, resolved by a different
	// rule than the source beside it.
	t.Run("a base that is neither word", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
docker:
  mounts:
    - {source: ./orc-agent, target: /tmp/.pi/agent, base: repo}
`)
		_, err := loadConfig("")
		if err == nil || !strings.Contains(err.Error(), `base is "repo"`) {
			t.Errorf("err = %v, want it naming the bad base and the two words", err)
		}
	})

	// A tmpfs comes from nowhere, so a base on one is a misunderstanding of the type rather
	// than a wrong directory - the same reason it already refuses a source and a mode.
	t.Run("a base on a tmpfs", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
docker:
  mounts:
    - {type: tmpfs, target: /tmp/.pi/agent, base: project}
`)
		_, err := loadConfig("")
		if err == nil || !strings.Contains(err.Error(), "a tmpfs comes from nowhere") {
			t.Errorf("err = %v, want it refusing a base on a tmpfs", err)
		}
	})

	// A base measures a relative source. An absolute one - and a ~ source, which the loader
	// has already expanded by the time this is asked - is already where it is, so the pair
	// says two things about one entry and only Docker gets to say which it obeyed.
	t.Run("a base beside an absolute source", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
docker:
  mounts:
    - {source: /srv/orc.ai/orc-agent/models.json, target: /tmp/.pi/agent/models.json, base: project}
`)
		_, err := loadConfig("")
		if err == nil || !strings.Contains(err.Error(), "the source is already where it is") {
			t.Errorf("err = %v, want it refusing a base on an absolute source", err)
		}
	})

	t.Run("a base beside a ~ source, which is absolute by then", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
docker:
  mounts:
    - {source: ~/.pi/agent/auth.json, target: /tmp/.pi/agent/auth.json, base: project}
`)
		_, err := loadConfig("")
		if err == nil || !strings.Contains(err.Error(), "the source is already where it is") {
			t.Errorf("err = %v, want it refusing a base on a source ~ has made absolute", err)
		}
	})

	// The same target in docker.mounts and an agent's own list is not a conflict:
	// the agent's entry replaces the common one whole, which is how one agent gets
	// a different /work than the rest.
	t.Run("the same target in both lists is a replacement, not a conflict", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		writeLocal(t, `
docker:
  mounts:
    - {source: /common, target: /work}
agents:
  coder:
    provider: p
    model: m
    workMode: rw
    mounts:
      - {source: /own, target: /work, mode: rw}
`)
		cfg, err := loadConfig("")
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		got, err := mountsFor(cfg, cfg.Agents["coder"], "/worktree")
		if err != nil {
			t.Fatalf("mountsFor: %v", err)
		}
		if len(got) != 1 || got[0].Target != "/work" || got[0].Source != "/own" || got[0].ReadOnly {
			t.Errorf("mountsFor = %+v, want the agent's /work alone, from /own and writable", got)
		}
	})
}

// !override on a mount list is the way to say "the machine's list does not apply":
// the project's entries are the whole of it, and what the layers below accumulated is
// gone. Without the tag the same two lists would be a union, which is
// TestMountListsLayerAcrossLayers.
//
// An agent entry is still replaced whole apart from its mounts, so the project names
// planner in full, and an agent the project never mentions keeps what its layer gave
// it - the machine's reviewer keeps its own mount.
func TestMountListsOverrideReplacesWholeAcrossLayers(t *testing.T) {
	writeGlobal(t, `
docker:
  mounts:
    - {source: /global-one, target: /global-one}
    - {source: /global-two, target: /global-two, mode: rw}
agents:
  planner:
    provider: p
    model: m
  reviewer:
    provider: p
    model: m
    mounts:
      - {source: /reviewer, target: /reviewer}
`)
	writeLocal(t, `
docker:
  mounts: !override
    - {source: /local-one, target: /local-one}
agents:
  planner:
    provider: p
    model: m
    mounts: !override
      - {source: /planner, target: /planner}
`)

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	// The project's list is the whole of docker.mounts: one entry, not three.
	if len(cfg.Docker.Mounts.Entries) != 1 || cfg.Docker.Mounts.Entries[0].Source != "/local-one" {
		t.Errorf("docker.mounts = %+v, want the project's list and none of the machine's",
			cfg.Docker.Mounts)
	}
	// planner was named in full, so it is the project's, own mount and all.
	if got := cfg.Agents["planner"].Mounts; len(got.Entries) != 1 || got.Entries[0].Source != "/planner" {
		t.Errorf("planner mounts = %+v, want the project's", got)
	}
	// The project said nothing about reviewer: the machine's agent stands, mount included.
	if got := cfg.Agents["reviewer"].Mounts; len(got.Entries) != 1 || got.Entries[0].Source != "/reviewer" {
		t.Errorf("reviewer mounts = %+v, want the machine's left in place", got)
	}
}

// The two places a config names a mount list, and enough of the rest of a layer for it
// to load. Entries are given in flow style, so a case says one line and the tag it
// carries lands beside it: `[{source: /a, target: /a}]`, `!override [...]`, `!reset []`.
// Empty entries means the layer does not write the key at all.
var mountListPlaces = []struct {
	name  string
	layer func(entries string) string
	read  func(*OrcAiConfig) MountList
}{
	{
		name: "docker.mounts",
		layer: func(entries string) string {
			if entries == "" {
				return "" // a layer that writes no key at all
			}
			return "docker:\n  mounts: " + entries + "\n"
		},
		read: func(cfg *OrcAiConfig) MountList { return cfg.Docker.Mounts },
	},
	{
		name: "agents.<name>.mounts",
		layer: func(entries string) string {
			if entries == "" {
				return "agents:\n  planner:\n    provider: p\n    model: m\n"
			}
			return "agents:\n  planner:\n    provider: p\n    model: m\n    mounts: " + entries + "\n"
		},
		read: func(cfg *OrcAiConfig) MountList { return cfg.Agents["planner"].Mounts },
	},
}

// mountEntries spells a merged list out as a source and a mode per entry, in the order
// it holds them, which is what every case below is about: which entries survived the
// merge, where they sit, and whether one that was replaced left its mode behind. The
// modes are the settled ones, since loadConfig validates before it answers.
func mountEntries(list MountList) string {
	out := make([]string, 0, len(list.Entries))
	for _, m := range list.Entries {
		out = append(out, m.Source+" "+m.Mode)
	}
	return strings.Join(out, " ")
}

// Mount lists are the one list in the config that layers rather than replaces: a
// project that differs from the machine by one path should name that path, not repeat
// every entry it wanted to keep. The vocabulary is Compose's - no tag appends,
// !override replaces, !reset clears - and the rule is mergeMountLists, applied to
// docker.mounts and to an agent's own list alike and to nothing else.
func TestMountListsLayerAcrossLayers(t *testing.T) {
	const (
		globalTwo  = "[{source: /global-one, target: /one, mode: rw}, {source: /global-two, target: /two}]"
		projectOne = "[{source: /project-one, target: /project-one}]"
	)

	for _, place := range mountListPlaces {
		for _, tc := range []struct {
			name   string
			global string
			local  string
			want   []string
		}{
			{
				// The union, in layer order: the machine's entries first, the
				// project's after them.
				name:   "no tag appends to what the layers below accumulated",
				global: globalTwo,
				local:  projectOne,
				want:   []string{"/global-one rw", "/global-two ro", "/project-one ro"},
			},
			{
				// The whole point of appending: one entry of the machine's list,
				// replaced at its target, the other still there. The replacement is
				// the entry whole, so the writable mount of the machine's is not
				// left behind as a mode on the project's source.
				name:   "an entry at a target the layer below set replaces it",
				global: globalTwo,
				local:  "[{source: /project-one, target: /one}]",
				want:   []string{"/project-one ro", "/global-two ro"},
			},
			{
				// !override is TestMountListsOverrideReplacesWholeAcrossLayers;
				// here it is the same rule seen as a union that did not happen.
				name:   "!override discards the list the layers below accumulated",
				global: globalTwo,
				local:  "!override " + projectOne,
				want:   []string{"/project-one ro"},
			},
			{
				name:   "!reset leaves none",
				global: globalTwo,
				local:  "!reset []",
				want:   nil,
			},
			{
				// The target the merge compares is the one the entry becomes: the
				// machine wrote a bare name and the project wrote it absolute, and
				// they are still one mount, so the project's takes the slot rather
				// than adding a second entry that validateMounts would refuse.
				name:   "an entry at a target the layer below spelled otherwise replaces it",
				global: "[{source: /global-docs, target: docs}, {source: /global-two, target: /two}]",
				local:  "[{source: /project-docs, target: /docs}]",
				want:   []string{"/project-docs ro", "/global-two ro"},
			},
			{
				// Nothing below to extend: appending to nothing is the project's
				// list, and only that.
				name:   "a project naming mounts against a machine that named none",
				global: "",
				local:  projectOne,
				want:   []string{"/project-one ro"},
			},
			{
				// An empty list of its own is another way of saying nothing, not a
				// way of saying none: !reset [] is the one that empties the list.
				name:   "an untagged empty list leaves the list alone",
				global: globalTwo,
				local:  "[]",
				want:   []string{"/global-one rw", "/global-two ro"},
			},
			{
				// The other half of appending: a layer that says nothing about the
				// list leaves the one below standing, entry for entry. An agent
				// named again in full without a mounts key inherits its mounts, so
				// saying none is not a way of saying none.
				name:   "a layer that says nothing leaves the list alone",
				global: globalTwo,
				local:  "",
				want:   []string{"/global-one rw", "/global-two ro"},
			},
		} {
			t.Run(place.name+": "+tc.name, func(t *testing.T) {
				writeGlobal(t, place.layer(tc.global))
				writeLocal(t, place.layer(tc.local))

				cfg, err := loadConfig("")
				if err != nil {
					t.Fatalf("loadConfig: %v", err)
				}
				if got, want := mountEntries(place.read(cfg)), strings.Join(tc.want, " "); got != want {
					t.Errorf("merged list = %q, want %q", got, want)
				}
			})
		}
	}
}

// An anchor written on a mount list and a reference to it are one list. The decoder
// follows the alias to the sequence before it asks MountList to read one, so the hook
// never sees the alias itself - an anchored list and a reference to it are read the same
// way, tag and entries alike.
func TestMountListAliasIsFollowedToItsSequence(t *testing.T) {
	writeGlobal(t, "") // the machine says nothing, and needs to say less than a project
	writeLocal(t, `
docker:
  mounts: &shared
    - {source: /shared, target: /shared}
agents:
  coder:
    provider: p
    model: m
    mounts: *shared
`)

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	const want = "/shared ro"
	if got := mountEntries(cfg.Docker.Mounts); got != want {
		t.Errorf("docker.mounts = %q, want %q", got, want)
	}
	if got := mountEntries(cfg.Agents["coder"].Mounts); got != want {
		t.Errorf("coder's own mounts = %q, want %q", got, want)
	}
}

// A tag belongs to a sequence, so a tag with nothing after it is refused with the
// sequence it wants named, rather than read as a value of its own. An untagged nothing is
// the old thing it always was: a setting with no value, left alone, because the decoder
// answers that before it asks the type what to do with one.
func TestMountListTagWithoutItsSequenceIsRefused(t *testing.T) {
	for _, tag := range []string{"!reset", "!override"} {
		t.Run(tag, func(t *testing.T) {
			writeGlobal(t, "docker:\n  mounts: [{source: /global-one, target: /one}]\n")
			writeLocal(t, "docker:\n  mounts: "+tag+"\n")

			_, err := loadConfig("")
			if err == nil || !strings.Contains(err.Error(), "fronts the sequence it merges") {
				t.Errorf("err = %v, want a bare %s refused for the sequence it wants", err, tag)
			}
		})
	}

	t.Run("no tag and no value is left alone", func(t *testing.T) {
		writeGlobal(t, "docker:\n  mounts: [{source: /global-one, target: /one}]\n")
		writeLocal(t, "docker:\n  mounts:\n")

		cfg, err := loadConfig("")
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if got, want := mountEntries(cfg.Docker.Mounts), "/global-one ro"; got != want {
			t.Errorf("docker.mounts = %q, want %q: a null says nothing about the list", got, want)
		}
	})
}

// Folding the accumulated list into itself is what a layer that said nothing about its
// mounts does, so it has to leave the list alone rather than double it or drop it. !reset
// is not carried into the accumulated list, which is what keeps that true of a list that
// came out of a clear.
func TestMergeMountListsOfAListIntoItself(t *testing.T) {
	list := MountList{Entries: []Mount{
		{Source: "/a", Target: "/a"},
		{Source: "/b", Target: "/b", Mode: WorkModeReadWrite},
	}}
	for _, kind := range []struct {
		name string
		kind MergeKind
	}{{"untagged", MergeAppend}, {"!override", MergeOverride}} {
		list.Merge = kind.kind
		if got, want := mountEntries(mergeMountLists(list, list)), mountEntries(list); got != want {
			t.Errorf("%s list folded into itself = %q, want %q", kind.name, got, want)
		}
	}
	if cleared := mergeMountLists(list, MountList{Merge: MergeReset}); len(cleared.Entries) != 0 ||
		cleared.Merge != MergeAppend {
		t.Errorf("!reset left %+v, want an empty list carrying no tag", cleared)
	}
}

// Two entries at one target inside one layer's own list are not a duplicate for the merge
// to guess at: they reach the merged list as written, and validateMounts refuses them
// there. What the merge resolves is one layer taking a target another layer holds.
func TestMountListDuplicateTargetInOneLayerIsStillRefused(t *testing.T) {
	for _, place := range mountListPlaces {
		t.Run(place.name, func(t *testing.T) {
			writeGlobal(t, place.layer("[{source: /global-one, target: /one}]"))
			writeLocal(t, place.layer(
				"[{source: /project-one, target: /two}, {source: /project-two, target: /two}]"))

			_, err := loadConfig("")
			if err == nil || !strings.Contains(err.Error(), "two mounts at /two") {
				t.Errorf("err = %v, want the merged list refused for mounting /two twice", err)
			}
		})
	}
}

// The mount list is the one list in the config that layers. mailbox.taskExt is a list
// too, and nobody has needed to layer it: a project's list is still the whole list, and
// the machine's entries are gone with the layer below.
func TestTaskExtStillReplacesAcrossLayers(t *testing.T) {
	writeGlobal(t, "mailbox:\n  taskExt: [.md, .txt]\n")
	writeLocal(t, "mailbox:\n  taskExt: [.org]\n")

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if got, want := strings.Join(cfg.Mailbox.TaskExt, " "), ".org"; got != want {
		t.Errorf("mailbox.taskExt = %q, want %q: only mount lists append", got, want)
	}
}

// !reset clears a list and takes no entries of its own, because "clear them, then use
// these" is what !override already means; a tag that meant both would make the two
// tags one tag. A tag nobody invented is refused beside it, so a misspelling of
// !override does not quietly become an append.
func TestMountListMergeTagsAreRefused(t *testing.T) {
	for _, place := range mountListPlaces {
		for _, tc := range []struct {
			name  string
			local string
			want  string
		}{
			{
				name:  "!reset with entries",
				local: "!reset [{source: /project-one, target: /one}]",
				want:  "!reset",
			},
			{
				name:  "a tag that is neither",
				local: "!keep [{source: /project-one, target: /one}]",
				want:  `got "!keep"`,
			},
		} {
			t.Run(place.name+": "+tc.name, func(t *testing.T) {
				writeGlobal(t, place.layer("[{source: /global-one, target: /one}]"))
				writeLocal(t, place.layer(tc.local))

				_, err := loadConfig("")
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("err = %v, want it refusing %s", err, tc.name)
				}
			})
		}
	}
}

// Every declared source has to exist before a task is claimed, and a missing one
// is named. Nothing is created on a run's behalf to make the check pass.
func TestCheckMountSources(t *testing.T) {
	cfg := &OrcAiConfig{}
	cfg.Agents = map[string]AgentSpec{"coder": {Provider: "p", Model: "m"}}
	if err := cfg.checkMountSources(); err != nil {
		t.Fatalf("no mounts declared: %v", err)
	}

	present := t.TempDir()
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	cfg.Docker.Mounts = mountListOf(Mount{Source: present, Target: "/present"})
	coder := cfg.Agents["coder"]
	coder.Mounts = mountListOf(
		Mount{Source: present, Target: "/again"}, // same source, another target: checked once
		Mount{Source: missing, Target: "/missing"},
	)
	cfg.Agents["coder"] = coder
	err := cfg.checkMountSources()
	if err == nil || !strings.Contains(err.Error(), missing) {
		t.Errorf("err = %v, want it naming the missing source %s", err, missing)
	}
}
