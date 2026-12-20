package main

// Whose turn it is to claim, when one server watches several queues.
//
// Every project has its own mailbox loop, on its own goroutine, behind its own gates. That is
// what stopped one project's queue being the reason another project's agent could not start,
// but it said nothing about which project the next free slot goes to, and a machine with one
// slot and two queues turned out to be decided by nothing but scheduling: whichever loop
// happened to be awake when the slot came free took it, and one project's queue could be
// worked through while the other's tickets sat untouched - not blocked, not refused, never
// looked at.
//
// So the server keeps a cursor. It is one number, held by the process that serves the list,
// pointing at the project that gets first pick. A project that claims a ticket moves it to the
// one behind, so the pick walks around the list and every queue with something in it is reached
// before any queue is reached twice. Two things are deliberately not turns:
//
//   - a queue with nothing claimable in it is not in the running at all, because asking an
//     empty queue whether it is empty spends nothing, and the project behind it is asked
//     instead;
//   - an attempt that claimed nothing moves the cursor nowhere, because the cursor is about who
//     goes next and not about what happened.
//
// What a look then costs is the part that has to be said out loud, because the two answers pull
// against each other. A project whose own tickets could not start - its agents full, a dependency
// unfinished, a plan that will not build - is set aside for the rest of the round, so one project's
// trouble cannot hold up the machine. A project turned away because the machine itself had no slot,
// or because its containers could not be counted, is not set aside: that answer is the same for
// every queue on the list, and a queue that spent its pick on it would leave the next free slot to
// whichever tick happened to fall after the slot came free, which is the thing the cursor exists to
// stop. When every queue that has something in it has had a look that counted and nothing was
// claimed, the round starts again from the cursor: a project that cannot start its own tickets is
// waited on for a round, not written off.
//
// So the round-robin above holds between two claims, and a machine refusal ends a round early
// rather than being one more look in it. A poll the machine refused re-arms every queue's
// eligibility, because a round in which nothing could have been claimed is not a round that
// happened - which means that while the machine is filling and emptying, a queue that honestly
// spent its pick can find itself eligible again before the round has gone round. That is the price
// of the refusal rule, and the alternative - holding a look against a project that was never able
// to claim - is the coin toss on which tick fell after the slot came free. Read "every queue is
// reached once before any is reached twice" as the rule between claims, not as an invariant that
// survives a machine that cannot be counted.
//
// Solo is the same cursor with one name in front of it. `orc.ai project solo <name>` says that
// one project is to be worked through on its own. Every other queue is left alone for new
// claims - runs already going elsewhere go on going, since solo decides who claims next and not
// what is running - and it is claimed from again as soon as the soloed project's queue holds
// nothing claimable. That end comes by itself, with a line saying so, because a solo that never
// ends is a server that quietly stopped watching the rest of the machine; `solo off` ends it
// sooner. Waiting for the soloed project's own runs to finish is not part of it either: the
// queue being empty is the condition, and a run in flight does not empty it or fill it.
//
// "Nothing claimable" is asked two ways, because a name in a directory and a ticket that can
// start are not the same thing. Between projects, the cheap question is the right one: a queue
// with a bare task file in it is worth a look, and the look costs what it costs. For ending a
// solo the cheap answer would hold a machine: a ticket waiting on a depends-on nothing will ever
// meet, or one whose frontmatter will not parse, is a bare file that stays bare for as long as
// the server runs, and every other project would wait behind it. A chain of tickets is read to its
// end for the same reason: a ticket whose dependency is in the queue is only as startable as that
// dependency is, and a queue that stops at a link nothing can start stops there for good. So the
// solo ends on what the scan found rather than on what the listing found - see claimTurn.scanned -
// and the line that ends it names the end of what it left behind, so a queue pronounced drained is
// not silently holding one.
//
// All of this is the running server's memory and nothing else. It is in no config file, it does
// not survive a restart, and no other process can see it. That is the same bargain the machine
// caps already make: `agent.max` is counted from containers because a container carries no
// label saying who started it, and two servers on one machine each keep their own cursor. What
// belongs in a file is what a project needs in order to run; who goes next is one process's
// business while it runs.

import (
	"log"
	"sync"
)

