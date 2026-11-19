package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
)

// fakeKilledProcess is runContainer for a process a test stops from outside,
// the stand-in for a container a cancel sends SIGTERM to: the script runs as
// the process, the test signals it through the channel, and the run ends with
// the code the process ends with. The transport dies with the process - the
// prompt and the nudges are fed while it lives, and when it is gone nothing
// reads the run's stdin any more, so a nudge that arrives after the kill
// blocks rather than being silently dropped: the close the run makes when its
// container ends is what fails it.
func fakeKilledProcess(t *testing.T, script string, env ...string) (
	func(ctx context.Context, spec docker.ContainerSpec, stdout, stderr io.Writer) (int64, error), <-chan *exec.Cmd) {
	t.Helper()
	started := make(chan *exec.Cmd, 1)
	codeCh := make(chan int64, 1)

	// The transport lives with the process: a copy carries the run's stdin to
	// it while it is there, and when the process is gone the copy's other end
	// is closed, so a write that then finds no reader blocks until the run's
	// own close fails it - the shape of a write to a stopped container.
	pr, pw := io.Pipe()
	feederDone := make(chan struct{})
	streamed := make(chan struct{})

	run := func(ctx context.Context, spec docker.ContainerSpec, stdout, stderr io.Writer) (int64, error) {
		cmd := exec.Command("sh", script)
		cmd.Env = append(os.Environ(), env...)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return -1, err
		}
		outR, outW, err := os.Pipe()
		if err != nil {
			return -1, err
		}
		cmd.Stdout = outW
		cmd.Stderr = stderr
		if err := cmd.Start(); err != nil {
			return -1, err
		}
		started <- cmd

		go func() { io.Copy(pw, spec.Stdin) }() // the run's stdin, to the transport
		go func() {
			io.Copy(stdout, outR) // the process's stdout, to the run
			close(streamed)
		}()
		go func() {
			defer close(feederDone)
			io.Copy(stdin, pr) // the transport, to the process
			stdin.Close()
		}()
		go func() {
			code := processExitCode(cmd.Wait())
			pw.Close() // the process is gone: the transport is too
			pr.Close()
			codeCh <- code
		}()

		code := <-codeCh
		outW.Close()
		<-streamed
		<-feederDone
		return code, nil
	}
	return run, started
}

// processExitCode is the code a dead process ends with, in the daemon's
// convention: 128 plus the signal's number for a signal - 137 the SIGKILL,
// 143 the SIGTERM that was heeded - the process's own exit otherwise.
func processExitCode(err error) int64 {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return -1
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int64(ws.Signal())
	}
	return int64(ee.ExitCode())
}

// startRunAgent runs runAgent in its own goroutine and answers with the wait:
// the test signals the process from its own goroutine while the run is in
// flight, and the wait fails the test if the run does not end - the cancel
// tests are about the run ending when its container is stopped, and a run
// that hangs is the failure the whole point is to rule out.
func startRunAgent(t *testing.T, cfg *OrcAiConfig, agent AgentSpec, wip string) func() {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runAgent(context.Background(), cfg, agent, rpcTestRun, newSubmissions(), wip,
			planFor(t, cfg, agent, rpcTestRun, wip))
	}()
	return func() {
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatal("the run did not end when its container was stopped")
		}
	}
}

