package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/CalebFrench/task"
	"go.yaml.in/yaml/v4"
)

// AgentSpec is one named agent: the model it runs and the instructions it is
// given. Agents live in a map keyed by name, and a task's `agent:` header is what
// selects one.
type AgentSpec struct {
	// Name is the key this agent is filed under, filled in by resolveAgent. It is
	// not written in the config file, where the key already says it.
	Name     string `yaml:"-"`
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	Prompt   string `yaml:"prompt"`
	Max      int    `yaml:"max"` // concurrent runs of this agent

	// WorkMode is what this agent may do to the worktree mounted for it at /work: "ro",
	// the default, or "rw". Unset means read-only, so an agent has to be told it may change
	// the project rather than get that permission by omission - the mount is the guard, and
	// no amount of prompting writes through a read-only one. Every agent gets the task's
	// worktree; this decides the mode, not the source. See workSourceFor.
	WorkMode string `yaml:"workMode"`

	// GitDir is whether this agent's mount of the repository's git directory at
	// /repo.git is read-write. Every run gets the mount, read-only by default: git
	// can read the branch, the index and the refs, and it refuses to change them.
	// A commit needs the index and the branch written, and the worktree's own of
	// those live under /repo.git/worktrees/<task id>, so committing in a container
	// needs this set. It is this agent's decision only - write access to the
	// repository's git directory is not something the others inherit - and the
	// same mount carries hooks/ and every other worktree's metadata, which is what
	// a read-write agent gets in full rather than a corner of.
	GitDir bool `yaml:"gitDir"`
}

// The two work modes an agent can be given. Committing is a decision on its own,
// agents.<name>.gitDir: the git directory is mounted read-only on every run, and
// the flag is what makes that one agent's copy read-write, which is what a
// commit to the worktree's own branch needs.
const (
	WorkModeReadOnly  = "ro"
	WorkModeReadWrite = "rw"
)

// Writable reports whether this agent's container gets /work read-write.
func (a AgentSpec) Writable() bool { return a.WorkMode == WorkModeReadWrite }

// AgentSettings is the agent block: settings shared by every run.
type AgentSettings struct {
	// Preamble is shared text set after each agent's own prompt, and
	// SubmitInstructions explains the tool it finishes with, while PromptTemplate
	// places them around the task. All three have a hardcoded default that config
	// replaces.
	Preamble           string `yaml:"preamble"`
	PromptTemplate     string `yaml:"promptTemplate"`
	SubmitInstructions string `yaml:"submitInstructions"`

	LogDir       string `yaml:"logDir"` // one subdirectory per task; unset saves nothing
	ShowThinking bool   `yaml:"showThinking"`
	// Max is the intended global limit on concurrent runs across all agents. It is
	// still parsed and defaulted, but nothing enforces it yet: a limit counted by
	// container label has to span servers, and that is the work that will build it
	// (global-agent-limit). Until then it has no effect, and the only thing in force
	// is each agent's own agents.<name>.max.
	Max int `yaml:"max"`

	// Instance is the agent running the task a prompt is being built for. It
	// exists only during rendering and is not a config setting.
	Instance *AgentSpec `yaml:"-"`
}

