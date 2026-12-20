package main

// Whose turn it is to claim.
//
// Two kinds of test here. The first is the rotation on its own: a queue's "do I have anything
// claimable" answer is a function the test holds, so a round can be walked through without a
// mailbox, a daemon or a second goroutine, and the three rules the ticket names - the pick moving
// to the project behind the one that claimed, an empty queue taking no turn, an attempt that
// claimed nothing moving nothing - can be said exactly rather than inferred from timing.
//
// The second is two polls sharing one rotation on one machine, with the runs held by the fake so
// that the test decides when a slot comes free. That is the only way to see the thing the cursor
// exists for: which queue the next free slot went to, out of two that were both asking for it.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CalebFrench/docker"
)

// turnProbe is one queue's answer to "do you have anything claimable", held by the test. The real
// answer is a look at a directory; what a rotation test needs is to empty and fill a queue without
// touching a filesystem, and to be asked when it is asked.
type turnProbe struct {
	mu    sync.Mutex
	ready bool

	// calls is how many looks asked this queue, and hook is something to do while answering. Both
	// are for the tests about what a look costs and what it holds: the walks a rotation does, and
	// whether it holds anything while doing them. See turnView.probes and claimTurn.nextIs.
	calls int
	hook  func()
}

func (p *turnProbe) set(ready bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ready = ready
}

// onAsking puts something in the way of the answer, which is how a test says what the rotation was
// holding when the answer was asked: what the hook does with the rotation waits on that holding.
func (p *turnProbe) onAsking(hook func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hook = hook
}

// asked is the number of looks that wanted this queue's answer.
func (p *turnProbe) asked() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *turnProbe) probe() bool {
	p.mu.Lock()
	p.calls++
	ready, hook := p.ready, p.hook
	p.mu.Unlock()

	if hook != nil {
		hook()
	}
	return ready
}

// turnFixture is a rotation over named queues, each under a directory of its own so a name
// resolves the way a real project's does.
type turnFixture struct {
	t      *testing.T
	turn   *claimTurn
	dirs   map[string]string
	probes map[string]*turnProbe
}

func newTurnFixture(t *testing.T, names ...string) *turnFixture {
	t.Helper()

	root := t.TempDir()
	f := &turnFixture{
		t:      t,
		turn:   newClaimTurn(),
		dirs:   map[string]string{},
		probes: map[string]*turnProbe{},
	}
	for _, name := range names {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		p := &turnProbe{ready: true}
		f.dirs[name] = dir
		f.probes[name] = p
		f.turn.watch(dir, p.probe)
	}
	return f
}

// wants is one poll asking whether it may look at the machine now: its loop woke, and the answer is
// whether the rotation let it. looked is the rest of that poll - it scanned its own tickets and
// nothing started - which is what spends the pick. Both are here because the split between being
// offered a look and having one count is the part of the rotation that is easy to get wrong and
// impossible to see from the outside: a queue turned away because the machine had no slot was never
// looked at in any sense that matters, and must not lose its place to the queue whose tick happened
// to fall later. The failure names the state it promised from, since a round of polls is exactly
// the thing a test wants to read rather than infer.
func (f *turnFixture) wants(name string, may bool) {
	f.t.Helper()

	if got := f.turn.nextIs(f.dirs[name]); got != may {
		f.t.Fatalf("%s was told %v, want %v\n  the pick is index %d of %v\n  looked since the last claim: %v",
			name, got, may, f.turn.cursor, queueNames(f.turn.order, f.dirs), queueNames(sortedKeys(f.turn.passed), f.dirs))
	}
}

// looked finishes the poll that wants started: the queue scanned, and nothing started out of it, for
// a reason of its own. That is what sets it aside for the round.
func (f *turnFixture) looked(name string) {
	f.turn.spentPick(f.dirs[name])
}

// refusedByTheMachine finishes the other kind of poll: it got as far as the machine, and the machine
// had no room, or could not be counted, which is nobody's turn to lose. The round of looks starts
// over, so a look that counted before the machine filled is not held against the queue that earned
// it.
func (f *turnFixture) refusedByTheMachine(name string) { f.turn.noRoom() }

func (f *turnFixture) claim(name string) { f.turn.claimed(f.dirs[name]) }

// empty and fill are the queue having nothing claimable and having something. The first is what an
// empty mailbox is from the rotation's side; whether the reason is no files, every file claimed, or
// a queue that could not be read is the probe's business, not the rotation's.
func (f *turnFixture) empty(name string) { f.probes[name].set(false) }
func (f *turnFixture) fill(name string)  { f.probes[name].set(true) }

// asks is how many of the looks so far walked this queue's mailbox, which is the cost of a
// rotation said in the one unit that matters to the project paying for it.
func (f *turnFixture) asks(name string) int { return f.probes[name].asked() }

// queueNames is a list of identities spelled the way the test named them, for a failure message a
// person can read.
func queueNames(order []string, dirs map[string]string) []string {
	byDir := map[string]string{}
	for name, dir := range dirs {
		byDir[projectIdentity(dir)] = name
	}
	out := make([]string, 0, len(order))
	for _, dir := range order {
		if name, ok := byDir[dir]; ok {
			out = append(out, name)
			continue
		}
		out = append(out, dir)
	}
	return out
}

// TestAProjectThatClaimedIsBehindTheProjectsThatDidNot is the cursor in one line, and the reason one
// exists: a round of polls looks at each queue with something to claim exactly once, and it starts
// the round behind the project that took the last ticket. Which project had that ticket is not the
// rotation's business - the first round belongs to whichever loop started first - so this states the
// rule from a claim the test makes itself, over three queues asked in an order the rotation does not
// control.
func TestAProjectThatClaimedIsBehindTheProjectsThatDidNot(t *testing.T) {
	f := newTurnFixture(t, "alpha", "beta", "gamma")
	f.claim("alpha") // alpha had a ticket and took it; the round after this starts at beta

	// The loops wake in the order gamma, alpha, beta, which is none of the orders the rotation
	// prefers. What they get is beta, then gamma, then alpha: the list, walked from the cursor.
	f.wants("gamma", false)
	f.wants("alpha", false)
	f.wants("beta", true)
	f.looked("beta")
	f.wants("gamma", true)
	f.looked("gamma")
	f.wants("alpha", true)
	f.looked("alpha")

	// Every queue has now been looked at since that claim, so this round is over. beta asking again
	// is refused - one look a round is what makes the order mean anything - and the poll that finds
	// the round spent is refused with it, since finding out a round is over costs a queue nothing.
	f.wants("beta", false)
	f.wants("gamma", false)
	// The round after starts where this one did: beta first, because beta is the queue that claimed
	// last and alpha is behind it.
	f.wants("beta", true)
}

