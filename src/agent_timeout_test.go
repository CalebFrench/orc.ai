package main

import (
	"bytes"
	"context"
	"encoding/json"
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

// fakeStallingProcess is runContainer for a process that outlives its timeout:
// the stand-in for a container that never exits. It runs the given script,
// which is expected to trap SIGTERM and then stay alive - the shape of a hung
// run - and the stop the deadline asks for answers the way docker.StopRun
// answers one: SIGTERM first, then, still there after the grace, SIGKILL, and
// the code a killed process ends with. stopAsked is closed the moment the stop
// is asked for, so a test can assert the deadline made the stop happen.
//
// stopRun is installed here, before the test calls runAgent, and the process is
// handed to it over a channel: the stop runs on the run's own goroutine, and
// the run's must not share a variable with it without a happens-before edge.
func fakeStallingProcess(t *testing.T, script string, env ...string) (
	func(ctx context.Context, spec docker.ContainerSpec, stdout, stderr io.Writer) (int64, error), <-chan struct{}) {
	t.Helper()
	started := make(chan *exec.Cmd, 1) // run -> stop: the process to end
	finished := make(chan int64, 1)    // stop -> run: the code the kill produced
	stopAsked := make(chan struct{})
	stopRun = func(ctx context.Context, run string, grace time.Duration) (int64, error) {
		cmd := <-started // the run's process; the send is before this receive
		close(stopAsked)
		// SIGTERM first: a process that cannot end on the signal stays.
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			return -1, err
		}
		// Still there after the grace - half a second here, the daemon's ten
		// where the stop really goes - so it is killed.
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return -1, ctx.Err()
		}
		if err := cmd.Process.Kill(); err != nil {
			return -1, err
		}
		if err := cmd.Wait(); err == nil {
			t.Error("the process ended by something other than the kill")
		}
		code := int64(137) // the code a killed process ends with, as Docker answers it
		finished <- code
		return code, nil
	}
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
		streamed := make(chan struct{})
		go func() {
			io.Copy(stdout, outR)
			close(streamed)
		}()
		go func() {
			io.Copy(stdin, spec.Stdin) // the prompt and whatever else comes; the process owns it
			stdin.Close()
		}()
		// The process never ends on its own, so the run ends when the deadline's
		// stop kills it, and the run ends with the code the stop answers.
		code := <-finished
		outW.Close()
		<-streamed
		return code, nil
	}
	return run, stopAsked
}

// stalledForeverScript is the process shape of a container that never exits:
// nothing on stdout, SIGTERM ignored, and a sleep long enough to outlive the
// test's deadline by a wide margin.
const stalledForeverScript = "#!/bin/sh\ntrap '' TERM\nexec sleep 300\n"

// A container that never exits must not hold its slot and its ticket forever:
// the run is stopped when it passes its deadline, the ticket comes back to
// blocked with an entry that names the timeout and the run's log, and the
// history records the run with the code the kill produced.
func TestRunAgentStopsAContainerThatOutlivesItsTimeout(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	timeout := 2 * time.Second
	agent.Timeout = &timeout

	script := filepath.Join(t.TempDir(), "staller.sh")
	if err := os.WriteFile(script, []byte(stalledForeverScript), 0o755); err != nil {
		t.Fatal(err)
	}
	realRun, realStop := runContainer, stopRun
	staller, stopAsked := fakeStallingProcess(t, script)
	runContainer = staller
	defer func() { runContainer, stopRun = realRun, realStop }()

	start := time.Now()
	runAgent(context.Background(), cfg, agent, rpcTestRun, newSubmissions(), wip, planFor(t, cfg, agent, rpcTestRun, wip))
	elapsed := time.Since(start)

	select {
	case <-stopAsked:
	default:
		t.Fatalf("the run passed its %s deadline and the stop was never asked for", timeout)
	}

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
	// The entry that explains the run is the supervisor's, under the run, and it
	// is the timeout entry rather than the one a run that merely stopped would
	// get.
	if !bytes.Contains(data, []byte("# "+timeoutAuthor+" - "+rpcTestRun)) {
		t.Errorf("no %s entry under the run:\n%s", timeoutAuthor, s)
	}
	if bytes.Contains(data, []byte("# "+agent.Name+" - "+rpcTestRun)) {
		t.Errorf("a timed-out run is not an agent submission:\n%s", s)
	}
	if bytes.Contains(data, []byte("without calling SubmitResults")) {
		t.Errorf("the timeout entry is written, not the ended-without-submitting one:\n%s", s)
	}
	for _, want := range []string{
		"Timed out after " + timeout.String(),
		"Agent: " + agent.Name,
		"Run: " + rpcTestRun,
	} {
		if !bytes.Contains(data, []byte(want)) {
			t.Errorf("the entry is missing %q:\n%s", want, s)
		}
	}

	// The entry names the run's log in a form a person can copy, and the log is
	// there.
	logPath := filepath.Join(cfg.Agent.LogDir, rpcTestID, agent.Name+"-"+rpcTestRun+task.LogSuffix)
	if !bytes.Contains(data, []byte("Log: "+logPath)) {
		t.Errorf("the entry does not name the run's log:\n%s", s)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Errorf("the run's log is not where the entry says it is: %v", err)
	}

	// The history records the run as it ended: the code the kill produced, and
	// the deadline that stopped it.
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
	if h.Timeout != timeout {
		t.Errorf("history timeout = %s, want the deadline %s", h.Timeout, timeout)
	}

	// A run that ran out of its time leaves its ticket in blocked for a person and
	// adds nothing to its decision count: the cap is on the workflow deciding, not on
	// the runs this ticket has been through.
	if header.Decisions != 0 {
		t.Errorf("a timed out run left %d decisions on the ticket, want none", header.Decisions)
	}

	// It stopped at the one deadline: no earlier, and no run longer than a
	// deadline plus the stop.
	if elapsed < timeout {
		t.Errorf("the run ended after %s, before its deadline", elapsed)
	}
	if elapsed >= 2*timeout {
		t.Errorf("the run took %s, longer than its deadline plus the stop", elapsed)
	}
}