// claimTurn is the rotation over the queues one server watches, and the solo it may be running.
//
// The zero value is not usable - the maps are made by newClaimTurn - but every method takes a
// nil receiver, because a poll with no server behind it has no rotation and asks nothing of
// anybody. See projectTurn.
type claimTurn struct {
	mu sync.Mutex

	// order holds the watched projects by identity, in the order the server started their
	// loops. Only a project whose loop is running is here: a project in the rotation with no
	// loop would hold first pick with nobody to take it, which is every other queue starved
	// by a queue that never asks.
	order []string

	// cursor is the index in order of the project that gets first pick.
	cursor int

	// passed are the projects that have been given a pick since the last claim. A claim
	// empties it, so a round lies between two claims rather than between two polls.
	passed map[string]bool

	// round counts the rounds of looks. It moves with every new one - a claim, a machine
	// refusal, a solo ending, and the poll that finds the round spent - and a look taken from a
	// copy of the rotation says which round it was copied from, so closing a round cannot undo a
	// different one. See claimTurn.nextIs.
	round uint64

	// claimable answers, per project, whether that queue holds a ticket a scan could pick
	// up. It is the only way one project's loop learns what another project has to do, and
	// it is a look at names rather than a read of tickets - see queueHasClaimable.
	claimable map[string]func() bool

	// warned are the projects that asked about their turn without being in the rotation, and
	// were told once that this is odd. See claimTurn.nextIs.
	warned map[string]bool

	// solo is the project claimed from alone, by identity; empty is no solo.
	solo string
}

func newClaimTurn() *claimTurn {
	return &claimTurn{
		passed:    map[string]bool{},
		claimable: map[string]func() bool{},
		warned:    map[string]bool{},
	}
}

// watch puts a project in the rotation, once, with the way of asking whether its queue has
// anything in it. The server calls it at the watch that starts the project's loop and nowhere
// else, which is what keeps order honest - see claimTurn.order.
func (t *claimTurn) watch(dir string, ready func() bool) {
	if t == nil {
		return
	}
	id := projectIdentity(dir)

	t.mu.Lock()
	defer t.mu.Unlock()
	t.claimable[id] = ready
	for _, have := range t.order {
		if have == id {
			return
		}
	}
	t.order = append(t.order, id)
}

// unwatch takes a project out of the rotation, which is what keeps order the list of queues that
// are actually being polled - see claimTurn.order. The server calls it when a project's claims are
// stopped, which is the moment it is known that nothing will ask this queue's turn again: a project
// that comes off the machine's list keeps its mailbox exactly as it is and its loop ends with its
// last run, so its queue stays claimable-looking for ever while nothing polls it.
//
// That is the one state a rotation cannot hold. The candidate walk gives first pick to the first
// queue that has something in it and has not had its look, and a queue nothing polls never spends
// its pick and never claims, so the round never closes and every other queue on the machine is
// told to wait on a mailbox nobody reads - which is the thing the rotation exists to stop, arriving
// from the opposite direction. `projectServer.pendingRemoval` is where a loop stops asking, so that
// is where the queue comes out.
//
// A solo naming the project that went ends here, with the reason: nothing else will ever ask that
// queue whether it has run out, and the check in nextIs that ends a solo naming a queue the rotation
// does not hold is only reached by a queue that is still polled.
func (t *claimTurn) unwatch(dir string) {
	if t == nil {
		return
	}
	id := projectIdentity(dir)

	t.mu.Lock()
	defer t.mu.Unlock()

	i := indexOf(t.order, id)
	if i < 0 {
		return
	}
	t.order = append(t.order[:i], t.order[i+1:]...)
	delete(t.claimable, id)
	delete(t.passed, id)
	delete(t.warned, id)

	// The cursor is an index, so the list moving under it is the only thing to put right. A pick
	// that was pointing past the entry that went means the same project one place earlier; a pick
	// that was on it means the project behind, which is who should have had it; a pick off the end
	// of a list that lost its last entry starts the line again.
	switch {
	case len(t.order) == 0:
		t.cursor = 0
	case t.cursor > i:
		t.cursor--
	case t.cursor >= len(t.order):
		t.cursor = 0
	}

	if t.solo == id {
		t.endLocked("was taken off the machine's list, so nothing is left to ask whether it has anything more to claim")
	}
}