// TestAnEmptyQueueTakesNoTurn is the first of the two things that are not a turn. A queue with
// nothing claimable is not counted: the busy project is not made to wait a round on a mailbox that
// has nothing to give it, and it is not given a second turn for it either. Then the empty project
// gets a ticket, and it is asked the tick it has one - which is the same rule from the side of the
// queue that was passed over, and the half a bare round-robin gets wrong.
func TestAnEmptyQueueTakesNoTurn(t *testing.T) {
	f := newTurnFixture(t, "alpha", "beta")
	f.empty("beta")

	// alpha is on its own, and none of it costs beta a turn: alpha keeps being asked and keeps
	// being the one the pick belongs to, because beta is not in the running. It is asked even
	// though it has looked, and looked again - an empty queue is not a queue waiting on it.
	for range 3 {
		f.wants("alpha", true)
		f.looked("alpha")
		f.claim("alpha")
	}

	// beta has a ticket now. alpha claimed a moment ago, so the pick is alpha's - and it gives it
	// up at once, because the queue behind it has work and has never been looked at.
	f.fill("beta")
	f.wants("alpha", false)
	f.wants("beta", true)
}

// TestAClaimThatClaimedNothingMovesTheCursorNowhere is the second of the two. A scan that took no
// ticket - a dependency unmet, a plan that will not build, another loop winning the file out from
// under the rename - says nothing about who goes next, so the cursor does not move. What moves is
// the round: the queue that looked is set aside for the rest of it, which is the half that stops one
// project's own trouble holding up the machine.
func TestAClaimThatClaimedNothingMovesTheCursorNowhere(t *testing.T) {
	f := newTurnFixture(t, "alpha", "beta")

	f.wants("alpha", true) // alpha has the pick, looks, and takes nothing
	f.looked("alpha")
	f.wants("beta", true) // beta is looked at in this same round, not the next one
	f.looked("beta")
	f.wants("alpha", false) // both have been looked at with nothing claimed: the round is spent
	f.wants("beta", false)  // and the round after starts where this one did, at alpha
	f.wants("alpha", true)  // the pick alpha never gave up

	// A claim is what closes a round, so a failed look is not held against alpha once anybody has
	// taken a ticket: beta claimed, so the next round starts behind beta, which is alpha.
	f.claim("beta")
	f.wants("beta", false)
	f.wants("alpha", true)
}

// TestALookTheMachineRefusedCostsNoTurn is the difference between waiting for a turn and losing one,
// and the reason being offered a look and having it count are two answers rather than one. One slot,
// two queues: alpha takes it, and every queue behind that is refused for want of a slot - the
// machine at agent.max, its containers uncountable, a create turned down for room - is the same
// answer for every project on the list, so it spends nothing. When the slot comes free, beta has the
// pick it never lost.
//
// Spend the pick on a refusal instead and the round closes on looks that could not have claimed
// anything, the next round opens with every queue eligible and unordered in practice, and the freed
// slot goes to whichever tick fell after it. That is how one project's queue got worked through
// while another's tickets sat untouched, and it is why this test is here.
func TestALookTheMachineRefusedCostsNoTurn(t *testing.T) {
	f := newTurnFixture(t, "alpha", "beta")

	f.wants("alpha", true)
	f.claim("alpha") // one slot, and alpha took it; the pick is beta's now

	// beta is offered the look and the machine has no room for it, so no look happens and nothing
	// is spent. alpha, which claimed, cannot step into the gap: the pick is not its question.
	f.wants("beta", true)
	f.refusedByTheMachine("beta")
	f.wants("alpha", false)
	f.wants("beta", true)
	f.refusedByTheMachine("beta")

	// The slot comes free. beta asks first because beta is where the pick has been sitting, and it
	// takes the slot - not because its tick was the lucky one.
	f.claim("beta")
	f.wants("alpha", true)
}

// TestAMachineThatFilledIsNotARoundThatHappened is the same rule at the awkward end: a queue looks,
// spends its pick honestly - its agents are full of its own runs, and the machine has room, so the
// projects behind it are right to be asked - and then the machine fills and empties again while it is
// still set aside. The look it spent is not held against it across a machine that could not have
// claimed anything in between, because when the slot comes free that queue is at the head of the line
// and the slot is its turn, not whichever project's tick happened to land second.
func TestAMachineThatFilledIsNotARoundThatHappened(t *testing.T) {
	f := newTurnFixture(t, "alpha", "beta")

	f.wants("alpha", true)
	f.looked("alpha") // alpha's own agents are full while the machine has room: its look counted
	f.wants("beta", true)
	f.refusedByTheMachine("beta") // and the machine filled before beta could use its turn

	// alpha is back at the head, which is where it will take the slot when one comes free.
	f.wants("alpha", true)
	f.claim("alpha")
	f.wants("beta", true)
}

// TestSoloLeavesEveryOtherQueueAloneUntilItsOwnIsDry is solo from inside the rotation: one queue is
// claimed from and the others are not even asked, and the solo ends the moment the named queue has
// nothing left to claim - by itself, saying so, with the other queues back in the running without
// anybody being told.
func TestSoloLeavesEveryOtherQueueAloneUntilItsOwnIsDry(t *testing.T) {
	f := newTurnFixture(t, "alpha", "beta")
	logs := captureLog(t)

	f.turn.soloOn(f.dirs["alpha"])
	if dir, on := f.turn.soloState(); !on || dir != projectIdentity(f.dirs["alpha"]) {
		t.Fatalf("soloState = %q, %v: want the solo on with alpha named", dir, on)
	}

	// alpha keeps the pick for as many claims as its queue yields. Nothing here waits for a run to
	// end: the queue has tickets, so the queue is asked. beta is not asked at all.
	for range 3 {
		f.wants("beta", false)
		f.wants("alpha", true)
		f.claim("alpha")
	}

	// The queue is empty. The next time its own loop asks is the moment the server can know, and the
	// answer it gets is no - and beta, which has work and was never asked, is next.
	f.empty("alpha")
	f.wants("alpha", false)
	if _, on := f.turn.soloState(); on {
		t.Error("solo is still on after its project's queue emptied")
	}
	// And the ending is said once, by the rotation, with nobody being asked to say it.
	if lines := logLinesWith(t, logs, "solo: over", "alpha", "nothing left to claim"); len(lines) != 1 {
		t.Errorf("the log said the solo ending %d times, want once: %v", len(lines), lines)
	}

	// alpha's queue has tickets again and it is an ordinary queue now: the pick is beta's, because
	// beta has work and has not been looked at, and alpha's turn comes after that - a turn, where a
	// moment ago it was the only queue in the machine.
	f.fill("alpha")
	f.wants("alpha", false)
	f.wants("beta", true)
	f.looked("beta")
	f.wants("alpha", true)
}

