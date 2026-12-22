package docker

import (
	"context"
	"fmt"
	"io"
	"log"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

// The labels a run's container carries, and how any other process finds it by
// them: RunContainer stamps them on, and RunState and TaskRuns read them back,
// so the two spellings live here rather than in two files that could drift.
const (
	LabelManagedBy = "managed-by"
	LabelRun       = "ai.orc.run"
	LabelTask      = "ai.orc.task"
	LabelAgent     = "ai.orc.agent"
)

// ManagedBy is the value LabelManagedBy carries, and so the whole filter a count
// of our containers is made with: managed-by=orc-ai. It is spelled once because
// the server that stamps it and the server that counts by it must not drift - a
// count that misses a label is a limit that misses a container.
const ManagedBy = "orc-ai"

// cleanupWait is how long a finished run waits for the daemon to take its container
// back, past the run's own context. Generous enough for a daemon that is busy and
// stopped enough that a wedged one cannot hold a server open.
const cleanupWait = 3 * time.Second

// ContainerSpec describes a one-shot container run.
type ContainerSpec struct {
	Image string

	// User is the identity the container's process runs as, "user:group". Empty
	// runs as whatever the image says. orc.ai sets it to the host's uid and gid,
	// so a file an agent creates in its worktree belongs to whoever owns the
	// repository rather than to root, and git does not call the tree dubious
	// ownership when it is read back.
	User string

	Cmd     []string
	WorkDir string
	Env     []string
	Mounts  []mount.Mount

	// Entrypoint replaces the image's entrypoint. Cmd alone cannot say what the
	// container runs, because the image's own entrypoint is prepended to it: the
	// orc.ai image starts pi, so a container that means to run something else -
	// a project's own check, say - has to name the program it runs and leave Cmd
	// to be that program's arguments. Empty means the image's entrypoint stands.
	Entrypoint []string

	// ExtraHosts adds lines to the container's /etc/hosts, as "name:address".
	// The address "host-gateway" means the host's own gateway address.
	ExtraHosts []string

	// Stdin, when set, is copied to the container's standard input. When
	// StdinClosed is nil the stream is closed as soon as the copy is done,
	// so the program reads EOF; when it is not, the stream is held open
	// until that channel closes, or until the container is gone - the caller
	// decides when nothing more is coming, which for a long-lived client is
	// when the run is over rather than when the copy is.
	Stdin       io.Reader
	StdinClosed <-chan struct{}

	// Labels are Docker metadata: who owns this container and which run it is. Any
	// other process can list them, which is how a second server counts slots and a
	// cleanup command finds abandoned work without our state.
	Labels map[string]string

	// ContainerID is the container this spec was already used to make, when
	// somebody made one first: the capacity reservation creates the container under
	// the machine's lock, hands the id to the run, and RunContainer starts that
	// container instead of making a second one for the same run. Empty means there
	// is nothing to start yet, so RunContainer creates it, as it always has.
	//
	// The spec still describes the run when the id is set: stdin, and the channel
	// that closes it, are read at run time, and they are the caller's to change
	// between the create and the start - which is how a run gets its prompt only
	// once its container already holds a slot.
	ContainerID string
}

// CreateContainer makes the container and leaves it stopped, answering its id.
//
// That is the capacity reservation: a created container is counted by every other
// server on the machine exactly as a running one is, so making one - and only
// making one, under the lock - is taking a slot. Whoever created it starts it
// later with RunContainer and the id on the spec.
//
// Nothing removes what this makes. A caller that creates and then cannot run is
// left holding a container, which is deliberate: it is capacity a person can see
// with docker ps and clear, not a slot quietly held by nobody.
func CreateContainer(ctx context.Context, spec ContainerSpec) (string, error) {
	cli, err := client.New(client.FromEnv) // honors DOCKER_HOST etc.
	if err != nil {
		return "", err
	}
	defer cli.Close()
	return createContainer(ctx, cli, spec)
}

// RemoveContainer takes one container away, past the caller's cancellation: handing a
// slot back is not something a caller that gave up should fail to do. It is bounded,
// because a daemon that has stopped answering must not be able to hold a caller that
// is finished with it.
func RemoveContainer(ctx context.Context, id string) error {
	cli, err := client.New(client.FromEnv) // honors DOCKER_HOST etc.
	if err != nil {
		return err
	}
	defer cli.Close()

	gone, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupWait)
	defer cancel()
	_, err = cli.ContainerRemove(gone, id, client.ContainerRemoveOptions{Force: true})
	return err
}

