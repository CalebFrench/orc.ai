package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
)

// withWindow sets agent.gracePeriod - the window a run that passed its deadline gets to
// hand in what it has - for the length of the test.
//
// Every test about a deadline calls it, including the ones that want the window off,
// because the default is three minutes: a test that left it alone would hold a stopped
// run's container open for three minutes before saying nothing new about it.
func withWindow(t *testing.T, cfg *OrcAiConfig, d time.Duration) {
	t.Helper()
	prev := cfg.Agent.GracePeriod
	cfg.Agent.GracePeriod = &d
	t.Cleanup(func() { cfg.Agent.GracePeriod = prev })
}

// TestGracePeriodIsTheSettingItIsNamed reads gracePeriod out of a config file the way
// an operator writes it. The name is the whole of what a person has to get right, and a
// key the loader did not read would sit in a config doing nothing silently.
func TestGracePeriodIsTheSettingItIsNamed(t *testing.T) {
	path := writeLocal(t, "agent:\n  gracePeriod: 90s\n")
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if got := cfg.Agent.GraceWindow(); got != 90*time.Second {
		t.Errorf("gracePeriod 90s is the window %s, want 90s", got)
	}
}

// TestGraceWindowIsTheDefaultWithoutAConfigSetting: a machine that says nothing gets the
// three minutes, rather than a run stopped the second its deadline passes - which is the
// behaviour every run had before this setting existed, and the reason it has a default
// rather than a zero.
func TestGraceWindowIsTheDefaultWithoutAConfigSetting(t *testing.T) {
	if got := (AgentSettings{}).GraceWindow(); got != DefaultGracePeriod {
		t.Errorf("an unset gracePeriod is the window %s, want the default %s", got, DefaultGracePeriod)
	}
	if DefaultGracePeriod != 3*time.Minute {
		t.Errorf("the default window is %s; the ticket asks for three minutes", DefaultGracePeriod)
	}
}

// TestGracePeriodZeroOrNegativeTurnsTheWindowOff is the way out of the feature: zero
// says stop the run at its deadline as it always was. A negative window is the same
// answer rather than a wait of negative length, which a timer would take as "now" and a
// deadline goroutine would take as a window already spent at the moment it opened.
func TestGracePeriodZeroOrNegativeTurnsTheWindowOff(t *testing.T) {
	for _, tt := range []struct {
		name string
		set  time.Duration
	}{
		{"zero", 0},
		{"negative", -time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := tt.set
			if got := (AgentSettings{GracePeriod: &d}).GraceWindow(); got != tt.set {
				t.Errorf("gracePeriod %s reads as the window %s, want it back unchanged: turning it off is the setting's job", tt.set, got)
			}
			if why := whyNotAsked((AgentSettings{GracePeriod: &d}).GraceWindow(), time.Minute, false, false); why == "" {
				t.Errorf("a window of %s still asks the run for something", tt.set)
			} else if !strings.Contains(why, "agent.gracePeriod") {
				t.Errorf("the reason a window of %s asks for nothing names neither the setting nor the value: %q", tt.set, why)
			}
		})
	}
}

// TestTheWindowIsMeasuredFromTheDeadlineNotTheAsk is what a suspend costs. The window is
// the deadline's own, so the seconds between the deadline and the moment the machine
// noticed are spent rather than added: a run woken after a two hour sleep gets what the
// window has left, and a run whose deadline was noticed on time gets the whole of it.
func TestTheWindowIsMeasuredFromTheDeadlineNotTheAsk(t *testing.T) {
	const window = 3 * time.Minute
	for _, tt := range []struct {
		name    string
		elapsed time.Duration
		want    time.Duration
	}{
		{"noticed on the deadline", 6 * time.Hour, window},
		{"noticed a minute late", 6*time.Hour + time.Minute, window - time.Minute},
		{"noticed with a second left", 6*time.Hour + 2*time.Minute + 59*time.Second, time.Second},
		{"noticed after the window was gone", 6*time.Hour + 3*time.Minute, 0},
		{"noticed two hours after that", 8 * time.Hour, -(2*time.Hour - window)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := graceRemaining(window, tt.elapsed, 6*time.Hour); got != tt.want {
				t.Errorf("a %s window %s past the deadline leaves %s, want %s", window, tt.elapsed-6*time.Hour, got, tt.want)
			}
		})
	}
	// A window turned off leaves nothing however early the notice is, which is the
	// difference between "no time left" and "there was never any".
	if got := graceRemaining(0, 6*time.Hour, 6*time.Hour); got != 0 {
		t.Errorf("a window of 0 leaves %s; there was nothing to spend", got)
	}
}

// TestTheTimeLeftIsStatedInWholeSeconds is the sentence the ask says with: a window with
// three tenths of a second left is a run that has one second, not a run that has none.
// Rounding to the nearest is what makes "stopped in 0s" appear in the middle of a
// request to use the time you have.
func TestTheTimeLeftIsStatedInWholeSeconds(t *testing.T) {
	for _, tt := range []struct {
		name string
		left time.Duration
		want time.Duration
	}{
		{"a whole window", 3 * time.Minute, 3 * time.Minute},
		{"three tenths of a second", 300 * time.Millisecond, time.Second},
		{"a second and a half", 1500 * time.Millisecond, 2 * time.Second},
		{"exactly a second", time.Second, time.Second},
		{"nothing", 0, 0},
		{"less than nothing", -time.Minute, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := wholeSeconds(tt.left); got != tt.want {
				t.Errorf("wholeSeconds(%s) = %s, want %s", tt.left, got, tt.want)
			}
		})
	}
	// And the ask itself never says zero, however little is left: the number a run is
	// told is the one it has to work to.
	if p := gracePrompt(200 * time.Millisecond); strings.Contains(p, "stopped in 0s") {
		t.Errorf("the ask tells a run it has no time and asks it to use it:\n%s", p)
	}
	if p := gracePrompt(90 * time.Second); !strings.Contains(p, "stopped in 1m30s") {
		t.Errorf("the ask does not say how long is left:\n%s", p)
	}
}

