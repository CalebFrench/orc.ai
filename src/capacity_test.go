// agent.max and agents.<name>.max as the machine's own limits.
//
// These tests put containers on a machine this server did not make, point two polls at
// one machine at a time, and take the docker daemon out of reach, because those are the
// three things a limit kept in one server's memory cannot see. The machine they stand on
// is machine_test.go's; the lock the two polls wait behind is the real one, under the
// config directory the test names.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/CalebFrench/docker"
)

// oneMachine names one config directory for the whole test, which is what makes two
// polls two servers on one machine: the machine lock is the one file under it. It
// answers the lock's path, for a test that wants to hold it from outside.
func oneMachine(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	return theLockPath(t)
}

// capacityServer leaves one server's whole world - a repository to cut a tree from, a
// mailbox that polls every ten milliseconds - with the machine cap and the agent caps
// the test asked for. Two of these are two servers on one machine: they share nothing
// but HOME, the lock under it, and the machine the test installed.
func capacityServer(t *testing.T, machineMax int, agents map[string]AgentSpec) (*OrcAiConfig, string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := t.TempDir()
	gitRepo(t, repo)

	cfg, active, blocked, _ := newMailbox(t)
	cfg.Docker.WorkDir = repo
	cfg.Docker.Image = "orc.ai"
	cfg.Git.WorktreeDir = filepath.Join(t.TempDir(), "worktrees")
	cfg.Mailbox.TaskExt = []string{".md"}
	cfg.Mailbox.Poll = 10 * time.Millisecond
	cfg.Agent.Max = machineMax
	cfg.Agents = agents
	return cfg, active, blocked
}

// startServer runs one server's poll and answers the function that stops it. Stopping
// waits: a run that is ending is still moving its ticket, and a test that returns while
// it does has Go removing the directories underneath it and reports a directory not
// being empty instead of anything the server did.
func startServer(t *testing.T, cfg *OrcAiConfig, active string, machines ...*fakeMachine) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var polling sync.WaitGroup
	polling.Add(1)
	go func() {
		defer polling.Done()
		serveMailbox(ctx, holderOf(cfg), active, newSubmissions(), nil, nil)
	}()

	stopped := false
	return func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		// The poll is the goroutine reading the package's capacity timings, so a test that
		// puts them back has to wait for it to be gone rather than merely ask it to stop.
		polling.Wait()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			held := false
			for _, m := range machines {
				if m.up() != 0 {
					held = true
				}
			}
			if !held {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(200 * time.Millisecond) // the last of the file work a finished run does
	}
}

// machineLockBusy says whether the agent lock is held at this moment. The poll holds it
// on its own descriptor while it reserves, so asking for it without waiting is refused
// exactly then - which is how a test tells the scan's count from the one taken under the
// lock, the one that decides.
func machineLockBusy(t *testing.T) bool {
	t.Helper()
	// O_CREATE because a lock needs a file to live in and the ask is "is anybody holding
	// it", not "did anybody get here first": a file made here is free the instant it is
	// made, so this answers false for a machine no poll has reserved on yet.
	f, err := os.OpenFile(theLockPath(t), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("open %s: %v", theLockPath(t), err)
		}
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// watchLog sends the log to a buffer the test reads while the poll writes it.
func watchLog(t *testing.T) *safeBuffer {
	t.Helper()
	old := log.Writer()
	buf := &safeBuffer{}
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return buf
}

// linesWith answers the log lines carrying every needle, which is how a test counts the
// lines that are meant to be said once and finds the one that carries the counts.
func linesWith(buf *safeBuffer, needles ...string) []string {
	var out []string
	for _, line := range strings.Split(buf.String(), "\n") {
		all := true
		for _, want := range needles {
			if !strings.Contains(line, want) {
				all = false
				break
			}
		}
		if all {
			out = append(out, line)
		}
	}
	return out
}

// stillBare is the ticket the whole design exists to protect: a bare <id>.<ext> in
// active/, no run name on it, nothing in blocked/. Waiting for capacity leaves it so.
func stillBare(t *testing.T, active, blocked, id string) {
	t.Helper()
	if names := taskNames(active, id); len(names) != 1 || names[0] != filepath.Join(active, id+".md") {
		t.Fatalf("%s is not its bare name: %v", id, names)
	}
	if _, err := os.Stat(filepath.Join(blocked, id+".md")); !os.IsNotExist(err) {
		t.Fatalf("%s must not be refused for a full machine: %v", id, err)
	}
}

// TestMachineFullFromAContainerThisServerNeverMade: agent.max is the machine's cap, so a
// container another server made is one of the slots - and one that was created and never
// started, which is what a reservation looks like before anything runs. The ticket stays
// a bare file, no container is asked for, and the log says the counts on both sides of
// the cap, once.
func TestMachineFullFromAContainerThisServerNeverMade(t *testing.T) {
	oneMachine(t)
	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)
	m.hold("coder") // another server's reservation: created, not running

	// The agent's own cap is looser than the machine's, so it is the machine that binds.
	cfg, active, blocked := capacityServer(t, 1, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 3},
	})
	const id = "machine-full-1a4b3c4d"
	queuedTask(t, active, id, "coder")

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop()

	time.Sleep(250 * time.Millisecond) // ~25 ticks at the ten-millisecond poll
	stillBare(t, active, blocked, id)
	if got := m.madeCount(); got != 0 {
		t.Errorf("containers made = %d, want none on a full machine", got)
	}

	lines := linesWith(out, "capacity:")
	if len(lines) != 1 {
		t.Fatalf("capacity lines = %d, want the count said once:\n%s", len(lines), out.String())
	}
	for _, want := range []string{"agent.max 1", "1 of ours up"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("capacity line = %q, want it to name %q", lines[0], want)
		}
	}
}

// TestAgentCapCountsWhatAnotherServerRuns: agents.<name>.max is counted from the labels
// as well, so a coder container belonging to another server fills this agent's cap and
// nobody else's. The coder ticket waits bare while the review ticket runs, which is the
// difference between a per-agent cap and a machine that has been serialized.
func TestAgentCapCountsWhatAnotherServerRuns(t *testing.T) {
	oneMachine(t)
	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)
	m.hold("coder") // another server's coder container

	cfg, active, blocked := capacityServer(t, 4, map[string]AgentSpec{
		"coder":  {Provider: "p", Model: "m", Max: 1},
		"review": {Provider: "p", Model: "m", Max: 2},
	})
	const coderTask, reviewTask = "coder-held-1a4b3c4d", "review-free-2b5c4d5e"
	queuedTask(t, active, coderTask, "coder")
	queuedTask(t, active, reviewTask, "review")

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop()

	eventually(t, 5*time.Second, "the review ticket to run while coder waits", func() bool {
		return m.beganFor("review") == 1 && len(wipOf(active, reviewTask)) == 1
	})
	stillBare(t, active, blocked, coderTask)
	if got := m.upFor("coder"); got != 1 {
		t.Errorf("coder containers up = %d, want only the one another server made: %v", got, m.held())
	}
	lines := linesWith(out, "capacity:", "coder")
	if len(lines) != 1 {
		t.Fatalf("capacity lines for coder = %d, want the count said once:\n%s", len(lines), out.String())
	}
	for _, want := range []string{"its machine cap", "1 of its 1"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("capacity line = %q, want it to name %q", lines[0], want)
		}
	}
}