// RunContainer runs one container to the end: it starts the container - making it
// first, unless spec.ContainerID says somebody already made it - sends spec.Stdin
// if given, holding its stream open while spec.StdinClosed is open as the comment
// on the field says, streams its stdout/stderr to the given writers as it runs,
// removes it afterward, and returns the exit code.
func RunContainer(ctx context.Context, spec ContainerSpec, stdout, stderr io.Writer) (int64, error) {
	cli, err := client.New(client.FromEnv) // honors DOCKER_HOST etc.
	if err != nil {
		if spec.ContainerID != "" {
			// A container somebody reserved under the machine lock is still sitting
			// there, holding a slot, and this call is the only thing that was going to
			// take it away. Removing it would fail on the same environment that just
			// failed here, so what is left to hand over is the address: the error is the
			// one place a person can still find the container named.
			return -1, fmt.Errorf("%w: container %s was never started, is still there and still holds its slot", err, spec.ContainerID)
		}
		return -1, err
	}
	defer cli.Close()

	id := spec.ContainerID
	if id == "" {
		if id, err = createContainer(ctx, cli, spec); err != nil {
			return -1, err
		}
	}
	return runStarted(ctx, cli, id, spec, stdout, stderr)
}

// createContainer is the create half: the spec made into a container that sits in
// state created until somebody starts it.
func createContainer(ctx context.Context, cli *client.Client, spec ContainerSpec) (string, error) {
	specConfig := &container.Config{
		User:       spec.User,
		Cmd:        spec.Cmd,
		Entrypoint: spec.Entrypoint,
		WorkingDir: spec.WorkDir,
		Env:        spec.Env,
		Labels:     spec.Labels,
	}
	if spec.Stdin != nil {
		// OpenStdin keeps the stream open for the copy below, StdinOnce has the
		// daemon close it the moment we are done writing.
		specConfig.OpenStdin = true
		specConfig.StdinOnce = true
		specConfig.AttachStdin = true
	}

	resp, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Image:  spec.Image,
		Config: specConfig,
		HostConfig: &container.HostConfig{
			Mounts:     spec.Mounts,
			ExtraHosts: spec.ExtraHosts,
		},
	})
	if err != nil {
		return "", err
	}
	return resp.ID, nil
}

// runStarted is the run half: start the container, feed it, stream it, wait for
// it, and take it away whatever happened on the way - so a run that failed to
// start leaves no container behind, and a server that dies between the create and
// the start leaves one a person can see and clear.
func runStarted(ctx context.Context, cli *client.Client, id string, spec ContainerSpec, stdout, stderr io.Writer) (int64, error) {
	// Remove even if ctx was cancelled - but not forever, and not silently. Since the
	// container may have been made by the capacity reservation rather than here, this
	// is the only place its run can hand the slot back, and a daemon that has stopped
	// answering would otherwise hold the run open long after its ticket went back to
	// the mailbox. A container that outlives this is labelled, so it is one a person
	// sees with docker ps and one orc.ai status finds by the same labels: a stopped one
	// left behind is its ticket sitting in the stuck bucket.
	defer func() {
		gone, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupWait)
		defer cancel()
		if _, err := cli.ContainerRemove(gone, id, client.ContainerRemoveOptions{Force: true}); err != nil {
			log.Printf("container %s could not be handed back after its run: %v", id, err)
		}
	}()

	if _, err := cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return -1, err
	}

	if spec.Stdin != nil {
		// The closer's escape hatch, open for the life of this call: when the
		// container is gone there is nothing left to close, and the closer
		// should not outlive the call.
		stdinDone := make(chan struct{})
		defer close(stdinDone)
		if err := writeStdin(ctx, cli, id, spec.Stdin, spec.StdinClosed, stdinDone); err != nil {
			return -1, err
		}
	}

	// Follow logs while it runs; this returns when the container exits.
	logs, err := cli.ContainerLogs(ctx, id, client.ContainerLogsOptions{
		ShowStdout: true, ShowStderr: true, Follow: true,
	})
	if err != nil {
		return -1, err
	}
	defer logs.Close()

	if _, err := stdcopy.StdCopy(stdout, stderr, logs); err != nil {
		return -1, err
	}

	wait := cli.ContainerWait(ctx, id, client.ContainerWaitOptions{})
	select {
	case err := <-wait.Error:
		return -1, err
	case res := <-wait.Result:
		return res.StatusCode, nil
	}
}

