package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
	"github.com/moby/moby/api/types/mount"
)

// runAgent runs one container for the claimed task file taskPath, using the agent
// named in its header. The rendered prompt goes in over stdin; run output goes to
// <agent.logDir>/<task id>/<agent>-<attempt>.log, or nowhere when agent.logDir is
// unset. Progress and failures go to stderr. When the container finishes runAgent
// returns and the server keeps running.
//
// The run is the middle phase: the task arrived already frozen, stamped and
// published as <id>.md.wip, and it leaves frozen again while the attempt is written
// to it, so the only writing that happens in the open is an agent's single
// submission.
func runAgent(ctx context.Context, cfg *OrcAiConfig, agent AgentSpec, run string, submissions *submissions, taskPath string) {
	exts := cfg.Mailbox.TaskExt
	id := task.Stem(taskPath, exts)
	defer submissions.release(run)

	prompt, err := renderPrompt(cfg, agent, taskPath)
	if err != nil {
		log.Printf("agent[%s]: %v", id, err)
		return
	}

	spec, err := containerSpec(cfg, agent, run, id, prompt)
	if err != nil {
		log.Printf("agent[%s]: %v", id, err)
		return
	}

	logPath, err := runLogPath(cfg, id, agent.Name, run)
	if err != nil {
		log.Printf("agent[%s]: %v", id, err)
		return
	}

	out := io.Writer(io.Discard) // agent.logDir unset: run output is not saved
	if logPath != "" {
		f, err := os.Create(logPath)
		if err != nil {
			log.Printf("agent[%s]: %v", id, err)
			return
		}
		defer f.Close()
		out = f
	}

	dest := logPath
	if dest == "" {
		dest = "discarded, agent.logDir unset"
	}

	// The renderer consumes the container's stdout on its own goroutine, while
	// RunContainer writes into the other end of the pipe.
	pr, pw := io.Pipe()
	defer pr.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := render(pr, out, cfg.Agent.ShowThinking); err != nil {
			log.Printf("agent[%s]: render %s: %v", id, dest, err)
		}
	}()

	log.Printf("agent[%s]: running %s on a %d byte prompt (%s)", id, agent.Name, len(prompt), dest)
	start := time.Now()
	code, err := docker.RunContainer(ctx, spec, pw, os.Stderr)
	pw.Close() // EOF for the renderer, whatever happened to the container
	<-done

	if err != nil {
		log.Printf("agent[%s]: container failed: %v", id, err)
	} else {
		log.Printf("agent[%s]: container exited with code %d", id, code)
	}

	// The run is over, so the file goes back to blocked for a person to read and
	// route - frozen first, because the attempt is about to be written into it.
	// Handing off straight to another agent isn't implemented, so every finished
	// task waits there, whether it worked or not.
	frozen, err := freeze(taskPath, cfg.Mailbox.Blocked, "", exts)
	if err != nil {
		log.Printf("agent[%s]: %v", id, err)
		return
	}

	// The attempt belongs to the task now, however it ended. A run that never
	// started or was killed at shutdown still lands as a failed attempt, with the
	// code Docker gave us, so the file shows the work was tried.
	if err := recordHistory(frozen, task.HistoryEntry{
		Run:   run,
		Agent: agent.Name,
		Start: start,
		End:   time.Now(),
		Exit:  int(code),
	}); err != nil {
		// The run happened whether or not the record can be written, so publish the
		// file with whatever the agent left in it rather than strand it frozen.
		log.Printf("agent[%s]: history: %v", id, err)
	}

	to, err := unfreeze(frozen, plainName(frozen, exts))
	if err != nil {
		log.Printf("agent[%s]: %v", id, err)
		return
	}
	log.Printf("agent[%s]: back to %s", id, to)
}

// taskAgent resolves the agent a task file names in its header. ok is false when
// the file cannot be read or parsed, names no agent, or names one that isn't
// configured; the reason is logged either way.
func taskAgent(cfg *OrcAiConfig, taskPath string) (AgentSpec, bool) {
	id := task.Stem(taskPath, cfg.Mailbox.TaskExt)

	data, err := os.ReadFile(taskPath)
	if err != nil {
		log.Printf("agent[%s]: %v", id, err)
		return AgentSpec{}, false
	}

	header, _, err := task.Parse(data)
	if err != nil {
		log.Printf("agent[%s]: %v", id, err)
		return AgentSpec{}, false
	}

	agent, ok := cfg.resolveAgent(header.Agent)
	if !ok {
		log.Printf("agent[%s]: agent %q is not configured, returning it to %s",
			id, header.Agent, cfg.Mailbox.Blocked)
		return AgentSpec{}, false
	}
	return agent, true
}

