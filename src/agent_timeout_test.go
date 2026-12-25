package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

// deadlineChecksEvery shortens the interval a run's wall clock deadline is checked
// on for the length of the test, so a test with a two second deadline is a two
// second test and not a ten second one. It moves nothing else about the deadline:
// the interval is the bound on how late a stop can be, and these tests are the
// ones that care what that bound is.
// A deadline shorter than the interval is checked on the deadline instead, so the
// helper is not what keeps a short test honest - it is what keeps a long one cheap,
// by putting a check well inside the deadline rather than at the end of it.
func deadlineChecksEvery(t *testing.T, interval time.Duration) {
	t.Helper()
	real := runDeadlineCheck
	runDeadlineCheck = interval
	t.Cleanup(func() { runDeadlineCheck = real })
}

// fakeClock is a wall clock a test can move: it reads a fixed instant plus
// whatever the test has jumped it by, so four hours of a run's life cost a test
// nothing and a suspend is one call.
//
// Its readings carry a monotonic reading the way time.Now's do, and that reading
// moves along with the jump - the honest limit of a fake, since nothing in a test
// can advance a wall clock without the monotonic one keeping pace. So what these
// tests decide is what a deadline does with the elapsed it is handed; that the
// elapsed is the wall clock's rather than the awake time is a property of the
// subtraction, which runDeadline.check spells out and
// TestRunDeadlineStartCarriesNoMonotonicReading is the one thing a fake cannot show
// and so asks of the value itself.
type fakeClock struct {
	mu     sync.Mutex
	base   time.Time
	offset time.Duration
}

func newFakeClock() *fakeClock { return &fakeClock{base: time.Now()} }

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.base.Add(c.offset)
}

// jump moves the clock on by d, which is what a machine that slept for d and woke
// up does to its own.
func (c *fakeClock) jump(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offset += d
}

// use makes the clock the one runs are measured on, and interval the deadline
// check interval, for the length of the test.
func (c *fakeClock) use(t *testing.T, interval time.Duration) {
	t.Helper()
	realClock, realInterval := runClock, runDeadlineCheck
	runClock, runDeadlineCheck = c.now, interval
	t.Cleanup(func() { runClock, runDeadlineCheck = realClock, realInterval })
}

// timedOutAfter reads the elapsed the timeout entry reports - "Timed out after
// 21h3m4s of wall clock" - so a test can say how long the run was stopped for
// rather than squinting at the sentence.
func timedOutAfter(t *testing.T, body string) time.Duration {
	t.Helper()
	const prefix = "Timed out after "
	i := strings.Index(body, prefix)
	if i < 0 {
		t.Fatalf("the entry does not say what the run timed out after:\n%s", body)
	}
	rest := body[i+len(prefix):]
	word := rest
	if j := strings.IndexByte(word, ' '); j >= 0 {
		word = word[:j]
	}
	d, err := time.ParseDuration(word)
	if err != nil {
		t.Fatalf("the entry's elapsed %q is not a duration:\n%s", word, body)
	}
	return d
}

