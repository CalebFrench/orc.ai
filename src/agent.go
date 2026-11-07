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
// be given its tree must not start: every agent gets the task's worktree at /work -
// <git.worktreeDir>/<task id> on a branch named after it - and workMode decides only
// whether that mount is writable. When it cannot be made, git's reason goes to the log
// and the ticket goes back to the blocked directory, the same handback the mailbox uses
// for a task that names no agent, so a person can read why nothing ran.
//
// The run is the middle phase: the task arrived already frozen, stamped and
// published as <id>.md.wip, and it leaves frozen again while the attempt is written
// to it, so the only writing that happens in the open is an agent's single
// submission.
func runAgent(ctx context.Context, cfg *OrcAiConfig, agent AgentSpec, run string, submissions *submissions, taskPath string) {
	exts := cfg.Mailbox.TaskExt
	id := task.Stem(taskPath, exts)
	defer submissions.release(run)

	repo, workSource, err := workSourceFor(cfg, agent, id)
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

	spec, err := containerSpec(cfg, agent, run, id, repo, workSource, prompt)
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

// workSourceFor is where /work comes from for one run, and the repository it sits in: the
// task's worktree, for every agent alike, so a review reads the same tree the coder wrote
// in. The repository is answered for every run, read-only ones included, because every run
// mounts its git directory and gets the GIT_DIR and GIT_WORK_TREE that point into it.
// workMode is not consulted here - it decides the mount's mode, not its source.
//
// The error is the reason a run does not start: a repository has to be there to cut the
// tree from, and git's own answer says so.
func workSourceFor(cfg *OrcAiConfig, agent AgentSpec, id string) (repo, workSource string, err error) {
	if repo, err = repoRoot(cfg.Docker.WorkDir); err != nil {
		return "", "", err
	}
	if workSource, err = worktreeFor(cfg, id); err != nil {
		return "", "", err
	}
	return repo, workSource, nil
}

// containerHome is HOME inside an agent container, and the parent of pi's agent directory:
// one path, so the env entry and the mount targets cannot disagree about it.
const containerHome = "/tmp"

// containerRepoGit is where the repository's git directory is mounted, on every run:
// the branch, the index and the refs a run reads and, with gitDir set, commits
// against, and the directory GIT_DIR points at. The source of the mount is
// <repository>/.git, which the caller answers as workSourceFor does.
const containerRepoGit = "/repo.git"

// containerAgentDir is where pi keeps its own state in a container: its agent directory,
// which is ~/.pi/agent under containerHome. Nothing sets PI_CODING_AGENT_DIR, so this is
// pi's own default; the three files it reads are mounted here, and the directory itself is
// on the container's filesystem.
const containerAgentDir = containerHome + "/.pi/agent"

// containerSpec describes the agent container: the pi image, the resolved agent's
// provider and model, and the prompt waiting on stdin. Everything it mounts is
// read-only except /work when this agent's workMode says rw and /repo.git when
// its gitDir says otherwise - a permission on each mount, and a guard on both.
//
// The three files pi reads are mounted into its agent directory, which is ~/.pi/agent
// under the container's HOME and therefore /tmp/.pi/agent here: the image writes there,
// the run ends with it, and nothing is shared with the machine or with another run.
//
//   - ~/.pi/agent/auth.json as /tmp/.pi/agent/auth.json   credentials for the provider
//   - docker.modelsConfig as /tmp/.pi/agent/models.json   the router and its models
//   - docker.mcpConfig as /tmp/.pi/agent/mcp.json         our endpoint, with ${ORC_RUN}
//
// They are always read-only, because they are the machine's or ours. Docker makes the
// target directory inside the container, which is why nothing has to exist on the host
// beyond the three files themselves.
//
// The source of /work is the caller's answer, not cfg.Docker.WorkDir: runAgent resolves
// the task's worktree and passes it in, for every agent alike. The mount is still the
// guard: an agent given a read-only worktree that decides to edit it finds it cannot,
// which is the point, and its submission is where the change goes instead.
//
// The repository's git directory is mounted the same way, at /repo.git on every
// run, so the repository path is the caller's, not written down twice: read-only
// by default, read-write when this agent's gitDir says otherwise. Alongside it,
// every run gets GIT_WORK_TREE=/work and GIT_DIR - /repo.git/worktrees/<task id>
// for a run with a worktree, /repo.git for one without - which is what makes git
// work in a tree whose own .git points at a host path that is not in the
// container. The worktree's own metadata is what makes the branch, the index and
// the refs the task's, not the main checkout's, so a change made in one task's
// container is not a change in another task's worktree; GIT_WORK_TREE is what
// makes the paths git reports the ones the agent sees at /work.
//
// When git.authorName and git.authorEmail are set, the run commits as them: the
// four GIT_AUTHOR_* and GIT_COMMITTER_* variables, because the container's HOME
// has no .gitconfig to ask. With neither set, git is left to its own devices.
//
// The host's git is not part of any of this: it still makes the worktrees with
// -C, and the git the container runs is the container's business from the mount
// and the two variables on.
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
func containerSpec(cfg *OrcAiConfig, agent AgentSpec, run, id, repo, workSource, prompt string) (docker.ContainerSpec, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return docker.ContainerSpec{}, err
	}
	mounts := []mount.Mount{
		{Type: mount.TypeBind, Source: filepath.Join(home, ".pi", "agent", "auth.json"),
			Target: filepath.Join(containerAgentDir, "auth.json"), ReadOnly: true},
		{
			// The same tree for every agent; workMode decides only whether this mount is
			// writable. An agent given it read-only that decides to edit finds it cannot.
			Type: mount.TypeBind, Source: workSource, Target: "/work",
			ReadOnly: !agent.Writable(),
		},
		{
			// The repository's git directory, on every run. Read-only by default: git
			// can read the branch and the refs and refuse to write them. Read-write
			// when this agent's gitDir says otherwise, which is what a commit needs
			// rather than a preference - the index and the branch live here - and it
			// is this agent's decision only. The same mount carries hooks/ and every
			// other worktree's metadata, which a read-write agent gets in full.
			Type: mount.TypeBind, Source: filepath.Join(repo, ".git"),
			Target: containerRepoGit, ReadOnly: !agent.GitDir,
		},
	}
	if cfg.Docker.ModelsConfig != "" {
		// pi has no llama.cpp provider until the catalog declares one, and the URL in
		// it has to be one a container resolves, so the host's own pi config cannot
		// stand in. Written at startup from the router; see writeModelsConfig.
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: cfg.Docker.ModelsConfig,
			Target: filepath.Join(containerAgentDir, "models.json"), ReadOnly: true})
	}
	if cfg.Docker.MCPConfig != "" {
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: cfg.Docker.MCPConfig,
			Target: filepath.Join(containerAgentDir, "mcp.json"), ReadOnly: true})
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

	// HOME has to be said out loud because the user is numeric: the image has no
	// passwd entry for it, so Docker's answer is "/", and /.cache is not writable.
	// `go build` then dies before it compiles anything - "failed to initialize build
	// cache at /.cache/go-build" - which is every agent that builds, not only the
	// writable ones. /tmp is 1777 in the image, and the build cache, ~/.gitconfig and
	// any npm cache land there and die with the run.
	env := []string{"HOME=" + containerHome, "ORC_RUN=" + run,
		// The pair the worktree's own .git file would have pointed at, with the
		// container's paths rather than the host's: git works in a tree whose .git
		// is a file pointing at a directory that is not in the container only when
		// the directory is mounted and the variables point at it.
		"GIT_WORK_TREE=/work"}
	// A run with a worktree - which is every run - gets that worktree's own metadata, so
	// the branch, the index and the refs are the task's and not the main checkout's.
	env = append(env, "GIT_DIR="+containerRepoGit+"/worktrees/"+id)
	// The identity a commit is made under, when the config gives one: the same
	// name and email for author and committer, and only the four variables, so
	// nothing in the container has to hold an identity.
	if cfg.Git.AuthorName != "" {
		env = append(env, "GIT_AUTHOR_NAME="+cfg.Git.AuthorName, "GIT_COMMITTER_NAME="+cfg.Git.AuthorName)
	}
	if cfg.Git.AuthorEmail != "" {
		env = append(env, "GIT_AUTHOR_EMAIL="+cfg.Git.AuthorEmail, "GIT_COMMITTER_EMAIL="+cfg.Git.AuthorEmail)
	}

	return docker.ContainerSpec{
		Image:  cfg.Docker.Image,
		Labels: labels,
		// A run is ephemeral and unattended: nothing to resume, and no one to answer pi's
		// project-local trust question. Without both, pi tries to write a session directory
		// and a trust lock in its agent directory, and exits with EACCES when that directory
		// is read-only.
		Cmd:        []string{"--provider", agent.Provider, "--model", agent.Model, "--mode", "json", "-p", "--no-session", "--approve"},
		User:       fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		WorkDir:    "/work",
		Stdin:      strings.NewReader(prompt),
		Env:        env,
		ExtraHosts: []string{"host.docker.internal:host-gateway"},
		Mounts:     mounts,
	}, nil
}