// TestTwoServersOnOneMachineKeepAgentMax is the point of the whole thing: two servers,
// neither seeing the other's runs, one machine, one cap between them. The high water
// mark is the assertion - a cap kept at every moment rather than on average - and the
// six tickets coming to rest is the proof the two polls never wedged on the lock.
//
// Which of its assertions carries the weight, since they are not equal: with the lock
// taken out of capacity.reserve, the peak assertions have been seen to hold and the
// overlapping one to fire, because two creates can land inside the same window and one of
// them is removed before the machine is next looked at. So overlapping is the guard here,
// and the deterministic guard for the same invariant is
// TestTheCountUnderTheLockIsTheOneThatDecides, which hands the last slot to another server
// at a chosen moment rather than hoping two polls collide. Take out either and the machine
// cap stops being a cap.
func TestTwoServersOnOneMachineKeepAgentMax(t *testing.T) {
	oneMachine(t)
	shortCapacityPoll(t) // the queue is three waves deep, and a full machine is waited out fast
	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)

	// agent.max 2 with each server allowed 3 of its own: only the machine can hold this
	// down, and neither server can see the reason.
	const machineMax = 2
	agents := map[string]AgentSpec{"coder": {Provider: "p", Model: "m", Max: 3}}

	cfgA, activeA, blockedA := capacityServer(t, machineMax, agents)
	cfgB, activeB, blockedB := capacityServer(t, machineMax, agents)

	idsA := []string{"a-one-11111111", "a-two-22222222", "a-three-33333333"}
	idsB := []string{"b-one-44444444", "b-two-55555555", "b-three-66666666"}
	for _, id := range idsA {
		queuedTask(t, activeA, id, "coder")
	}
	for _, id := range idsB {
		queuedTask(t, activeB, id, "coder")
	}

	stopA := startServer(t, cfgA, activeA, m)
	stopB := startServer(t, cfgB, activeB, m)
	defer func() { stopA(); stopB() }()
	out := watchLog(t)

	eventually(t, 10*time.Second, "both servers to have work of their own", func() bool {
		return m.up() == machineMax && len(wipOf(activeA, idsA[0]))+len(wipOf(activeB, idsB[0])) >= 1
	})
	time.Sleep(500 * time.Millisecond)
	if got := m.peak(); got > machineMax {
		t.Errorf("the machine held %d containers at its peak, want at most agent.max %d", got, machineMax)
	}
	if m.overlapping() {
		t.Errorf("two containers were being made at once, so the lock did not cover the reservation")
	}

	// End what is running and the queue drains to the end: three waves, no wedge on the
	// lock, and no slot left held by a run that is over. The polls keep running while
	// this happens, since they are the only thing that claims the next ticket.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		m.finishAll()
		if allBlocked(blockedA, idsA) && allBlocked(blockedB, idsB) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !allBlocked(blockedA, idsA) || !allBlocked(blockedB, idsB) {
		t.Errorf("the six tickets did not all come to rest\n  A active: %v\n  B active: %v\n  log:\n%s",
			dirNames(t, activeA), dirNames(t, activeB), out.String())
	}
	stopA()
	stopB()
	if got := m.peak(); got > machineMax {
		t.Errorf("the machine held %d containers at its peak, want at most agent.max %d", got, machineMax)
	}
	if made, gone := m.madeCount(), m.removedCount(); made != gone {
		t.Errorf("containers made %d, taken away %d: a slot was left held by nothing", made, gone)
	}
}

// allBlocked is every id sitting in dir with its bare name.
func allBlocked(dir string, ids []string) bool {
	for _, id := range ids {
		if st, err := os.Stat(filepath.Join(dir, id+".md")); err != nil || st.IsDir() {
			return false
		}
	}
	return true
}

// TestTwoServersShareOneAgentsCapAndNotTheMachine: agent.max has room to spare and one
// agent's cap does not, so the two servers take turns at coder and run review together.
// A cap that held review as well would be a machine serialized, which is a failure this
// design is supposed to avoid rather than cause.
func TestTwoServersShareOneAgentsCapAndNotTheMachine(t *testing.T) {
	oneMachine(t)
	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)

	agents := map[string]AgentSpec{
		"coder":  {Provider: "p", Model: "m", Max: 1}, // one coder on the whole machine
		"review": {Provider: "p", Model: "m", Max: 2}, // two reviews may go together
	}
	cfgA, activeA, _ := capacityServer(t, 4, agents)
	cfgB, activeB, _ := capacityServer(t, 4, agents)
	queuedTask(t, activeA, "coder-a-11111111", "coder")
	queuedTask(t, activeA, "review-a-22222222", "review")
	queuedTask(t, activeB, "coder-b-33333333", "coder")
	queuedTask(t, activeB, "review-b-44444444", "review")

	stopA := startServer(t, cfgA, activeA, m)
	stopB := startServer(t, cfgB, activeB, m)
	defer func() { stopA(); stopB() }()

	// Both reviews are up at the same time, so the coder cap did not become a global one.
	eventually(t, 5*time.Second, "both servers to have a review up at once", func() bool {
		return m.upFor("review") >= 2
	})
	time.Sleep(300 * time.Millisecond)
	if got := m.peakFor("coder"); got > 1 {
		t.Errorf("coder peaked at %d containers, want 1 across the two servers", got)
	}
	if got := m.peak(); got > 4 {
		t.Errorf("the machine peaked at %d containers, want at most agent.max 4", got)
	}
}

// TestTheCountUnderTheLockIsTheOneThatDecides: the scan's count is only a hint. A
// container that lands in the gap between it and the count taken under the lock - another
// server winning the same last slot - means no container is made and the ticket is left
// as it was found.
func TestTheCountUnderTheLockIsTheOneThatDecides(t *testing.T) {
	oneMachine(t)
	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)

	// The container lands during the count taken with the lock held, which is the one
	// that decides. Which count that is is not a number to count to: a scan that finds
	// nothing to claim never reserves, so the test asks the lock whether it is busy.
	m.setOnCount(func(int) {
		if machineLockBusy(t) {
			m.hold("coder")
		}
	})

	cfg, active, blocked := capacityServer(t, 1, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 1},
	})
	const id = "slot-taken-1a4b3c4d"
	queuedTask(t, active, id, "coder")

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop()

	eventually(t, 5*time.Second, "the refusal that names the slot", func() bool {
		return len(linesWith(out, "no slot for one coder container for task", id)) >= 1
	})
	stillBare(t, active, blocked, id)
	if got := m.madeCount(); got != 0 {
		t.Errorf("containers made = %d, want none: the count under the lock said the slot was gone", got)
	}
	line := linesWith(out, "no slot for one coder container")[0]
	for _, want := range []string{"coder has 1 up of its 1", "agent.max 1"} {
		if !strings.Contains(line, want) {
			t.Errorf("refusal = %q, want it to name %q", line, want)
		}
	}
}