// A container that never exits must not hold its slot and its ticket forever:
// the run is stopped when it passes its deadline, the ticket comes back to
// blocked with an entry that names the timeout and the run's log, and the
// history records the run with the code the kill produced.
func TestRunAgentStopsAContainerThatOutlivesItsTimeout(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	timeout := 2 * time.Second
	agent.Timeout = &timeout
	// The grace window is off here: this test is the deadline and the stop with nothing
	// between them. What goes between them is agent_grace_test.go.
	withWindow(t, cfg, 0)
	deadlineChecksEvery(t, 20*time.Millisecond)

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
		"deadline agents." + agent.Name + ".timeout gives this agent's runs",
		"Agent: " + agent.Name,
		"Run: " + rpcTestRun,
	} {
		if !bytes.Contains(data, []byte(want)) {
			t.Errorf("the entry is missing %q:\n%s", want, s)
		}
	}

	// The elapsed the entry reports is the run's, read off the wall clock at the
	// stop: at least the deadline, and no more than a check's worth past it - which
	// on a machine that never slept is a rounding difference from the deadline and
	// nothing more.
	spent := timedOutAfter(t, s)
	if spent < timeout || spent > timeout+2*time.Second {
		t.Errorf("the entry says the run timed out after %s, want the deadline %s plus at most a check", spent, timeout)
	}
	// And it reads in whole seconds, the way `orc.ai watch` prints the same elapsed
	// off the run's history, so the ticket and the watch report give one number for
	// one run rather than 2.000395392s beside 2s.
	if spent != spent.Round(time.Second) {
		t.Errorf("the entry's elapsed %s carries sub-second noise; this is the number a person reads", spent)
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
	// Off for the same reason and with the same covering test: the question here is one
	// deadline per run, and a window would answer a different one.
	withWindow(t, cfg, 0)
	deadlineChecksEvery(t, 20*time.Millisecond)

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

// runningSignal wraps a stand-in container with a channel closed the moment the run
// gets it. That moment is just after the deadline recorded where the run starts, and
// a test that moves the clock has to wait for it: jump first and the clock moves
// before the run began, so the deadline starts from where the test left it.
func runningSignal(inner func(ctx context.Context, spec docker.ContainerSpec, stdout, stderr io.Writer) (int64, error)) (
	func(ctx context.Context, spec docker.ContainerSpec, stdout, stderr io.Writer) (int64, error), <-chan struct{}) {
	var once sync.Once
	running := make(chan struct{})
	return func(ctx context.Context, spec docker.ContainerSpec, stdout, stderr io.Writer) (int64, error) {
		once.Do(func() { close(running) })
		return inner(ctx, spec, stdout, stderr)
	}, running
}

// waitRunning waits for a stand-in container to be handed the run, which is the
// point from which the deadline is counting.
func waitRunning(t *testing.T, running <-chan struct{}) {
	t.Helper()
	select {
	case <-running:
	case <-time.After(30 * time.Second):
		t.Fatal("the run never reached its container")
	}
}

// stalledRun sets the fixture's agent to the given deadline, installs a container
// that never exits and a clock the test moves, and starts the run on its own
// goroutine. It returns the channel closed when the stop is asked for, the one
// closed when the run is over, and the log the supervisor wrote to.
func stalledRun(t *testing.T, cfg *OrcAiConfig, agent AgentSpec, wip string, timeout, interval time.Duration) (
	clock *fakeClock, stopAsked <-chan struct{}, done <-chan struct{}, logged *safeBuffer) {
	t.Helper()

	agent.Timeout = &timeout
	clock = newFakeClock()
	clock.use(t, interval)

	logged = &safeBuffer{}
	oldLog := log.Writer()
	log.SetOutput(logged)
	t.Cleanup(func() { log.SetOutput(oldLog) })

	script := filepath.Join(t.TempDir(), "staller.sh")
	if err := os.WriteFile(script, []byte(stalledForeverScript), 0o755); err != nil {
		t.Fatal(err)
	}
	realRun, realStop := runContainer, stopRun
	staller, asked := fakeStallingProcess(t, script)
	stub, running := runningSignal(staller)
	runContainer = stub
	t.Cleanup(func() { runContainer, stopRun = realRun, realStop })

	plan := planFor(t, cfg, agent, rpcTestRun, wip)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		runAgent(context.Background(), cfg, agent, rpcTestRun, newSubmissions(), wip, plan)
	}()
	waitRunning(t, running)
	return clock, asked, finished, logged
}

// TestRunDeadlineCheckCountsWallClock is the check on its own, with the hours handed
// straight to it: the deadline has not passed at three hours fifty nine minutes and
// has at four, and a run the wall clock saw for twenty one hours is past a four hour
// deadline however little awake time those hours were.
func TestRunDeadlineCheckCountsWallClock(t *testing.T) {
	start := time.Date(2026, 3, 14, 15, 41, 0, 0, time.UTC)
	for _, tt := range []struct {
		name     string
		elapsed  time.Duration
		wantPass bool
	}{
		{"three hours still to go", time.Hour, false},
		{"a minute still to go", 3*time.Hour + 59*time.Minute, false},
		{"at the deadline", 4 * time.Hour, true},
		{"a minute past", 4*time.Hour + time.Minute, true},
		{"the machine slept through the night", 21*time.Hour + 57*time.Minute, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := runDeadline{
				start:   start,
				timeout: 4 * time.Hour,
				now:     func() time.Time { return start.Add(tt.elapsed) },
			}
			elapsed, passed := d.check()
			if elapsed != tt.elapsed || passed != tt.wantPass {
				t.Errorf("check() = %s passed %v, want %s passed %v", elapsed, passed, tt.elapsed, tt.wantPass)
			}
		})
	}
}