// claimed says this queue just claimed a ticket: the next pick starts with the project behind
// this one, and every queue is eligible for a look again - so the round a failed attempt is set
// aside for ends at the next claim anywhere on the machine.
func (t *claimTurn) claimed(dir string) {
	if t == nil {
		return
	}
	id := projectIdentity(dir)

	t.mu.Lock()
	defer t.mu.Unlock()
	if i := indexOf(t.order, id); i >= 0 {
		t.cursor = (i + 1) % len(t.order)
	}
	t.passed = map[string]bool{}
	t.round++
}

// turnView is the rotation as one poll's tick sees it: the state copied out under the lock, and
// read after the lock is given back.
//
// The copy is what keeps one project's mailbox from being every other project's stall. A queue's
// answer to "do you have anything claimable" is a walk of that project's directory, and a rotation
// held across it is a rotation that cannot let the next queue ask its turn and cannot answer
// `orc.ai project solo off` for as long as that walk takes - one project's slow disk, or one
// project's enormous queue, becomes the whole machine's problem. What the other loops decided
// between the copy and the answer is not in the view, which is the same race two mailbox loops
// have always raced: what a claim leaves behind is still taken under the lock, and the answer here
// is only ever an offer to look.
type turnView struct {
	round  uint64
	solo   string
	order  []string
	cursor int
	passed map[string]bool
	probe  map[string]func() bool
}

// viewLocked copies the rotation, and the ways of asking each queue, for a caller that means to
// ask them with nothing held. The caller holds the lock.
func (t *claimTurn) viewLocked() turnView {
	v := turnView{
		round:  t.round,
		solo:   t.solo,
		order:  append([]string(nil), t.order...),
		cursor: t.cursor,
		passed: make(map[string]bool, len(t.passed)),
		probe:  make(map[string]func() bool, len(t.claimable)),
	}
	for id, ok := range t.passed {
		v.passed[id] = ok
	}
	for id, probe := range t.claimable {
		v.probe[id] = probe
	}
	return v
}

// holds says whether the rotation has a place in line for this queue at all.
func (v turnView) holds(id string) bool { return inOrder(v.order, id) }

// indexOf is a queue's place in the rotation's order, or -1 for a queue that is not in it.
//
// It is written once because the same list is searched from both sides of the lock - by a tick's
// copy and by the rotation itself - and a membership rule that drifts between the two is a queue
// the rotation says it holds while the tick holding the copy says it does not.
func indexOf(order []string, id string) int {
	for i, have := range order {
		if have == id {
			return i
		}
	}
	return -1
}

// inOrder is indexOf asked as a yes or a no.
func inOrder(order []string, id string) bool { return indexOf(order, id) >= 0 }

// probes is the view's way of asking whether a queue has anything claimable, answering any one
// queue once per look. The queue asking and the head of the line are usually the same directory,
// and a mailbox walked twice to answer one question is one project's disk doing the same walk
// twice for the same tick.
//
// A queue with no probe registered is taken to have work: not knowing is not a reason to leave a
// queue alone.
func (v turnView) probes() func(string) bool {
	answers := make(map[string]bool, len(v.probe))
	return func(id string) bool {
		if got, ok := answers[id]; ok {
			return got
		}
		probe := v.probe[id]
		if probe == nil {
			answers[id] = true
			return true
		}
		got := probe()
		answers[id] = got
		return got
	}
}

// watched says whether this rotation holds a place in line for the project, which is the
// condition for a solo over it to be able to end on its own: a solo ends on the soloed queue's
// own tick, and a queue with no loop never has one. `projectServer.soloOn` asks it before it
// takes a person's word for a project.
func (t *claimTurn) watched(dir string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.holdsLocked(projectIdentity(dir))
}

// rotates says whether there is another queue in the running for this one to be fair against.
// It is the question a tick asks before it decides what to count: the machine's containers are
// counted before this project's own gates only because a refusal has to be booked as the
// machine's or as this project's, and with nothing to inform the cheap order is kept - see
// serveMailbox.
func (t *claimTurn) rotates() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.order) > 1
}