// fakePiStallScript is a fake pi that stalls after its turns: it answers the
// prompt, runs a turn, and settles without submitting. When the nudge arrives
// it ends one more turn - then it stalls for good: no output and no exit, a
// process that ignores SIGTERM, the shape of a model waiting on a call that
// never answers.
const fakePiStallScript = `#!/bin/sh
read -r cmd
printf '%s\n' "$cmd" > "$FAKE_PI_COMMANDS"
printf '%s\n' \
  '{"id":"'$FAKE_PI_ID'","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}' \
  '{"type":"agent_start"}' \
  '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"turn one, then nothing"}]}}' \
  '{"type":"agent_end"}' \
  '{"type":"agent_settled"}'
read -r cmd
printf '%s\n' "$cmd" >> "$FAKE_PI_COMMANDS"
printf '%s\n' '{"type":"agent_end"}' '{"type":"agent_settled"}'
trap '' TERM
exec sleep 3600
`

// A nudge is another turn on the same run, so it buys no fresh deadline: a run
// that stalls, is nudged, and stalls again ends at the one deadline - stopped,
// the ticket back with the entry that names the timeout, and the history
// carrying the code the kill produced - rather than one timeout per turn.
func TestRunAgentNudgesDoNotBuyAFreshDeadline(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	agent.Nudges = 1
	timeout := 2 * time.Second
	agent.Timeout = &timeout

	script := filepath.Join(t.TempDir(), "fake-pi.sh")
	if err := os.WriteFile(script, []byte(fakePiStallScript), 0o755); err != nil {
		t.Fatal(err)
	}
	commands := filepath.Join(t.TempDir(), "commands.jsonl")
	realRun, realStop := runContainer, stopRun
	staller, stopAsked := fakeStallingProcess(t, script, "FAKE_PI_COMMANDS="+commands)
	runContainer = staller
	defer func() { runContainer, stopRun = realRun, realStop }()

	start := time.Now()
	runAgent(context.Background(), cfg, agent, rpcTestRun, newSubmissions(), wip, planFor(t, cfg, agent, rpcTestRun, wip))
	elapsed := time.Since(start)

	select {
	case <-stopAsked:
	default:
		t.Fatalf("the stalled run passed its deadline and the stop was never asked for")
	}

	// The run had one deadline, not one per turn: it ended no earlier than the
	// deadline, and no later than the deadline plus the stop.
	if elapsed < timeout {
		t.Errorf("the run ended after %s, before its deadline", elapsed)
	}
	if elapsed >= 2*timeout {
		t.Errorf("the run took %s, as if the nudge bought a fresh deadline", elapsed)
	}

	// It was really nudged once, and the nudge was the same run's, not a new
	// one's.
	raw, err := os.ReadFile(commands)
	if err != nil {
		t.Fatalf("the fake never saw the prompt: %v", err)
	}
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("the fake saw %d commands, want the prompt and one nudge:\n%s", len(lines), raw)
	}
	var nudge struct {
		ID      string `json:"id"`
		Command string `json:"command"`
	}
	if err := json.Unmarshal(lines[1], &nudge); err != nil {
		t.Fatalf("second command is not json: %v\n%s", err, lines[1])
	}
	if nudge.ID != rpcTestRun+"-nudge-1" {
		t.Errorf("second command %s is from %s, want %s-nudge-1: the nudge is this run's, not a new one's",
			nudge.ID, nudge.Command, rpcTestRun)
	}

	// The ticket is back, with the timeout entry naming the log, and no entry of
	// any other kind.
	back := filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md")
	data, err := os.ReadFile(back)
	if err != nil {
		t.Fatalf("the ticket did not come back to %s: %v", back, err)
	}
	s := string(data)
	if !bytes.Contains(data, []byte("# "+timeoutAuthor+" - "+rpcTestRun)) {
		t.Errorf("no %s entry under the run:\n%s", timeoutAuthor, s)
	}
	if bytes.Contains(data, []byte("without calling SubmitResults")) {
		t.Errorf("the nudged run ended by the deadline, so the timeout entry is written:\n%s", s)
	}
	logPath := filepath.Join(cfg.Agent.LogDir, rpcTestID, agent.Name+"-"+rpcTestRun+task.LogSuffix)
	if !bytes.Contains(data, []byte("Log: "+logPath)) {
		t.Errorf("the entry does not name the run's log:\n%s", s)
	}

	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %d entries, want 1", len(header.History))
	}
	if header.History[0].Exit != 137 {
		t.Errorf("history exit = %d, want 137, the code the kill produced", header.History[0].Exit)
	}
	if header.History[0].Timeout != timeout {
		t.Errorf("history timeout = %s, want the deadline %s", header.History[0].Timeout, timeout)
	}
}