// TestRunDeadlineCheckReadsTheClockItWasGiven says the elapsed is read off the clock
// the deadline was given rather than off the moment a check happens to run: two
// hours of that clock against a one hour budget is two hours, whether the check is
// made a breath later or an hour.
func TestRunDeadlineCheckReadsTheClockItWasGiven(t *testing.T) {
	clock := newFakeClock()
	realClock, realInterval := runClock, runDeadlineCheck
	runClock, runDeadlineCheck = clock.now, time.Millisecond
	t.Cleanup(func() { runClock, runDeadlineCheck = realClock, realInterval })

	d := newRunDeadline(time.Hour)
	clock.jump(2 * time.Hour)
	if elapsed, passed := d.check(); !passed || elapsed < 2*time.Hour {
		t.Errorf("a clock that jumped two hours reads %s elapsed, passed %v", elapsed, passed)
	}
}

// TestRunDeadlineStartCarriesNoMonotonicReading is the half of the fix the fake clock
// cannot reach, pinned by asking the value directly instead of by watching a run.
//
// time.Now answers with a monotonic reading alongside the wall one, two times that
// each carry a reading are subtracted on those readings, and the monotonic clock is
// the one that stops when the machine does. Round(0) takes the reading off, and that
// is what makes a run's elapsed be the wall clock's rather than its awake time. No
// test with a fake clock can notice the stripping - a fake's monotonic reading moves
// along with its wall one, so even a start that kept the reading would measure what
// the test moved - which means the fix would survive its own suite with the reading
// back in place. So this test does not watch a run: it asks whether the deadline's
// start is its own Round(0), which is true only of a time that carries no reading.
func TestRunDeadlineStartCarriesNoMonotonicReading(t *testing.T) {
	realClock, realInterval := runClock, runDeadlineCheck
	runClock, runDeadlineCheck = time.Now, time.Millisecond
	t.Cleanup(func() { runClock, runDeadlineCheck = realClock, realInterval })

	// The premise, stated so a failure says which half moved: time.Now does carry
	// the reading, which is why there is anything to strip. Were it ever not to - a
	// Go that stopped offering it, a platform without one - the fault this ticket is
	// about would not exist, and the check below would prove nothing.
	if raw := time.Now(); raw == raw.Round(0) {
		t.Fatal("time.Now carries no monotonic reading here, so stripping it has nothing to do")
	}

	if d := newRunDeadline(time.Hour); d.start != d.start.Round(0) {
		t.Error("the deadline's start still carries a monotonic reading, so the run's elapsed will be awake time and a suspended night free")
	}
}

// TestRunDeadlineIsCheckedAtLeastAsOftenAsItsDeadline keeps the claim that the
// overshoot is bounded honest for the short deadlines a person might write. The check
// interval is the whole of the bound on how late a stop can be, so a deadline shorter
// than the interval is checked on the deadline instead: a run given three seconds is
// not one that gets to keep going until the ten second tick says so. An interval of
// no use is normalised where the deadline is made, which is the only place it needs
// normalising - a deadline made here is the only kind a run gets.
func TestRunDeadlineIsCheckedAtLeastAsOftenAsItsDeadline(t *testing.T) {
	real := runDeadlineCheck
	t.Cleanup(func() { runDeadlineCheck = real })

	for _, tt := range []struct {
		name     string
		interval time.Duration
		timeout  time.Duration
		want     time.Duration
	}{
		{"an everyday deadline is checked on the interval", defaultRunDeadlineCheck, time.Hour, defaultRunDeadlineCheck},
		{"a deadline shorter than the interval is checked on the deadline", defaultRunDeadlineCheck, 3 * time.Second, 3 * time.Second},
		{"an interval of no use falls back to the default", 0, time.Hour, defaultRunDeadlineCheck},
		{"so does a negative one", -time.Second, time.Hour, defaultRunDeadlineCheck},
		// A timeout of no use is refused when the config loads, so this is not a
		// person's mistake reaching production; it is the promise that no deadline
		// made here can be watched without an interval, since a ticker asked for zero
		// panics. The interval stays the default rather than becoming the timeout.
		{"a deadline of no use is still checked on something", defaultRunDeadlineCheck, 0, defaultRunDeadlineCheck},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runDeadlineCheck = tt.interval
			if d := newRunDeadline(tt.timeout); d.interval != tt.want {
				t.Errorf("a %s deadline set to be checked every %s is checked every %s, want %s",
					tt.timeout, tt.interval, d.interval, tt.want)
			}
		})
	}
}