// TestTheDeadlineSaysWhyItAskedForNothing is the four endings a person can tell apart
// only from the log line: the run is stopped and nothing was written to it, and any of
// four things can be why. The reason names the thing to act on, and the order says so -
// the setting a person can change comes before the facts the machine produced.
func TestTheDeadlineSaysWhyItAskedForNothing(t *testing.T) {
	for _, tt := range []struct {
		name    string
		window  time.Duration
		left    time.Duration
		filed   bool
		gone    bool
		want    string
		also    string
		notWant bool
	}{
		{
			name:   "there is a window left, so there is a reason to ask",
			window: 3 * time.Minute, left: 2 * time.Minute,
			notWant: true,
		},
		{
			name:   "a window turned off is somebody's decision in a config file",
			window: 0, left: 0,
			want: "agent.gracePeriod is 0s, which turns the window off",
		},
		{
			name:   "so is a negative one, and it is the first thing said of it",
			window: -time.Minute, left: -time.Minute,
			want: "agent.gracePeriod is -1m0s",
		},
		{
			name:   "the one thing the ask asks for has already happened",
			window: 3 * time.Minute, left: 3 * time.Minute, filed: true,
			want: "its results were already filed",
		},
		{
			name:   "the window was spent before the machine noticed",
			window: 3 * time.Minute, left: -90 * time.Second,
			want: "was spent",
			also: "1m30s before the deadline was even noticed",
		},
		{
			name:   "the container went first",
			window: 3 * time.Minute, left: 3 * time.Minute, gone: true,
			want: "its container had already gone",
		},
		{
			name:   "a gone container with results on the ticket is the good news first",
			window: 3 * time.Minute, left: 3 * time.Minute, filed: true, gone: true,
			want: "its results were already filed",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := whyNotAsked(tt.window, tt.left, tt.filed, tt.gone)
			if tt.notWant {
				if got != "" {
					t.Errorf("a run with a window left was told it is asked for nothing: %q", got)
				}
				return
			}
			if !strings.Contains(got, tt.want) {
				t.Errorf("the reason is %q, want it to say %q", got, tt.want)
			}
			if tt.also != "" && !strings.Contains(got, tt.also) {
				t.Errorf("the reason %q does not give the measure %q", got, tt.also)
			}
		})
	}
}

// fakePiMidTurnScript is a run that is in the middle of a turn when the deadline's ask
// comes, which is the only shape a run at its deadline is ever in. It answers a command
// written while a turn is open by the rule rpc mode holds: one that says how pi should
// queue it is taken, and one that says nothing is refused with "Agent is already
// processing". The turn the ask was delivered into ends when the test files the run's
// answer in $FAKE_PI_COMMANDS.done, and the fake then waits for the protocol's shutdown
// the way pi does. Every command it reads is appended to $FAKE_PI_COMMANDS, one per line.
const fakePiMidTurnScript = `#!/bin/sh
id_of() { printf '%s\n' "$1" | sed 's/.*"id":"\([^"]*\)".*/\1/'; }
read -r cmd
printf '%s\n' "$cmd" > "$FAKE_PI_COMMANDS"
printf '{"id":"%s","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}\n' "$(id_of "$cmd")"
printf '%s\n' '{"type":"agent_start"}'
while read -r cmd; do
  printf '%s\n' "$cmd" >> "$FAKE_PI_COMMANDS"
  id=$(id_of "$cmd")
  case "$cmd" in
    *streamingBehavior*)
      printf '{"id":"%s","type":"response","command":"prompt","success":true,"data":{"disposition":"queued"}}\n' "$id"
      ;;
    *)
      printf '{"id":"%s","type":"response","command":"prompt","success":false,"error":"Agent is already processing. Specify streamingBehavior to queue the message."}\n' "$id"
      continue
      ;;
  esac
  case "$id" in
    *-grace)
      i=0
      while [ ! -f "$FAKE_PI_COMMANDS.done" ] && [ "$i" -lt 200 ]; do
        sleep 0.05
        i=$((i+1))
      done
      printf '%s\n' '{"type":"agent_end"}' '{"type":"agent_settled"}'
      # The work is filed and the turn is over, so this run has nothing left to do and
      # leaves - which is what a run that answered the ask does, the protocol's close
      # having been written at its settle. A supervisor that stopped it anyway would be
      # describing an exit it gave as an exit the run had.
      exit 0
      ;;
  esac
done
exit 0
`

// fakePiRefusesEveryExtraCommandScript is the run that cannot take a second message at
// all - what pi does when there is nothing to queue into - and the turn in progress
// carries on regardless. A supervisor that treated the refusal as the end of the run
// would kill a working run for asking it a question; one that treated the write as the
// run being told would wait a window for an answer that was refused at the door.
const fakePiRefusesEveryExtraCommandScript = `#!/bin/sh
id_of() { printf '%s\n' "$1" | sed 's/.*"id":"\([^"]*\)".*/\1/'; }
read -r cmd
printf '%s\n' "$cmd" > "$FAKE_PI_COMMANDS"
printf '{"id":"%s","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}\n' "$(id_of "$cmd")"
printf '%s\n' '{"type":"agent_start"}'
while read -r cmd; do
  printf '%s\n' "$cmd" >> "$FAKE_PI_COMMANDS"
  printf '{"id":"%s","type":"response","command":"prompt","success":false,"error":"Cannot queue a message while compacting the session."}\n' "$(id_of "$cmd")"
done
exit 0
`

// fakePiHoldsItsTurnScript is a run working, plainly: it answers the prompt, starts a
// turn, and holds it open until the protocol closes stdin. It reads no further command,
// so the ask that reaches it is refused for want of an answer.
const fakePiHoldsItsTurnScript = `#!/bin/sh
read -r cmd
printf '%s\n' "$cmd" > "$FAKE_PI_COMMANDS"
printf '{"id":"'$FAKE_PI_ID'","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}\n'
printf '%s\n' '{"type":"agent_start"}'
# A run at work takes nothing else in until it has something to say: what is written is
# recorded and left unanswered, and the fake leaves when the protocol does.
while read -r cmd; do
  printf '%s\n' "$cmd" >> "$FAKE_PI_COMMANDS"
done
exit 0
`