// ImageReady answers, before a caller commits to anything, the two questions a
// container run asks of the daemon: can it be reached at all, and does it hold
// the image the container is to be made from. It pulls nothing - an image is
// built or fetched by a person's decision, and a completion that quietly pulled
// one would be a completion running a toolchain nobody chose.
//
// The answer is a reason rather than a bool, because the caller refuses with it:
// a command that must not do the thing it was about to do has to say why in the
// words the person can act on - start the daemon, or build the image.
func ImageReady(ctx context.Context, image string) error {
	cli, err := client.New(client.FromEnv) // honors DOCKER_HOST etc.
	if err != nil {
		return fmt.Errorf("the docker daemon cannot be reached: %w", err)
	}
	defer cli.Close()

	if _, err := cli.Ping(ctx, client.PingOptions{}); err != nil {
		return fmt.Errorf("the docker daemon cannot be reached: %w", err)
	}
	if _, err := cli.ImageInspect(ctx, image); err != nil {
		return fmt.Errorf("the docker daemon has no image %s: %w", image, err)
	}
	return nil
}

// Counts is how many of our containers are up right now, in total and per agent.
// Both of the machine's limits are counted from it - agent.max from Total,
// agents.<name>.max from ByAgent - because the daemon is the one thing every
// orc.ai server on this machine shares.
type Counts struct {
	Total   int
	ByAgent map[string]int
}

// CountAgentContainers counts the containers of ours that are up: every container
// labelled managed-by=orc-ai that is in state created or running, totalled and
// grouped by ai.orc.agent.
//
// created counts for as much as running. A created container is a slot already
// taken - the reservation another server has to see before this one's run has
// started, and, if its server dies before the start, capacity a person has to
// remove - and a count that ignored it would hand the same slot twice.
//
// A container that has finished is not counted: RunContainer removes it when it
// exits, so one that outlived its run is a crash, and a stopped container is not
// capacity anyone is using.
func CountAgentContainers(ctx context.Context) (*Counts, error) {
	cli, err := client.New(client.FromEnv) // honors DOCKER_HOST etc.
	if err != nil {
		return nil, err
	}
	defer cli.Close()

	// All: true, because a created container is not in the running list; the state
	// is then read off each entry rather than asked for, so "up" is one answer here
	// and not two filters that could drift.
	resp, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", LabelManagedBy+"="+ManagedBy),
	})
	if err != nil {
		return nil, err
	}
	return countUp(resp.Items), nil
}

// countUp is the counting apart from the daemon: of these containers, the ones
// that are up, totalled and grouped by the agent label they carry.
func countUp(items []container.Summary) *Counts {
	counts := &Counts{ByAgent: map[string]int{}}
	for _, s := range items {
		if s.State != container.StateCreated && s.State != container.StateRunning {
			continue
		}
		counts.Total++
		if agent := s.Labels[LabelAgent]; agent != "" {
			counts.ByAgent[agent]++
		}
	}
	return counts
}

// StopGrace is how long a stop waits after SIGTERM before SIGKILL: a model
// mid-tool-call gets the chance to end cleanly, and a container that cannot
// is gone in bounded time. It is what a timeout's stop uses, and the default
// a caller cancelling a run gives the same call.
const StopGrace = 10 * time.Second

// StopRun stops the run's container by its ai.orc.run label, gently: SIGTERM
// first, then SIGKILL after grace, so a run caught mid-tool-call ends cleanly
// when it can and is killed when it cannot. It answers the exit code the
// container ends with - for a stopped run that is the stop's, not an answer
// - and an error when the run has no container: one that has already ended
// went with its removal, and there is nothing to stop.
func StopRun(ctx context.Context, run string, grace time.Duration) (int64, error) {
	items, err := listByLabel(ctx, LabelRun, run)
	if err != nil {
		return -1, err
	}
	if len(items) == 0 {
		return -1, fmt.Errorf("no container for run %s", run)
	}
	id := items[0].ID

	cli, err := client.New(client.FromEnv) // honors DOCKER_HOST etc.
	if err != nil {
		return -1, err
	}
	defer cli.Close()

	graceSec := int(grace.Round(time.Second) / time.Second)
	if graceSec < 1 {
		graceSec = 1 // the daemon takes whole seconds
	}
	if _, err := cli.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &graceSec}); err != nil {
		return -1, err
	}

	// The stop is done: the code the container ended with is what a history
	// entry for the run needs.
	wait := cli.ContainerWait(ctx, id, client.ContainerWaitOptions{})
	select {
	case err := <-wait.Error:
		return -1, err
	case res := <-wait.Result:
		return res.StatusCode, nil
	}
}