// runLogPath is <agent.logDir>/<task id>/<agent>-<run id>.log, so a log names the
// attempt that wrote it and no two runs can land on the same file. The history
// entry for the run holds the same id, which is how a log found on disk leads back
// to the task. An empty agent.logDir means run output is not saved, reported as "".
func runLogPath(cfg *OrcAiConfig, id, agent, run string) (string, error) {
	dir := strings.TrimSpace(cfg.Agent.LogDir)
	if dir == "" {
		return "", nil
	}
	if !task.ValidRunID(run) {
		return "", fmt.Errorf("%q is not a run id", run)
	}

	dir = filepath.Join(dir, id) // one subdirectory per task
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return filepath.Join(dir, agent+"-"+run+task.LogSuffix), nil
}

// containerSpec describes the agent container: the pi image, the resolved agent's
// provider and model, and the prompt waiting on stdin. Everything it mounts is
// read-only, because the agent's one way to change the world is SubmitResults:
//
//   - ~/.pi/agent/auth.json              credentials for the provider, read-only
//   - docker.modelsConfig as models.json  the router and its models, read-only
//   - docker.mcpConfig as mcp.json        our endpoint, with ${ORC_RUN}, read-only
//
// The three pi files are always read-only, because they are the machine's or ours: a
// container that refreshed a token or rewrote a catalog would be editing something
// outside its run. /work is the one mount whose mode is the agent's to decide, by its
// workMode, and the only one an agent can ever write. pi's own state, sessions and
// settings included, is left unmounted, so it lives and dies inside the container.
//
// host-gateway is how Docker spells "the host" from inside a bridge network: the
// daemon fills in its own address rather than us guessing a bridge IP.
//
// The run id travels as the ORC_RUN environment variable: pi fills ${ORC_RUN} into
// the x-orc-run header of every request it makes to us, which ties a submission to
// a task without the model repeating itself. It goes in a header rather than the
// URL because pi interpolates env vars only in env and header values, never in the
// URL, so a per-run URL would mean a per-run config file.
func containerSpec(cfg *OrcAiConfig, agent AgentSpec, run, id, prompt string) (docker.ContainerSpec, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return docker.ContainerSpec{}, err
	}
	piDir := filepath.Join(home, ".pi", "agent")

	mounts := []mount.Mount{
		{Type: mount.TypeBind, Source: filepath.Join(piDir, "auth.json"),
			Target: "/root/.pi/agent/auth.json", ReadOnly: true},
		{
			// Read-only unless this agent's workMode says rw. The mount is the guard:
			// an agent that decides to edit a project it was given read-only finds it
			// cannot, which is the point, and its submission is where the change goes
			// instead.
			Type: mount.TypeBind, Source: cfg.Docker.WorkDir, Target: "/work",
			ReadOnly: !agent.Writable(),
		},
	}
	if cfg.Docker.ModelsConfig != "" {
		// pi has no llama.cpp provider until the catalog declares one, and the URL in
		// it has to be one a container resolves, so the host's own pi config cannot
		// stand in. Written at startup from the router; see writeModelsConfig.
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: cfg.Docker.ModelsConfig,
			Target: "/root/.pi/agent/models.json", ReadOnly: true})
	}
	if cfg.Docker.MCPConfig != "" {
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: cfg.Docker.MCPConfig,
			Target: "/root/.pi/agent/mcp.json", ReadOnly: true})
	}

	// Every container says who owns it and which run it is. That is what lets
	// another process - a second server counting slots, or task stuck looking for
	// abandoned work - tell our containers from anyone else's without parsing our
	// state.
	labels := map[string]string{
		"managed-by":   "orc-ai",
		"ai.orc.run":   run,
		"ai.orc.task":  id,
		"ai.orc.agent": agent.Name,
	}

	return docker.ContainerSpec{
		Image:      cfg.Docker.Image,
		Labels:     labels,
		Cmd:        []string{"--provider", agent.Provider, "--model", agent.Model, "--mode", "json", "-p"},
		WorkDir:    "/work",
		Stdin:      strings.NewReader(prompt),
		Env:        []string{"ORC_RUN=" + run},
		ExtraHosts: []string{"host.docker.internal:host-gateway"},
		Mounts:     mounts,
	}, nil
}
