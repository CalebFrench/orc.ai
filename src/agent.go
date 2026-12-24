package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
	"github.com/moby/moby/api/types/mount"
)

// runContainer is how a run is started and waited on: one container, the
// prompt command on stdin, the event stream out on stdout, the exit code at
// the end. The spec carries the id of the container the capacity reservation
// made for this run, and that is the one it starts; see planRun.
//
// A test replaces it with a process that speaks pi's rpc protocol,
// so a run can be driven without a docker daemon; the framing, the rendering
// and the history all run the same either way.
var runContainer = docker.RunContainer

// stopRun is how a run that has passed its deadline is stopped: docker.StopRun
// is the answer - SIGTERM, then SIGKILL after the grace - and the same call a
// cancelled run will make. A test replaces it with the stop of whatever stands
// in for the container.
var stopRun = docker.StopRun

// defaultRunDeadlineCheck is how often a running container is asked whether it has
// outlived its deadline.
//
// It is the whole of the bound on how late a stop can be, and it is a bound rather
// than a timer set for the deadline itself because a timer is the wrong clock for
// the promise. Go's timers run on the monotonic clock, which does not advance while
// the machine is suspended, so a timer armed for four hours does not fire for four
// hours of *awake* time however long the lid stayed shut - and the timer that would
// notice the deadline is delayed by the very suspend that delayed the deadline.
// Checking the wall clock on an interval costs one late check instead, and the one
// check a machine wakes to reads all the missing time at once.
const defaultRunDeadlineCheck = 10 * time.Second

// runClock is the clock a run's elapsed time is read from and runDeadlineCheck how
// often a running container is asked whether it has outlived its deadline. A
// deadline made by newRunDeadline takes both from here, which is how a test lives a
// run's four hours in a second: it hands the deadline a clock that jumps and
// shortens the interval to what it is willing to wait on. Both are vars for the same
// reason runContainer and stopRun are. There is no way to suspend a machine from a
// test.
var (
	runClock         = time.Now
	runDeadlineCheck = defaultRunDeadlineCheck
)

// runDeadline is one run's deadline, measured in wall clock time.
//
// agents.<name>.timeout is a promise about elapsed time, and the elapsed time a
// person means is the one the clock on the wall counts - including the hours the
// machine spent asleep. A time.Timer cannot keep that promise, because the
// monotonic clock it runs on stops when the machine does; a comparison can. So
// the deadline records where the run started and asks, every runDeadlineCheck,
// whether the wall clock has moved that far past it.
//
// Because the comparison is against a reading rather than against accumulated
// ticks, the interval says nothing about what is measured: a suspend delays the
// ticker along with everything else on the machine, and the first check after it
// wakes sees the whole of the missing span and ends the run.
type runDeadline struct {
	// start is when the run's container started, stripped of the monotonic
	// reading time.Now carries. The stripping is the whole of the trick: two
	// times that both carry a monotonic reading are subtracted on that reading,
	// which ignores the suspended hours, while a time that carries none is
	// subtracted on the wall clock, which does not.
	start time.Time

	// timeout is the budget the run was given, agents.<name>.timeout.
	timeout time.Duration

	// now is the clock the elapsed is read from and interval how often the check
	// is made. A deadline made by newRunDeadline takes both from the package
	// variables of the same purpose, which is how a test hands it a clock that
	// jumps six hours between two checks and watches the deadline fire on the
	// next one rather than the one after that. The interval is never longer than
	// the deadline, so the bound on a late stop is never longer than the budget it
	// is bounding.
	now      func() time.Time
	interval time.Duration
}

// newRunDeadline records where the run starts and gives the deadline that runs
// from there. The reading is the wall clock's, so everything the finished run is
// measured against - the history's start as much as the deadline - counts the same
// elapsed time, and the elapsed a person reads is the elapsed that stopped it.
func newRunDeadline(timeout time.Duration) runDeadline {
	// The check interval is the bound on how late a stop can be, so a deadline
	// shorter than the interval is checked on the deadline instead: a run given
	// three seconds is not one that gets to keep going for ten. A configured
	// interval of no use - zero or negative, which only a test can arrange - falls
	// back to the default here rather than panicking in time.NewTicker, which is
	// the one place the interval is checked, since a deadline made here is the only
	// kind a run gets.
	interval := runDeadlineCheck
	if interval <= 0 {
		interval = defaultRunDeadlineCheck
	}
	if timeout > 0 && timeout < interval {
		interval = timeout
	}
	return runDeadline{
		start:    runClock().Round(0),
		timeout:  timeout,
		now:      runClock,
		interval: interval,
	}
}