type OrcAiConfig struct {
	// loadedFrom are the files that were read, lowest layer first. Unexported, so a
	// prompt template cannot reach it; it is only here so the server can say at
	// startup which config it is running on.
	loadedFrom []string

	// Git is where runs get a tree of their own: every agent runs in a worktree of the
	// repository docker.workDir sits in, at <git.worktreeDir>/<task id> on a branch named
	// <task id>, mounted read-only or read-write according to workMode. That is what makes
	// a run separable - a run that goes wrong changes a branch nobody is standing in - and
	// resumable - a second run of a ticket finds the directory and the branch the first one
	// left - and what lets a review read the tree the coder wrote in.
	Git struct {
		// WorktreeDir is the directory the per-task worktrees are created under, one
		// subdirectory per task. Unset means a sibling of the repository root named
		// <repo folder name>-wt, worked out from git when a worktree is first needed -
		// not from docker.workDir, which may point inside the repository.
		WorktreeDir string `yaml:"worktreeDir"`

		// AuthorName and AuthorEmail are the identity a run commits under, exported
		// to every container as the four GIT_AUTHOR_* and GIT_COMMITTER_* variables.
		// Both are optional: the container's HOME is /tmp, which has no .gitconfig,
		// so without them git is left to its own devices - which for a commit means
		// it fails to find an identity and says so.
		AuthorName  string `yaml:"authorName"`
		AuthorEmail string `yaml:"authorEmail"`
	} `yaml:"git"`

	Server struct {
		// Port is where the MCP server listens, and the port agent containers
		// connect back to through host.docker.internal. Defaults to 8765, which is
		// open to them.
		Port int16 `yaml:"port"`
	} `yaml:"server"`

	Docker struct {
		Image string `yaml:"image"`
		// WorkDir is the host directory a read-only agent mounts at /work, and the
		// directory that sits in the repository a writable agent's worktree is cut
		// from. Defaults to the working directory of the server.
		WorkDir string `yaml:"workDir"`

		// MCPConfig is where the server writes the pi MCP config at startup, and
		// what it mounts read-only into every agent container so pi can call us
		// back. Unset leaves the agents with no way to submit results.
		MCPConfig string `yaml:"mcpConfig"`

		// ModelBaseURL is the OpenAI-compatible endpoint the containers are told
		// to talk to, without the /v1, e.g. http://192.168.1.77:8192. At startup the
		// server asks it what it is serving and writes the catalog pi reads as
		// models.json.
		//
		// It has to be an address a container resolves, and it has to be written
		// down: llama.cpp is not one of the providers pi knows out of the box, so
		// without a catalog --provider llama.cpp is simply unknown. Unset writes
		// nothing, and agents use whatever pi's image and auth.json already give them.
		ModelBaseURL string `yaml:"modelBaseURL"`

		// ModelsConfig is where that catalog is written, and what every container
		// mounts read-only as models.json in its PI_CODING_AGENT_DIR.
		ModelsConfig string `yaml:"modelsConfig"`
	} `yaml:"docker"`

	Agent AgentSettings `yaml:"agent"`

	// Agents are keyed by name, which is what a task's agent header names.
	Agents map[string]AgentSpec `yaml:"agents"`

	// Mailbox holds the three task directories. They are independent paths, not
	// relative to one another: blocked is drafts and parked work, active is the
	// watched directory holding every queued and in-flight task, complete is
	// finished work.
	Mailbox struct {
		Blocked  string        `yaml:"blocked"`
		Active   string        `yaml:"active"`
		Complete string        `yaml:"complete"`
		Debounce time.Duration `yaml:"debounce"`

		// TaskExt is the list of extensions a task file may carry, as in
		// mailbox.taskExt: a file is a task only if its name, once the state
		// suffixes are removed, ends in one of these. Unset defaults to [.md]; an
		// explicitly empty list is refused, because a mailbox that accepts nothing
		// is never what anyone means, and it would fail silently. resolvePaths
		// normalizes each entry to a lowercase dotted form.
		TaskExt []string `yaml:"taskExt"`
	} `yaml:"mailbox"`
}