// TestSoloOffEndsTheSoloBeforeItsQueueIsDry is the other way a solo ends, and the sooner one. The
// named project still has tickets, which is the only reason the solo was holding; saying the word is
// enough, and the queue that was waiting takes its turn with nothing left to wait for.
func TestSoloOffEndsTheSoloBeforeItsQueueIsDry(t *testing.T) {
	f := newTurnFixture(t, "alpha", "beta")
	logs := captureLog(t)

	f.turn.soloOn(f.dirs["alpha"])
	f.wants("beta", false)
	f.wants("alpha", true)
	f.claim("alpha")
	f.wants("beta", false) // alpha's queue is still full, and the solo is still on

	if !f.turn.soloOff() {
		t.Fatal("soloOff says there was nothing to end, with a solo on")
	}
	if _, on := f.turn.soloState(); on {
		t.Error("solo is still on after soloOff")
	}
	// beta takes the turn it was owed, with alpha's tickets still sitting in alpha's queue.
	f.wants("beta", true)
	if lines := logLinesWith(t, logs, "solo: over", "solo off"); len(lines) != 1 {
		t.Errorf("the log said the solo ending %d times, want once: %v", len(lines), lines)
	}

	// Ending one that is not on is not a fault, but it is not a change either.
	if f.turn.soloOff() {
		t.Error("soloOff ended a solo that was already off")
	}
}

// TestSoloReplacedByNameSaysWhichGaveWay is the third way a solo ends and the only one a person
// types twice: setting a solo over a solo ends the first of them. It is not a fault and it is not
// silence either - the solo they set first has stopped, and the log is the only place either of them
// is written down. What it does not say is every project being claimed from again, because nobody is:
// the queue in front of the cursor has changed its name and every other queue is still behind one.
func TestSoloReplacedByNameSaysWhichGaveWay(t *testing.T) {
	f := newTurnFixture(t, "alpha", "beta")
	logs := captureLog(t)

	f.turn.soloOn(f.dirs["alpha"])
	f.turn.soloOn(f.dirs["beta"])

	if dir, on := f.turn.soloState(); !on || dir != projectIdentity(f.dirs["beta"]) {
		t.Fatalf("soloState = %q, %v: want the solo on with beta named", dir, on)
	}
	if lines := logLinesWith(t, logs, "solo: over", f.dirs["alpha"], "gave its place to", f.dirs["beta"]); len(lines) != 1 {
		t.Errorf("the log said alpha gave its place to beta %d times, want once: %v", len(lines), lines)
	}

	// The queue that gave way is not back in the running: it is behind a solo, the same one every
	// other queue is, and the new one is claimed from.
	f.wants("alpha", false)
	f.wants("beta", true)
	f.claim("beta")

	// The name said twice is one solo and not two, so setting it over itself changes nothing and has
	// nothing to write down.
	f.turn.soloOn(f.dirs["beta"])
	if lines := logLinesWith(t, logs, "gave its place to"); len(lines) != 1 {
		t.Errorf("the log said a solo gave its place %d times, want the one time: %v", len(lines), lines)
	}
	if lines := logLinesWith(t, logs, "solo: over", "claimed from again"); len(lines) != 0 {
		t.Errorf("the log said every project is claimed from again, and one project is not: %v", lines)
	}
}

// TestARotationOfOneIsTheQueueItHas is the shape every mailbox test has always been, and the shape
// every standalone poll is: one queue, no server watching a list, nothing to wait for and nobody to
// tell. A nil turn is not a missing rotation to be puzzled by; it is the absence of one.
func TestARotationOfOneIsTheQueueItHas(t *testing.T) {
	var turn *projectTurn

	for range 3 {
		if !turn.isNext() {
			t.Fatal("a poll with no rotation was told to wait")
		}
		turn.spentPick() // no panic, and no server to tell
		turn.claimed()
	}
}

// TestAQueueWithNoPlaceInLineIsNotLeftThere is the one queue the rotation cannot place: a poll that
// came with a turn for a project the rotation was never told about. The server registers a queue at
// the watch that starts its loop, so arriving without a place is a bookkeeping fault rather than a
// state to design around - and the difference between the two answers it could be given is the
// difference between waiting and never. It goes, it says once that it had no place, and a solo still
// outranks it: solo names the one queue claimed from, and a queue that wandered in is not it.
func TestAQueueWithNoPlaceInLineIsNotLeftThere(t *testing.T) {
	f := newTurnFixture(t, "alpha", "beta")
	logs := turnLog(t)

	stray := filepath.Join(t.TempDir(), "stray")
	if err := os.MkdirAll(stray, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", stray, err)
	}

	// alpha has had its look and is set aside for the round, so beta holds the pick.
	f.looked("alpha")
	f.wants("beta", true)

	for range 2 {
		if !f.turn.nextIs(stray) {
			t.Fatal("a queue with no place in line was told to wait, which is a wait it can never end")
		}
	}
	if got := logLinesWith(t, logs, "never watched"); len(got) != 1 {
		t.Errorf("the rotation said %d lines about the queue with no place, want the one:\n%s",
			len(got), strings.Join(got, "\n"))
	}

	f.turn.soloOn(f.dirs["beta"])
	if f.turn.nextIs(stray) {
		t.Error("a queue with no place claimed under a solo set over another project")
	}
	f.wants("alpha", false) // under a solo, a queue with a place waits too
	f.wants("beta", true)
}