// nextIs answers whether this queue is the one to look at now. It does not spend the pick: the
// caller answers that itself, with spentPick or claimed, because whether a look counted is not
// something the queue knows when it is offered. See spentPick for what does and does not spend it.
//
// Solo answers first. Under a solo the named queue is the only one asked, and it stays the only
// one until it has nothing left, which is what ends the solo here rather than on some timer -
// this is the moment the server knows, and the line is said once, at the moment it ends.
//
// Otherwise the queue to look at is the first one from the cursor, around the list, that has
// something claimable and has not had its look since the last claim. Someone else being first is
// a wait, and a wait costs this queue nothing: it is asked again on its next tick.
//
// The other queues' mailboxes are walked with the lock given back, so the round this decides is
// the round as it looked when the walk began. The one thing not to be done off a stale view is
// ending a round, which is why that step checks the round it found rather than emptying whatever
// the rotation is holding by then.
func (t *claimTurn) nextIs(dir string) bool {
	if t == nil {
		return true
	}
	id := projectIdentity(dir)

	t.mu.Lock()
	// One queue in the running and no solo on has nobody to be fair against: it is next because
	// it is the only one, which is what a mailbox loop with no server behind it has always
	// answered. Both of the things a tick would otherwise pay for - the listing of this queue, and
	// the machine's count of its containers, which this answer is the gate to - are bought by the
	// chance that another queue is waiting behind this one, or by a solo being kept up: a solo is
	// ended by a walk over its own queue, so the soloed queue is walked whatever its names say, and
	// the asking of it is what a solo costs. With neither, the tick is asked nothing.
	if t.solo == "" && len(t.order) < 2 {
		t.mu.Unlock()
		return true
	}
	view := t.viewLocked()
	t.mu.Unlock()

	ready := view.probes()

	solo := view.solo
	if solo != "" && solo != id && !view.holds(solo) {
		// The solo names a queue the rotation does not hold, so nothing will ever ask it whether
		// it has run out, and a solo nothing asks about never ends. Left alone that is every other
		// queue on the machine waiting on a mailbox no loop reads, which is the one thing a solo is
		// not for. `projectServer.soloOn` refuses the name at the command; this is the solo whose
		// queue came out of the rotation afterwards.
		if t.endSolo(solo, "is not being watched by this server, so nothing is asked whether it has anything left to claim") {
			solo = ""
		}
	}

	if solo != "" {
		// The solo names the one queue claimed from. Every other queue is told to wait here, with no
		// look at its mailbox and no count of the machine: the point of the thing is that the other
		// queues stop being walked while this one has work, and a tick that reads nothing is a tick
		// that costs nothing.
		if solo != id {
			return false
		}
		if !ready(id) {
			// Not one bare task file in it. That is a question the names can answer, and the cheapest
			// answer there is: with nothing in the directory there is nothing for a walk to look at,
			// the solo is over, and the queues behind it are claimed from again on the tick it is.
			// It is the ending for the queue that is empty and for nothing else - a queue holding files
			// no scan will start is a queue of names too, and that half belongs to the walk.
			t.endSolo(id, "has nothing left to claim")
			return false
		}
		// And a queue with names in it is asked every tick, whatever they say. A bare name is not a
		// ticket that can start - a depends-on on a ticket parked in blocked/, a frontmatter nothing
		// can read, a plan that will not build, are all names that stay bare for as long as the server
		// runs - so a solo ended off the names alone would hold every other project behind a ticket no
		// tick will ever start. Only the walk tells drained from waiting from broken, and so the walk
		// is what ends this: claimTurn.scanned takes a scan that started nothing and says which of the
		// three it walked into. The two endings cannot disagree about the file that is merely early, a
		// save still landing being a name the probe does see, so the queue is walked and the walk
		// answers it waiting rather than drained.
		return true
	}

	if !ready(id) {
		// Nothing to claim here, so nothing to be fair about. The queue that was next in
		// line is still next; this one is not in this round at all.
		return false
	}

	// A queue the rotation does not hold cannot be placed in line, and the answer it would get
	// from the walk below is a no it can never grow out of - every round would find someone
	// else first, forever. So it goes, and says once that it is going without a place: the
	// server registers a queue at the watch that starts its loop, which means a queue here
	// with no place is a loop that was started by something other than that watch, and the
	// thing to find out is why - not that one project's tickets never start.
	if !view.holds(id) {
		t.warnUnwatched(dir)
		return true
	}

	for k := 0; k < len(view.order); k++ {
		cand := view.order[(view.cursor+k)%len(view.order)]
		if view.passed[cand] || !ready(cand) {
			continue
		}
		return cand == id // someone else with work is first in line
	}

	// Every queue with something in it has been looked at since the last claim and none of them
	// claimed. The round is over, and the one after it starts here - which is how a queue that
	// cannot start its own tickets is waited on rather than left for ever, and why it is waited
	// on one poll at a time rather than by spinning.
	//
	// Only the round this view saw, though: a claim that landed while this queue was listing
	// mailboxes has already opened the next one, and a round opened after the walk began is not
	// this look's to close.
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.round == view.round {
		t.round++
		t.passed = map[string]bool{}
	}
	return false
}