// A run stopped from outside - the container killed while the turn is still
// in flight - is a cancel, and the ticket says so: the entry is the cancel's,
// beside the timeout one, not the one a run that merely stopped would get,
// and the history marks the run as cancelled with the code the stop produced.
func TestRunAgentRecordsACancelledRun(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)

	script := filepath.Join(t.TempDir(), "fake-pi.sh")
	const scriptBody = `#!/bin/sh
read -r cmd
printf '%s\n' \
  '{"id":"'$FAKE_PI_ID'","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}' \
  '{"type":"agent_start"}' \
  '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"mid turn, then nothing"}]}}'
# the turn is in flight when the cancel arrives: the process dies on the kill.
exec sleep 300
`
	if err := os.WriteFile(script, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}
	realRun := runContainer
	killer, started := fakeKilledProcess(t, script, "FAKE_PI_ID="+rpcTestRun)
	runContainer = killer
	defer func() { runContainer = realRun }()

	waitDone := startRunAgent(t, cfg, agent, wip)
	cmd := <-started

	// The turn is in flight, and it stays in flight: no settled, so no nudge
	// can have gone out. The cancel arrives as the kill.
	logPath := filepath.Join(cfg.Agent.LogDir, rpcTestID, agent.Name+"-"+rpcTestRun+task.LogSuffix)
	eventually(t, 10*time.Second, "the run's first output", func() bool {
		data, err := os.ReadFile(logPath)
		return err == nil && bytes.Contains(data, []byte("mid turn, then nothing"))
	})
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL: %v", err)
	}
	waitDone()

	// The ticket is back where a finished run's is, and the in-flight copy is
	// gone with it.
	back := filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md")
	data, err := os.ReadFile(back)
	if err != nil {
		t.Fatalf("the ticket did not come back to %s: %v", back, err)
	}
	if _, err := os.Stat(wip); !os.IsNotExist(err) {
		t.Errorf("%s is still in the active mailbox; want it back in blocked", wip)
	}
	s := string(data)

	// The entry that explains the run is the cancel's, under the run: not the
	// agent's, not the ended-without-submitting one, not the timeout's.
	if !bytes.Contains(data, []byte("# "+cancelAuthor+" - "+rpcTestRun)) {
		t.Errorf("no %s entry under the run:\n%s", cancelAuthor, s)
	}
	if bytes.Contains(data, []byte("# "+agent.Name+" - "+rpcTestRun)) {
		t.Errorf("a cancelled run is not an agent submission:\n%s", s)
	}
	if bytes.Contains(data, []byte("without calling SubmitResults")) {
		t.Errorf("the cancel entry is written, not the ended-without-submitting one:\n%s", s)
	}
	if bytes.Contains(data, []byte("# "+timeoutAuthor)) {
		t.Errorf("the run was cancelled, not timed out:\n%s", s)
	}
	if !bytes.Contains(data, []byte("Cancelled:")) {
		t.Errorf("the entry does not say the run was cancelled:\n%s", s)
	}

	// The history marks the run as cancelled, with the code the stop produced.
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %d entries, want 1", len(header.History))
	}
	h := header.History[0]
	if h.Run != rpcTestRun || h.Agent != agent.Name {
		t.Errorf("history entry = %+v, want the run %s by %s", h, rpcTestRun, agent.Name)
	}
	if h.Exit != 137 {
		t.Errorf("history exit = %d, want 137, the code the kill produced", h.Exit)
	}
	if !h.Cancelled {
		t.Errorf("history entry is not marked cancelled: %+v", h)
	}
	if h.Timeout != 0 {
		t.Errorf("history timeout = %s, want none", h.Timeout)
	}

	// And the ticket's decision count is where it was. A cancelled run is a person
	// stopping work, not the workflow deciding what follows it, so it is nothing for
	// agent.maxHops to count - which is what keeps a ticket that has been stopped a
	// few times from arriving at the cap before it has ever looped.
	if header.Decisions != 0 {
		t.Errorf("a cancelled run left %d decisions on the ticket, want none", header.Decisions)
	}
}

// A run whose container dies while the nudge is still in flight - settled
// emitted and the process gone, the nudge write landing after the transport
// has died - ends the same way: the write fails rather than blocking forever,
// and the run is recorded as a cancel with the code the container ended
// with.
func TestRunAgentEndsWhenTheContainerDiesWithANudgeInFlight(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)

	script := filepath.Join(t.TempDir(), "fake-pi.sh")
	const scriptBody = `#!/bin/sh
read -r cmd
printf '%s\n' \
  '{"id":"'$FAKE_PI_ID'","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}' \
  '{"type":"agent_start"}' \
  '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"a turn that ends without submitting"}]}}' \
  '{"type":"agent_end"}' \
  '{"type":"agent_settled"}'
# settled, and gone: the shape of a pi that dies answering a stop, the
# nudge the run's settling asks for still to be written.
exit 0
`
	if err := os.WriteFile(script, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}
	realRun := runContainer
	killer, started := fakeKilledProcess(t, script, "FAKE_PI_ID="+rpcTestRun)
	runContainer = killer
	defer func() { runContainer = realRun }()

	waitDone := startRunAgent(t, cfg, agent, wip)
	<-started
	waitDone()

	back := filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md")
	data, err := os.ReadFile(back)
	if err != nil {
		t.Fatalf("the ticket did not come back to %s: %v", back, err)
	}
	s := string(data)
	if !bytes.Contains(data, []byte("# "+cancelAuthor+" - "+rpcTestRun)) {
		t.Errorf("no %s entry under the run:\n%s", cancelAuthor, s)
	}
	if bytes.Contains(data, []byte("without calling SubmitResults")) {
		t.Errorf("the container died, so the ended-without-submitting entry is not the run's:\n%s", s)
	}

	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %d entries, want 1", len(header.History))
	}
	if header.History[0].Exit != 0 {
		t.Errorf("history exit = %d, want 0, the code the container ended with", header.History[0].Exit)
	}
	if !header.History[0].Cancelled {
		t.Errorf("history entry is not marked cancelled: %+v", header.History[0])
	}
}

