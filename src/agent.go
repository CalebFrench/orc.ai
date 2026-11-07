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
// named in its header. The prompt goes in over stdin, the run's output goes to
// <agent.logDir>/<task id>/<agent>-<run>.log or nowhere when agent.logDir is unset,
// and progress and failures go to stderr. When the container finishes runAgent
// returns and the server keeps running.
//
// What the container gets of the project is settled first, because a run that cannot
// be given its tree must not start: a writable agent gets the task's worktree -
// <git.workDir>/<task id> on a branch named after it - at /work, and a read-only one
// gets docker.workDir. When that fails, git's reason goes to the log and the ticket
// goes back to the blocked directory, the same handback the mailbox uses for a task
// that names no agent, so a person can read why nothing ran.
//
// The run is the middle phase: the task arrived already frozen, stamped and
// published as <id>.md.wip, and it leaves frozen again while the attempt is written
// to it, so the only writing that happens in the open is an agent's single
// submission.
func runAgent(ctx context.Context, cfg *OrcAiConfig, agent AgentSpec, run string, submissions *submissions, taskPath string) {
	exts := cfg.Mailbox.TaskExt
	id := task.Stem(taskPath, exts)
	defer submissions.release(run)

	workSource, err := workSourceFor(cfg, agent, id)
	if err != nil {
		log.Printf("agent[%s]: %v", id, err)
		if _, err := moveTask(taskPath, cfg.Mailbox.Blocked, exts); err != nil {
			log.Printf("agent[%s]: %v", id, err)
		}
		return
	}

	prompt, err := renderPrompt(cfg, agent, taskPath)
	if err != nil {
		log.Printf("agent[%s]: %v", id, err)
		return
	}

	spec, err := containerSpec(cfg, agent, run, id, workSource, prompt)
	if err != nil {
		// A mount that cannot be made is a run that does not start, like a worktree
		// that cannot be cut: the reason goes to the log and the ticket goes back
		// where a person will find it.
		log.Printf("agent[%s]: %v", id, err)
		if _, err := moveTask(taskPath, cfg.Mailbox.Blocked, exts); err != nil {
			log.Printf("agent[%s]: %v", id, err)
		}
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

	log.Printf("agent[%s]: /work from %s", id, workSource)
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

// workSourceFor is where /work comes from for one run: the task's worktree when
// the agent may write, the configured directory when it may not. A read-only agent
// creates nothing on the way to that answer; a writable one can fail, and the
// error is the reason its run does not start.
func workSourceFor(cfg *OrcAiConfig, agent AgentSpec, id string) (string, error) {
	if !agent.Writable() {
		return cfg.Docker.WorkDir, nil
	}
	return worktreeFor(cfg, id)
}

// containerHome is HOME inside an agent container, and the parent of pi's agent
// directory as the container sees it: /tmp/.pi/agent, pi's own default under that
// HOME, which is where the configured mounts put it and where pi finds it because
// nothing sets PI_CODING_AGENT_DIR.
const containerHome = "/tmp"

// mountsFor is the container's whole view of the host filesystem: the automatic /work
// entry first, then docker.mounts, which every agent gets, then this agent's own,
// each entry replacing what it meets at its target whole - source and mode, not
// field by field, the rule config layering already uses. It is a pure function of
// the config and the /work source its caller settled; nothing here is decided,
// only merged, and a target named twice in one list was already refused at load,
// because Docker refuses two mounts at one target.
// mountsFor is everything the container gets, as one ordered list, or the reason it gets
// nothing: the automatic /work entry, then docker.mounts, then the agent's, each replacing
// what it meets at its target whole. A relative source means inside the tree this run was
// given, so it is resolved here against workSource - there is no tree until a task is
// claimed - and a relative source that is not there stops the run before it starts.
func mountsFor(cfg *OrcAiConfig, agent AgentSpec, workSource string) ([]mount.Mount, error) {
	byTarget := map[string]mount.Mount{}
	order := []string{}
	add := func(entries ...mount.Mount) {
		for _, m := range entries {
			if _, seen := byTarget[m.Target]; !seen {
				order = append(order, m.Target)
			}
			byTarget[m.Target] = m
		}
	}

	// The automatic entry is what workMode says /work is for this agent: the
	// caller's source, writable only when the agent is. A configured mount at
	// /work replaces it, source and mode alike - and without a mode of its own it
	// is read-only, so a config that mentions /work cannot make it writable by
	// omission.
	add(mount.Mount{Type: mount.TypeBind, Source: workSource, Target: "/work",
		ReadOnly: !agent.Writable()})

	common, err := toMounts(cfg.Docker.Mounts, workSource) // every agent
	if err != nil {
		return nil, err
	}
	add(common...)

	own, err := toMounts(agent.Mounts, workSource) // this one
	if err != nil {
		return nil, err
	}
	add(own...)

	mounts := make([]mount.Mount, 0, len(order))
	for _, target := range order {
		mounts = append(mounts, byTarget[target])
	}
	return mounts, nil
}

// toMounts is a declared entry made into what Docker takes: a bind, read-only
// unless its mode says rw.
func toMounts(entries []Mount, tree string) ([]mount.Mount, error) {
	mounts := make([]mount.Mount, 0, len(entries))
	for _, e := range entries {
		if e.Type == mountTypeTmpfs {
			mounts = append(mounts, mount.Mount{Type: mount.TypeTmpfs, Target: e.Target})
			continue
		}
		source := e.Source
		if !filepath.IsAbs(source) {
			// Relative means inside the tree this run was given, which is the only tree
			// a container can see. It is also the only source the load-time check could
			// not look at, so it is looked at now.
			source = filepath.Join(tree, source)
			if _, err := os.Stat(source); err != nil {
				return nil, fmt.Errorf("mount source %q is not in the task's tree: %v", e.Source, err)
			}
		}
		mounts = append(mounts, mount.Mount{
			Type: mount.TypeBind, Source: source, Target: e.Target,
			ReadOnly: e.Mode != WorkModeReadWrite,
		})
	}
	return mounts, nil
}

// containerSpec describes the agent container: the image, the resolved agent's
// provider and model, and the prompt waiting on stdin. The mounts are what
// mountsFor says of the config - the automatic /work entry and whatever the config
// declares - and nothing here knows a path of its own: what pi reads comes in
// through the configured mounts, and its agent directory is the config's business,
// not the spec's.
//
// It has no failure path of its own: the config was resolved and validated at load,
// and the /work source was settled by the caller.
//
// The source of /work is the caller's answer, not cfg.Docker.WorkDir: runAgent
// resolves the task's worktree for a writable agent and passes it in, and the
// configured directory for a read-only one. The mount is still the guard: an
// agent that decides to edit a project it was given read-only finds it cannot,
// which is the point, and its submission is where the change goes instead.
//
// The container runs as the host's uid and gid: a file an agent creates belongs
// to whoever owns the repository, and git does not call the tree dubious
// ownership on the way back.
//
// host-gateway is how Docker spells "the host" from inside a bridge network: the
// daemon fills in its own address rather than us guessing a bridge IP.
//
// The run id travels as the ORC_RUN environment variable: pi fills ${ORC_RUN} into
// the x-orc-run header of every request it makes to us, which ties a submission to
// a task without the model repeating itself. It goes in a header rather than the
// URL because pi interpolates env vars only in env and header values, never in the
// URL, so a per-run URL would mean a per-run config file.
func containerSpec(cfg *OrcAiConfig, agent AgentSpec, run, id, workSource, prompt string) (docker.ContainerSpec, error) {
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

	mounts, err := mountsFor(cfg, agent, workSource)
	if err != nil {
		return docker.ContainerSpec{}, err
	}

	return docker.ContainerSpec{
		Image:   cfg.Docker.Image,
		Labels:  labels,
		Cmd:     []string{"--provider", agent.Provider, "--model", agent.Model, "--mode", "json", "-p"},
		User:    fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		WorkDir: "/work",
		Stdin:   strings.NewReader(prompt),
		// HOME has to be said out loud because the user is numeric: the image has no
		// passwd entry for it, so Docker's answer is "/", and /.cache is not writable.
		// `go build` then dies before it compiles anything - "failed to initialize build
		// cache at /.cache/go-build" - which is every agent that builds, not only the
		// writable ones. /tmp is 1777 in the image, and the build cache, ~/.gitconfig and
		// any npm cache land there and die with the run.
		Env:        []string{"HOME=" + containerHome, "ORC_RUN=" + run},
		ExtraHosts: []string{"host.docker.internal:host-gateway"},
		Mounts:     mounts,
	}, nil
}