// loadConfig reads the configuration in three layers, each winning over the last
// key by key: the defaults below, this machine's file, then the project's.
//
// A yaml decoder only sets the keys a file mentions, so a project can override one
// setting and inherit everything else from the machine. Blocks, maps and lists merge
// and replace as decodeConfig describes.
//
// Relative paths are resolved against the working directory, not the file they came
// from, so the machine's file should hold absolute paths or nothing at all.
func loadConfig(path string) (*OrcAiConfig, error) {
	cfg := &OrcAiConfig{}
	// 8765 because agent containers reach the MCP endpoint through
	// host.docker.internal, and this is the port open to them.
	cfg.Server.Port = 8765
	cfg.Docker.Image = "orc-ai"
	cfg.Docker.WorkDir = "."
	cfg.Docker.MCPConfig = "./orc.mcp.json"
	cfg.Docker.ModelsConfig = "./orc.models.json"
	cfg.Agent.ShowThinking = true
	cfg.Agent.Max = 1
	cfg.Agent.Preamble = defaultPreamble
	cfg.Agent.PromptTemplate = defaultPromptTemplate
	cfg.Agent.SubmitInstructions = defaultSubmitInstructions
	cfg.Mailbox.Blocked = "./tickets/blocked"
	cfg.Mailbox.Active = "./tickets/active"
	cfg.Mailbox.Complete = "./tickets/complete"
	cfg.Mailbox.Debounce = 500 * time.Millisecond

	path = strings.TrimSpace(path)
	defaulted := path == ""
	if defaulted {
		path = "./config.yaml"
	}

	global, err := globalConfigPath()
	if err != nil {
		return nil, err
	}

	// A missing global file is normal, and so is a missing ./config.yaml that nobody
	// asked for. Anything else has to exist, and anything that exists has to read and
	// parse: running on half a config is worse than not starting.
	for _, layer := range []struct {
		file     string
		optional bool
	}{
		{global, true},
		{path, defaulted},
	} {
		if err := decodeConfig(layer.file, cfg); err != nil {
			if layer.optional && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		cfg.loadedFrom = append(cfg.loadedFrom, layer.file)
	}

	if err := cfg.resolvePaths(); err != nil {
		return nil, err
	}
	if err := cfg.validateAgents(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// globalConfigPath is this machine's own config: $XDG_CONFIG_HOME/orc.ai, which is
// ~/.config/orc.ai unless told otherwise. A project file overrides it, which is how
// one project runs a different set of agents, or more of them, than the machine
// default.
func globalConfigPath() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); dir != "" {
		return filepath.Join(dir, "orc.ai", "config.yaml"), nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "orc.ai", "config.yaml"), nil
}

// decodeConfig reads one layer over what cfg already holds. Unknown keys are an
// error rather than a shrug, because a typo that is quietly ignored is how an agent
// ends up running the machine's model instead of the project's.
//
// Blocks in the config struct merge field by field, which is what makes the layers
// work at all. Maps and lists replace wholesale instead, so overriding one field of
// an agent named in the machine's file means repeating the rest of it: an entry
// written as agents.planner.model on its own drops that agent's provider, and
// validateAgents then refuses the result rather than running something unspecified.
//
// Nothing removes a key. A lower layer's value has to be shadowed, and there is no
// syntax for "the machine defined an agent I don't want".
func decodeConfig(path string, cfg *OrcAiConfig) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		// An empty file, or one holding only comments, is a layer that sets nothing
		// rather than a broken one.
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// resolvePaths turns the configured directories into absolute paths, relative to
// the working directory, so the server and the task commands agree no matter
// where they were invoked from.
func (c *OrcAiConfig) resolvePaths() error {
	for _, dir := range []*string{
		&c.Mailbox.Blocked, &c.Mailbox.Active, &c.Mailbox.Complete,
		&c.Agent.LogDir, &c.Docker.WorkDir, &c.Docker.MCPConfig, &c.Docker.ModelsConfig,
		&c.Git.WorktreeDir,
	} {
		if strings.TrimSpace(*dir) == "" {
			continue // agent.logDir may legitimately be unset
		}
		abs, err := filepath.Abs(*dir)
		if err != nil {
			return err
		}
		*dir = abs
	}

	// git.worktreeDir is deliberately left empty when it is unset: its default is a sibling
	// of the repository, which git has to be asked for, so it is worked out in worktreeRoot
	// when a worktree is first needed rather than here.

	switch {
	case c.Mailbox.Blocked == "":
		return errors.New("config: mailbox.blocked must be set")
	case c.Mailbox.Active == "":
		return errors.New("config: mailbox.active must be set")
	case c.Mailbox.Blocked == c.Mailbox.Active:
		return errors.New("config: mailbox.blocked and mailbox.active must be different directories")
	}

	// Unset means the default; an explicitly empty list is a mailbox that accepts
	// no tasks at all, which is never what anyone means, and it would fail
	// silently - a warning a person would never read - so it is refused.
	switch {
	case c.Mailbox.TaskExt == nil:
		c.Mailbox.TaskExt = []string{task.MarkdownSuffix}
	case len(c.Mailbox.TaskExt) == 0:
		return errors.New("config: mailbox.taskExt must not be empty: no extension means no task is ever claimed")
	}
	for i, ext := range c.Mailbox.TaskExt {
		ext = strings.ToLower(strings.TrimSpace(ext))
		if ext == "" {
			return errors.New("config: mailbox.taskExt contains an empty entry")
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		c.Mailbox.TaskExt[i] = ext
	}
	return nil
}

// agentNamePattern bounds agent names to something safe to use in a file name.
// A task naming an agent that isn't configured is not an error here; it is
// returned to the blocked directory at claim time.
var agentNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// validateAgents rejects an agent that could not be run: a name that would land
// outside its log directory, or a missing model to point at.
func (c *OrcAiConfig) validateAgents() error {
	for name, spec := range c.Agents {
		if !agentNamePattern.MatchString(name) {
			return fmt.Errorf("config: agent name %q may use only letters, digits, dot, dash and underscore", name)
		}
		if strings.TrimSpace(spec.Provider) == "" {
			return fmt.Errorf("config: agents.%s.provider must be set", name)
		}
		if strings.TrimSpace(spec.Model) == "" {
			return fmt.Errorf("config: agents.%s.model must be set", name)
		}
		switch spec.WorkMode {
		case "":
			spec.WorkMode = WorkModeReadOnly
		case WorkModeReadOnly, WorkModeReadWrite:
		default:
			return fmt.Errorf("config: agents.%s.workMode is %q, want %q or %q",
				name, spec.WorkMode, WorkModeReadOnly, WorkModeReadWrite)
		}

		if spec.Max < 1 {
			spec.Max = 1
		}

		// Either of the two above may have just filled in a default, and every reader
		// of the map should see one answer rather than a re-derivation of it.
		c.Agents[name] = spec
	}
	return nil
}

// resolveAgent finds the agent a task named, reporting whether it is configured.
// The returned spec carries its Name, which the map key holds and the value does
// not.
func (c *OrcAiConfig) resolveAgent(name string) (AgentSpec, bool) {
	spec, ok := c.Agents[name]
	if !ok {
		return AgentSpec{}, false
	}
	spec.Name = name
	return spec, true
}