// TestReservationIsMadeWhileTheTicketIsStillBare: the container is created while the
// ticket is still a bare file, so the slot is held by something every server can see
// from the moment this one has decided to run, and the slow part - the start - happens
// with the lock handed back.
func TestReservationIsMadeWhileTheTicketIsStillBare(t *testing.T) {
	oneMachine(t)
	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)

	cfg, active, _ := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	const id = "reserve-first-1a4b3c4d"
	queuedTask(t, active, id, "coder")

	// What the mailbox held at the moment the container was made, and the labels it came
	// with: the reservation is what the count of agent.max is built from, so those
	// labels are the whole agreement.
	var (
		mu        sync.Mutex
		atMake    []string
		gotLabels map[string]string
	)
	m.setOnMake(func(spec docker.ContainerSpec, _ string) {
		mu.Lock()
		defer mu.Unlock()
		atMake = taskNames(active, id)
		gotLabels = spec.Labels
	})

	stop := startServer(t, cfg, active, m)
	defer stop()

	eventually(t, 5*time.Second, "the ticket to be claimed and its run started", func() bool {
		return len(wipOf(active, id)) == 1
	})
	mu.Lock()
	defer mu.Unlock()
	if len(atMake) != 1 || atMake[0] != filepath.Join(active, id+".md") {
		t.Errorf("when the container was made the ticket was %v, want its bare name", atMake)
	}
	if gotLabels[docker.LabelManagedBy] != docker.ManagedBy || gotLabels[docker.LabelAgent] != "coder" ||
		gotLabels[docker.LabelTask] != id || gotLabels[docker.LabelRun] == "" {
		t.Errorf("the reserved container's labels = %v, want ours, this agent, this task and this run", gotLabels)
	}
}

// TestAContainerTheDaemonRefusesLeavesTheTicketBare: a slot that cannot be reserved is
// not a run that starts anyway. The ticket waits, still bare, and the log says what the
// daemon said - once. The conditions that refuse a create (no such image, no space left)
// do not change between two ticks, so a refusal said every tick is a condition nobody can
// read: the machine is asked again and again, and the log stays at one line.
func TestAContainerTheDaemonRefusesLeavesTheTicketBare(t *testing.T) {
	oneMachine(t)
	shortCapacityPoll(t) // 120ms here, so several refusals fit in one test
	m := newFakeMachine()
	m.install(t)
	m.setCreateErr(errors.New("no space left on device"))

	cfg, active, blocked := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	const id = "refused-slot-1a4b3c4d"
	queuedTask(t, active, id, "coder")

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop()

	eventually(t, 5*time.Second, "the line naming the refusal", func() bool {
		return len(linesWith(out, "cannot reserve a slot")) >= 1
	})
	stillBare(t, active, blocked, id)
	line := linesWith(out, "cannot reserve a slot")[0]
	if !strings.Contains(line, "no space left on device") {
		t.Errorf("refusal = %q, want the daemon's own reason in it", line)
	}
	if got := m.up(); got != 0 {
		t.Errorf("the machine holds %d containers, want none: %v", got, m.held())
	}

	// The loop does go round again - the machine is asked more than once over three
	// capacity waits - and the refusal is still one line. Without the second half of
	// this the test would pass on a loop that gave up after one try.
	before := m.countsMade()
	time.Sleep(600 * time.Millisecond)
	if got := m.countsMade(); got < before+2 {
		t.Fatalf("the machine was counted %d more times in 600ms after the refusal, want the loop to have gone round again",
			got-before)
	}
	if got := linesWith(out, "cannot reserve a slot"); len(got) != 1 {
		t.Errorf("the refusal was said %d times with one unchanging reason, want once:\n%s",
			len(got), strings.Join(got, "\n"))
	}
}