// TestAQueueThatStoppedBeingPolledHoldsNothing is a project coming off the machine's list, seen from
// the rotation. Its claims stop, its loop ends with its last run, and its mailbox is left exactly as
// it stands - so its queue answers "do you have anything claimable" yes for as long as the server
// runs, to anyone who asks, while nothing ever asks it. A queue like that left in line holds first
// pick for ever: it never spends its pick and never claims, so the round never closes and every
// project still being polled is told to wait on a mailbox nobody reads. That is the one state the
// rotation cannot hold, and the server ends it by taking the queue out when the claims stop.
func TestAQueueThatStoppedBeingPolledHoldsNothing(t *testing.T) {
	f := newTurnFixture(t, "alpha", "beta", "gamma")
	logs := turnLog(t)

	f.claim("alpha") // the pick is beta's, and alpha is the project that has just gone
	f.turn.unwatch(f.dirs["alpha"])

	// The pick still means beta, which is who had it before the list moved, and beta is asked from
	// with alpha out of the running: three ticks' worth, because the failure this is about is a round
	// that can never close, and one green tick does not say the next one is green.
	for i := range 3 {
		f.wants("beta", true)
		if got := f.asks("alpha"); got != 0 {
			t.Fatalf("alpha's queue was asked on tick %d, so it is still in the running", i)
		}
		f.looked("beta")
		f.wants("gamma", true)
		f.looked("gamma")
		f.claim("gamma") // a claim re-arms the round, which is what a working machine does
	}

	// And a solo naming the project that went ends at the taking-out, since what ends a solo is that
	// queue's own scan saying it is out of work, and a queue with no loop never runs one. Without
	// this the solo holds every project on the machine, and the only way out is `solo off`.
	f.turn.soloOn(f.dirs["beta"])
	f.turn.unwatch(f.dirs["beta"])
	if _, on := f.turn.soloState(); on {
		t.Error("the solo names a project that is no longer watched, and nothing will ever ask it whether it is done")
	}
	if got := logLinesWith(t, logs, "taken off the machine's list"); len(got) != 1 {
		t.Errorf("the rotation said %d lines about the solo that went with its project, want the one:\n%s",
			len(got), strings.Join(got, "\n"))
	}
	f.wants("gamma", true)
}

// TestTheQueueThatAsksIsNotAskedTwiceForOneAnswer is the cost of a look from the side of the queue
// being looked at. The queue asking whether it is next and the queue at the head of the line are the
// same directory more often than not, so a rotation that answers its own question and then restarts
// the walk from the front asks one project's mailbox to do the same listing twice for one tick.
// What a look costs is every queue on the machine once - and the queues behind the head are not
// reached at all, because the answer is settled by the first one with work in it.
func TestTheQueueThatAsksIsNotAskedTwiceForOneAnswer(t *testing.T) {
	f := newTurnFixture(t, "alpha", "beta", "gamma")

	f.wants("alpha", true) // alpha holds the pick: it is first, and it asked
	if got := f.asks("alpha"); got != 1 {
		t.Errorf("alpha's queue was listed %d times for the one answer that it is next, want once", got)
	}
	if got := f.asks("beta") + f.asks("gamma"); got != 0 {
		t.Errorf("the queues behind the one that asked were listed %d times, want not at all", got)
	}

	// gamma's look is the one that has to walk: its own queue, then the head of the line, which is
	// alpha. beta sits behind alpha and nothing about this answer turns on beta having work or not.
	f.wants("gamma", false)
	if got := f.asks("gamma"); got != 1 {
		t.Errorf("gamma's queue was listed %d times for one look, want once", got)
	}
	if got := f.asks("alpha"); got != 2 {
		t.Errorf("alpha was listed %d times across the two looks, want twice: once for its own question and once as the head of the line", got)
	}
	if got := f.asks("beta"); got != 0 {
		t.Errorf("beta was listed %d times, want not at all: the walk stops at the first queue with work that is ahead of the one asking", got)
	}
}

// TestAQueueIsAskedWhetherItHasWorkWithTheRotationGivenBack is the same cost from the side of
// everybody else. A queue's answer is a walk of that project's directory, and a rotation held across
// it is a rotation that answers nobody for as long as the walk takes - not the next queue asking its
// turn, and not the `orc.ai project solo off` a person types when they can see their own queue is
// not moving. So the answers are gathered with the lock given back, and this is the way to say
// whether they are: ask the rotation a question from inside the answer, which is a question that
// waits on that lock and on nothing else.
func TestAQueueIsAskedWhetherItHasWorkWithTheRotationGivenBack(t *testing.T) {
	f := newTurnFixture(t, "alpha", "beta")

	// Under a solo, on purpose: it is the path on which the soloed queue's own answer is the whole
	// decision, and the path on which a held lock is also a solo that cannot be ended.
	f.turn.soloOn(f.dirs["alpha"])
	f.probes["alpha"].onAsking(func() {
		f.turn.soloState()            // the read that `solo off` and both reports make
		f.turn.nextIs(f.dirs["beta"]) // and the question the queue next door is asking
	})

	answered := make(chan bool, 1)
	go func() { answered <- f.turn.nextIs(f.dirs["alpha"]) }()
	select {
	case got := <-answered:
		if !got {
			t.Error("the soloed queue was told to wait while its own answer says it has work")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a queue's mailbox was walked with the rotation held: every other project's turn, and " +
			"every solo off, waits behind the slowest mailbox on the machine")
	}
}

// TestASoloOverAQueueNobodyPollsEndsRatherThanHoldingEverything is the guard on the one solo that
// could otherwise last for ever. A solo ends when the named queue asks whether it is next and finds
// nothing to claim, and that is a question only the queue's own loop asks. A solo over a queue the
// rotation does not hold - a project whose loop is not running - is therefore a solo nothing will
// ever ask about: every other queue is refused by it, and nothing ends it. The command refuses such
// a name (`projectServer.soloOn`), which leaves the case the command cannot see: the loop going away
// after the solo was set. The look that finds it ends it, and says what it ended it for.
func TestASoloOverAQueueNobodyPollsEndsRatherThanHoldingEverything(t *testing.T) {
	f := newTurnFixture(t, "alpha", "beta")
	logs := turnLog(t)

	gone := filepath.Join(t.TempDir(), "gone")
	if err := os.MkdirAll(gone, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", gone, err)
	}
	f.turn.soloOn(gone) // set past the command, since the command refuses this
	if _, on := f.turn.soloState(); !on {
		t.Fatal("the solo was not set, so the guard below proves nothing")
	}

	// alpha is the first queue asked, and a solo it can never end is not a reason to hold it.
	f.wants("alpha", true)
	if dir, on := f.turn.soloState(); on {
		t.Errorf("the solo over %s is still on: every queue behind it is waiting on a question that project's loop never asks", dir)
	}
	if lines := logLinesWith(t, logs, "solo: over", "not being watched"); len(lines) != 1 {
		t.Errorf("the ending of a solo nobody was polling was said %d times, want once: %v", len(lines), lines)
	}

	// beta is then refused for the ordinary reason - alpha holds the pick - and not by a solo.
	f.wants("beta", false)
}

// claimRecord is which project each run was started for, in the order the containers were made. A
// container carries the task it runs in its labels, and a task belongs to the queue it was written
// in, which is the only way to say whose claim this was once two loops are polling.
type claimRecord struct {
	mu         sync.Mutex
	projects   map[string]string // task id -> the project the test wrote it in
	byTask     map[string]string // task id -> the container it was made in
	order      []string          // project names, in the order their runs began
	containers []string          // the same runs' container ids, in that order
}