// fakePiIgnoresTheAskScript is a run that is told and does not answer: it takes the
// deadline's request the way a mid-turn run takes one, says nothing, and outlives the
// signal - the shape of a model waiting on a call that never answers. The window is what
// ends this run, and the stop after it is what kills it.
const fakePiIgnoresTheAskScript = `#!/bin/sh
id_of() { printf '%s\n' "$1" | sed 's/.*"id":"\([^"]*\)".*/\1/'; }
read -r cmd
printf '%s\n' "$cmd" > "$FAKE_PI_COMMANDS"
printf '{"id":"%s","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}\n' "$(id_of "$cmd")"
printf '%s\n' '{"type":"agent_start"}'
read -r cmd
printf '%s\n' "$cmd" >> "$FAKE_PI_COMMANDS"
case "$cmd" in
  *streamingBehavior*)
    printf '{"id":"%s","type":"response","command":"prompt","success":true,"data":{"disposition":"queued"}}\n' "$(id_of "$cmd")"
    ;;
  *)
    printf '{"id":"%s","type":"response","command":"prompt","success":false,"error":"Agent is already processing."}\n' "$(id_of "$cmd")"
    ;;
esac
trap '' TERM
exec sleep 300
`

// fakePiGoneAtTheAskScript is a container that leaves at the moment it is asked: it
// answers the prompt, opens a turn, takes the deadline's message off the pipe and goes
// without answering it - pi crashing, or something outside the run taking it. The window
// has nobody left to wait for and the deadline has no container left to stop, which is
// what the timeout entry has to get right rather than recite its SIGTERM and kill.
const fakePiGoneAtTheAskScript = `#!/bin/sh
read -r cmd
printf '%s\n' "$cmd" > "$FAKE_PI_COMMANDS"
printf '{"id":"'$FAKE_PI_ID'","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}\n'
printf '%s\n' '{"type":"agent_start"}'
# The ask, read and left: no response to it, and no process for one to arrive in.
read -r cmd
printf '%s\n' "$cmd" >> "$FAKE_PI_COMMANDS"
exit 0
`

// fakePiNudgedThenAskedScript is a run that stopped once without submitting, was nudged
// into a second turn, and ran out of its clock inside that turn. It settles the first
// turn with nothing filed, takes the nudge as a turn of its own, and takes the deadline's
// request by the mid-turn rule; the second turn ends when the test files the answer.
const fakePiNudgedThenAskedScript = `#!/bin/sh
id_of() { printf '%s\n' "$1" | sed 's/.*"id":"\([^"]*\)".*/\1/'; }
ask() { printf '{"id":"%s","type":"response","command":"prompt","success":true,"data":{"disposition":"%s"}}\n' "$(id_of "$1")" "$2"; }
read -r cmd
printf '%s\n' "$cmd" > "$FAKE_PI_COMMANDS"
ask "$cmd" started
printf '%s\n' '{"type":"agent_start"}' '{"type":"agent_end"}' '{"type":"agent_settled"}'
read -r cmd
printf '%s\n' "$cmd" >> "$FAKE_PI_COMMANDS"
ask "$cmd" started
printf '%s\n' '{"type":"agent_start"}'
read -r cmd
printf '%s\n' "$cmd" >> "$FAKE_PI_COMMANDS"
case "$cmd" in
  *streamingBehavior*) ask "$cmd" queued ;;
  *) printf '{"id":"%s","type":"response","command":"prompt","success":false,"error":"Agent is already processing."}\n' "$(id_of "$cmd")" ;;
esac
i=0
while [ ! -f "$FAKE_PI_COMMANDS.done" ] && [ "$i" -lt 200 ]; do
  sleep 0.05
  i=$((i+1))
done
printf '%s\n' '{"type":"agent_end"}' '{"type":"agent_settled"}'
exit 0
`

// commandLog is a test's read of what a fake pi took from its stdin: one command per
// line, appended as it arrives.
type commandLog struct {
	path string
}