// TestRunDeadlineWatchFiresOnce is the "one deadline per run" half of the promise
// taken apart from a whole run: the checking ends when the run ends, and the
// deadline that fired is done - nothing re-arms it.
func TestRunDeadlineWatchFiresOnce(t *testing.T) {
	t.Run("a run that ended is not stopped", func(t *testing.T) {
		clock := newFakeClock()
		d := runDeadline{start: clock.now(), timeout: time.Hour, now: clock.now, interval: time.Millisecond}
		over := make(chan struct{})
		fired := make(chan time.Duration, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.watch(over, func(elapsed time.Duration) { fired <- elapsed })
		}()

		close(over) // the run is over, and the deadline has nothing left to say
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("a run that ended left its deadline still checking")
		}
		select {
		case e := <-fired:
			t.Errorf("the deadline fired %s after the run had ended", e)
		default:
		}
	})

	t.Run("the deadline that passes is one deadline", func(t *testing.T) {
		// The real clock here, because what this waits on is a deadline passing in
		// it; a fake one only moves when a test moves it, and no test is asked to.
		d := runDeadline{start: time.Now(), timeout: 50 * time.Millisecond, now: time.Now, interval: 2 * time.Millisecond}
		over := make(chan struct{})
		defer close(over)
		var fires atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.watch(over, func(time.Duration) { fires.Add(1) })
		}()

		eventually(t, 10*time.Second, "the deadline to fire", func() bool { return fires.Load() == 1 })
		<-done // watch returns on the fire: there is no second one to wait for
		time.Sleep(50 * time.Millisecond)
		if n := fires.Load(); n != 1 {
			t.Errorf("the deadline fired %d times, want once", n)
		}
	})
}

// TestRunDeadlineIsWallClockElapsedNotAwakeTime is the ticket: a four hour deadline
// on a machine that spends the evening asleep. At three hours fifty nine the checks
// say no; the clock moves a minute and the next check stops the run, with the same
// line and the same entry a deadline passing while awake produces - apart from the
// elapsed, which is the four hours of the world's time rather than whatever awake
// time the process itself counted.
//
// The clock this run is measured on moves only when the test moves it, so every
// number below is exact.
func TestRunDeadlineIsWallClockElapsedNotAwakeTime(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	const timeout = 4 * time.Hour
	interval := 20 * time.Millisecond
	// Off, and it matters here in particular: the window is real time, and a fake clock
	// cannot walk it, so a run waiting out a window of three minutes is a test that waits
	// three minutes to say nothing new.
	withWindow(t, cfg, 0)
	clock, stopAsked, done, logged := stalledRun(t, cfg, agent, wip, timeout, interval)

	clock.jump(3*time.Hour + 59*time.Minute)
	time.Sleep(10 * interval)
	select {
	case <-stopAsked:
		t.Fatal("a run three hours and fifty nine minutes into a four hour deadline was stopped")
	default:
	}

	clock.jump(time.Minute)
	select {
	case <-stopAsked:
	case <-time.After(30 * time.Second):
		t.Fatal("a run four hours into a four hour deadline was never stopped")
	}
	<-done

	// The line a person reads is the one a deadline passing while awake writes, and
	// it says which of the two clocks the elapsed came off.
	// The sentence ends where the fact does, and the next line says what is done about
	// it: with agent.gracePeriod off there is nothing to ask, so it names the setting.
	const wantLine = "run " + rpcTestRun + " passed its 4h0m0s deadline after 4h0m0s of wall clock"
	if got := logged.String(); !strings.Contains(got, wantLine) {
		t.Errorf("the log does not say the run passed its deadline in wall clock time:\n%s", got)
	}

	back := filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md")
	data, err := os.ReadFile(back)
	if err != nil {
		t.Fatalf("the ticket did not come back to %s: %v", back, err)
	}
	s := string(data)
	if !strings.Contains(s, "# "+timeoutAuthor+" - "+rpcTestRun) {
		t.Errorf("no %s entry under the run:\n%s", timeoutAuthor, s)
	}
	if spent := timedOutAfter(t, s); spent != timeout {
		t.Errorf("the entry says the run timed out after %s, want the %s of wall clock the clock reached", spent, timeout)
	}
	if got := logged.String(); !strings.Contains(got, "run "+rpcTestRun+" timed out after 4h0m0s") {
		t.Errorf("the log's verdict does not give the wall clock elapsed:\n%s", got)
	}

	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %d entries, want 1", len(header.History))
	}
	h := header.History[0]
	if h.Exit != 137 {
		t.Errorf("history exit = %d, want 137, the code the kill produced", h.Exit)
	}
	if h.Timeout != timeout {
		t.Errorf("history timeout = %s, want the deadline %s", h.Timeout, timeout)
	}
	if got := h.End.Sub(h.Start); got != timeout {
		t.Errorf("the history's elapsed = %s, want %s: start and end are read off the clock the deadline was", got, timeout)
	}
}