// A run that ends its turn without submitting, is nudged, and is then stopped
// from outside is the same cancel: the nudge neither changes the verdict nor
// leaves the run frozen, and the entry is the cancel's. The process answers
// SIGTERM by ending its turn and going, which is what a live pi does for a
// stop.
func TestRunAgentRecordsACancelAfterANudgedTurn(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)

	script := filepath.Join(t.TempDir(), "fake-pi.sh")
	const scriptBody = `#!/bin/sh
read -r cmd
printf '%s\n' "$cmd" > "$FAKE_PI_COMMANDS"
printf '%s\n' \
  '{"id":"'$FAKE_PI_ID'","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}' \
  '{"type":"agent_start"}' \
  '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"a turn that ends without submitting"}]}}' \
  '{"type":"agent_end"}' \
  '{"type":"agent_settled"}'
# the turn ended without submitting and the run waits to be told to carry on.
# The nudge, when it comes, is read and kept; the cancel, when it comes, is
# answered the way a live process answers one: end the turn, and go.
trap 'exit 0' TERM
read -r cmd
printf '%s\n' "$cmd" >> "$FAKE_PI_COMMANDS"
while :; do sleep 1; done
`
	if err := os.WriteFile(script, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}
	commands := filepath.Join(t.TempDir(), "commands.jsonl")
	realRun := runContainer
	killer, started := fakeKilledProcess(t, script,
		"FAKE_PI_ID="+rpcTestRun, "FAKE_PI_COMMANDS="+commands)
	runContainer = killer
	defer func() { runContainer = realRun }()

	waitDone := startRunAgent(t, cfg, agent, wip)
	cmd := <-started

	// The turn settled without submitting, so the nudge went out: the run is
	// in the shape a cancel finds - the nudge in flight, the process alive.
	eventually(t, 10*time.Second, "the nudge to reach the process", func() bool {
		data, err := os.ReadFile(commands)
		return err == nil && bytes.Contains(data, []byte(rpcTestRun+"-nudge-1"))
	})
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	waitDone()

	back := filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md")
	data, err := os.ReadFile(back)
	if err != nil {
		t.Fatalf("the ticket did not come back to %s: %v", back, err)
	}
	s := string(data)
	if !bytes.Contains(data, []byte("# "+cancelAuthor+" - "+rpcTestRun)) {
		t.Errorf("no %s entry under the run:\n%s", cancelAuthor, s)
	}
	if bytes.Contains(data, []byte("without calling SubmitResults")) {
		t.Errorf("the run was stopped on purpose; the ended-without-submitting entry is not its:\n%s", s)
	}
	if !bytes.Contains(data, []byte("Cancelled:")) {
		t.Errorf("the entry does not say the run was cancelled:\n%s", s)
	}

	// The process answered SIGTERM with exit 0: the history records that code
	// and the cancel, not the nudge's verdict.
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %d entries, want 1", len(header.History))
	}
	h := header.History[0]
	if h.Exit != 0 {
		t.Errorf("history exit = %d, want 0, the code the process ended with on SIGTERM", h.Exit)
	}
	if !h.Cancelled {
		t.Errorf("history entry is not marked cancelled: %+v", h)
	}
}