// warnUnwatched says once per queue that it is being polled with a turn but has no place in the
// rotation, which is a bookkeeping fault rather than a state to design around. See nextIs.
func (t *claimTurn) warnUnwatched(dir string) {
	id := projectIdentity(dir)

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.warned[id] {
		return
	}
	t.warned[id] = true
	log.Printf("solo: rotation: project %s is polled with a turn but was never watched, so it has no place in line; it is claimed from as though it were first", dir)
}

// scanned is the other way a solo ends, and the reason the solo can be trusted to end at all.
//
// A solo ends when the soloed queue has nothing left to claim. One answer to that comes cheap and
// stays in nextIs: not one bare task file in the directory, which is a question a listing can ask
// and the reason an empty queue is not worth a walk. This is the other answer, and the one the
// names cannot give, because a name is not a ticket that can start: a task waiting on a depends-on
// that will never be met - a dependency parked in blocked/, which nothing ever watches - a file
// whose frontmatter will not parse, a ticket whose plan will not build, are all bare names that
// stay bare for as long as the server runs. Read as "still claimable", one of them holds every
// other project on the machine behind a ticket no tick will ever start, which is the thing this
// rotation refuses everywhere else; and the opposite reading is wrong the same way, since a save
// that has not finished landing is a file the scan will not start this tick and will start on the
// next one, and a solo ended over it is a solo that ended with work left in the queue. Only the
// walk can tell the three apart, so the walk says which of them it walked into - and it follows a
// chain of dependencies to whichever of them the chain ends on, because a ticket waiting behind one
// of those is stuck in exactly the same way and by the same tick. See heldWalk.
//
// What is kept of the look is nothing else. Whether it counted is spentPick's question, and a
// queue that is not the soloed one has no use for this answer.
func (t *claimTurn) scanned(dir string, l scanLook) {
	if t == nil {
		return
	}
	id := projectIdentity(dir)

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.solo != id {
		return // no solo, or not the one this walk belongs to: it was set after the walk began
	}
	if l.waiting {
		// Something here will start by itself - a save landing, an agent with a run in flight -
		// so the queue is not drained and the solo waits for a later walk.
		return
	}

	why := "has nothing left to claim"
	if l.stuck != "" {
		why = "has nothing left its own scan could start and leaves " + l.stuck
	}
	t.endLocked(why)
}

// endSolo ends the solo and says whether there was one to end. It is how `solo off` gets out and
// how a solo that ran out of tickets ends, and the name is checked because a look that took its
// answer from a copy of the rotation must not end a solo that was set after the copy was made.
func (t *claimTurn) endSolo(want, why string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.solo != want {
		return false
	}
	t.endLocked(why)
	return true
}

// holdsLocked says whether this queue is in the rotation at all. The caller holds the lock.
func (t *claimTurn) holdsLocked(id string) bool { return inOrder(t.order, id) }

// spentPick says this queue had its look at the machine this round, whether or not anything came
// of it: the queue is set aside until the next claim, and the projects behind it are asked.
//
// A poll that never got to look spends nothing, which is the whole point of the split, and neither
// does a poll the machine itself refused - see noRoom. What spends a pick is a reason of this
// project's own: its agents all full, its tickets waiting on dependencies, a plan that will not
// build, a walk that ran out of tickets. Those say nothing about anyone else's queue, and a project
// that cannot use the machine is not one the rest of the machine waits behind.
func (t *claimTurn) spentPick(dir string) {
	if t == nil {
		return
	}
	id := projectIdentity(dir)

	t.mu.Lock()
	defer t.mu.Unlock()
	t.passed[id] = true
}