// check reads the deadline against the clock: the run's elapsed, and whether that is
// at or past the deadline. It is a function of the deadline's own clock rather than
// of time.Now at the point of comparison, so a test can hand it a clock that jumps
// an hour and see the deadline fire.
//
// The reading is stripped of any monotonic clock reading it came with. Two times
// that each carry one are subtracted on those readings, and that is the arithmetic
// that stops when the machine does; a subtraction with at least one side stripped
// is the wall clock's. newRunDeadline strips the start, and stripping the reading
// here as well means the comparison is the wall clock's however a deadline was put
// together - which matters, because nothing in a test can tell a machine that spent
// the night asleep from one that was never closed, a fake clock's monotonic reading
// advancing along with its wall one. All a test can decide is what the check does
// with the elapsed it is handed; this is what makes the elapsed be the right one.
func (d runDeadline) check() (time.Duration, bool) {
	elapsed := d.now().Round(0).Sub(d.start)
	return elapsed, elapsed >= d.timeout
}

// watch makes that check every interval until it says the deadline has passed,
// calls fire once with the elapsed at that check, and returns.
//
// It returns without calling fire when over closes first: a run that ended on its
// own is a run no deadline has anything to say about, and it is the run's own end,
// not the interval, that stops the checking.
//
// There is one deadline per run. Nothing re-arms this - not a nudge, not a line of
// output, not a submission - so fire happens at most once, on this goroutine, which
// is where the run's container gets stopped.
func (d runDeadline) watch(over <-chan struct{}, fire func(elapsed time.Duration)) {
	tick := time.NewTicker(d.interval)
	defer tick.Stop()
	for {
		select {
		case <-over:
			return // the run ended on its own: there is nothing left to stop
		case <-tick.C:
			if elapsed, passed := d.check(); passed {
				fire(elapsed)
				return
			}
		}
	}
}

// runPlan is what one run is going to be, worked out before the ticket is claimed:
// the container's spec, the tree mounted at /work and the prompt that goes into it.
//
// It is a step of its own because of how the machine's capacity is taken: the slot
// is a container, reserved with a docker create that has to happen before the claim
// so that a task waiting for room stays a bare <id>.md file. Everything a create
// needs - the mounts, the labels, the environment, the prompt the run will be
// handed - is therefore settled while the task is still unclaimed, and the plan is
// how it reaches the run.
type runPlan struct {
	spec       docker.ContainerSpec
	workSource string
	prompt     string

	// giveBack hands the reserved slot back to the machine. The claim sets it when it
	// has created this run's container, and runAgent defers it, because a run that
	// gives up between that create and the start would otherwise leave a created
	// container holding one of agent.max's slots for ever with nothing in the log
	// pointing at it.
	//
	// Nil means nothing was reserved: a plan made by hand in a test, or one whose
	// caller never got as far as the reservation.
	giveBack func()
}

// planRun works that plan up, or says why there is none. Every agent gets the
// task's worktree at /work - <git.worktreeDir>/<task id> on a branch named after it -
// and workMode decides only whether that mount is writable.
//
// The prompt is rendered first, before git is asked for anything: a template the config
// got wrong fails every ticket in the mailbox the same way, and finding that out should
// cost the reading of a ticket rather than a worktree and a branch apiece. The tree and
// the repository come next, since the spec wants both in hand along with the prompt.
//
// A ticket with two problems is reported for the one it hits first, so the order is worth
// knowing: a ticket whose template will not render and whose project is missing stays bare
// for as long as the config is broken, and goes to the blocked directory - where its own
// defect belongs - once the template renders again.
//
// A plan that cannot be made is a run that must not start, and the reason goes
// where a person will find it: git's reason for a worktree that cannot be cut, and
// for a mount whose source is missing, the ticket goes back to the blocked
// directory, the same handback the mailbox makes for a task that names no agent.
// A prompt that will not render leaves the ticket where it is, as it always has:
// the file is fine, the template is not, and the next tick will fail the same way until
// somebody edits the config - which is why that reason goes through failures rather than
// straight to the log.
//
// What a plan costs a ticket that never runs is worth writing down, since the plan is
// made before the claim: a ticket that plans and then finds no machine to run on keeps
// its bare name and its new worktree, and the branch was cut when the ticket was first
// attempted rather than when a run of it began. That tree is the ticket's own and not
// stale, so nothing should sweep it as left behind: worktreeFor picks it up on the next
// attempt, and the run writes in the same tree it was planned for.
//
// It costs a docker create's worth of thinking and no io to the daemon: the worktree
// is made here, on the host, and the reservation is the caller's to make or hand
// back.
func planRun(cfg *OrcAiConfig, agent AgentSpec, run, taskPath string, failures *planFailures) (runPlan, bool) {
	exts := cfg.Mailbox.TaskExt
	id := task.Stem(taskPath, exts)

	// blocked is the handback a run that cannot be given its tree makes: the reason
	// to the log, the ticket where a person looks for it.
	blocked := func(err error) {
		log.Printf("agent[%s]: %v", id, err)
		if _, err := moveTask(taskPath, cfg.Mailbox.Blocked, exts); err != nil {
			log.Printf("agent[%s]: %v", id, err)
		}
	}

	prompt, err := renderPrompt(cfg, agent, taskPath)
	if err != nil {
		// The ticket stays where it is: nothing about the file is wrong, and a later tick
		// may find a config that renders. failures keeps that retry from being a line per
		// tick per ticket.
		failures.say(id, err)
		return runPlan{}, false
	}

	repo, workSource, err := workSourceFor(cfg, agent, id)
	if err != nil {
		blocked(err)
		return runPlan{}, false
	}

	spec, err := containerSpec(cfg, agent, run, id, repo, workSource, prompt)
	if err != nil {
		// A mount that cannot be made is a run that does not start, like a worktree
		// that cannot be cut.
		blocked(err)
		return runPlan{}, false
	}
	failures.forget(id) // this ticket plans again, so a reason that comes back is news
	return runPlan{spec: spec, workSource: workSource, prompt: prompt}, true
}