// RunInfo is the daemon's answer to "what is run id run doing right now": the
// container its label names, with Docker's state and its full label set, so a
// caller can read ai.orc.agent from the same answer it used to find the
// container.
type RunInfo struct {
	ID      string
	State   string // docker's state word: created, running, exited, ...
	Status  string // docker's human line, "Exited (1)" once it has stopped
	Created int64  // unix seconds
	Labels  map[string]string
}

// RunState looks up a run's container by its ai.orc.run label - the same query
// a second server counting slots or a cleanup command finding abandoned work
// makes - and answers whether the run is live right now, nothing more.
// RunContainer removes its container when it exits (Force: true), so a
// finished run has no container to find: (nil, nil) is not an error, it says
// "no container for that run", and a finished run's outcome - its exit code,
// agent and how long it ran - has to come from the task file's history, the
// only record that survives the removal.
func RunState(ctx context.Context, run string) (*RunInfo, error) {
	items, err := listByLabel(ctx, LabelRun, run)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}
	s := items[0]
	return &RunInfo{
		ID:      s.ID,
		State:   string(s.State),
		Status:  s.Status,
		Created: s.Created,
		Labels:  s.Labels,
	}, nil
}

// TaskRuns answers what is running for a task: every container carrying its
// ai.orc.task label, finished ones included. A task runs one run at a time -
// the .wip name is one at a time - so more than one match is a container that
// outlived the run that started it, and a caller that stops by task stops
// every one it finds.
func TaskRuns(ctx context.Context, task string) ([]RunInfo, error) {
	items, err := listByLabel(ctx, LabelTask, task)
	if err != nil {
		return nil, err
	}
	infos := make([]RunInfo, len(items))
	for i, s := range items {
		infos[i] = RunInfo{
			ID:      s.ID,
			State:   string(s.State),
			Status:  s.Status,
			Created: s.Created,
			Labels:  s.Labels,
		}
	}
	return infos, nil
}

// listByLabel is the label query the lookups above answer with: every
// container carrying label=value, finished ones included. Run ids are random
// twelve hex characters, so more than one match by run is a collision, not a
// normal shape, and callers take the first.
func listByLabel(ctx context.Context, label, value string) ([]container.Summary, error) {
	cli, err := client.New(client.FromEnv) // honors DOCKER_HOST etc.
	if err != nil {
		return nil, err
	}
	defer cli.Close()

	resp, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", label+"="+value),
	})
	if err != nil {
		return nil, err
	}
	return resp.Items, nil
}

// writeStdin feeds a started container's standard input and returns when the
// copy is done. When closed is nil the stream is closed on the return, which
// is how the program inside learns nothing more is coming; when it is not, the
// stream is left open and closed when closed closes - the caller saying the
// same thing - or when done closes, the container being gone and there being
// nothing to close. Only stdin is attached here; output still arrives through
// ContainerLogs.
func writeStdin(ctx context.Context, cli *client.Client, id string, in io.Reader, closed, done <-chan struct{}) error {
	attached, err := cli.ContainerAttach(ctx, id, client.ContainerAttachOptions{
		Stdin:  true,
		Stream: true,
	})
	if err != nil {
		return err
	}
	// The copy runs on its own goroutine, because the stream can carry more than the
	// first command: a run that stops without submitting is nudged with a second
	// record on the same open stdin, and blocking here until the stream ends would
	// mean the supervisor could not see the events that tell it to nudge at all.
	go func() {
		if _, err := io.Copy(attached.Conn, in); err != nil {
			attached.Close()
			return
		}
		if closed == nil {
			attached.CloseWrite()
			attached.Close()
			return
		}
		select {
		case <-closed:
		case <-done:
		}
		// Best effort: when done has closed the container is already gone and
		// the close is a no-op.
		attached.CloseWrite()
		attached.Close()
	}()
	return nil
}