// noRoom says the machine, not this project, is what this poll got no claim out of: it is at
// agent.max, its containers could not be counted, its lock was not given up, or a create was turned
// down for want of a slot.
//
// That answer is the same for every project the server watches, so two things follow. Nothing is
// spent by it: the pick stays where it is, because the queue holding it is waiting for the very slot
// nobody can have. And the round of looks is re-armed, because a round in which nothing could have
// been claimed is not a round that happened - leaving a look that counted set against a project that
// was never able to claim is how a queue loses its place in line to a coin toss on which tick fell
// after the slot came free, which is the whole thing the cursor exists to stop.
func (t *claimTurn) noRoom() {
	if t == nil {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.passed = map[string]bool{}
	t.round++
}

// soloOn names the project to claim from alone. It is the answer to `project solo <name>`, and
// the line it leaves is the answer to "why has nothing of mine started".
func (t *claimTurn) soloOn(dir string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.solo != "" && t.solo != projectIdentity(dir) {
		// One solo replaced by another, which is a thing a person does rather than a fault - but
		// the solo they set first has ended, and the log is the only place either of them is
		// written down. It is not said to end the way the other endings do, because what happens
		// next is not what happens next to them: no project is claimed from again, the queue in
		// front of the cursor simply has a different name on it.
		log.Printf("solo: over: project %s gave its place to %s, which is claimed from alone now", t.solo, dir)
	}
	t.solo = projectIdentity(dir)
	// The round starts over: whatever the other queues were told before the solo has nothing
	// to do with what happens after it ends.
	t.passed = map[string]bool{}
	t.round++
	log.Printf("solo: on: project %s is claimed from alone; the other projects wait for new claims, and what is already running runs on", dir)
}

// soloOff ends solo, and says whether there was one to end - so `solo off` can tell a person
// it ended the solo from having nothing to end.
func (t *claimTurn) soloOff() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.solo == "" {
		return false
	}
	t.endLocked("was ended by `orc.ai project solo off`")
	return true
}

// soloState is the solo: the directory of the project it names, and whether it is on at all.
func (t *claimTurn) soloState() (dir string, on bool) {
	if t == nil {
		return "", false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.solo == "" {
		return "", false
	}
	return t.solo, true
}

// endLocked is solo ending, however it ended: the project named, why, and the rest of the
// machine claimed from again. The caller holds the lock.
//
// The line is said here rather than by the two callers so that the solo a person ends and the
// solo that ran out of tickets end the same way in the log, and so that no path out of a solo
// can forget to say it.
func (t *claimTurn) endLocked(why string) {
	dir := t.solo
	t.solo = ""
	t.passed = map[string]bool{}
	t.round++
	log.Printf("solo: over: project %s %s; every project is claimed from again", dir, why)
}

// projectTurn is one project's standing in the rotation: the server's cursor, and which project
// in it this loop is.
//
// A poll with no server behind it - a task command's, or a mailbox test's - has no turn to
// ask about, and every method on a nil *projectTurn answers the way a poll with one queue ever
// did: go ahead, you are the only one here.
type projectTurn struct {
	server *claimTurn
	dir    string
}

// isNext says whether this project's queue is the one to scan now. False means wait, not stop:
// the loop is asked again on its next tick, and a queue that is empty or is behind a solo is
// not a queue that has been passed over.
func (t *projectTurn) isNext() bool {
	if t == nil {
		return true
	}
	return t.server.nextIs(t.dir)
}

// claimed says this project's queue just claimed a ticket, so the pick moves past it.
func (t *projectTurn) claimed() {
	if t == nil {
		return
	}
	t.server.claimed(t.dir)
}

// spentPick says this project's queue looked at the machine and this round is done with it. See
// claimTurn.spentPick for what counts as a look and what does not.
func (t *projectTurn) spentPick() {
	if t == nil {
		return
	}
	t.server.spentPick(t.dir)
}

// noRoom says the machine itself is what this poll got no claim out of. See claimTurn.noRoom: the
// pick stays where it is, and every queue is eligible again.
func (t *projectTurn) noRoom() {
	if t == nil {
		return
	}
	t.server.noRoom()
}

// scanned says this project's queue has been walked to its end and nothing started, and passes on
// what the walk learned about what is left in it. See claimTurn.scanned: this is the half of a
// solo's ending that only a walk over the queue knows, which is why it travels with the walk's
// answer rather than with the offer to look.
func (t *projectTurn) scanned(l scanLook) {
	if t == nil {
		return
	}
	t.server.scanned(t.dir, l)
}

// rotates says whether this poll has another queue to be fair against, which is what decides
// whether the machine's containers have to be counted before this project's own gates are asked -
// a refusal means something different to the rotation depending on whose it was, and nothing at
// all depending on it when there is nobody else in the running. See serveMailbox.
func (t *projectTurn) rotates() bool {
	if t == nil {
		return false
	}
	return t.server.rotates()
}
