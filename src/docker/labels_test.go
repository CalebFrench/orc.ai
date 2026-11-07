package docker

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// The labels are how anything other than the process that started a container
// recognises it: a second server counting how many of an agent's runs are going, or
// a cleanup command looking for work whose container outlived its server. So they
// have to survive to the daemon, and a list filtered by label has to find them.
//
// Needs a docker daemon, like the other tests in this file:
//
//	DOCKER_TEST=1 go test -run Labels ./docker
func TestRunContainerLabels(t *testing.T) {
	if os.Getenv("DOCKER_TEST") == "" {
		t.Skip("set DOCKER_TEST=1 to run against a docker daemon")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	want := map[string]string{
		"managed-by":   "orc-ai",
		"ai.orc.run":   "0123456789ab",
		"ai.orc.task":  "note-11223344",
		"ai.orc.agent": "planner",
	}

	done := make(chan struct{})
	go func() {
		defer close(done)

		var out, errOut bytes.Buffer
		code, err := RunContainer(ctx, ContainerSpec{
			Image:  "alpine:latest",
			Cmd:    []string{"sleep", "3"},
			Labels: want,
		}, &out, &errOut)
		if err != nil {
			t.Errorf("RunContainer: %v (%s)", err, errOut.String())
		}
		if code != 0 {
			t.Errorf("exit code = %d, want 0", code)
		}
	}()

	// The container only exists for a few seconds, so ask until it answers rather
	// than sleeping a guess. The query is by run id rather than by owner alone: a
	// daemon may well hold containers from earlier runs that were never cleaned up,
	// and finding one of those proves nothing about this one.
	deadline := time.Now().Add(20 * time.Second)
	for {
		got, err := runContainers(ctx, want["ai.orc.run"])
		if err != nil {
			t.Fatalf("ContainerList: %v", err)
		}

		if len(got) == 1 {
			for key, value := range want {
				if got[0].Labels[key] != value {
					t.Errorf("label %s = %q, want %q", key, got[0].Labels[key], value)
				}
			}
			t.Logf("seen as %s in state %s", got[0].ID[:12], got[0].State)
			break
		}
		if len(got) > 1 {
			t.Fatalf("the filter matched %d containers, want 1", len(got))
		}
		if time.Now().After(deadline) {
			t.Fatal("the labeled container never appeared in a filtered list")
		}

		time.Sleep(200 * time.Millisecond)
	}

	<-done
}

// runContainers is the query a process with no state of its own makes: the
// containers of one run, finished ones included, found by label alone.
func runContainers(ctx context.Context, run string) ([]container.Summary, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, err
	}
	defer cli.Close()

	resp, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", "ai.orc.run="+run),
	})
	if err != nil {
		return nil, err
	}
	return resp.Items, nil
}
