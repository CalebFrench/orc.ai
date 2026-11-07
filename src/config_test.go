package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain keeps the machine's own config out of every test in the package. Without
// it, a real ~/.config/orc.ai/config.yaml would be read by every loadConfig call
// below and quietly change the values the assertions make.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "orc-ai-no-config")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("XDG_CONFIG_HOME", dir)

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

func writeLocal(t *testing.T, text string) string {
	t.Helper()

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
  max: 4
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
	if cfg.Agent.Max != 4 || cfg.Agent.Preamble != "from the machine" {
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

// A project raising a limit above the machine's is deliberate: the merged number is
// what that server runs, and the lock (later) compares it against one shared count.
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
agent:
  max: 6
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

	if cfg.Agent.Max != 6 {
		t.Errorf("agent.max = %d, want the project's 6", cfg.Agent.Max)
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
	if cfg.Server.Port != 8765 || cfg.Docker.Image != "orc-ai" || cfg.Agent.Max != 1 {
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