// TestARefusedCreateIsSaidOncePerReason is the dedupe and the wait on their own, without
// a poll in the way: the daemon refuses the same create three times, and that is one line
// and one lengthened wait; then it gives a different reason, which is a second line; then
// a second ticket is refused for that same reason, which is a third; then the first ticket
// gets its container, which ends its streak, so the reason coming back for it is news
// again.
//
// The lines are per ticket and reason, which is the only way both of those hold: a
// refusal that is the machine's names every ticket it got the answer for rather than the
// first one only, and a refusal that belongs to one ticket stays one line however many
// creates go through beside it. A key on the reason alone would do the second half and
// hide the first; a "last reason said" would do neither, since a busy machine takes a
// create often enough to re-announce a poison ticket at every start.
//
// The loop-level test above cannot tell these apart - it sees one reason and one ticket
// for as long as it runs.
func TestARefusedCreateIsSaidOncePerReason(t *testing.T) {
	oneMachine(t)
	m := newFakeMachine()
	m.install(t)

	cfg, _, _ := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	agent := cfg.Agents["coder"]
	agent.Name = "coder"
	spec := docker.ContainerSpec{
		Image:  "orc.ai",
		Labels: map[string]string{docker.LabelManagedBy: docker.ManagedBy, docker.LabelAgent: "coder"},
	}
	caps := newCapacity() // after install, so this gate asks the fake
	out := watchLog(t)

	const head, other = "refused-repeat-1a4b3c4d", "refused-other-2b5c4d5e"
	refuse := func(task, reason string) bool {
		m.setCreateErr(errors.New(reason))
		_, where := caps.reserve(context.Background(), cfg, agent, task, spec)
		return where == roomTaken
	}

	if refuse(head, "no space left on device") || refuse(head, "no space left on device") ||
		refuse(head, "no space left on device") {
		t.Fatal("a create the daemon was made to refuse was taken")
	}
	lines := linesWith(out, "cannot reserve a slot")
	if len(lines) != 1 {
		t.Fatalf("refusal lines = %d for three refusals of one reason, want one:\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[0], "no space left on device") || !strings.Contains(lines[0], head) {
		t.Errorf("refusal = %q, want the daemon's reason and the ticket it cost", lines[0])
	}
	// The wait a refusal puts the loop on, since the log being quiet is only half of it:
	// a daemon said no to at the mailbox's own rate is a daemon being hammered.
	if got := caps.nextWait(10 * time.Millisecond); got < capacityPoll {
		t.Errorf("the wait after a refused create = %s, want at least the capacity poll's %s", got, capacityPoll)
	}

	// A different reason is a different condition, and worth the line.
	if refuse(head, "no such image: orc.ai") {
		t.Fatal("a create the daemon was made to refuse was taken")
	}
	if got := linesWith(out, "cannot reserve a slot"); len(got) != 2 {
		t.Errorf("refusal lines = %d after the reason changed, want two:\n%s", len(got), strings.Join(got, "\n"))
	}

	// A second ticket refused for the reason the first was said for is a line of its own:
	// the daemon's answer is one answer, and the tickets it cost are several.
	if refuse(other, "no such image: orc.ai") {
		t.Fatal("a create the daemon was made to refuse was taken")
	}
	if got := linesWith(out, "cannot reserve a slot"); len(got) != 3 {
		t.Errorf("refusal lines = %d after a second ticket was refused for the same reason, want three:\n%s",
			len(got), strings.Join(got, "\n"))
	}
	if got := linesWith(out, "cannot reserve a slot", other); len(got) != 1 {
		t.Errorf("the second ticket was told about its refusal %d times, want once:\n%s", len(got), out.String())
	}

	// A slot taken ends the streak for the ticket that got it, so the same refusal coming
	// back for that ticket is said again rather than being the ninth telling of a
	// condition that went away and returned. The other ticket, still refused, stays at its
	// one line: a create going through for somebody else is not news about this one.
	m.setCreateErr(nil)
	id, where := caps.reserve(context.Background(), cfg, agent, head, spec)
	if where != roomTaken || id == "" {
		t.Fatalf("the daemon took nothing after the refusals: %q, %s", id, where)
	}
	if got := caps.nextWait(10 * time.Millisecond); got != 10*time.Millisecond {
		t.Errorf("the wait after a create was taken = %s, want the mailbox's own poll back", got)
	}
	m.takeAway(id) // the machine holds nothing this gate made when the test is done

	if refuse(head, "no space left on device") {
		t.Fatal("a create the daemon was made to refuse was taken")
	}
	if got := linesWith(out, "cannot reserve a slot"); len(got) != 4 {
		t.Errorf("refusal lines = %d after the reason came back for the ticket that had its slot, want four:\n%s",
			len(got), strings.Join(got, "\n"))
	}
	// And refusing the other ticket again, with the same reason it was refused with, is
	// still the one line it had.
	if refuse(other, "no such image: orc.ai") {
		t.Fatal("a create the daemon was made to refuse was taken")
	}
	if got := linesWith(out, "cannot reserve a slot", other); len(got) != 1 {
		t.Errorf("the still-refused ticket was said again after another ticket's create went through: %v\n%s",
			got, out.String())
	}
}

// TestClaimThatFailsHandsTheSlotBack: a container made for a run that never starts -
// here, a ticket that would not rename - is taken away again rather than left holding a
// slot on a machine somebody else is waiting for.
func TestClaimThatFailsHandsTheSlotBack(t *testing.T) {
	oneMachine(t)
	m := newFakeMachine()
	m.install(t)

	cfg, active, blocked := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	const id = "claim-failed-1a4b3c4d"
	queuedTask(t, active, id, "coder")

	// The mailbox loses its write bit while the reservation is being made, so the rename
	// that claims the ticket fails and the claim is handed back.
	m.setOnMake(func(docker.ContainerSpec, string) {
		if err := os.Chmod(active, 0o500); err != nil {
			t.Errorf("chmod %s: %v", active, err)
		}
	})

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop()

	eventually(t, 5*time.Second, "a reservation to be made and handed back", func() bool {
		return m.madeCount() >= 1 && len(linesWith(out, "handed back")) >= 1
	})
	stillBare(t, active, blocked, id)

	// Stop the poll, then look: nothing is left holding a slot that nothing is running.
	stop()
	if made, gone := m.madeCount(), m.removedCount(); made != gone {
		t.Errorf("containers made %d, taken away %d: a slot was left held by nothing", made, gone)
	}
	if up := m.up(); up != 0 {
		t.Errorf("the machine still holds %d containers this server made: %v", up, m.held())
	}
	if err := os.Chmod(active, 0o700); err != nil {
		t.Fatalf("chmod %s back: %v", active, err)
	}
}

// TestCreatedContainerHoldsItsSlotUntilItIsTakenAway: the slot a created container holds
// is released when the container goes, and the ticket that was waiting takes it. Waiting
// on capacity ends on what the daemon reports, not on any one server's say-so.
func TestCreatedContainerHoldsItsSlotUntilItIsTakenAway(t *testing.T) {
	oneMachine(t)
	shortCapacityPoll(t)

	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)
	held := m.hold("coder")

	cfg, active, blocked := capacityServer(t, 1, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	const id = "after-held-1a4b3c4d"
	queuedTask(t, active, id, "coder")

	stop := startServer(t, cfg, active, m)
	defer stop()

	time.Sleep(150 * time.Millisecond)
	stillBare(t, active, blocked, id)

	m.takeAway(held)
	eventually(t, 5*time.Second, "the waiting ticket to take the freed slot", func() bool {
		return len(wipOf(active, id)) == 1
	})
}

// TestFullMachineWaitsTheCapacityPoll: with every slot taken there is nothing to notice,
// so the scan waits capacityPoll rather than running at the mailbox poll's rate.
func TestFullMachineWaitsTheCapacityPoll(t *testing.T) {
	oneMachine(t)
	shortCapacityPoll(t) // 120ms here; the value the server uses is five seconds

	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)
	m.hold("coder")

	cfg, active, _ := capacityServer(t, 1, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	cfg.Mailbox.Poll = 10 * time.Millisecond
	queuedTask(t, active, "slow-poll-1a4b3c4d", "coder")

	stop := startServer(t, cfg, active, m)
	defer stop()

	time.Sleep(400 * time.Millisecond)
	// At the mailbox's own ten-millisecond poll this window would have counted forty
	// times; a full machine is waited out a handful of times instead.
	if got := m.countsMade(); got > 6 {
		t.Errorf("counts while full = %d in 400ms, want the capacity poll's few rather than the mailbox poll's many", got)
	}
}

// TestDockerOutOfReachSkipsTheScanAndBacksOff: the daemon not answering is not a machine
// with room in it. The scan is skipped, the ticket stays bare, the first failure is said
// once, the retries are said with the wait they are on, and that wait doubles.
func TestDockerOutOfReachSkipsTheScanAndBacksOff(t *testing.T) {
	oneMachine(t)
	shortDaemonRetry(t) // 20ms here, so several doublings fit in one test

	m := newFakeMachine()
	m.install(t)
	// The run, once the daemon answers, holds its container: the ticket being claimed is
	// what the test waits to see, and a run allowed to finish takes its .wip name away
	// with it, which is a thing to catch mid-flight rather than to assert on.
	m.holdRuns(t)
	m.setCountErr(errors.New("cannot connect to the daemon at http+unix:///nope/docker.sock"))

	cfg, active, blocked := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	const id = "daemon-gone-1a4b3c4d"
	queuedTask(t, active, id, "coder")

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop()

	eventually(t, 5*time.Second, "the first failure to be said", func() bool {
		return len(linesWith(out, "docker is out of reach, skipping this scan")) == 1
	})
	eventually(t, 5*time.Second, "a retry to be said with the wait it is on", func() bool {
		return len(linesWith(out, "still out of reach after")) >= 1
	})

	// The daemon's silence is not read as an empty machine: nothing was counted, so
	// nothing was started, and the ticket is where it was left.
	stillBare(t, active, blocked, id)
	if got := m.madeCount(); got != 0 {
		t.Errorf("containers made = %d, want none while the count cannot be made", got)
	}
	if got := m.countsMade(); got > 20 {
		t.Errorf("counts attempted = %d, want the backing-off few rather than one per tick", got)
	}

	// The wait doubles: the second retry line is on a wait at least twice the first. It
	// has to be waited for, since the retry is on a timer of its own and the first line
	// is out before the second doubling has been reached.
	eventually(t, 5*time.Second, "the wait to be said twice as it grew", func() bool {
		return len(retryWaits(t, out)) >= 2
	})
	waits := retryWaits(t, out)
	if waits[1] < 2*waits[0] {
		t.Errorf("the waits were %v, want the second at least double the first", waits)
	}
	first := linesWith(out, "docker is out of reach, skipping this scan")
	if len(first) != 1 {
		t.Errorf("the out-of-reach line was said %d times, want once", len(first))
	}

	// The daemon comes back: the recovery says how many attempts it took and how long
	// they were waited out, and the ticket that was waiting is claimed.
	m.setCountErr(nil)
	eventually(t, 5*time.Second, "the recovery to be said", func() bool {
		return len(linesWith(out, "docker answers again after")) == 1
	})
	line := linesWith(out, "docker answers again after")[0]
	if !strings.Contains(line, "attempts") || !strings.Contains(line, "retries") {
		t.Errorf("recovery line = %q, want the attempts and the time they cost", line)
	}
	eventually(t, 5*time.Second, "the ticket to be claimed once the daemon answers", func() bool {
		return len(wipOf(active, id)) == 1
	})
}

// retryWaits are the waits the retry lines were on, in the order they were said.
func retryWaits(t *testing.T, out *safeBuffer) []time.Duration {
	t.Helper()
	var out2 []time.Duration
	for _, line := range linesWith(out, "still out of reach after") {
		const at = "next scan in "
		i := strings.Index(line, at)
		if i < 0 {
			continue
		}
		field := strings.Fields(line[i+len(at):])
		if len(field) == 0 {
			continue
		}
		// The wait is followed by the daemon's own words, so the colon is not part of it.
		d, err := time.ParseDuration(strings.TrimSuffix(field[0], ":"))
		if err != nil {
			t.Errorf("retry line %q has a wait %q that is not a duration", line, field[0])
			continue
		}
		out2 = append(out2, d)
	}
	return out2
}

// TestTheWaitForTheDaemonIsSaidOnceAtItsCap: the doubling has an end, and the streak
// must be as quiet after it as it was loud before. The first failure is said, each
// lengthening of the wait is said, the wait reaching its cap is said once - and then a
// daemon that stays away for another hundred of them says nothing more, because a line
// repeated every sixty seconds forever is not a signal, it is the log equivalent of a
// fan.
func TestTheWaitForTheDaemonIsSaidOnceAtItsCap(t *testing.T) {
	oneMachine(t)
	shortDaemonRetry(t)
	shortDaemonRetryCap(t) // 20ms, 40ms, capped at 40ms: the cap is reached in three attempts

	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)
	m.setCountErr(errors.New("cannot connect to the daemon at http+unix:///nope/docker.sock"))

	cfg, active, blocked := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	const id = "retry-capped-1a4b3c4d"
	queuedTask(t, active, id, "coder")

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop()

	eventually(t, 5*time.Second, "the wait to reach its cap and say so", func() bool {
		return len(linesWith(out, "at its", "cap")) >= 1
	})
	// Several capped waits, so that "once" has been tested against more than the one
	// attempt that hit the cap.
	time.Sleep(200 * time.Millisecond)

	if got := linesWith(out, "at its", "cap"); len(got) != 1 {
		t.Errorf("the wait reaching its cap was said %d times, want once:\n%s", len(got), strings.Join(got, "\n"))
	}
	// Past the cap there is nothing to report: no growth line, and no repeat of the
	// opening one either.
	if got := linesWith(out, "still out of reach after"); len(got) >= 3 {
		t.Errorf("the streak said %d growth lines with a 40ms cap, want the two doublings and nothing after:\n%s",
			len(got), strings.Join(got, "\n"))
	}
	if got := linesWith(out, "docker is out of reach"); len(got) != 1 {
		t.Errorf("the out-of-reach line was said %d times, want once however long the streak runs:\n%s",
			len(got), strings.Join(got, "\n"))
	}
	// And the waits that were said stayed under the cap they stopped at.
	for _, w := range retryWaits(t, out) {
		if w > daemonRetryCap {
			t.Errorf("a retry was said on a wait of %s, longer than the %s cap", w, daemonRetryCap)
		}
	}
	stillBare(t, active, blocked, id)
}