// TestRunDeadlineJumpStopsOnTheNextCheck is the bound on the overshoot. The deadline
// is checked on a fixed interval rather than on one timer that the suspend delays
// along with the deadline, so a clock that jumps six hours between two checks stops
// the run on the next check - not on the checks before it, and not one check later
// than the next. A two hour deadline is a run that was still an hour of work from
// home when the lid closed; the entry reads the six hours the wall clock reached and
// not the two hour deadline with a check's worth of overshoot on the end of it.
func TestRunDeadlineJumpStopsOnTheNextCheck(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	const timeout = 2 * time.Hour
	interval := 200 * time.Millisecond
	withWindow(t, cfg, 0)
	clock, stopAsked, done, logged := stalledRun(t, cfg, agent, wip, timeout, interval)

	// A few checks before the deadline: a run is never stopped by a check alone,
	// however many of them there are.
	time.Sleep(3 * interval)
	select {
	case <-stopAsked:
		t.Fatal("a run at the start of a two hour deadline was stopped before its clock moved")
	default:
	}

	jumped := time.Now()
	clock.jump(6 * time.Hour)

	select {
	case <-stopAsked:
	case <-time.After(30 * time.Second):
		t.Fatal("a jump of six hours past a two hour deadline did not stop the run")
	}
	if late := time.Since(jumped); late > 5*interval {
		t.Errorf("the stop came %s after the deadline passed, want at most a check's %s", late, interval)
	}
	<-done

	if got := logged.String(); !strings.Contains(got,
		"run "+rpcTestRun+" passed its 2h0m0s deadline after 6h0m0s of wall clock") {
		t.Errorf("the log does not say what the wall clock reached:\n%s", got)
	}

	back := filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md")
	data, err := os.ReadFile(back)
	if err != nil {
		t.Fatalf("the ticket did not come back to %s: %v", back, err)
	}
	s := string(data)
	if spent := timedOutAfter(t, s); spent != 6*time.Hour {
		t.Errorf("the entry says the run timed out after %s, want the 6h0m0s the wall clock saw", spent)
	}
	if strings.Contains(s, "Timed out after 2h") {
		t.Errorf("the entry reports the deadline as though it were the elapsed:\n%s", s)
	}

	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %d entries, want 1", len(header.History))
	}
	// The deadline the history records is still the deadline the agent was given;
	// the elapsed is what start and end are for.
	if h := header.History[0]; h.Timeout != timeout || h.Exit != 137 {
		t.Errorf("history entry = %+v, want timeout %s and exit 137", h, timeout)
	}
}

// TestRunEndingOnItsOwnIsUnaffectedByTheDeadline is the last criterion: a run that
// finishes well inside its deadline ends exactly as it always did - submitted, exit
// 0, no timeout said anywhere - and the checking goes when the run goes, so a clock
// that walks past the deadline afterwards stops nothing.
func TestRunEndingOnItsOwnIsUnaffectedByTheDeadline(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	timeout := 4 * time.Hour
	agent.Timeout = &timeout

	interval := 5 * time.Millisecond
	clock := newFakeClock()
	clock.use(t, interval)

	var stops atomic.Int32
	realStop := stopRun
	stopRun = func(ctx context.Context, run string, grace time.Duration) (int64, error) {
		stops.Add(1)
		return 137, nil
	}
	t.Cleanup(func() { stopRun = realStop })

	runThatSubmits(t, cfg, agent, wip, "The work is done and the tree is committed.", true)

	// The run is over, so nothing is checking its deadline: eight hours on and forty
	// checks by, the stop is still not asked for.
	clock.jump(8 * time.Hour)
	time.Sleep(40 * interval)
	if n := stops.Load(); n != 0 {
		t.Errorf("the deadline stopped the run %d time(s) after it had ended on its own", n)
	}

	back, err := os.ReadFile(filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md"))
	if err != nil {
		t.Fatalf("the ticket did not come back to blocked: %v", err)
	}
	if bytes.Contains(back, []byte("# "+timeoutAuthor+" - "+rpcTestRun)) {
		t.Errorf("a run that finished has no timeout entry:\n%s", back)
	}
	header, _, err := task.Parse(back)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %d entries, want 1", len(header.History))
	}
	if h := header.History[0]; h.Exit != 0 || h.Timeout != 0 {
		t.Errorf("history entry = %+v, want a run that ended on its own with no deadline recorded", h)
	}
}