// reached tells whether a command containing want got to the fake, waiting up to d. It
// says nothing about the test - a caller that wants the failure reported asks the test
// itself - because it runs on the test's goroutine beside the run and may still be
// waiting when the test is over.
func (c commandLog) reached(want string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if data, err := os.ReadFile(c.path); err == nil && strings.Contains(string(data), want) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// lines is every command the fake took, in order.
func (c commandLog) lines(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(c.path)
	if err != nil {
		t.Fatalf("the fake pi kept no record of its stdin: %v", err)
	}
	s := strings.TrimSuffix(string(raw), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// askedRun runs the fixture's claimed task against a script standing in for pi until the
// run is over, with the deadline checked every interval so a test about a short deadline
// is a short test rather than a long one.
//
// The container's stop is a stub that ends the process the way docker.StopRun does -
// SIGTERM, then, still there after half a second, SIGKILL - because the tests that reach
// the end of a window need a run that had to be killed, and none of them wants a daemon.
// The count it answers is the point: a run that handed its work in and left is a run no
// stop was asked for.
//
// during, when set, runs beside the container. It is how a test says what the run hands
// in and at which moment: it is given the submission tracker the run reports into - the
// same one the SubmitResults tool claims through - and the fake's record of commands. It
// must not talk to t: it may still be running when the test is over.
//
// It answers the commands the fake took, how many stops the supervisor asked for, what
// the supervisor logged, and how long the run took end to end.
func askedRun(t *testing.T, cfg *OrcAiConfig, agent AgentSpec, wip, script string,
	interval time.Duration, during func(subs *submissions, cmds commandLog)) (
	cmds commandLog, stops int32, logged string, elapsed time.Duration) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "fake-pi.sh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cmds = commandLog{filepath.Join(t.TempDir(), "commands.jsonl")}
	t.Cleanup(func() { os.Remove(cmds.path + ".done") })

	subs := newSubmissions()

	loggedBuf := &safeBuffer{}
	oldLog := log.Writer()
	log.SetOutput(loggedBuf)
	t.Cleanup(func() { log.SetOutput(oldLog) })

	realRun, realStop := runContainer, stopRun
	t.Cleanup(func() { runContainer, stopRun = realRun, realStop })

	var stopsN atomic.Int32
	started := make(chan *exec.Cmd, 1) // run -> stop: the process to end

	stopRun = func(ctx context.Context, name string, _ time.Duration) (int64, error) {
		if n := stopsN.Add(1); n > 1 {
			// One stop per run is what the deadline promises. A second is a fault the
			// count reports, not something to signal twice.
			return 137, nil
		}
		select {
		case cmd := <-started:
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				return -1, err
			}
			// Still there after the grace - half a second here, the daemon's ten where
			// the stop really goes - so it is killed.
			select {
			case <-time.After(500 * time.Millisecond):
			case <-ctx.Done():
				return -1, ctx.Err()
			}
			if err := cmd.Process.Kill(); err != nil {
				return -1, err
			}
			return 137, nil
		case <-time.After(30 * time.Second):
			t.Errorf("the stop for %s found no process to end", name)
			return -1, fmt.Errorf("no process running for %s", name)
		}
	}

	runContainer = func(_ context.Context, spec docker.ContainerSpec, stdout, stderr io.Writer) (int64, error) {
		cmd := exec.Command("sh", path)
		cmd.Env = append(os.Environ(),
			"FAKE_PI_COMMANDS="+cmds.path,
			"FAKE_PI_ID="+rpcTestRun)
		in, err := cmd.StdinPipe()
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
		// The prompt and everything after it, and the close held until the supervisor
		// says nothing more is coming: the protocol's own shutdown, the way pi exits.
		go func() {
			io.Copy(in, spec.Stdin)
			in.Close()
		}()
		// The process ends on stdin's close when it took the hint, and by the kill when
		// it did not. Either way its code is the run's.
		err = cmd.Wait()
		outW.Close()
		<-streamed
		if ee, ok := err.(*exec.ExitError); ok {
			code := int64(ee.ExitCode())
			if code < 0 {
				code = 137 // ended by a signal, which is what the kill does
			}
			return code, nil
		}
		if err != nil {
			return -1, err
		}
		return 0, nil
	}

	deadlineChecksEvery(t, interval)

	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runAgent(context.Background(), cfg, agent, rpcTestRun, subs, wip,
			planFor(t, cfg, agent, rpcTestRun, wip))
	}()
	if during != nil {
		go during(subs, cmds)
	}
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("the run never finished")
	}
	elapsed = time.Since(start)

	return cmds, stopsN.Load(), loggedBuf.String(), elapsed
}

// commandFields is the part of a prompt command that says what it is: its id, and what
// pi was told to do with it if a turn was running.
type commandFields struct {
	ID                string `json:"id"`
	Type              string `json:"type"`
	Message           string `json:"message"`
	StreamingBehavior string `json:"streamingBehavior"`
}

func parsedCommand(t *testing.T, line string) commandFields {
	t.Helper()
	var got commandFields
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("the command is not json: %v\n%s", err, line)
	}
	return got
}

