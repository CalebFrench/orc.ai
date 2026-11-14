package docker

import (
	"context"
	"fmt"
	"io"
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
}

// RunContainer creates and starts the container, sends spec.Stdin if given
// - holding its stream open while spec.StdinClosed is open, as the comment
// on the field says - streams its stdout/stderr to the given writers as it
// runs, removes it afterward, and returns the exit code.
func RunContainer(ctx context.Context, spec ContainerSpec, stdout, stderr io.Writer) (int64, error) {
	cli, err := client.New(client.FromEnv) // honors DOCKER_HOST etc.
	if err != nil {
		return -1, err
	}
	defer cli.Close()

	specConfig := &container.Config{
		User:       spec.User,
		Cmd:        spec.Cmd,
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
		return -1, err
	}
	// Remove even if ctx was cancelled.
	defer cli.ContainerRemove(context.WithoutCancel(ctx), resp.ID,
		client.ContainerRemoveOptions{Force: true})

	if _, err := cli.ContainerStart(ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		return -1, err
	}

	if spec.Stdin != nil {
		// The closer's escape hatch, open for the life of this call: when the
		// container is gone there is nothing left to close, and the closer
		// should not outlive the call.
		stdinDone := make(chan struct{})
		defer close(stdinDone)
		if err := writeStdin(ctx, cli, resp.ID, spec.Stdin, spec.StdinClosed, stdinDone); err != nil {
			return -1, err
		}
	}

	// Follow logs while it runs; this returns when the container exits.
	logs, err := cli.ContainerLogs(ctx, resp.ID, client.ContainerLogsOptions{
		ShowStdout: true, ShowStderr: true, Follow: true,
	})
	if err != nil {
		return -1, err
	}
	defer logs.Close()

	if _, err := stdcopy.StdCopy(stdout, stderr, logs); err != nil {
		return -1, err
	}

	wait := cli.ContainerWait(ctx, resp.ID, client.ContainerWaitOptions{})
	select {
	case err := <-wait.Error:
		return -1, err
	case res := <-wait.Result:
		return res.StatusCode, nil
	}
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