// planFailures is the reason a ticket's plan could not be made, remembered per task.
//
// Two kinds of reason come through here. One sends the ticket to the blocked directory,
// which takes it out of the queue, so it is said once because there is no second tick
// that looks at that ticket again. The other leaves the ticket exactly where it is, and
// a prompt template the config got wrong is the one of those: it will not render on the
// next tick either, or the one after, and every ticket in the mailbox is asked in every
// walk now that a ticket which cannot start does not stop the walk. Said every time, that
// is a line per ticket per poll forever, for a condition only an edit to the config ends;
// said once per task and reason it is one line naming each ticket that is stuck, and a
// reason that changes is still news.
//
// Only the polling goroutine plans, so like waitLog it takes no lock.
type planFailures struct {
	said map[string]string // task id -> the reason last logged for it
}

func newPlanFailures() *planFailures {
	return &planFailures{said: map[string]string{}}
}

// say is the reason a plan could not be made, once per task and reason: the first "no"
// for this ticket names it, a repeat of the same reason says nothing new, and a reason
// that is not the one already said for this ticket is worth reading again. A nil
// planFailures logs every reason as it comes, which is what a caller that makes one plan
// and does not poll wants.
func (f *planFailures) say(id string, err error) {
	if f == nil {
		log.Printf("agent[%s]: %v", id, err)
		return
	}
	if f.said[id] == err.Error() {
		return
	}
	f.said[id] = err.Error()
	log.Printf("agent[%s]: %v", id, err)
}

// forget drops a ticket's last reason, so a plan that works now and fails again later is
// said again rather than swallowed as the one already in the log.
func (f *planFailures) forget(id string) {
	if f == nil {
		return
	}
	delete(f.said, id)
}