func newClaimRecord() *claimRecord {
	return &claimRecord{projects: map[string]string{}, byTask: map[string]string{}}
}

// put says which project a task belongs to, before any poll can claim it.
func (r *claimRecord) put(task, project string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.projects[task] = project
}

// make is the fake machine's hook: a container was asked for, so a ticket was claimed.
func (r *claimRecord) make(spec docker.ContainerSpec, id string) {
	name := spec.Labels[docker.LabelTask]

	r.mu.Lock()
	defer r.mu.Unlock()
	r.byTask[name] = id
	project, ok := r.projects[name]
	if !ok {
		project = "untracked-" + name
	}
	r.order = append(r.order, project)
	r.containers = append(r.containers, id)
}

func (r *claimRecord) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.order)
}

func (r *claimRecord) nth(i int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if i >= len(r.order) {
		return ""
	}
	return r.order[i]
}

// nthContainer is the container the i-th claim made, which is the run a test takes away to free the
// slot. A queue's own order of tickets is priority then mtime then name, so a test that wants to end
// the run that is up ends the one the record says is up, not the one it wrote first.
func (r *claimRecord) nthContainer(i int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if i >= len(r.containers) {
		return ""
	}
	return r.containers[i]
}

func (r *claimRecord) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.order...)
}

func (r *claimRecord) container(task string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byTask[task]
}

// turnQueue is one project's side of a two-project server: a repository to cut a tree from, a
// mailbox that polls every ten milliseconds, and the queue its loop reads.
type turnQueue struct {
	cfg     *OrcAiConfig
	active  string
	blocked string
}

func newTurnQueue(t *testing.T, machineMax int) *turnQueue {
	t.Helper()

	cfg, active, blocked, _ := newMailbox(t)
	repo := t.TempDir()
	gitRepo(t, repo)
	cfg.Docker.WorkDir = repo
	cfg.Docker.Image = "orc.ai"
	cfg.Git.WorktreeDir = filepath.Join(t.TempDir(), "worktrees")
	cfg.Mailbox.TaskExt = []string{".md"}
	cfg.Mailbox.Poll = 10 * time.Millisecond
	cfg.Agent.Max = machineMax
	cfg.Agents = map[string]AgentSpec{"coder": {Provider: "p", Model: "m", Max: machineMax}}
	return &turnQueue{cfg: cfg, active: active, blocked: blocked}
}

// startTurnPoll is capacity_test's startServer for a poll that belongs to a server watching more
// than one queue: the loop is handed its place in the rotation, which is what makes two of these
// two projects on one server rather than two servers on one machine.
func startTurnPoll(t *testing.T, q *turnQueue, turn *projectTurn) func() {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	var polling sync.WaitGroup
	polling.Add(1)
	go func() {
		defer polling.Done()
		serveMailbox(ctx, holderOf(q.cfg), q.active, newSubmissions(), nil, turn)
	}()

	stopped := false
	return func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		polling.Wait()
		// The last of the file work a finished run does, so a test that returns while a poll is
		// still moving a ticket does not have its directories taken away underneath it.
		time.Sleep(200 * time.Millisecond)
	}
}

// newTurnServer is two queues and one rotation between them, on one machine whose runs the test
// ends. Nothing polls yet: a loop that starts before its project is in the rotation holds a pick
// nobody registered to take, and a task written after a loop starts is a task whose first tick the
// test is racing.
func newTurnServer(t *testing.T, machineMax int) (*claimTurn, *fakeMachine, *claimRecord, *turnQueue, *turnQueue) {
	t.Helper()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	oneMachine(t)
	// Every test here wants a slot that is not there yet, which the server waits out at
	// capacityPoll - five seconds, right, since a container going away is not a half-second kind
	// of thing. These tests are the ones that would be sitting on it.
	shortCapacityPoll(t)

	alpha, beta := newTurnQueue(t, machineMax), newTurnQueue(t, machineMax)

	// The machine is installed over the ones each queue's config directory put in place, which
	// answer "nothing of ours is up": this server is about what the machine is holding.
	mc := newFakeMachine()
	mc.holdRuns(t)
	mc.install(t)

	rec := newClaimRecord()
	mc.setOnMake(rec.make)

	return newClaimTurn(), mc, rec, alpha, beta
}

// watchTurnServer puts both queues in the rotation and starts their polls, answering the function
// that stops both. The probes are the real ones - a look at the names in that queue - so a test
// empties a queue by claiming out of it, the way a server does.
func watchTurnServer(t *testing.T, turns *claimTurn, queues ...*turnQueue) func() {
	t.Helper()

	var stops []func()
	for _, q := range queues {
		turns.watch(q.active, func() bool { return queueHasClaimable(q.cfg, q.active) })
		stops = append(stops, startTurnPoll(t, q, &projectTurn{server: turns, dir: q.active}))
	}
	return func() {
		for _, stop := range stops {
			stop()
		}
	}
}

// TestOneFreeSlotBetweenTwoProjectsGoesToThemInTurn is the ticket's first requirement, end to end:
// two queues with tickets in them, one slot on the machine, and that slot given to one and then to
// the other, rather than to whichever loop happened to be awake for it.
func TestOneFreeSlotBetweenTwoProjectsGoesToThemInTurn(t *testing.T) {
	turns, mc, rec, alpha, beta := newTurnServer(t, 1)
	turnLog(t)
	rec.put("alpha-one", "alpha")
	rec.put("alpha-two", "alpha")
	rec.put("beta-one", "beta")
	rec.put("beta-two", "beta")
	queuedTask(t, alpha.active, "alpha-one", "coder")
	queuedTask(t, beta.active, "beta-one", "coder")
	queuedTask(t, alpha.active, "alpha-two", "coder")
	queuedTask(t, beta.active, "beta-two", "coder")

	stop := watchTurnServer(t, turns, alpha, beta)
	defer stop()
	defer mc.finishAll()

	eventually(t, 20*time.Second, "the first ticket to be claimed", func() bool { return rec.count() >= 1 })
	first := rec.nth(0)
	if first != "alpha" && first != "beta" {
		t.Fatalf("the first claim came from %q", first)
	}

	// The slot is taken, so the other project's ticket is a bare file with nothing on it: being
	// refused for a full machine costs a queue nothing.
	other, otherQueue := "beta", beta
	if first == "beta" {
		other, otherQueue = "alpha", alpha
	}
	stillBare(t, otherQueue.active, otherQueue.blocked, other+"-one")

	// The slot comes free, and goes to the project that did not have it.
	endRun(t, mc, rec, 0)
	eventually(t, 20*time.Second, "the second ticket to be claimed", func() bool { return rec.count() >= 2 })
	if got := rec.nth(1); got != other {
		t.Errorf("the second claim came from %q, want %q: the pick is the project behind the one that claimed: %v",
			got, other, rec.all())
	}

	// And back again the other way. Both rounds come from the cursor, not from which goroutine
	// won the race to a freed slot.
	endRun(t, mc, rec, 1)
	eventually(t, 20*time.Second, "the third ticket to be claimed", func() bool { return rec.count() >= 3 })
	if got := rec.nth(2); got != first {
		t.Errorf("the third claim came from %q, want %q: %v", got, first, rec.all())
	}
}

