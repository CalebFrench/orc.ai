package docker

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestRunContainerStdin needs a docker daemon and alpine, so it stays out of the
// normal run:
//
//	DOCKER_TEST=1 go test -run Stdin ./docker
func TestRunContainerStdin(t *testing.T) {
	if os.Getenv("DOCKER_TEST") == "" {
		t.Skip("set DOCKER_TEST=1 to run against a docker daemon")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var out, errOut bytes.Buffer
	code, err := RunContainer(ctx, ContainerSpec{
		Image: "alpine:latest",
		Cmd:   []string{"cat"},
		Stdin: bytes.NewReader([]byte("the prompt\n")),
	}, &out, &errOut)
	if err != nil {
		t.Fatalf("RunContainer: %v (%s)", err, errOut.String())
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	// cat echoing the text and exiting at all is the point: it only exits when the
	// write side is closed, so this proves the prompt arrived and got its EOF.
	if got := out.String(); got != "the prompt\n" {
		t.Errorf("stdout = %q, want the prompt back", got)
	}
}

// TestRunContainerExtraHosts needs a docker daemon, like the test above. This is
// how an agent calls back into the orchestrator, so the mapping has to land in the
// container rather than be requested and silently ignored.
func TestRunContainerExtraHosts(t *testing.T) {
	if os.Getenv("DOCKER_TEST") == "" {
		t.Skip("set DOCKER_TEST=1 to run against a docker daemon")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var out, errOut bytes.Buffer
	code, err := RunContainer(ctx, ContainerSpec{
		Image:      "alpine:latest",
		Cmd:        []string{"cat", "/etc/hosts"},
		ExtraHosts: []string{"host.docker.internal:host-gateway"},
	}, &out, &errOut)
	if err != nil {
		t.Fatalf("RunContainer: %v (%s)", err, errOut.String())
	}
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}

	hosts := out.String()
	if !strings.Contains(hosts, "host.docker.internal") {
		t.Errorf("/etc/hosts has no host.docker.internal:\n%s", hosts)
	} else {
		t.Logf("/etc/hosts:\n%s", hosts)
	}
}

// Without Stdin nothing is attached and the container still runs.
func TestRunContainerWithoutStdin(t *testing.T) {
	if os.Getenv("DOCKER_TEST") == "" {
		t.Skip("set DOCKER_TEST=1 to run against a docker daemon")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var out, errOut bytes.Buffer
	code, err := RunContainer(ctx, ContainerSpec{
		Image: "alpine:latest",
		Cmd:   []string{"echo", "no stdin"},
	}, &out, &errOut)
	if err != nil {
		t.Fatalf("RunContainer: %v (%s)", err, errOut.String())
	}
	if code != 0 || out.String() != "no stdin\n" {
		t.Errorf("code = %d, stdout = %q", code, out.String())
	}
}