// runAgent runs one container for the claimed task file taskPath, using the agent
// named in its header. The prompt goes in over stdin as one rpc command,
// the run's output goes to
// <agent.logDir>/<task id>/<agent>-<run>.log or nowhere when agent.logDir is unset,
// and progress and failures go to stderr. When the container finishes runAgent
// returns and the server keeps running.
//
// The run has a deadline, agents.<name>.timeout, from when the container starts
// to the end of the whole run, nudges included, measured in wall clock time so
// the hours the machine spent suspended count against it as the hours they took.
// A run that passes it is stopped - SIGTERM, then killed after the grace - and the
// task is told it timed out with the elapsed the wall clock had reached, the slot
// and the ticket are let go, and the history records the run with the code the kill
// produced.
//
// What the run starts is plan, made by planRun before the ticket was claimed: the
// machine's capacity is reserved with a docker create of this very container, so
// its tree, its prompt and its spec are settled while the task is still a bare
// file. Everything here is the running of a container already made - except that a
// run which never gets that far hands the slot back, so a run that gives up on its
// own log file does not park one of agent.max's containers on the machine.
//
// The run is the middle phase: the task arrived already frozen, stamped and
// published as <id>.md.wip, and it leaves frozen again while the attempt is written
// to it, so the only writing that happens in the open is an agent's single
// submission.
func runAgent(ctx context.Context, cfg *OrcAiConfig, agent AgentSpec, run string, submissions *submissions, taskPath string, plan runPlan) {
	exts := cfg.Mailbox.TaskExt
	id := task.Stem(taskPath, exts)
	defer submissions.release(run)

	// The reservation is this run's to hand back until its container is being run.
	// Everything between here and that call is fallible - the prompt command, the run
	// log's path, its directory, the file itself - and a run that gives up on any of it
	// has to give back the slot its container is holding, since a created container
	// counts against agent.max on every server on this machine for as long as it is
	// there. runContainer's own cleanup takes the job over from the line below, and
	// removes the container whatever the run does with it.
	reachedContainer := false
	defer func() {
		if !reachedContainer && plan.giveBack != nil {
			plan.giveBack()
		}
	}()

	spec := plan.spec

	// The transport is rpc: pi is a long-lived client, and the run ends when the
	// process exits, so the process has to be told to exit. The protocol's orderly
	// shutdown is a close of stdin, and the stream is held open until the run is
	// over - agent_settled, or a response that refused the prompt and started no
	// run at all. The renderer, which is the only one that sees where the stream
	// is, closes the channel at that moment.
	// The stdin stream is ours to write to more than once: the prompt command now, and
	// a nudge later if the run stops without submitting. One record per line, so the
	// second one is read exactly as the first was - no new transport, nothing to
	// restart.
	stdinR, stdinW := io.Pipe()
	spec.Stdin = stdinR

	closeStdin := make(chan struct{})
	var closeOnce sync.Once
	closeNow := func() {
		closeOnce.Do(func() {
			close(closeStdin)
			stdinW.Close()
		})
	}
	spec.StdinClosed = closeStdin

	// One command goes now, on its own goroutine because a pipe write waits for the
	// reader and the container is not attached until runContainer is called.
	command, err := promptCommand(run, plan.prompt)
	if err != nil {
		log.Printf("agent[%s]: %v", id, err)
		return
	}
	go func() {
		if _, err := stdinW.Write(command); err != nil {
			log.Printf("agent[%s]: write the prompt command: %v", id, err)
		}
	}()

	// The deadline is armed where the container starts, below: it counts from that
	// moment, and a run that gives up on its log file before it has a container has
	// no run for a deadline to be measured over.

	// A run that stops without submitting gets told to carry on or submit, a bounded
	// number of times. The run is over when it has submitted, when the nudges are
	// spent, or when the prompt was refused - and then stdin is closed, which is how
	// pi is told nothing more is coming.
	//
	// How the run ended is what the verdict writes down, and the two ways that are
	// not a submission are told apart here: the nudges spent, or the prompt
	// refused, is the supervisor ending the run, and it is recorded as a stop; a
	// nudge write that fails is the container gone while the loop is still in it -
	// the run was stopped from outside, a cancel - and it is recorded as such. A
	// run a person stopped on purpose must not carry the
	// ended-without-submitting entry, so the reason the nudge went unsent is what
	// comes back, not only whether it was sent.
	nudges := 0
	endedByUs := false
	type nudgeOutcome int
	const (
		nudgeAsked  nudgeOutcome = iota // a nudge went out: the run is not over
		nudgeSpent                      // the nudges are spent, or the run submitted: the supervisor ends it
		nudgeFailed                     // the write failed: the container is gone, the run was stopped
	)
	nudge := func() nudgeOutcome {
		if submissions.has(run) || nudges >= agent.NudgeCount() {
			return nudgeSpent
		}
		nudges++
		cmd, err := promptCommand(fmt.Sprintf("%s-nudge-%d", run, nudges), nudgePrompt)
		if err != nil {
			log.Printf("agent[%s]: %v", id, err)
			return nudgeSpent
		}
		log.Printf("agent[%s]: run %s stopped without submitting; nudge %d of %d",
			id, run, nudges, agent.NudgeCount())
		if _, err := stdinW.Write(cmd); err != nil {
			// The write failed, so the container is gone: the run was stopped while
			// the loop was still in it. The failure is not a stop the supervisor
			// made, and it is what the verdict reads as a cancel.
			log.Printf("agent[%s]: nudge: %v", id, err)
			return nudgeFailed
		}
		return nudgeAsked
	}
	onRunOver := func(settled bool) {
		if settled {
			switch nudge() {
			case nudgeAsked:
				return // it is being asked to finish: the run is not over
			case nudgeSpent:
				endedByUs = true // the nudges are spent, or the run submitted: the run ends on its own terms
			}
			// nudgeFailed: the container is gone and the run was stopped from outside
		} else {
			endedByUs = true // the prompt was refused: no run started
		}
		closeNow()
	}

	logPath, err := runLogPath(cfg, id, agent.Name, run)
	if err != nil {
		log.Printf("agent[%s]: %v", id, err)
		return
	}

	out := io.Writer(io.Discard) // agent.logDir unset: run output is not saved
	if logPath != "" {
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			log.Printf("agent[%s]: %v", id, err)
			return
		}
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
	// runContainer writes into the other end of the pipe. Keeping stdout drained
	// continuously is what lets pi's own writes keep flowing: it honors pipe
	// backpressure, and a reader that stops can stall it.
	pr, pw := io.Pipe()
	defer pr.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer closeNow() // the stream ended without saying so: nothing more is coming
		if err := render(pr, out, cfg.Agent.ShowThinking, cfg.Agent.ShowEvents, onRunOver); err != nil {
			log.Printf("agent[%s]: render %s: %v", id, dest, err)
		}
	}()

	log.Printf("agent[%s]: /work from %s", id, plan.workSource)
	log.Printf("agent[%s]: running %s on a %d byte prompt (%s)", id, agent.Name, len(plan.prompt), dest)
	// From this line the container is runContainer's, cleanup included: the deferred
	// hand-back above stands down, because a container whose run has begun is removed
	// by the run that is ending, not twice over.
	reachedContainer = true

	// The deadline, from here - the container's start - to the end of the whole run:
	// nudges inside the run share it, so a nudge buys no fresh time, and the wall
	// clock, not the gap between lines and not the awake time the process has seen,
	// is what a run must stay inside. When it passes, the container is stopped and the
	// run's stdin is closed with it: a supervisor cannot nudge a container it has just
	// killed, and the nudge loop ends with the run.
	//
	// fired is closed, not sent on: the verdict reads it once the container is gone,
	// and the close is also what makes spent safe to read there - it is written on the
	// checking goroutine, before the close, and read only by a verdict that saw the
	// channel closed. spent is the elapsed at the stop, which is the elapsed the ticket
	// is told: on a machine that slept through part of the run it is more than the
	// deadline, and the entry says both.
	deadline := newRunDeadline(agent.RunTimeout())
	timeout := deadline.timeout
	start := deadline.start
	fired := make(chan struct{})
	over := make(chan struct{})
	defer close(over)
	var spent time.Duration
	go deadline.watch(over, func(elapsed time.Duration) {
		// Rounded to the second, the way every other elapsed this project prints for
		// a person is - and the way `orc.ai watch` prints start-to-end - so the
		// sentence in the ticket and the line in the watch report give one number
		// rather than 6h0m3.412s beside 6h0m3s. Rounding cannot make a run read
		// shorter than its budget, because the elapsed is only ever read here, at or
		// past the deadline.
		spent = elapsed.Round(time.Second)
		close(fired) // the verdict reads this: the check runs once and then is done
		log.Printf("agent[%s]: run %s passed its %s deadline after %s of wall clock; stopping the container", id, run, timeout, spent)
		stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*docker.StopGrace)
		defer stopCancel()
		if _, err := stopRun(stopCtx, run, docker.StopGrace); err != nil {
			log.Printf("agent[%s]: stop %s after the timeout: %v", id, run, err)
		}
		closeNow()
	})

	code, err := runContainer(ctx, spec, pw, os.Stderr)
	// The container is gone: the protocol's orderly shutdown goes now. A nudge
	// whose write is still out cannot block on a pipe nothing reads - it fails
	// instead, which is what the verdict reads as a cancel - and the run cannot
	// be left frozen behind a nudge that arrives after the kill. Whatever else
	// closed stdin first, the once makes this a no-op.
	closeNow()
	pw.Close() // EOF for the renderer, whatever happened to the container
	<-done

	// The verdict is the clock: the run outlived its deadline if it had passed by
	// the time the container was over, whatever the container's exit code says.
	// Reading fired closed is what licenses reading spent with it.
	timedOut := false
	select {
	case <-fired:
		timedOut = true
	default:
	}

	if err != nil {
		log.Printf("agent[%s]: container failed: %v", id, err)
	} else {
		log.Printf("agent[%s]: container exited with code %d", id, code)
	}
	// Held on to because the hand-off at the end reads it, by which time err is the
	// next statement's own again.
	runFailed := err != nil

	// A run that never submitted is a failure whatever the exit code says. A run
	// that talked and never filed exits 0, which is exactly how a lost run comes to
	// look like a finished one, so the task is told in the place a person reads.
	// A run that was stopped from outside - a cancel - is not a run that merely
	// stopped: the entry it gets says so, beside the timeout one, and the same
	// way the run's own completion path always writes, so a cancel is not a
	// second way a run ends and the ticket cannot be left frozen behind it.
	cancelled := !submissions.has(run) && !timedOut && !endedByUs
	if !submissions.has(run) {
		switch {
		case timedOut:
			// The timeout entry stands in for the one a run that merely stopped would
			// get: the run was killed, and the entry says why, with the heading naming
			// the writer so nobody reads it as something the agent said.
			// The elapsed the entry reports is the wall clock's at the stop rather than
			// the deadline itself, because on a machine that was suspended the two are
			// not the same number and the one a person is asking about is how long the
			// run was really there.
			entry := fmt.Sprintf("Timed out after %s of wall clock, against the %s deadline agents.%s.timeout gives this agent's runs. The container was stopped with SIGTERM and, still running, killed %s later, so the exit code the history records is the kill's rather than an answer.\n\nAgent: %s\nRun: %s\nLog: %s",
				spent, timeout, agent.Name, docker.StopGrace, agent.Name, run, dest)
			if err := appendResults(taskPath, timeoutAuthor, run, entry, false); err != nil {
				log.Printf("agent[%s]: %v", id, err)
			}
			log.Printf("agent[%s]: run %s timed out after %s", id, run, spent)
		case cancelled:
			// The container is gone with the run still in flight, and the supervisor
			// never ended the run: it was stopped from outside, a cancel. The entry
			// is the cancel's, with the heading naming the writer so nobody reads it
			// as something the agent said - or as a run that merely stopped.
			entry := fmt.Sprintf("Cancelled: the container was stopped from outside the run - SIGTERM, and, still running, killed %s later - so the exit code the history records is the stop's rather than an answer. The ticket is back in the blocked directory for a person to read it and send the run again.\n\nAgent: %s\nRun: %s\nLog: %s",
				docker.StopGrace, agent.Name, run, dest)
			if err := appendResults(taskPath, cancelAuthor, run, entry, false); err != nil {
				log.Printf("agent[%s]: %v", id, err)
			}
			log.Printf("agent[%s]: run %s was cancelled: the container was stopped from outside the run", id, run)
		default:
			entry := fmt.Sprintf("Stopped without calling SubmitResults, after %d nudge(s), so nothing it did reached the user. The run is recorded as a failure.\n\nIts log: %s",
				nudges, dest)
			if err := appendResults(taskPath, nudgeAuthor, run, entry, false); err != nil {
				log.Printf("agent[%s]: %v", id, err)
			}
			log.Printf("agent[%s]: run %s ended without submitting", id, run)
		}
	}

	// The run is over, so the file goes back to blocked - frozen first, because the
	// attempt is about to be written into it. That is where it waits for a person, and
	// where it stays unless agents.<name>.next says what follows this agent: a
	// workflow hands it straight on from here, in workflow.go.
	frozen, err := freeze(taskPath, cfg.Mailbox.Blocked, "", exts)
	if err != nil {
		log.Printf("agent[%s]: %v", id, err)
		return
	}

	// The attempt belongs to the task now, however it ended. A run that never
	// started or was killed at shutdown still lands as a failed attempt, with the
	// code Docker gave us, so the file shows the work was tried; a run that
	// outlived its deadline lands the same way, with the deadline that stopped it
	// recorded so a person reading the entry sees why the code is the kill's; and
	// a cancelled run the same way again, with the cancel marked so the code -
	// the stop's, whatever it was - is not read as an answer.
	entry := task.HistoryEntry{
		Run:   run,
		Agent: agent.Name,
		Start: start,
		// The deadline's own clock, so the elapsed a person reads off start and end
		// is the elapsed that stopped the run - including what the machine spent
		// asleep through it - rather than a second reading that happens to agree.
		End:  deadline.now(),
		Exit: int(code),
	}
	if timedOut {
		entry.Timeout = timeout
	}
	if cancelled {
		entry.Cancelled = true
	}
	// What the run claimed about its own work travels with the attempt. Only a run that
	// submitted has a claim to record, and only false is written: a finished run's entry
	// carries nothing new, so every ticket written before the argument existed still
	// reads as finished. A submission that arrived before a restart of the server is no
	// longer in the tracker, and its claim survives in the heading the submission wrote.
	if completed, submitted := submissions.goalCompleted(run); submitted && !completed {
		entry.GoalCompleted = &completed
	}
	if err := recordHistory(frozen, entry); err != nil {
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

	// What follows the run is the workflow's business, and only a run that submitted
	// and ended on its own terms has any to say: one that failed, ran out of its time
	// or was cancelled leaves its ticket in blocked for a person, which is what every
	// run did before there were workflows.
	if runFailed || code != 0 || !submissions.has(run) {
		return
	}
	handOff(ctx, cfg, agent, to)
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
// It answers where a log is or will be without creating anything: making the
// directory is the caller's step, because runAgent writes one but watch must not
// create a log directory for a run it only reports.
//
// The task id is the one part of that path a stranger chose - it comes from the
// name of a file dropped into the mailbox - so it goes through safeTaskID before
// the Join: an id that is not one directory name cannot write outside
// agent.logDir. The agent name comes from the operator's own config.yaml and the
// run id is checked by task.ValidRunID, so neither of those is guarded here.
//
// Asking git is what that check costs, so this is no longer only string work, and
// watch asks it often: its loop looks at the task once a second, every look ends
// in heartbeat, and heartbeat asks for the log path before its beat gate decides
// whether to say anything - so a watched run costs one git process per second for
// one verdict about the same id, plus one per history entry when it finishes. The
// watch asked nothing of git before this, and a git that will not answer now
// reaches it as an error where a path used to come back: finish reports the log as
// not recorded for a log that is being written, and heartbeat goes quiet. Both
// costs go away if the watcher checks w.id once and passes the verdict down, which
// is a change to watch rather than to the rule.
func runLogPath(cfg *OrcAiConfig, id, agent, run string) (string, error) {
	dir := taskLogRoot(cfg)
	if dir == "" {
		return "", nil
	}
	if !task.ValidRunID(run) {
		return "", fmt.Errorf("%q is not a run id", run)
	}
	if _, err := safeTaskID(id); err != nil {
		return "", err
	}
	return filepath.Join(dir, id, agent+"-"+run+task.LogSuffix), nil // one subdirectory per task
}

// taskLogRoot is the directory the per-task log directories sit under: trimmed
// agent.logDir, empty when it is unset and a run's output is saved nowhere. It
// is the one answer to where a task's logs live, shared by the writer here and
// by task remove, which takes a task's whole directory of them away.
func taskLogRoot(cfg *OrcAiConfig) string {
	return strings.TrimSpace(cfg.Agent.LogDir)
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

// containerHome is HOME inside an agent container, and the parent of pi's agent
// directory as the container sees it: /tmp/.pi/agent, pi's own default under that
// HOME, which is where the configured mounts put it and where pi finds it because
// nothing sets PI_CODING_AGENT_DIR.
const containerHome = "/tmp"

// containerRepoGit is where the repository's git directory is mounted, on every run:
// the branch, the index and the refs a run reads and, with gitDir set, commits
// against, and the directory GIT_DIR points at. The source of the mount is
// <repository>/.git, which the caller answers as workSourceFor does.
const containerRepoGit = "/repo.git"

// mountsFor is everything the container gets, as one ordered list, or the reason it gets
// nothing: the automatic /work entry, then docker.mounts, then the agent's, each replacing
// what it meets at its target whole - source and mode, not field by field, the rule config
// layering already uses. A relative source means inside the tree this run was given, so it
// is resolved here against workSource - there is no tree until a task is claimed - and a
// relative source that is not there stops the run before it starts.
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

	common, err := toMounts(cfg.Docker.Mounts.Entries, workSource) // every agent
	if err != nil {
		return nil, err
	}
	add(common...)

	own, err := toMounts(agent.Mounts.Entries, workSource) // this one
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

// ticketGuard is one mailbox directory a writable mount would otherwise leave
// writable inside the container, and the read-only mount that closes it: where the
// directory is seen in the container, the host directory that path comes from, and
// the container target of the writable mount that exposes it.
type ticketGuard struct {
	target string // the container path of the directory, e.g. /work/tickets/blocked
	source string // the host directory that path comes from inside the parent mount
	via    string // the target of the writable mount that would leave it writable
}

// ticketGuards is the pass over a container's finished mount list that works out
// which of the three ticket directories the run would be able to write, and so
// which read-only mounts close them.
//
// The tickets are the part of the tree the supervisor owns rather than the ticket,
// and they are writable only because a parent of them is mounted: /work for a
// writable agent, and for any agent a configured mount whose source happens to hold
// the tree. So the question is asked of the mounts that exist rather than of
// workMode, which names /work and nothing else. Every writable bind that exposes a
// directory gives up the host directory behind that path, and each is mounted
// read-only over itself: the run sees the same files and can no longer write them.
//
// Every one, and not just the first: two writable mounts can reach the same
// directory by two paths - a coder with /work and a config that also mounts the
// repository read-write somewhere else - and closing one while the other stays open
// leaves the directory writable, which is the thing this exists to stop.
//
// The path a guard is added at is that directory's own path in the container, which
// is the mount's target with the directory's path relative to the repository root
// below it: the mailbox is configured by host path, and the tree repeats the
// repository's layout, so the same depth is what a mount of it exposes. A mailbox
// outside the repository is outside every tree, and gets no guard from anyone.
//
// Three things leave a directory unmounted, which is what keeps this from adding
// anything a writable parent would not otherwise have exposed:
//
//   - no writable mount reaches it. A read-only /work, or a tree with no tickets/ in
//     it, needs nothing, and the container's mounts are the ones it already had.
//   - that container path is already mounted. docker.mounts or agents.<name>.mounts
//     that names it said so deliberately, read-only or read-write, and a mount
//     somebody wrote down outranks an inference about what they meant.
//   - the directory is not in that tree. Nothing is created on a run's behalf - the
//     daemon must not leave a root-owned tickets/ inside a host worktree - so a
//     directory that is not there is skipped and the next writable mount is asked.
func ticketGuards(cfg *OrcAiConfig, repo string, mounts []mount.Mount) []ticketGuard {
	// Where each ticket directory sits in the tree, worked out once: the same
	// repository layout every mount of it repeats.
	var rels []string
	for _, dir := range []string{cfg.Mailbox.Blocked, cfg.Mailbox.Active, cfg.Mailbox.Complete} {
		if dir == "" {
			continue
		}
		rel, err := filepath.Rel(repo, dir)
		if err != nil || rel == "" || rel == "." || rel == ".." ||
			strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue // not inside the repository, so not inside any run's tree either
		}
		rels = append(rels, rel)
	}
	if len(rels) == 0 {
		return nil
	}

	// A target holds one mount, so a path already in the list is settled: whether
	// by the config or by a guard added for an earlier directory, nothing here
	// goes over it.
	at := make(map[string]bool, len(mounts))
	for _, m := range mounts {
		at[m.Target] = true
	}

	var guards []ticketGuard
	for _, rel := range rels {
		for _, m := range mounts {
			if m.Type != mount.TypeBind || m.ReadOnly || m.Source == "" {
				continue // only a writable bind of somewhere leaves what is under it writable
			}
			target := filepath.Join(m.Target, rel)
			if at[target] {
				continue // mounted already, and deliberately
			}
			source := filepath.Join(m.Source, rel)
			if !isDir(source) {
				continue // not in this tree, and nothing is made for a run
			}
			at[target] = true
			guards = append(guards, ticketGuard{target: target, source: source, via: m.Target})
		}
	}
	return guards
}

// containerSpec describes the agent container: the image, the resolved agent's
// provider and model, and the prompt waiting on stdin as one rpc command. Its
// mounts are what mountsFor says of the config - the automatic /work entry and
// whatever the config declares - plus the repository's git directory, which is the
// supervisor's on every run, plus the read-only ticket directories that ticketGuards
// adds over any writable mount which exposes them. Nothing else knows a path of its
// own: what pi reads arrives through the configured mounts.
//
// The source of /work is the caller's answer, not cfg.Docker.WorkDir: runAgent resolves
// the task's worktree and passes it in, for every agent alike. The mount is still the
// guard: an agent given a read-only worktree that decides to edit it finds it cannot,
// which is the point, and its submission is where the change goes instead.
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
	mounts, err := mountsFor(cfg, agent, workSource)
	if err != nil {
		return docker.ContainerSpec{}, err
	}
	// The ticket directories, read-only over the mount that would otherwise leave them
	// writable. A run works in its own tree and submits its results; rewriting the
	// mailbox through its own /work is nobody's intent, and saying so here costs a
	// mount and no staleness, since the files are the same ones it already saw.
	for _, g := range ticketGuards(cfg, repo, mounts) {
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: g.source,
			Target: g.target, ReadOnly: true})
		log.Printf("agent[%s]: %s is mounted read-only at %s, which %s would otherwise leave writable",
			id, g.source, g.target, g.via)
	}
	// The repository's git directory, on every run, and not a config entry: the mount and
	// the GIT_DIR that names it are one decision, and a config that had one without the
	// other would be a container whose git silently does nothing. Read-only by default -
	// git can read the branch and the refs and refuses to write them - and read-write when
	// this agent's gitDir says otherwise, which is what a commit needs rather than a
	// preference: the index and the branch live here. The same mount carries hooks/ and
	// every other worktree's metadata, which a read-write agent gets in full.
	mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: filepath.Join(repo, ".git"),
		Target: containerRepoGit, ReadOnly: !agent.GitDir})
	// Every container says who owns it and which run it is. That is what lets
	// another process - a second server counting slots, or task stuck looking for
	// abandoned work - tell our containers from anyone else's without parsing our
	// state.
	labels := map[string]string{
		docker.LabelManagedBy: docker.ManagedBy,
		docker.LabelRun:       run,
		docker.LabelTask:      id,
		docker.LabelAgent:     agent.Name,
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
	// The one command the run sends pi, framed for rpc mode: one JSON object
	// terminated by LF, the run id as its id. Encoding can only fail on a
	// string that holds invalid UTF-8, which a prompt never does.
	stdin, err := promptCommand(run, prompt)
	if err != nil {
		return docker.ContainerSpec{}, err
	}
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
		// rpc mode: pi is a long-lived client, driven over JSONL - commands in on
		// stdin, session events out on stdout - and the run's one prompt goes in as
		// the prompt command. The supervisor is the client that way, so talking to a
		// run later is a matter of sending another command rather than replacing the
		// transport a second time. Nothing else is ever sent in this run.
		//
		// A run is ephemeral and unattended: nothing to resume, and no one to answer
		// pi's project-local trust question. Without both, pi tries to write a session
		// directory and a trust lock in its agent directory, and exits with EACCES when
		// that directory is read-only. --no-session stays: a session that lives nowhere
		// is fine here.
		Cmd:        []string{"--provider", agent.Provider, "--model", agent.Model, "--mode", "rpc", "--no-session", "--approve"},
		User:       fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		WorkDir:    "/work",
		Stdin:      bytes.NewReader(stdin),
		Env:        env,
		ExtraHosts: []string{"host.docker.internal:host-gateway"},
		Mounts:     mounts,
	}, nil
}