// TestTheRecoveryNamesTheGapItCovered: the line saying the daemon answers again is read
// after the fact - "how long was nothing running?" - so it carries the number of attempts
// and the time they cost, and both have to be the real ones rather than a zero that came
// from forgetting when the streak started.
func TestTheRecoveryNamesTheGapItCovered(t *testing.T) {
	oneMachine(t)
	shortDaemonRetry(t)

	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)
	m.setCountErr(errors.New("cannot connect to the daemon at http+unix:///nope/docker.sock"))

	// The ticket is only there to give the streak something to refuse; what the recovery
	// does with it is another test's claim.
	cfg, active, _ := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	const id = "recovery-gap-1a4b3c4d"
	queuedTask(t, active, id, "coder")

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop()

	// Two growth lines means three attempts, which is a streak worth a count.
	eventually(t, 5*time.Second, "the streak to reach a third attempt", func() bool {
		return len(retryWaits(t, out)) >= 2
	})

	m.setCountErr(nil)
	eventually(t, 5*time.Second, "the recovery to be said", func() bool {
		return len(linesWith(out, "docker answers again after")) == 1
	})

	line := linesWith(out, "docker answers again after")[0]
	attempts, gap := recoveryGap(t, line)
	if attempts < 3 {
		t.Errorf("recovery line = %q, named %d attempts after at least three were made", line, attempts)
	}
	// The gap is the wall clock between the first failure and this one, and at least the
	// two waits the streak already said were spent in it.
	if want := retryWaits(t, out)[0]; gap < want {
		t.Errorf("recovery line = %q, said a gap of %s, shorter than the %s the first retry waited", line, gap, want)
	}
}

// recoveryGap reads the attempts and the time out of the line that says the daemon
// answers again, and fails the test if the line is not in that shape.
func recoveryGap(t *testing.T, line string) (int, time.Duration) {
	t.Helper()
	const (
		after = "after "
		mid   = " attempts, "
		end   = " of retries"
	)
	i, j, k := strings.Index(line, after), strings.Index(line, mid), strings.Index(line, end)
	if i < 0 || j <= i || k <= j {
		t.Fatalf("recovery line %q is not in the shape the gate says it in", line)
	}
	attempts, err := strconv.Atoi(line[i+len(after) : j])
	if err != nil {
		t.Fatalf("recovery line %q: attempts: %v", line, err)
	}
	gap, err := time.ParseDuration(line[j+len(mid) : k])
	if err != nil {
		t.Fatalf("recovery line %q: the gap: %v", line, err)
	}
	return attempts, gap
}

// shortDaemonRetryCap shrinks the cap on the doubling as well as its start, so a test can
// watch the wait stop growing instead of waiting out sixty seconds of doublings.
func shortDaemonRetryCap(t *testing.T) {
	t.Helper()
	old := daemonRetryCap
	daemonRetryCap = 40 * time.Millisecond
	t.Cleanup(func() { daemonRetryCap = old })
}