// TestRunAgentAsksAMidTurnRunAndHandsItsAnswerToTheNextStage is the ticket in one run:
// a run still working at its deadline is asked - in the form a run in the middle of a
// turn can actually take, which is a queued message rather than a bare prompt - and what
// it hands in inside the window becomes its result. The run said the work is finished,
// so the workflow gets its say and the ticket moves on, even though the run ended with
// the deadline rather than with a turn.
func TestRunAgentAsksAMidTurnRunAndHandsItsAnswerToTheNextStage(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	agent.Next = map[string]string{"review": ""}
	cfg.Agents["review"] = AgentSpec{Provider: "p", Model: "m"}
	timeout := 300 * time.Millisecond
	agent.Timeout = &timeout
	// A window long enough that it is the run that ends it, not the clock.
	withWindow(t, cfg, 20*time.Second)

	cmds, stops, logged, _ := askedRun(t, cfg, agent, wip, fakePiMidTurnScript, 10*time.Millisecond,
		func(subs *submissions, cmds commandLog) {
			if !cmds.reached(rpcTestRun+gracePromptSuffix, 20*time.Second) {
				return
			}
			subs.take(rpcTestRun, true)
			os.WriteFile(cmds.path+".done", []byte("answered\n"), 0o644)
		})

	// The ask went out, and it went out as a message pi takes while a turn is running.
	// A bare prompt at this moment is refused - "Agent is already processing" - and a
	// refused ask is a run that was never asked anything.
	lines := cmds.lines(t)
	if len(lines) != 2 {
		t.Fatalf("the fake took %d commands, want the prompt and the ask:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	ask := parsedCommand(t, lines[1])
	if ask.ID != rpcTestRun+gracePromptSuffix {
		t.Errorf("the ask is command %q, want %s: it is this run's ask, not a nudge", ask.ID, rpcTestRun+gracePromptSuffix)
	}
	if ask.StreamingBehavior != steerBehavior {
		t.Errorf("the ask carries streamingBehavior %q, want %q: mid-turn, that is the difference between queued and refused",
			ask.StreamingBehavior, steerBehavior)
	}
	if !strings.Contains(ask.Message, "SubmitResults") || !strings.Contains(ask.Message, "goal_completed false") {
		t.Errorf("the ask does not ask for what the ticket says to ask for:\n%s", ask.Message)
	}
	if !strings.Contains(ask.Message, "Start nothing new") {
		t.Errorf("the ask does not tell the run to start nothing new:\n%s", ask.Message)
	}

	// What the run handed in is treated as its result: the log says the window was
	// answered, and the deadline is a fact about the run rather than the end of it.
	if !strings.Contains(logged, "was asked and submitted inside the window") {
		t.Errorf("the log does not say the run answered the ask inside the window:\n%s", logged)
	}
	if !strings.Contains(logged, "handed in work after the deadline") {
		t.Errorf("the log does not say the work came late:\n%s", logged)
	}
	if strings.Contains(logged, "was stopped without being told") {
		t.Errorf("the run took the ask, and the log says it was never told:\n%s", logged)
	}
	if n := stops; n != 0 {
		t.Errorf("the supervisor asked for %d stop(s) of a run that answered and left", n)
	}

	// And the ticket moved on, which is what a finished run does whatever its exit code
	// says - the exit here is the deadline's, not the run's.
	active, blocked := cfg.Mailbox.Active, cfg.Mailbox.Blocked
	if !mailboxHas(active, rpcTestID+".md") {
		t.Fatalf("the ticket was not handed on to active/: blocked %v, active %v", listing(blocked), listing(active))
	}
	if got := ticketAgent(t, active, rpcTestID); got != "review" {
		t.Errorf("the ticket names %q, want review", got)
	}

	data, err := os.ReadFile(filepath.Join(active, rpcTestID+".md"))
	if err != nil {
		t.Fatal(err)
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the handed-on ticket does not parse: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %+v, want the one run", header.History)
	}
	h := header.History[0]
	if h.Timeout == 0 || !h.Late {
		t.Errorf("history entry = %+v, want the run recorded as both timed out and late", h)
	}
	if h.GoalCompleted != nil && !*h.GoalCompleted {
		t.Errorf("a run that said its work was finished left %v on the entry", *h.GoalCompleted)
	}
}

// TestRunAgentKeepsUnfinishedWorkOffTheWorkflow is the other half of the deadline's
// answer: a run that hands in work and says goal_completed false gets no workflow answer
// at all. `next` is not consulted, because the agent's own word is that the job is not
// done; the partial work is on the ticket, and the ticket stays in blocked for a person.
func TestRunAgentKeepsUnfinishedWorkOffTheWorkflow(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	agent.Next = map[string]string{"review": ""}
	cfg.Agents["review"] = AgentSpec{Provider: "p", Model: "m"}
	timeout := 300 * time.Millisecond
	agent.Timeout = &timeout
	withWindow(t, cfg, 20*time.Second)

	cmds, _, logged, _ := askedRun(t, cfg, agent, wip, fakePiMidTurnScript, 10*time.Millisecond,
		func(subs *submissions, cmds commandLog) {
			if !cmds.reached(rpcTestRun+gracePromptSuffix, 20*time.Second) {
				return
			}
			subs.take(rpcTestRun, false)
			os.WriteFile(cmds.path+".done", []byte("answered\n"), 0o644)
		})

	if !cmds.reached(rpcTestRun+gracePromptSuffix, 10*time.Millisecond) {
		t.Fatalf("the run was never asked:\n%s", logged)
	}

	active, blocked := cfg.Mailbox.Active, cfg.Mailbox.Blocked
	if mailboxHas(active, rpcTestID+".md") {
		t.Errorf("a run that said its work was unfinished was handed on anyway: active %v", listing(active))
	}
	if !mailboxHas(blocked, rpcTestID+".md") {
		t.Fatalf("the ticket is not in blocked for a person: %v", listing(blocked))
	}
	if got := ticketAgent(t, blocked, rpcTestID); got != "coder" {
		t.Errorf("the ticket names %q, want the agent that ran it", got)
	}
	if !strings.Contains(logged, "says its work is unfinished") {
		t.Errorf("the log does not say why nothing was handed on:\n%s", logged)
	}

	data, err := os.ReadFile(filepath.Join(blocked, rpcTestID+".md"))
	if err != nil {
		t.Fatal(err)
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the ticket does not parse: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %+v, want the one run", header.History)
	}
	h := header.History[0]
	if h.Timeout == 0 || !h.Late {
		t.Errorf("history entry = %+v, want the run recorded as both timed out and late", h)
	}
	if h.GoalCompleted == nil || *h.GoalCompleted {
		t.Errorf("history entry = %+v, want the run's own word that the work is unfinished", h)
	}
	if header.Decisions != 0 {
		t.Errorf("a ticket that was never routed on carries %d decisions, want none", header.Decisions)
	}
}

// TestRunAgentKeepsUnfinishedWorkOffTheWorkflowWithoutADeadline says the routing is the
// answer's and not the clock's: a run that ends inside its deadline having filed
// goal_completed false is held back exactly the same way. Nothing about the deadline
// makes an unfinished job look finished.
func TestRunAgentKeepsUnfinishedWorkOffTheWorkflowWithoutADeadline(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	agent.Next = map[string]string{"review": ""}
	cfg.Agents["review"] = AgentSpec{Provider: "p", Model: "m"}
	agent.Nudges = -1
	timeout := 4 * time.Hour
	agent.Timeout = &timeout
	withWindow(t, cfg, 10*time.Second)

	subs := newSubmissions()
	if !subs.take(rpcTestRun, false) {
		t.Fatal("the first submission is never refused")
	}
	runAgainstFakePi(t, cfg, agent, wip, mustFakePiScript(t, fakePiScript), subs, "")

	active, blocked := cfg.Mailbox.Active, cfg.Mailbox.Blocked
	if mailboxHas(active, rpcTestID+".md") {
		t.Errorf("unfinished work was handed on: active %v", listing(active))
	}
	if !mailboxHas(blocked, rpcTestID+".md") {
		t.Fatalf("the ticket is not in blocked: %v", listing(blocked))
	}
	data, err := os.ReadFile(filepath.Join(blocked, rpcTestID+".md"))
	if err != nil {
		t.Fatal(err)
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the ticket does not parse: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %+v, want one entry", header.History)
	}
	h := header.History[0]
	if h.Timeout != 0 || h.Late {
		t.Errorf("history entry = %+v, want a run that never reached its deadline", h)
	}
	if h.GoalCompleted == nil || *h.GoalCompleted {
		t.Errorf("history entry = %+v, want the run's word that the work is unfinished", h)
	}
}

// TestRunAgentStopsARunThatIgnoresTheAskWhenTheWindowEnds is the window's other end: a
// run that was told and said nothing is stopped when the window runs out, once, with the
// stop a hung run needs - and the timeout entry says it was asked, which is what tells
// this run from one the clock took without a word.
func TestRunAgentStopsARunThatIgnoresTheAskWhenTheWindowEnds(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	timeout := 300 * time.Millisecond
	window := time.Second
	agent.Timeout = &timeout
	withWindow(t, cfg, window)

	cmds, stops, logged, elapsed := askedRun(t, cfg, agent, wip, fakePiIgnoresTheAskScript,
		10*time.Millisecond, nil)

	lines := cmds.lines(t)
	if len(lines) != 2 {
		t.Fatalf("the fake took %d commands, want the prompt and the ask:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	if got := parsedCommand(t, lines[1]).StreamingBehavior; got != steerBehavior {
		t.Errorf("the ask carries streamingBehavior %q, want %q", got, steerBehavior)
	}

	if !strings.Contains(logged, "was asked and handed in nothing: the window ran out") {
		t.Errorf("the log does not say the window ran out on a run that was told:\n%s", logged)
	}
	// The window is measured from the deadline, so the run is gone a window after it and
	// not two windows after: plus the stop's own half second, which the kill of a script
	// that ignores SIGTERM costs.
	if want := timeout + window; elapsed < want {
		t.Errorf("the run ended after %s, before its deadline and window %s", elapsed, want)
	}
	if elapsed > timeout+window+5*time.Second {
		t.Errorf("the run took %s; the window did not end it", elapsed)
	}
	if stops != 1 {
		t.Errorf("the supervisor asked for %d stops, want exactly one for a run that outstayed its window", stops)
	}

	data, err := os.ReadFile(filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md"))
	if err != nil {
		t.Fatalf("the ticket did not come back to blocked: %v", err)
	}
	s := string(data)
	if !strings.Contains(s, "# "+timeoutAuthor+" - "+rpcTestRun) {
		t.Errorf("no %s entry under the run:\n%s", timeoutAuthor, s)
	}
	// The entry says the run was given its window and let it go - and says it in whole
	// seconds, since it is a number a person reads.
	if !strings.Contains(s, "It was asked at the deadline to submit what it had within 1s") {
		t.Errorf("the entry does not say the run was asked:\n%s", s)
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %+v, want the one run", header.History)
	}
	if h := header.History[0]; h.Timeout != timeout || h.Late {
		t.Errorf("history entry = %+v, want a timeout with no work handed in", h)
	}
}

// TestRunAgentStopsAtOnceWhenTheRunWasNeverTold is the refusal. The window is there for
// an answer to the request, so a request that was refused at the door ends the waiting
// rather than starting it: the run is stopped when its deadline says, not a window later,
// and nothing on the ticket claims it was asked - because it wasn't.
func TestRunAgentStopsAtOnceWhenTheRunWasNeverTold(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	timeout := 300 * time.Millisecond
	agent.Timeout = &timeout
	// A window deliberately long: if a refusal were taken for the start of a window,
	// this test would sit in it and say so by being slow.
	withWindow(t, cfg, 30*time.Second)

	_, stops, logged, elapsed := askedRun(t, cfg, agent, wip, fakePiRefusesEveryExtraCommandScript,
		10*time.Millisecond, nil)

	if !strings.Contains(logged, "the ask was refused") {
		t.Errorf("the log does not say the ask was refused:\n%s", logged)
	}
	if strings.Contains(logged, "was asked and") {
		t.Errorf("the log says a refused ask asked something:\n%s", logged)
	}
	if strings.Contains(logged, "handed in work after the deadline") {
		t.Errorf("nothing was handed in, and the log says work came late:\n%s", logged)
	}
	// The deadline, the stop's own half second, and nothing resembling a window.
	if elapsed > 10*time.Second {
		t.Errorf("the run took %s: a refusal opened the window it was meant to close", elapsed)
	}
	if stops != 1 {
		t.Errorf("the supervisor asked for %d stops, want the one the deadline owes", stops)
	}

	data, err := os.ReadFile(filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md"))
	if err != nil {
		t.Fatalf("the ticket did not come back to blocked: %v", err)
	}
	s := string(data)
	if !strings.Contains(s, "# "+timeoutAuthor+" - "+rpcTestRun) {
		t.Errorf("a run that never handed anything in has no timeout entry:\n%s", s)
	}
	if strings.Contains(s, "It was asked at the deadline") {
		t.Errorf("the entry claims the run was asked, and it was refused:\n%s", s)
	}
}

// TestRunAgentDoesNotAskARunWhoseResultsAreAlreadyFiled: the ask asks for one thing, and
// a run that has already done it is not asked again. Asking would add a second entry to
// the ticket for the same work, and credit a submission that arrived on its own with
// being an answer to a request the run never needed.
func TestRunAgentDoesNotAskARunWhoseResultsAreAlreadyFiled(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	timeout := 400 * time.Millisecond
	agent.Timeout = &timeout
	withWindow(t, cfg, 20*time.Second)

	cmds, stops, logged, _ := askedRun(t, cfg, agent, wip, fakePiHoldsItsTurnScript, 10*time.Millisecond,
		func(subs *submissions, cmds commandLog) {
			// Filed at once, well inside the deadline: the run is still working when the
			// clock runs out, and its results are already on the ticket.
			subs.take(rpcTestRun, true)
		})

	if lines := cmds.lines(t); len(lines) != 1 {
		t.Fatalf("the fake took %d commands, want only the prompt - a run whose work is filed is not asked again:\n%s",
			len(lines), strings.Join(lines, "\n"))
	}
	if !strings.Contains(logged, "its results were already filed") {
		t.Errorf("the log does not say why nothing was asked:\n%s", logged)
	}
	// The work was in before the deadline, so it is not late work; the run did time out.
	if strings.Contains(logged, "handed in work after the deadline") {
		t.Errorf("work filed before the deadline is called late:\n%s", logged)
	}
	if stops != 1 {
		t.Errorf("the supervisor asked for %d stops, want the one the deadline owes a run still working", stops)
	}

	data, err := os.ReadFile(filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md"))
	if err != nil {
		t.Fatalf("the ticket did not come back to blocked: %v", err)
	}
	if strings.Contains(string(data), "# "+timeoutAuthor+" - "+rpcTestRun) {
		t.Errorf("a run whose results are on the ticket has no timeout entry to write:\n%s", data)
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %+v, want the one run", header.History)
	}
	if h := header.History[0]; h.Timeout == 0 || h.Late {
		t.Errorf("history entry = %+v, want a timed-out run with its work filed in time", h)
	}
}

// TestRunAgentAsksAtTheDeadlineAfterANudge is the two messages kept in order. A run that
// stopped without submitting is nudged into another turn; that turn runs out its clock;
// the ask then goes out, and nothing else does. A run told to hand in what it has and
// then told to "continue it" has been told two opposite things down one pipe.
func TestRunAgentAsksAtTheDeadlineAfterANudge(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	timeout := 400 * time.Millisecond
	agent.Timeout = &timeout
	agent.Nudges = 2 // more than enough, so it is the deadline that ends the asking
	withWindow(t, cfg, 20*time.Second)

	cmds, _, logged, _ := askedRun(t, cfg, agent, wip, fakePiNudgedThenAskedScript, 10*time.Millisecond,
		func(subs *submissions, cmds commandLog) {
			if !cmds.reached(rpcTestRun+gracePromptSuffix, 20*time.Second) {
				return
			}
			subs.take(rpcTestRun, true)
			os.WriteFile(cmds.path+".done", []byte("answered\n"), 0o644)
		})

	lines := cmds.lines(t)
	if len(lines) != 3 {
		t.Fatalf("the fake took %d commands, want the prompt, one nudge and the ask:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	wantIDs := []string{rpcTestRun, rpcTestRun + "-nudge-1", rpcTestRun + gracePromptSuffix}
	wantBehavior := []string{"", followUpBehavior, steerBehavior}
	for i, line := range lines {
		c := parsedCommand(t, line)
		if c.ID != wantIDs[i] {
			t.Errorf("command %d is %q, want %q", i+1, c.ID, wantIDs[i])
		}
		if c.StreamingBehavior != wantBehavior[i] {
			t.Errorf("command %d (%s) carries streamingBehavior %q, want %q", i+1, c.ID, c.StreamingBehavior, wantBehavior[i])
		}
	}
	// The run reached the ask, answered it, and its answer is its result.
	if !strings.Contains(logged, "was asked and submitted inside the window") {
		t.Errorf("the log does not say the nudged run answered the ask:\n%s", logged)
	}
	if !strings.Contains(logged, "handed in work after the deadline") {
		t.Errorf("the answer came after the deadline and the log does not say so:\n%s", logged)
	}
}

// TestRunAgentStopsWithoutAskingWhenTheDeadlineWasMissed is the suspended machine, end to
// end. The clock is checked on an interval, so a deadline that passed while nothing was
// looking is noticed a whole interval late - and the window belongs to the deadline, so
// by then there is none of it left. The run is stopped where a run with the window off
// would be, and the log says the machine, not the run, spent the time.
func TestRunAgentStopsWithoutAskingWhenTheDeadlineWasMissed(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	// The interval belongs to the deadline's own check, which takes the shorter of the two:
	// a deadline checked once a second is a deadline noticed up to a second late, and a
	// window of a tenth of a second cannot survive that.
	timeout := 1500 * time.Millisecond
	agent.Timeout = &timeout
	withWindow(t, cfg, 100*time.Millisecond)

	// Checked once a second against a deadline of a second and a half: the check at 1s
	// finds nothing passed, and the one at 2s finds a deadline 500ms gone - five times
	// the window this run was given, so none of it is left to ask in.
	cmds, stops, logged, _ := askedRun(t, cfg, agent, wip, fakePiHoldsItsTurnScript,
		time.Second, nil)

	if lines := cmds.lines(t); len(lines) != 1 {
		t.Fatalf("the fake took %d commands, want only the prompt:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	if !strings.Contains(logged, "was spent") {
		t.Errorf("the log does not say the window was spent before the deadline was noticed:\n%s", logged)
	}
	if stops != 1 {
		t.Errorf("the supervisor asked for %d stops, want the one the deadline owes", stops)
	}

	data, err := os.ReadFile(filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md"))
	if err != nil {
		t.Fatalf("the ticket did not come back to blocked: %v", err)
	}
	s := string(data)
	if !strings.Contains(s, "# "+timeoutAuthor+" - "+rpcTestRun) {
		t.Errorf("no %s entry under the run:\n%s", timeoutAuthor, s)
	}
	if strings.Contains(s, "It was asked at the deadline") {
		t.Errorf("the entry says the run was asked, and there was no window left to ask in:\n%s", s)
	}
}

// TestRunAgentStopsNothingWhenTheContainerGoesBeforeItAnswers is the same rule seen from
// the run: a container that leaves with the ask unread leaves nothing for the window to
// wait on and nothing for the deadline to stop. What it must not do is recite the stop it
// never made - a person reading for a kill in a log with no kill in it finds nothing and
// concludes the machine did not notice, when the run left on its own.
func TestRunAgentStopsNothingWhenTheContainerGoesBeforeItAnswers(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	timeout := 300 * time.Millisecond
	agent.Timeout = &timeout
	// A window nobody is left to use: the test is that it is not waited on.
	withWindow(t, cfg, 20*time.Second)

	cmds, stops, logged, elapsed := askedRun(t, cfg, agent, wip, fakePiGoneAtTheAskScript,
		10*time.Millisecond, nil)

	// The ask went out - the container was there for it - and its going is what ended the
	// waiting, which is why the log says so instead of the window running out.
	if lines := cmds.lines(t); len(lines) != 2 {
		t.Fatalf("the fake took %d commands, want the prompt and the ask:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	if !strings.Contains(logged, "was asked and handed in nothing: its container went before it answered the ask") {
		t.Errorf("the log does not say the container went with the ask unread:\n%s", logged)
	}
	if elapsed > 5*time.Second {
		t.Errorf("the run took %s: a window waited on a container that had left", elapsed)
	}
	if stops != 0 {
		t.Errorf("the supervisor asked for %d stops of a container that had already left", stops)
	}

	data, err := os.ReadFile(filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md"))
	if err != nil {
		t.Fatalf("the ticket did not come back to blocked: %v", err)
	}
	s := string(data)
	if !strings.Contains(s, "Its container had already gone") {
		t.Errorf("the entry does not say the container was gone:\n%s", s)
	}
	if strings.Contains(s, "stopped with SIGTERM") {
		t.Errorf("the entry describes a stop that never happened:\n%s", s)
	}
	// The ask was written and never answered, so the entry does not claim the run was
	// told: pi never took the message at all.
	if strings.Contains(s, "It was asked at the deadline") {
		t.Errorf("the entry claims the run was asked, and pi never answered the ask:\n%s", s)
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %+v, want the one run", header.History)
	}
	if h := header.History[0]; h.Timeout == 0 {
		t.Errorf("history entry = %+v, want the deadline recorded against a run that outlived it", h)
	}
}

// TestRunAgentKeepsTheGraceWindowOutOfTheWayWhenTheRunEndsOnTime is the promise the
// feature makes to every run that behaves: a window that is configured and never needed.
// A run that submits and leaves inside its deadline is not asked anything, not stopped,
// and not held for a second longer than it took.
func TestRunAgentKeepsTheGraceWindowOutOfTheWayWhenTheRunEndsOnTime(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	timeout := 4 * time.Hour
	agent.Timeout = &timeout
	withWindow(t, cfg, 30*time.Second)

	var stops atomic.Int32
	realStop := stopRun
	stopRun = func(context.Context, string, time.Duration) (int64, error) {
		stops.Add(1)
		return 137, nil
	}
	t.Cleanup(func() { stopRun = realStop })

	subs := newSubmissions()
	if !subs.take(rpcTestRun, true) {
		t.Fatal("the first submission is never refused")
	}
	start := time.Now()
	_, commands := runAgainstFakePi(t, cfg, agent, wip, mustFakePiScript(t, fakePiScript), subs, "")
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("a run that finished on time took %s with a window configured", elapsed)
	}

	raw, err := os.ReadFile(commands)
	if err != nil {
		t.Fatalf("the fake pi kept no record of its stdin: %v", err)
	}
	if n := len(strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")); n != 1 {
		t.Errorf("the fake took %d commands, want only the prompt:\n%s", n, raw)
	}
	if n := stops.Load(); n != 0 {
		t.Errorf("the supervisor asked for %d stops of a run that ended on its own", n)
	}
	data, err := os.ReadFile(filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md"))
	if err != nil {
		t.Fatalf("the ticket did not come back to blocked: %v", err)
	}
	if strings.Contains(string(data), "# "+timeoutAuthor) {
		t.Errorf("a run that finished on time has no timeout entry:\n%s", data)
	}
}

// TestARefusedNudgeEndsNothing is the protocol rule the deadline's ask depends on: a
// prompt command refused mid-turn is one message the run did not take, and the run goes
// on. Were a refusal of any command the end of the run, the ask would be the thing that
// killed the run it was written to save.
func TestARefusedNudgeEndsNothing(t *testing.T) {
	events := `{"id":"` + rpcTestRun + `","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}
{"type":"agent_start"}
{"id":"` + rpcTestRun + gracePromptSuffix + `","type":"response","command":"prompt","success":false,"error":"Cannot queue a message while compacting the session."}
{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"still working"}]}}
{"type":"agent_end"}
{"type":"agent_settled"}
`
	var settled []bool
	var answers []promptAnswer
	out := &safeBuffer{}
	if err := render(strings.NewReader(events), out, false, false, rpcTestRun,
		func(s bool) { settled = append(settled, s) },
		func(a promptAnswer) { answers = append(answers, a) }); err != nil {
		t.Fatalf("render: %v", err)
	}

	// The run settled once, at the end, and the refusal did not settle it.
	if len(settled) != 1 || !settled[0] {
		t.Errorf("the run was told it was over %v, want once and settled", settled)
	}
	// Both answers were handed on, each keyed by the command it answers.
	if len(answers) != 2 {
		t.Fatalf("the supervisor heard %d answers, want the run's own and the ask's", len(answers))
	}
	if answers[0].ID != rpcTestRun || !answers[0].OK || answers[0].Note != "started" {
		t.Errorf("the first answer = %+v, want %q accepted as started", answers[0], rpcTestRun)
	}
	if answers[1].ID != rpcTestRun+gracePromptSuffix || answers[1].OK {
		t.Errorf("the second answer = %+v, want the ask refused", answers[1])
	}
	// And the refusal is still a thing a person sees in the log.
	if !strings.Contains(out.String(), "prompt rejected: Cannot queue a message") {
		t.Errorf("the refusal is not in the run log:\n%s", out)
	}
}

// TestTheRunOwnRefusalStillEndsIt is the half that must not change: a prompt refused
// before anything started is a run that never was, and there is nothing to wait for.
func TestTheRunOwnRefusalStillEndsIt(t *testing.T) {
	events := `{"id":"` + rpcTestRun + `","type":"response","command":"prompt","success":false,"error":"Model not found: p/m"}
`
	var settled []bool
	out := &safeBuffer{}
	if err := render(strings.NewReader(events), out, false, false, rpcTestRun,
		func(s bool) { settled = append(settled, s) }, nil); err != nil {
		t.Fatalf("render: %v", err)
	}
	if len(settled) != 1 || settled[0] {
		t.Errorf("the run was told it was over %v, want once and not settled", settled)
	}
}

// mustFakePiScript writes a script for runAgainstFakePi, which takes a path.
func mustFakePiScript(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-pi.sh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}