// TestAnEmptyQueueHoldsUpNothing is the empty mailbox at the scale of a server: one project with
// three tickets and one with none, one slot, and the busy project worked through without ever
// waiting on a queue that has nothing to give it. The empty project then takes its turn the tick it
// has something, which is the same rule from the side that was passed over.
func TestAnEmptyQueueHoldsUpNothing(t *testing.T) {
	turns, mc, rec, alpha, beta := newTurnServer(t, 1)
	turnLog(t)
	for _, id := range []string{"alpha-one", "alpha-two", "alpha-three"} {
		rec.put(id, "alpha")
		queuedTask(t, alpha.active, id, "coder")
	}

	stop := watchTurnServer(t, turns, alpha, beta)
	defer stop()
	defer mc.finishAll()

	// Which of alpha's three tickets goes in which order is the queue's own business - priority,
	// then mtime, then name - so this counts claims and asks whose each was, and ends whichever run
	// is up. What is being asserted is that all three of them come from alpha without ever waiting
	// on the empty queue next door.
	for i := 0; i < 3; i++ {
		eventually(t, 20*time.Second, "alpha's second ticket to be claimed", func() bool { return rec.count() >= i+1 })
		if got := rec.nth(i); got != "alpha" {
			t.Fatalf("claim %d came from %q, want alpha, whose neighbour's queue is empty: %v", i+1, got, rec.all())
		}
		endRun(t, mc, rec, i)
	}

	// beta has a ticket now, and alpha has none left. The pick was beta's for all the rounds it
	// was empty, and it takes it as soon as there is anything there to take.
	rec.put("beta-one", "beta")
	queuedTask(t, beta.active, "beta-one", "coder")
	eventually(t, 20*time.Second, "beta's ticket to be claimed", func() bool { return rec.count() >= 4 })
	if got := rec.nth(3); got != "beta" {
		t.Errorf("the fourth claim came from %q, want beta: %v", got, rec.all())
	}
}

// TestAPollNothingIsRotatingAboutNeverAsksTheDaemon is the cost the rotation would have added to
// every machine with one project on it, and did not need to. Whether a refusal was the machine's or
// this project's is what makes the machine get counted before a project's own gates, and with one
// queue in the running there is nobody behind it to be fair to: the tick keeps the order a mailbox
// loop has always had, and a poll whose own agents are all busy never reaches the daemon.
func TestAPollNothingIsRotatingAboutNeverAsksTheDaemon(t *testing.T) {
	_, mc, rec, alpha, _ := newTurnServer(t, 1)
	turnLog(t)
	rec.put("alpha-one", "alpha")
	rec.put("alpha-two", "alpha")
	queuedTask(t, alpha.active, "alpha-one", "coder")

	// No turn at all: the shape every mailbox test has always been, and every `task` command's
	// poll of its own queue.
	stop := startTurnPoll(t, alpha, nil)
	defer stop()
	defer mc.finishAll()

	eventually(t, 20*time.Second, "the first ticket to be claimed", func() bool { return rec.count() >= 1 })
	queuedTask(t, alpha.active, "alpha-two", "coder")

	// The one run this machine allows is up, so every tick from here is a tick whose own agents are
	// all busy - ten of them at this queue's ten-millisecond poll - and each of them answers "not
	// now" out of the project's own gates without asking the daemon what it is holding.
	if got := mc.up(); got != 1 {
		t.Fatalf("the machine holds %d containers, want the one run holding alpha's agent", got)
	}
	before := mc.countsMade()
	time.Sleep(100 * time.Millisecond)
	stillBare(t, alpha.active, alpha.blocked, "alpha-two")
	if got := mc.countsMade(); got != before {
		t.Errorf("a poll with no rotation made %d container counts over %d while its own agents were full, want none: the machine is asked first only where whose-no-it-was decides something",
			got-before, before)
	}
}

// TestAPollWithAQueueBehindItDoesAskTheDaemonFirst is the other half of that order, so the rule is
// not simply "the gates come first": with another queue in the rotation the machine is counted on a
// tick whose own agents are all busy, because the refusal has to be booked as this project's or as
// the machine's and the queue behind this one is waiting to hear which. A poll that skipped the
// daemon here would keep its pick while it was only ever its own agents that were full, and the
// neighbour would wait on it.
func TestAPollWithAQueueBehindItDoesAskTheDaemonFirst(t *testing.T) {
	turns, mc, rec, alpha, beta := newTurnServer(t, 3)
	turnLog(t)

	// One coder on the agent's cap and three slots on the machine's, so what holds alpha's second
	// ticket is alpha's own gate, with the machine having room the whole time.
	alpha.cfg.Agents = map[string]AgentSpec{"coder": {Provider: "p", Model: "m", Max: 1}}
	for _, id := range []string{"alpha-one", "alpha-two"} {
		rec.put(id, "alpha")
		queuedTask(t, alpha.active, id, "coder")
	}

	// Both queues are in the rotation - the whole of what changes the order - and only alpha's is
	// polled, so every count the fake machine takes is alpha's. beta's queue is empty, which is the
	// cheapest neighbour there is: the walk passes it without starting a run.
	for _, q := range []*turnQueue{alpha, beta} {
		queue := q
		turns.watch(queue.active, func() bool { return queueHasClaimable(queue.cfg, queue.active) })
	}
	stop := startTurnPoll(t, alpha, &projectTurn{server: turns, dir: alpha.active})
	defer stop()
	defer mc.finishAll()

	eventually(t, 20*time.Second, "the first ticket to be claimed", func() bool { return rec.count() >= 1 })
	if got := mc.up(); got != 1 {
		t.Fatalf("the machine holds %d containers, want the one run holding alpha's agent", got)
	}
	before := mc.countsMade()
	time.Sleep(200 * time.Millisecond)
	stillBare(t, alpha.active, alpha.blocked, "alpha-two")
	if got := mc.countsMade() - before; got <= 2 {
		t.Errorf("a poll in a rotation of two made %d container counts over %d while its own agents were full; a tick that has a queue behind it asks the machine first, whatever it then does with the answer",
			got, before)
	}
}