// TestARunThatGivesUpBeforeItsContainerHandsTheSlotBack: the slot is taken with a
// container before the ticket is claimed, so a run that gives up between that create and
// the start owes the machine the container back. Here it gives up on its own log file:
// agent.logDir names something that cannot hold a directory, which fails the run after
// the reservation and before the container is entered. A created container counts
// against agent.max on every server for as long as it is there, so the slot has to go,
// with the container named in the log for anyone counting what is left.
func TestARunThatGivesUpBeforeItsContainerHandsTheSlotBack(t *testing.T) {
	oneMachine(t)
	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t) // a run that did reach its container would be holding it; this one must not

	cfg, active, _ := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	// A regular file where the run's log tree wants to go: the plan is fine, the
	// reservation is made, and then the run cannot write its log.
	logs := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(logs, []byte("a file, not a directory\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", logs, err)
	}
	cfg.Agent.LogDir = logs

	const id = "run-gave-up-1a4b3c4d"
	queuedTask(t, active, id, "coder")

	var (
		mu       sync.Mutex
		reserved string
	)
	m.setOnMake(func(_ docker.ContainerSpec, made string) {
		mu.Lock()
		defer mu.Unlock()
		reserved = made
	})

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop() // stop is idempotent, and a test that fails partway must not leak the poll

	eventually(t, 5*time.Second, "the reservation to be made and handed back", func() bool {
		return m.madeCount() >= 1 && len(linesWith(out, "handed back")) >= 1
	})
	if got := m.beganFor("coder"); got != 0 {
		t.Errorf("runs started = %d, want none: the run was to give up before its container", got)
	}

	// The line names the container it let go of, since that is what a person would go
	// and look for if it had not.
	mu.Lock()
	slot := reserved
	mu.Unlock()
	line := linesWith(out, "handed back")[0]
	if !strings.Contains(line, slot) {
		t.Errorf("hand-back line = %q, want it to name the container %s", line, slot)
	}

	stop()
	if made, gone := m.madeCount(), m.removedCount(); made != gone {
		t.Errorf("containers made %d, taken away %d: a run that gave up left a slot held", made, gone)
	}
	if up := m.up(); up != 0 {
		t.Errorf("the machine still holds %d containers: %v", up, m.held())
	}
}

// TestACountThatNeverAnswersIsGivenUpOn: the daemon that accepts the connection and then
// says nothing is the worst shape of unreachable, because it answers no error, so the
// out-of-reach path - the log line, the skipped scan, the backing off - would never
// start and the polling goroutine would sit in the count until the process ended. The
// gate gives up on one call at its deadline, which turns the wedge into that path.
func TestACountThatNeverAnswersIsGivenUpOn(t *testing.T) {
	oneMachine(t)
	shortDaemonCall(t) // 25ms here, where the server gives a call ten seconds

	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)

	// A count that never answers, the way a wedged daemon answers nothing.
	hang := make(chan struct{})
	letGo := sync.OnceFunc(func() { close(hang) })
	t.Cleanup(letGo)
	countAgentContainers = func(ctx context.Context) (*docker.Counts, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-hang:
			return nil, errors.New("the test let go of the daemon")
		}
	}

	cfg, active, blocked := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	const id = "wedged-count-1a4b3c4d"
	queuedTask(t, active, id, "coder")

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop()

	// Noticed, and said, in about one deadline rather than never. The window is a
	// second: two orders of magnitude more than the 25ms this test set, and a fraction
	// of the hour a run timeout would have been.
	eventually(t, time.Second, "a count that never answers to be given up on", func() bool {
		return len(linesWith(out, "docker is out of reach")) >= 1
	})
	line := linesWith(out, "docker is out of reach")[0]
	if !strings.Contains(line, "deadline exceeded") {
		t.Errorf("out-of-reach line = %q, want the deadline the call ran out as the reason", line)
	}
	stillBare(t, active, blocked, id)
	if got := m.madeCount(); got != 0 {
		t.Errorf("containers made = %d, want none on a machine that was never counted", got)
	}

	letGo() // free anything still in a count before the poll is asked to stop
	stop()
}

// TestACreateThatNeverAnswersHandsTheLockBack: the create is the call made with the
// machine lock held, so a daemon that sits on it sits on every other server on this
// machine as well. It is given the same deadline, and the proof the lock came back is the
// machine being asked again - never queued on the lock - and then the ticket being claimed
// once the daemon takes a create at all, which is a slot taken under that same lock.
//
// The refusal is one line, as it is for a daemon that answers and says no: what the log
// has to carry is that the create was given up on and that a container may exist anyway,
// and one telling of each is enough to go and look.
func TestACreateThatNeverAnswersHandsTheLockBack(t *testing.T) {
	oneMachine(t)
	shortDaemonCall(t)
	shortCapacityPoll(t) // the refused create lengthens the wait, and this test wants several of them

	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)

	// A create that answers nothing until its deadline - and, once the test lets go,
	// takes the container the way the daemon behind the fake does.
	hang := make(chan struct{})
	letGo := sync.OnceFunc(func() { close(hang) })
	t.Cleanup(letGo)
	createContainer = func(ctx context.Context, spec docker.ContainerSpec) (string, error) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-hang:
			return m.create(ctx, spec)
		}
	}

	cfg, active, blocked := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	const id = "wedged-create-1a4b3c4d"
	queuedTask(t, active, id, "coder")

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop()

	eventually(t, 5*time.Second, "the create to be given up on", func() bool {
		return len(linesWith(out, "cannot reserve a slot")) >= 1
	})
	line := linesWith(out, "cannot reserve a slot")[0]
	if !strings.Contains(line, "deadline exceeded") {
		t.Errorf("refusal = %q, want the deadline the create ran out as the reason", line)
	}
	// A create that was asked for and never answered may have made a container after
	// all, and it holds a slot with none of this server's bookkeeping on it, so the log
	// says where to look - once, since where to look is one command however many attempts
	// ran out.
	if got := linesWith(out, "may exist all the same", "label="+docker.LabelManagedBy+"="+docker.ManagedBy); len(got) != 1 {
		t.Errorf("lines naming a container that may exist = %d, want the one naming the label filter:\n%s",
			len(got), out.String())
	}
	stillBare(t, active, blocked, id)
	if got := m.up(); got != 0 {
		t.Errorf("the machine holds %d containers: %v", got, m.held())
	}

	// The loop went round again, on the machine's own count rather than queued behind the
	// lock: a create that gave up with the lock still in its hands would have left this
	// server waiting on itself, and the line saying so is the proof it did not.
	seen := m.countsMade()
	eventually(t, 5*time.Second, "the loop to keep counting after the create gave up", func() bool {
		return m.countsMade() >= seen+2
	})
	if got := linesWith(out, "waiting for the agent lock"); len(got) != 0 {
		t.Errorf("the server queued on a lock it had given up on:\n%s", strings.Join(got, "\n"))
	}
	if got := linesWith(out, "cannot reserve a slot"); len(got) != 1 {
		t.Errorf("the refusal was said %d times over several attempts, once per reason wanted:\n%s",
			len(got), strings.Join(got, "\n"))
	}

	// The daemon takes a create again: the ticket that waited is claimed, which is a slot
	// taken under the lock this server gave up on and got back.
	letGo()
	eventually(t, 5*time.Second, "the waiting ticket to be claimed", func() bool {
		return len(wipOf(active, id)) == 1
	})

	stop()
}