// nudgePrompt is what a run is told when a turn ends and it has not submitted. It leaves
// both doors open on purpose: a stopped turn is not always a finished one, and telling it
// only to submit would turn a half-done run into a confident bad answer.
const nudgePrompt = `You stopped without calling SubmitResults, so nothing you have done so far has reached the
user. If there is work left, continue it. When you are done - or if you cannot go on - call
SubmitResults with what you have.`

// nudgeAuthor is the name a supervisor-written entry is filed under. It is not an agent's
// name on purpose: a run that had to be told to submit did not write its own ending.
const nudgeAuthor = "orc.ai"

// timeoutAuthor is the heading a timed-out run's entry is filed under: the
// supervisor's name with the reason, so the entry is told apart from an
// agent's own submission - and from a run that merely stopped - at a glance.
const timeoutAuthor = "orc.ai (timeout)"

// cancelAuthor is the heading a cancelled run's entry is filed under: the
// supervisor's name with the reason, the way the timeout entry is filed, so a
// run a person stopped on purpose reads as a cancel at a glance and not as
// something the agent said - or as a run that merely stopped.
const cancelAuthor = "orc.ai (cancel)"

// promptCommand is the one command a run sends pi: the prompt, framed as one
// JSON object terminated by LF, carrying the run id as its id. pi answers it
// with a response record that carries the same id, and then streams the run's
// session events on stdout. Nothing else is ever sent.
func promptCommand(run, prompt string) ([]byte, error) {
	rec, err := json.Marshal(struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Message string `json:"message"`
	}{ID: run, Type: "prompt", Message: prompt})
	if err != nil {
		return nil, fmt.Errorf("encode the prompt command: %v", err)
	}
	return append(rec, '\n'), nil
}