// TestSoloDrainsOneProjectAndLeavesTheOthersTicketsAlone is solo end to end, with a run of the
// other project going while it does. The named project's queue is worked through, the other
// project's tickets stay bare files, nothing already running is stopped, and the solo ends on its
// own when the named queue has nothing left to claim - after which the other project is claimed from
// again with no one asking.
//
// The two projects run different agents on purpose: an agent's cap is machine-wide, so two projects
// wanting one agent name are limited by each other before the rotation gets a say, and this test is
// about the rotation. With coder for alpha and researcher for beta there is a slot on the machine
// free the whole time beta is being refused, which is what makes the middle of the test a claim about
// the solo rather than about capacity.
func TestSoloDrainsOneProjectAndLeavesTheOthersTicketsAlone(t *testing.T) {
	turns, mc, rec, alpha, beta := newTurnServer(t, 3)
	logs := turnLog(t)

	for _, q := range []*turnQueue{alpha, beta} {
		q.cfg.Agents = map[string]AgentSpec{
			"coder":      {Provider: "p", Model: "m", Max: 1},
			"researcher": {Provider: "p", Model: "m", Max: 2},
		}
	}

	rec.put("beta-running", "beta")
	queuedTask(t, beta.active, "beta-running", "researcher")
	rec.put("alpha-one", "alpha")
	rec.put("alpha-two", "alpha")
	queuedTask(t, alpha.active, "alpha-one", "coder")
	queuedTask(t, alpha.active, "alpha-two", "coder")

	stop := watchTurnServer(t, turns, alpha, beta)
	defer stop()
	defer mc.finishAll()

	// One run of each project. Solo is then asked for over a queue with something in it, which is
	// the only kind of queue a solo can be asked for.
	eventually(t, 20*time.Second, "a run of each project to be going", func() bool {
		return rec.count() >= 2 && rec.nth(0) != rec.nth(1)
	})
	turns.soloOn(alpha.active)
	if dir, on := turns.soloState(); !on || projectIdentity(dir) != projectIdentity(alpha.active) {
		t.Fatalf("solo was asked for over alpha and the rotation answers %q, on is %v", dir, on)
	}
	// The other half of the line, which is the one a person goes looking for in the log when their
	// own queue has stopped moving: that it was asked for, and over whom. The ending of it is
	// asserted at the other end of this test, and both are said once.
	if lines := logLinesWith(t, logs, "solo: on", alpha.active); len(lines) != 1 {
		t.Errorf("solo being asked for was said %d times, want once naming alpha: %v", len(lines), lines)
	}

	// Beta's run goes on being up. Solo answers who claims next; it stops nothing and waits for
	// nothing.
	alphaUp, betaUp := rec.container("alpha-one"), rec.container("beta-running")
	eventually(t, 20*time.Second, "both runs to be up", func() bool {
		return containerUp(mc, alphaUp) && containerUp(mc, betaUp)
	})
	rec.put("beta-waiting", "beta")
	queuedTask(t, beta.active, "beta-waiting", "researcher")

	// A slot on the machine is free - alpha's coder cap is one and beta's researcher cap is two, so
	// neither is what is holding beta's new ticket - and beta's loop polls every ten milliseconds.
	// A quarter of a second is thirty of its ticks, which is the only way to assert that something
	// did not happen: there is no event to wait for.
	if mc.up() >= 3 {
		t.Fatalf("the machine is full, so beta being refused would prove nothing about the solo")
	}
	time.Sleep(300 * time.Millisecond)
	stillBare(t, beta.active, beta.blocked, "beta-waiting")
	if dir, on := turns.soloState(); !on || projectIdentity(dir) != projectIdentity(alpha.active) {
		t.Errorf("the solo ended with alpha's second ticket still a bare file: %v", rec.all())
	}

	// Alpha's run ends, and its own next ticket takes the slot - alpha's coder cap having a slot to
	// fill, while the machine had room all along and beta did not get any of it.
	mc.takeAway(alphaUp) // waited for above: the run is in the machine
	eventually(t, 20*time.Second, "alpha's second ticket to be claimed", func() bool {
		return rec.count() >= 3
	})
	for i := 2; i < rec.count(); i++ {
		if got := rec.nth(i); got != "alpha" {
			t.Fatalf("claim %d came from %q while alpha was soloed: %v", i+1, got, rec.all())
		}
	}

	// Alpha's queue is out of tickets to claim - what it claimed is running, which is not the same
	// question - and the solo ends by itself, saying so once. That is the last of alpha's tickets
	// going, so it ends now rather than when the run of it does.
	eventually(t, 20*time.Second, "the solo to be over on its own", func() bool {
		_, on := turns.soloState()
		return !on
	})
	if lines := logLinesWith(t, logs, "solo: over", "nothing left to claim"); len(lines) != 1 {
		t.Errorf("the solo ending was said %d times, want once: %v", len(lines), lines)
	}

	// And beta is claimed from again with nobody asked, including the ticket that waited the whole
	// solo out. Beta's own first run was never stopped for any of it.
	eventually(t, 20*time.Second, "beta's waiting ticket to be claimed", func() bool {
		return rec.count() >= 4 && rec.nth(rec.count()-1) == "beta"
	})
	if !containerUp(mc, betaUp) {
		t.Errorf("beta's run was stopped while the solo was on")
	}
}