// TestTheLockedCountSaysWhatItWasCountingFor: a count that fails with the machine lock
// held is a slot that could not be taken, not a scan that was skipped - and the scan
// that came a moment earlier answered fine. The streak is the daemon being out of reach
// either way; the line that opens it says what this one cost.
func TestTheLockedCountSaysWhatItWasCountingFor(t *testing.T) {
	oneMachine(t)
	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)

	// The daemon is out of reach for the count taken under the lock and for no other,
	// so the streak opens here rather than on a scan.
	m.setOnCount(func(int) {
		if machineLockBusy(t) {
			m.setCountErr(errors.New("the unix socket went away mid-count"))
			return
		}
		m.setCountErr(nil)
	})

	cfg, active, blocked := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	const id = "locked-count-1a4b3c4d"
	queuedTask(t, active, id, "coder")

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop()

	eventually(t, 5*time.Second, "the streak to open with the slot it cost", func() bool {
		return len(linesWith(out, "docker is out of reach", "no slot can be taken for one coder container for task", id)) >= 1
	})
	if got := linesWith(out, "skipping this scan"); len(got) != 0 {
		t.Errorf("the scan's sentence was said for a count taken under the lock:\n%s\nlog:\n%s",
			strings.Join(got, "\n"), out.String())
	}
	stillBare(t, active, blocked, id)
	if got := m.madeCount(); got != 0 {
		t.Errorf("containers made = %d, want none: the count that decides did not answer", got)
	}
}

// TestATicketTheDaemonRefusesDoesNotHoldUpTheOnesBehindIt: the head of the queue is
// refused a container and the ticket behind it is not, because the refusal is about the
// one task - a bind source that exists for it and nobody else. The head keeps its bare
// name and its turn, the ticket behind it runs, and the refusal is one line rather than
// one per walk.
//
// Both tickets are the same agent's on purpose. The answer to a refused create says
// nothing about the agent, so the walk cannot stop asking on its behalf the way it can
// when a count says its room is gone: a per-agent bound here would put the head back in
// front of the sibling every single walk and the sibling would never be reached.
//
// What the head does cost, and keeps: the plan is made before the machine is asked for a
// slot, so its worktree and branch are cut for it and stay - the note on planRun says why
// that is the deal rather than a leak.
func TestATicketTheDaemonRefusesDoesNotHoldUpTheOnesBehindIt(t *testing.T) {
	oneMachine(t)
	shortCapacityPoll(t) // the refused ticket is retried at the capacity rate, not the poll's
	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)

	const head, next = "refused-head-1a4b3c4d", "refused-next-2b5c4d5e"
	m.setCreateRefusal(func(spec docker.ContainerSpec) error {
		if spec.Labels[docker.LabelTask] == head {
			return fmt.Errorf("nothing to mount for task %s", head)
		}
		return nil
	})

	cfg, active, blocked := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	// The head first in the order, so it is the one the walk meets and refuses.
	queuedTaskPrio(t, active, head, "coder", 5, time.Now().Add(-time.Minute))
	queuedTaskPrio(t, active, next, "coder", 5, time.Now().Add(-30*time.Second))

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop()

	eventually(t, 5*time.Second, "the ticket behind the refused one to be claimed", func() bool {
		return len(wipOf(active, next)) == 1
	})
	stillBare(t, active, blocked, head)
	if got := linesWith(out, "cannot reserve a slot", head); len(got) != 1 {
		t.Errorf("the refusal was said %d times, want once:\n%s", len(got), strings.Join(got, "\n"))
	}
	if got := linesWith(out, "cannot reserve a slot", next); len(got) != 0 {
		t.Errorf("the ticket that ran was told it had no slot:\n%s", strings.Join(got, "\n"))
	}

	// And it stays that way: the head is asked again at the capacity rate, still refused,
	// and still nothing behind it is held up or said twice.
	time.Sleep(400 * time.Millisecond)
	if got := linesWith(out, "cannot reserve a slot"); len(got) != 1 {
		t.Errorf("the refusal was said %d times over several walks, want once:\n%s",
			len(got), strings.Join(got, "\n"))
	}
	if got := m.beganFor("coder"); got != 1 {
		t.Errorf("runs begun = %d, want the one ticket the daemon took:\n%s", got, out.String())
	}
	stillBare(t, active, blocked, head)
}

// TestATicketThatWillNotRenderDoesNotHoldUpTheOnesBehindIt is the same shape with the
// other per-task failure there is, the one that happens before the machine is asked for
// anything: the config's prompt template cannot be executed for this ticket, so there is
// no plan and no run. The ticket is left where it is - the file is fine, the template is
// not - and the walk goes past it to the ticket that plans.
//
// The reason it is worth pinning is that a broken template breaks every ticket the same
// way, and a walk that went on without a per-task dedupe would say so at the poll rate
// forever: this is one line naming the ticket, and the sibling running.
func TestATicketThatWillNotRenderDoesNotHoldUpTheOnesBehindIt(t *testing.T) {
	oneMachine(t)
	m := newFakeMachine()
	m.install(t)
	m.holdRuns(t)

	cfg, active, blocked := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	// A template the config parses and cannot execute, and that fails for one ticket
	// only: a field of the prompt data that is not there.
	cfg.Agent.PromptTemplate = `task {{ .Task.ID }}` +
		`{{if eq .Task.ID "render-head-1a4b3c4d"}} {{ .Nope.Nope }}{{end}}`

	const head, next = "render-head-1a4b3c4d", "render-next-2b5c4d5e"
	queuedTaskPrio(t, active, head, "coder", 5, time.Now().Add(-time.Minute))
	queuedTaskPrio(t, active, next, "coder", 5, time.Now().Add(-30*time.Second))

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop()

	eventually(t, 5*time.Second, "the ticket behind the unplannable one to be claimed", func() bool {
		return len(wipOf(active, next)) == 1
	})
	// Bare, not blocked: nothing about the ticket is wrong, and a config edit may be one
	// reload away.
	stillBare(t, active, blocked, head)
	if got := linesWith(out, "agent.promptTemplate"); len(got) != 1 {
		t.Errorf("the template was said unrenderable %d times, want once per ticket:\n%s",
			len(got), strings.Join(got, "\n"))
	}
	if got := linesWith(out, "agent.promptTemplate", head); len(got) != 1 {
		t.Errorf("the reason does not name the ticket it cost: %v", got)
	}
	if got := m.madeCount(); got != 1 {
		t.Errorf("containers made = %d, want the sibling's one: %v", got, m.held())
	}
}