// TestAScanThatStartedNothingEndsTheSoloByNamingWhatItFound is the half of a solo's ending the
// listing cannot give. An empty queue is one ending and the cheap one, said by the names; a queue
// holding a file is not empty, and whether what it holds can ever start is a question only a walk
// answers. A solo that ended only on the names would hold every other project on the machine behind
// a ticket no tick will ever start; a solo that took any file as "still claimable" would hold them
// behind a save that has not finished landing. So the walk reports three different things and the
// solo listens: drained, waiting, and held by one ticket it names.
func TestAScanThatStartedNothingEndsTheSoloByNamingWhatItFound(t *testing.T) {
	f := newTurnFixture(t, "alpha", "beta")
	logs := captureLog(t)

	f.turn.soloOn(f.dirs["alpha"])
	f.wants("beta", false)
	f.wants("alpha", true)
	f.looked("alpha") // the scan ran; what it found is the rest of this test

	// A queue whose tickets are only waiting on a slot - a save still landing, an agent with a run
	// in flight - is a queue still working, and the solo waits with it.
	f.turn.scanned(f.dirs["alpha"], scanLook{waiting: true})
	if _, on := f.turn.soloState(); !on {
		t.Fatal("the solo ended on a scan that said something in the queue will start by itself")
	}

	// A scan of anybody else's queue says nothing about this solo. The name is checked rather than
	// the state, because a walk that began before the solo was set is still going when it ends.
	f.turn.scanned(f.dirs["beta"], scanLook{})
	if _, on := f.turn.soloState(); !on {
		t.Fatal("a scan of another project's queue ended this project's solo")
	}

	// And the walk that came back with a ticket nothing here can start ends it, saying the ticket
	// and the reason - which is the whole of what a person reads when their own queue has not moved.
	f.turn.scanned(f.dirs["alpha"], scanLook{stuck: "alpha-waiting.md, which waits on a dependency nothing here will finish: alpha-dep"})
	if _, on := f.turn.soloState(); on {
		t.Error("the solo held on a queue its own scan could start nothing from")
	}
	lines := logLinesWith(t, logs, "solo: over", "alpha-waiting.md", "dependency nothing here will finish")
	if len(lines) != 1 {
		t.Errorf("the ending named the ticket it left %d times, want once: %v", len(lines), lines)
	}
	// It does not say the queue was empty, which is the thing the queue was not.
	if lines := logLinesWith(t, logs, "solo: over", "nothing left to claim"); len(lines) != 0 {
		t.Errorf("the solo called alpha's queue empty, and its scan had found a file in it: %v", lines)
	}

	// The machine is open again: alpha spends a look, and beta - which waited the whole solo out -
	// is claimed from with nobody being told.
	f.wants("alpha", true)
	f.looked("alpha")
	f.wants("beta", true)
}

// TestSoloOverAQueueNothingCanBeStartedFromEndsAndSaysSo is the same ending with two real polls and
// real files behind it, because the report only means anything if a walk produces it. alpha's queue
// holds two tickets, and the chain they make ends on a dependency somebody parked in blocked/ - a
// wait no scan, no tick and no run of this server will ever finish, and bare names all the same.
// Holding every other project behind it is the thing this rotation refuses everywhere else; ending
// the solo is the answer, and the line says what it left rather than that the queue was empty.
func TestSoloOverAQueueNothingCanBeStartedFromEndsAndSaysSo(t *testing.T) {
	turns, mc, rec, alpha, beta := newTurnServer(t, 3)
	logs := turnLog(t)

	// A chain of two whose end a person parked in blocked/, where nothing watches it. The one at the
	// front of it has the higher priority, so the walk meets it first, and what the line names is the
	// ticket waiting on the parked file - the end of the chain, which is what a person has to go and
	// move. The middle link is bare in the queue, and a dependency being in the queue is exactly the
	// reading that would hold every other project on the machine behind this one forever.
	depTicket(t, alpha.blocked, "alpha-dep") // parked: nothing here watches blocked/
	old := time.Now().Add(-time.Hour)
	queuedTaskDeps(t, alpha.active, "alpha-mid", "coder", []string{"alpha-dep"}, old)
	queuedTaskDepsPrio(t, alpha.active, "alpha-waiting", "coder", 1, []string{"alpha-mid"}, old)

	stop := watchTurnServer(t, turns, alpha, beta)
	defer stop()
	defer mc.finishAll()

	turns.soloOn(alpha.active)
	// Beta's ticket is written after the solo is on, so any claim of it is proof the solo ended: no
	// claim of beta's was possible while it was on.
	rec.put("beta-one", "beta")
	queuedTask(t, beta.active, "beta-one", "coder")

	eventually(t, 20*time.Second, "the solo over a queue nothing can start from to be over", func() bool {
		_, on := turns.soloState()
		return !on
	})
	if lines := logLinesWith(t, logs, "solo: over", "alpha-mid.md", "dependency nothing here will finish"); len(lines) != 1 {
		t.Errorf("the ending named the end of the chain and why %d times, want once: %v", len(lines), lines)
	}
	if lines := logLinesWith(t, logs, "solo: over", "alpha-waiting.md"); len(lines) != 0 {
		t.Errorf("the ending named a ticket behind the one that cannot start, and sent the reader to the wrong file: %v", lines)
	}
	if lines := logLinesWith(t, logs, "solo: over", "nothing left to claim"); len(lines) != 0 {
		t.Errorf("the solo said alpha's queue had nothing left to claim, and it has a file in it: %v", lines)
	}

	// The tickets the solo ended on are exactly where they were. This ending starts nothing, moves
	// nothing and refuses nothing: both are still waiting, the one on its dependency and the other on
	// it, for a person to settle.
	stillBare(t, alpha.active, alpha.blocked, "alpha-waiting")
	stillBare(t, alpha.active, alpha.blocked, "alpha-mid")

	// And beta is claimed from with nobody being asked.
	eventually(t, 20*time.Second, "beta's ticket to be claimed", func() bool {
		return rec.count() >= 1 && rec.nth(0) == "beta"
	})
}

// turnLog redirects the log for a test of running loops and prints it when the test fails. With
// three goroutines, a fake machine and intervals short enough that one tick lands a heartbeat
// behind another, the log is the only account of what each loop decided, and a failure without it
// is a guess about which of them blinked.
func turnLog(t *testing.T) *logCapture {
	t.Helper()

	c := captureLog(t)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the server's log:\n%s", strings.Join(c.lines(), "\n"))
		}
	})
	return c
}

// endRun takes the i-th claim's container away, which ends that run and frees the slot it held.
//
// It waits for the run to actually be in the machine first. The claim is recorded inside the create,
// and a container taken away in the moment between the create returning and the run beginning frees
// nothing that the run will ever notice: it ends up waiting on a channel nothing closes, holding its
// agent's slot for the rest of the test. That looks exactly like a rotation that would not move,
// which is why every test here goes through this rather than through takeAway.
func endRun(t *testing.T, mc *fakeMachine, rec *claimRecord, i int) string {
	t.Helper()

	id := rec.nthContainer(i)
	eventually(t, 20*time.Second, "the run in "+id+" to have begun", func() bool {
		return containerUp(mc, id)
	})
	mc.takeAway(id)
	return id
}

// containerUp says the fake machine still holds this container's slot, which is how a test tells
// "still running" from "finished" - the map is the machine's own, read the way the machine reads it.
func containerUp(mc *fakeMachine, id string) bool {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	_, ok := mc.running[id]
	return ok
}

// logLinesWith answers the captured log lines carrying every needle.
func logLinesWith(t *testing.T, c *logCapture, needles ...string) []string {
	t.Helper()

	var out []string
	for _, line := range c.lines() {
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