// TestALockNobodyGivesUpOnEndsTheWalkRatherThanStandingInItPerTicket: the machine lock is
// held - another server is inside, or a stuck one - and this server's timeout gives up.
// That is the machine saying no to anything it could be asked for, so the walk is over
// rather than another wait per ticket: two tickets behind the head would otherwise spend
// two timeouts in one tick and be logged as though the sibling had been refused its own
// room.
func TestALockNobodyGivesUpOnEndsTheWalkRatherThanStandingInItPerTicket(t *testing.T) {
	oneMachine(t)
	holdLock(t, "pid 4242 of orc.ai on host-1 holding it")
	m := newFakeMachine()
	m.install(t)

	// The wait for the lock is the agent's own timeout, so a short one is how this test
	// gets to see several walks.
	wait := 90 * time.Millisecond
	cfg, active, blocked := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2, Timeout: &wait},
	})
	const head, next = "heldlock-head-1a4b3c4d", "heldlock-next-2b5c4d5e"
	queuedTaskPrio(t, active, head, "coder", 5, time.Now().Add(-time.Minute))
	queuedTaskPrio(t, active, next, "coder", 5, time.Now().Add(-30*time.Second))

	out := watchLog(t)
	stop := startServer(t, cfg, active, m)
	defer stop()

	eventually(t, 5*time.Second, "the line about the lock nobody gave up on", func() bool {
		return len(linesWith(out, "gave up waiting for the agent lock")) >= 1
	})
	// Several walks over, and the lock has only ever been the head ticket's trouble: the
	// sibling was never asked, because asking it would be the same wait for the same no.
	time.Sleep(400 * time.Millisecond)
	for _, line := range linesWith(out, "agent lock") {
		if strings.Contains(line, next) {
			t.Errorf("the ticket behind the head was asked for the lock the head was waiting on: %q\nlog:\n%s",
				line, out.String())
		}
	}
	if got := m.madeCount(); got != 0 {
		t.Errorf("containers made = %d, want none behind a lock this server never held: %v", got, m.held())
	}
	stillBare(t, active, blocked, head)
	stillBare(t, active, blocked, next)
}

// TestTheSecondRefusalOfOneReasonEndsTheWalk is the bound on asking, without a poll in
// the way. A refused create sends the walk on, because the reason may be the ticket's
// own; the same reason from a second container in the same walk is the daemon's answer to
// us rather than to that ticket, and a third asking would be a mailbox of tickets hammering
// a daemon that is not listening - each one taking the machine lock another project wants.
func TestTheSecondRefusalOfOneReasonEndsTheWalk(t *testing.T) {
	oneMachine(t)
	m := newFakeMachine()
	m.install(t)

	cfg, _, _ := capacityServer(t, 4, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	agent := cfg.Agents["coder"]
	agent.Name = "coder"
	spec := docker.ContainerSpec{
		Image:  "orc.ai",
		Labels: map[string]string{docker.LabelManagedBy: docker.ManagedBy, docker.LabelAgent: "coder"},
	}
	caps := newCapacity() // after install, so this gate asks the fake
	watchLog(t)           // the refusals are the point here, not the test's output
	ctx := context.Background()

	ask := func(task string) room {
		_, where := caps.reserve(ctx, cfg, agent, task, spec)
		return where
	}

	m.setCreateErr(errors.New("no such image: orc.ai"))
	caps.beginScan(ctx)
	if got := ask("bound-head-1a4b3c4d"); got != roomLookOn {
		t.Errorf("the first refusal of a scan answered %s, want the walk to go on", got)
	}
	if got := ask("bound-next-2b5c4d5e"); got != roomMachineFull {
		t.Errorf("the second refusal of one reason answered %s, want the walk over", got)
	}

	// A reason this walk has not heard is a different condition and worth the asking,
	// which is what keeps a refusal belonging to one task from standing in for a full
	// machine.
	caps.beginScan(ctx)
	m.setCreateErr(errors.New("nothing to mount for it"))
	if got := ask("bound-head-1a4b3c4d"); got != roomLookOn {
		t.Errorf("a refusal of a reason new to the walk answered %s, want the walk to go on", got)
	}
	m.setCreateErr(errors.New("no such image: orc.ai"))
	if got := ask("bound-next-2b5c4d5e"); got != roomLookOn {
		t.Errorf("a refusal of a second reason new to the walk answered %s, want the walk to go on", got)
	}

	// A create that is taken empties the reasons the walk has heard, so a refusal after
	// it starts a fresh count rather than being the second of a streak that ended.
	m.setCreateErr(nil)
	caps.beginScan(ctx)
	id, where := caps.reserve(ctx, cfg, agent, "bound-taken-3c6d5e6f", spec)
	if where != roomTaken || id == "" {
		t.Fatalf("the daemon took nothing: %q, %s", id, where)
	}
	defer m.takeAway(id)
	caps.beginScan(ctx)
	m.setCreateErr(errors.New("no such image: orc.ai"))
	if got := ask("bound-head-1a4b3c4d"); got != roomLookOn {
		t.Errorf("the first refusal after a create was taken answered %s, want the walk to go on", got)
	}
}

// TestSlotLineSaysACapThatWasNeverSet: both counts go into the log on a machine whose
// config named neither number, and a bare 0 there is read as nothing being allowed to run
// rather than as no limit at all.
func TestSlotLineSaysACapThatWasNeverSet(t *testing.T) {
	cfg, _, _ := capacityServer(t, 0, map[string]AgentSpec{"coder": {Provider: "p", Model: "m"}})
	caps := newCapacity()
	caps.counts = &docker.Counts{Total: 4}

	line := caps.slotLine(cfg, "coder")
	if strings.Contains(line, "of its 0") || strings.Contains(line, "agent.max 0") {
		t.Errorf("slotLine = %q, want no bare zero: a 0 cap reads as nothing running", line)
	}
	if !strings.Contains(line, "no cap of its own") || !strings.Contains(line, "no machine-wide cap") {
		t.Errorf("slotLine = %q, want both halves to say their cap is not set", line)
	}

	// With both numbers set, this is the line the refusals and the lock waits carry.
	cfg.Agent.Max = 3
	cfg.Agents["coder"] = AgentSpec{Provider: "p", Model: "m", Max: 2}
	caps.counts = &docker.Counts{Total: 3, ByAgent: map[string]int{"coder": 2}}
	line = caps.slotLine(cfg, "coder")
	if !strings.Contains(line, "coder has 2 up of its 2") || !strings.Contains(line, "3 up of agent.max 3") {
		t.Errorf("slotLine = %q, want both counts with both caps", line)
	}
}

// shortDaemonCall shortens the deadline on one docker call, so a test can watch a wedged
// daemon be noticed rather than sit in it for ten seconds.
func shortDaemonCall(t *testing.T) {
	t.Helper()
	old := daemonCallTimeout
	daemonCallTimeout = 25 * time.Millisecond
	t.Cleanup(func() { daemonCallTimeout = old })
}

// shortCapacityPoll shortens the full-machine wait so a test can watch several of them.
func shortCapacityPoll(t *testing.T) {
	t.Helper()
	old := capacityPoll
	capacityPoll = 120 * time.Millisecond
	t.Cleanup(func() { capacityPoll = old })
}

// shortDaemonRetry does the same for the docker-unreachable backoff.
func shortDaemonRetry(t *testing.T) {
	t.Helper()
	old := daemonRetryStart
	daemonRetryStart = 20 * time.Millisecond
	t.Cleanup(func() { daemonRetryStart = old })
}
