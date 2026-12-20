package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/CalebFrench/task"
)

// errCrossDevice is what a rename reports when the two directories live on
// different filesystems, which task directories are allowed to do.
var errCrossDevice = syscall.EXDEV

// serveMailbox runs a container for each task queued in root - the mailbox's
// active directory, which holds every queued and in-flight task. A bare
// <task id>.<ext> - ext one of the mailbox's task extensions - is a queued
// task; anything else in the directory is somebody else's file and is never
// claimed, mentioned or touched.
//
// The loop polls the directory every cfg.Mailbox.Poll, and only while some
// agent has a slot free and the machine has room for one more container: with
// every slot taken, or the machine at agent.max, it does nothing to any task -
// no read, no agent resolved, no run id minted, no rename - and a queued task
// is exactly the bare file it was before the mailbox started, with no run
// stamp and no suffix. .wip means a container is working on a file, and a
// task that is hoping for a slot is not worked on, so a queued task may not
// wear that name. A machine at its limit is waited out at a slower rate, and a
// docker that will not answer is not scanned against at all.
//
// A tick scans the directory, orders it, and starts the first queued task whose
// agent has a slot free, whose agent has room on the machine and whose depends-on
// are done. A ticket it cannot start is left exactly where it is and the walk goes
// on to the next: the reason one ticket did not start is usually that ticket's own
// - a prompt template that will not render, a slot the daemon would not take for
// that one task - and the ticket behind it is a different question. The order is
// the order work starts: lowest priority first - 1 is highest, 5 what a missing,
// zero or negative priority settles to - then oldest mtime, then name, so a task
// that arrives late with a better priority jumps the line instead of waiting it
// out. A file is eligible only
// while its name is bare, its mtime is older than two intervals, and its
// frontmatter parses: a save that is still landing is seen whole, not half,
// and a file that will not parse is skipped rather than sorted in at a default
// it does not have. For the task it picks the whole job happens in one
// pass, in order: read, resolve the agent from that read, take the slot, mint
// the run id, freeze, publish as <task id>.<run id>.<ext>.wip, and start. The
// run id and the .wip name appear at the moment the slot is taken and the run
// is about to start, and nothing earlier: a task that never gets a slot never
// gets a run id, and a shutdown that finds one still waiting leaves a bare
// file behind, with no history entry to write. A tick starts at most one run; the
// tickets behind the one it picked are the next tick's, a mailbox.poll away, or a
// capacityPoll away once the machine has no room at all.
//
// The pick and the claim are the same act, done by the one goroutine that
// polls, and nothing else claims: a second server watching the same directory
// can only race the claim's rename, and only one rename of a file can succeed.
// The claim opens the first of two freeze windows: the file is frozen at its
// bare name and published from there, so no rewrite ever lands on a name a
// person or another writer may be looking at; only an agent's single
// submission appends in the open, and the run closes the second window when it
// writes history on the way back to blocked. While the file is frozen it is
// being worked on, not running; the .wip suffix appears at the publish and
// nowhere else.
//
// A task whose frontmatter names a depends-on is held by it: while any of
// the ids its references resolve to is not in the complete directory, it is
// not claimed - it stays in the active directory bare, holds no slot, blocks
// nothing and costs no container, and the log says which dependencies it is
// waiting on, once for each change of the set rather than on every scan. A
// reference that matches nothing holds it to no one. A self-dependency, or a
// cycle in the graph a walk of the references reaches, is refused - the
// whole loop named, and the ticket moved to the blocked directory for a
// person to break, the way an agent the config does not have is.
//
// The run itself runs on its own goroutine, because the poll has to keep
// ticking while it takes minutes; that goroutine is the run, not a waiter - it
// holds its slot from the moment the file is published until the run is over,
// and it does not read the file or touch the mailbox on its way in.
//
// How many of one agent may run at once is the per-agent slot count,
// agents.<name>.max: agents with their own slot free run at the same time,
// whatever other agents are running, and a task whose agent is at its max
// waits, bare, until a slot of its opens. The slots are counted gates rather
// than buffered channels, which is what lets max reload: raising it wakes the
// queue, lowering it stops new claims without disturbing a single run, and
// both take effect at the next claim.
//
// Both limits are then counted again across the whole machine, because a server
// cannot see what its neighbours started: agent.max caps our containers wherever
// they came from, and agents.<name>.max caps that agent's containers rather than
// this server's runs of it. Both are counted from the containers the docker daemon
// reports - created ones included, since a created container is a slot somebody has
// taken - and a slot is reserved by creating the run's own container under a lock
// every server on this machine takes, before the ticket that needs it is claimed.
// That is what capacity.go and agentslock.go are for, and a run waiting on room
// waits bare, under the name it arrived with.
//
// Tasks naming an agent that isn't configured go back to the blocked
// directory, under the name they arrived with - which includes an agent a
// reload took away: its running run keeps its gate until it ends, and nothing
// else may claim it.
//
// The loop runs on the config the holder publishes, taking one snapshot per
// tick and one per claimed run, so a reload reaches the next tick and the next
// claim and leaves everything already running on the config it started with.
// serveMailbox never stops the server.
//
// One holder is one project, and so is this loop: a server that watches a list runs one of
// these per project, each with the project's own gates, and hands the server's runMap in so a
// run claimed here can be found again by a submission that arrives at the one listener with
// nothing but its run id. runs may be nil - a mailbox polled with no server behind it has
// nobody to tell - and a nil map records nothing.
//
// The turn is this project's place in the server's rotation, and it may be nil: a mailbox polled
// with no server behind it has no rotation to be a turn in, and looks at its queue every tick the
// way a loop with one queue to watch always did. A poll with one waits for its turn, which is what
// keeps one project's queue from being worked through while another project's tickets are never
// looked at, and a server's loop hands its turn over rather than leaving it out - a queue polled
// without its turn is a queue nothing is rotating, which is the fault rotation.go exists to keep
// from happening. See rotation.go.
func serveMailbox(ctx context.Context, holder *configHolder, root string, submissions *submissions, runs *runMap, turn *projectTurn) {
	// What this project tells the server about the runs it claims: the map, and the holder
	// the map hands back for them - the project's live config, which is where its ticket is.
	rec := runs.forProject(holder)

	gates := holder.gates()
	caps := newCapacity()
	waits := newWaitLog()
	plans := newPlanFailures()

	cfg := holder.current()
	gates.applyLimits(cfg)

	// A timer rather than a ticker, because mailbox.poll is live: the wait for the
	// next tick is armed from the config that tick runs on.
	tick := time.NewTimer(pollInterval(cfg))
	defer tick.Stop()

	for {
		// The wait is for whichever comes first: the interval, the end of the
		// process, or a published config - which is how a reload that shortened
		// mailbox.poll is felt at once rather than when the interval it replaced
		// runs out. The channel is taken before the config is read, so a publish
		// between the two is one this wait sees as already over.
		changed := holder.published()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-changed:
		}

		// One snapshot per tick, and the whole tick reads that one: a reload that
		// lands midway cannot leave half of a scan working on each config.
		cfg := holder.current()

		// The next wait is the length this config says, which is the other half of
		// mailbox.poll being live - or the longer one the last tick earned, since a
		// machine at agent.max and a docker that will not answer each lengthen it and
		// nothing else touches it.
		if !tick.Stop() {
			select {
			case <-tick.C:
			default:
			}
		}
		tick.Reset(caps.nextWait(pollInterval(cfg)))

		// A project that has come off the machine's list claims nothing more. Its loop is kept
		// alive by the runs already up and by nothing else, and the mailbox under it is left
		// exactly as it stands: not listed, not renamed, not stamped with a claim that will never
		// run. Below the wait being re-armed on purpose - a loop that stops arming its own timer
		// cannot be woken by it, so a project put back on the list would sit unfed - and above
		// every read of the queue, which is what this is saying no to. A walk already halfway
		// through asks the same question of itself before each ticket it claims - a different moment,
		// and not a spare of this reading: see the note beside that one, below. What this reading
		// owns alone is everything before the walk: the queue never listed, the gates never asked for
		// room, the daemon never asked what is up - see
		// TestARemovedProjectAsksForNoCountOnTheTicksItStillWakesFor.
		if holder.claimsStopped() {
			continue
		}

		// max is live the same way: the limits in force are the ones this snapshot
		// carries, whether they arrived with a reload or with the process.
		gates.applyLimits(cfg)

		// Whose queue this tick gets to look at, asked before anything else is counted:
		// waiting for a turn is the cheapest answer to get, and a solo that has run out of
		// tickets ends here, whether or not this project's own agents are busy and whatever
		// the machine's containers add up to.
		if !turn.isNext() {
			continue
		}

		// Whether there is another queue in the running for this one to be fair against, which is
		// what the order of the two questions below turns on. The machine's cap is asked before
		// this project's own gates only so that a refusal can be booked as the machine's or as
		// this project's, and that distinction decides nothing when there is nobody behind this
		// queue to decide it for: a poll with no server behind it, and a server watching one
		// project, keep the order they have always had, where a tick whose own agents are all
		// busy costs no visit to the daemon at all.
		rotates := turn.rotates()

		// With nothing to inform, a slot free somewhere among this project's agents is the
		// condition for any work of ours at all, and with none the directory is not even listed,
		// let alone read from, and the machine is not asked what it is holding.
		if !rotates && !gates.anyFree(cfg) {
			continue
		}

		// The machine's own answers: its cap, and whether its containers can be counted at all.
		// Where a rotation is running this costs a count of the machine's containers on every
		// tick of every project, including the ticks whose own agents are all busy - one
		// `docker ps` per project per poll - which is the price of knowing whose "no" a refusal
		// was, and the whole of what the rotation has to know. A docker that will not answer skips
		// the tick rather than counting nothing, since a scan cannot tell an empty machine
		// from an unreachable one and starting a run on a count it does not have is the
		// failure that distinction exists to avoid.
		//
		// Neither answer spends the pick, and both re-arm the round of looks. A machine at
		// its cap or beyond counting is the same answer for every project the server watches,
		// so the queue at the head of the line keeps its place - it is waiting for exactly the
		// slot nobody can have - and a round in which nothing could have been claimed is not
		// recorded as a round that happened. See rotation.go: this is the difference between
		// waiting for a turn and losing one.
		if _, err := caps.beginScan(ctx); err != nil {
			turn.noRoom()
			continue
		}
		if caps.machineFull(cfg) {
			turn.noRoom()
			continue
		}

		// Then, where the rotation is running, a slot free somewhere among this project's
		// agents. With none the directory is not even listed, let alone read from - and this is
		// the project's own answer, with the machine already known to have room, so it spends the
		// pick: this queue is not waiting for the next free slot, and the projects behind it are
		// asked rather than left idle.
		if rotates && !gates.anyFree(cfg) {
			turn.spentPick()
			continue
		}

		// Every answer the walk can end on is named, because what each one does to the rotation is
		// the point of asking. A claimResult added later would fall through this switch unnoticed,
		// and whether a look counted is the one thing here that must not be left to a default. The
		// three cases below are all of them: claimAgentWaits, the fourth value, is the one answer a
		// walk cannot end on, because nextTick takes it for itself - this agent has no room, the
		// queue is waiting, the next ticket is asked - so it is one of these three by the time a
		// walk returns anything.
		//
		// The walk's second answer goes to the turn beside the first, and the two are not
		// interchangeable: whether this look counted is one question, whether this queue has
		// anything left in it is another, and only a walk that ran to the end knows the second.
		result, seen := nextTick(ctx, cfg, root, gates, submissions, waits, caps, plans, rec)
		switch result {
		case claimStarted:
			// The claim moves the server's pick past this project, so the next free slot
			// goes to whichever project has been waiting longest.
			turn.claimed()
		case claimTickOver:
			// The walk got as far as asking the machine and the machine said no: the count
			// moved under it, another server took the slot, no run id could be minted. The
			// pick stays where it was, as it does for the cap above.
			turn.noRoom()
		case claimLookOn:
			// Everything the queue had was looked at and nothing started, for reasons of this
			// ticket's own: a plan that would not build, a claim that found the file gone, and the
			// first container the daemon turned down in this walk - which is booked here as this
			// project's own answer rather than the machine's because the reason may well be this
			// ticket's, the bind source that exists only for it, and the ticket behind it is what
			// the daemon would take. See roomLookOn. Its look counted, so the projects behind it
			// are next.
			turn.spentPick()

			// And this queue has now been walked to its end, which is the only way anyone knows
			// whether it still holds work. A walk that stopped partway - claimStarted, or the
			// machine's claimTickOver - is not an answer to that question, so nothing is said.
			turn.scanned(seen)
		}
	}
}

// pollInterval is how long a tick waits for the next one: mailbox.poll as the live
// config holds it, with the default for a config that never set one - a zero interval
// would have the poll spin.
func pollInterval(cfg *OrcAiConfig) time.Duration {
	if cfg.Mailbox.Poll > 0 {
		return cfg.Mailbox.Poll
	}
	return DefaultMailboxPoll
}

// eligibleTasks is what the poll may claim this tick, in the order the next
// slot goes: lowest priority first, then oldest mtime, then name. A file is
// in the list only while its name is bare, its mtime is older than two
// intervals, and its frontmatter parses. A bare name is the only name a queued
// task has; a file that is still being written has a fresh mtime and waits out
// the two intervals before it is seen, so a save that is landing is read whole
// rather than half; a file whose frontmatter will not parse is left out of the
// ordering entirely, exactly as one still being written is, rather than being
// sorted in at some default.
//
// The ordering is what makes this a read rather than the stat it used to be:
// the priority is in the frontmatter, so every candidate that has waited out
// its intervals is read and parsed on every tick while a slot is free. A task
// already running wears a .wip name and is not a candidate, and a claimed
// task's priority is never re-read: this chooses what starts, nothing else.
//
// What it passed over comes back with the ordering, because whoever called it has
// a second question about the queue - is it drained, or is it holding something -
// and a walk that answers only the ordering cannot tell an empty directory from a
// directory of tickets it cannot use. See walked.
func eligibleTasks(root string, exts []string, poll time.Duration) ([]string, walked) {
	type found struct {
		path string
		mod  time.Time
		prio int
	}
	var files []found
	var passed walked

	// The fault a mailbox that cannot be walked leaves is dropped, here and in queueHasClaimable:
	// an unreadable queue is indistinguishable from an empty one to this walk, and nothing here
	// says which it met. See the end of queueHasClaimable for why that is the direction taken.
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			return err
		}
		if d.IsDir() || !task.Plain(d.Name(), exts) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		// A fresh mtime means a save that is still landing: not seen yet, and
		// not read, either. Counted, because it is a ticket that will be here on a
		// later tick with nobody touching it.
		if time.Since(info.ModTime()) <= 2*poll {
			passed.young++
			return nil
		}
		files = append(files, found{path: path, mod: info.ModTime()})
		return nil
	})

	// The read and parse: a file gone by now is a ticket that is no longer in the
	// queue, which is an answer in itself. Anything else that cannot be read or
	// parsed is out of the ordering, like one still landing - and named, because
	// what would put it right is an edit rather than a later tick.
	var ready []found
	for _, f := range files {
		data, err := os.ReadFile(f.path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			passed.unreadable = append(passed.unreadable, f.path)
			continue
		}
		header, _, err := task.Parse(data)
		if err != nil {
			passed.unreadable = append(passed.unreadable, f.path)
			continue
		}
		f.prio = settledPriority(header.Priority)
		ready = append(ready, f)
	}

	slices.SortFunc(ready, func(a, b found) int {
		// Priority decides first: 1 is highest, so the lowest number starts next.
		if a.prio != b.prio {
			return a.prio - b.prio
		}
		// A tie keeps the order the queue has always used: oldest mtime first,
		// then name. That is the rule, not something left to the sort's
		// implementation.
		if c := a.mod.Compare(b.mod); c != 0 {
			return c
		}
		return strings.Compare(a.path, b.path)
	})

	var out []string
	for _, f := range ready {
		out = append(out, f.path)
	}
	return out, passed
}

// walked is the part of a mailbox walk's answer that is not the ordering: the task
// files it passed over, split by the thing that would put them right.
//
// The split is the whole of the type. A file still inside the save grace becomes
// eligible on a later tick with nobody touching it; a file whose contents cannot be
// read or parsed stays bare until somebody edits it. A queue holding the first is
// not a queue holding the second, and neither is a queue holding nothing - which
// matters because a solo over a project ends when that project's queue has no more
// work in it, and this walk is the only thing that has looked at it. See scanLook.
type walked struct {
	// young is how many bare task files are still inside the save grace.
	young int

	// unreadable names the bare task files whose contents could not be read or
	// parsed, in the order the walk met them. A file that was gone by the time the
	// walk reached it is not among them: it is not in the queue any more.
	unreadable []string
}

// queueHasClaimable is the question the rotation asks of every queue on the machine, including
// the one it is asked for: is there a bare task file here at all. It is a look at the names and
// nothing else - no read of a ticket, no parse, no waiting - because the asking is per project per
// tick and the one queue that is about to be scanned is read properly by the scan itself: running
// eligibleTasks for every queue to answer a yes or a no would read and parse every candidate in
// every queue on every tick for one bit.
//
// It is therefore wider than the scan, on purpose. A file whose mtime is still inside the save
// grace, or whose frontmatter will not parse, is claimable-looking here and left alone by the scan,
// which costs its project a listing of names and nothing else. Counted per look rather than per
// round, that is: the queue asking is listed once for its own question, and a queue down the line
// is listed once more for every tick whose walk reaches it, which is up to N listings in a round
// over N projects. What is kept down is the same listing happening twice for one question, and the
// whole question going unasked where there is no other queue to be fair about - see
// turnView.probes and claimTurn.rotates. A look wasted on one queue is not a slot kept from
// another either way, since a round ends at the next claim anywhere. The other direction is
// the one that would do damage: a queue pronounced empty while it holds a ticket that is a moment
// from claimable is a queue the rotation walks past, and under a solo it is a solo ended a second
// early over a project that still had work in it. That is the direction this probe is wide for.
// The other direction - a queue still holding a ticket that no scan will ever start - is not this
// probe's to answer, and is answered by the scan itself instead. See walked and claimTurn.scanned.
//
// A queue that cannot be listed at all answers as a queue with nothing in it, and nothing says
// which: this walk gives up on the fault, the scan that would have read those same files gives up
// on its own (see eligibleTasks), and no line names a mailbox nobody could open. So a project whose
// active/ is unreadable, or briefly not there, is never claimed from and says nothing about it, and
// under a solo it is also the ending that fires - "has nothing left to claim", said of a queue
// nobody could read. A machine freed is the right answer to a mailbox nobody can read, since
// holding every other project off it is the same fault turned outward, and a fault that was only a
// directory being replaced mid-walk is gone by the next tick; what the answer is not, when the
// fault is real, is a diagnosis. The sentence is written down so the next reader stops looking for
// the log line that would have told them.
func queueHasClaimable(cfg *OrcAiConfig, root string) bool {
	// The extensions are the scan's own field, so the probe and the scan agree about which names
	// are tickets at all - and about a config that names none, which is the default list here too
	// rather than no list.
	exts := cfg.Mailbox.TaskExt
	found := false

	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			return err
		}
		if found || d.IsDir() || !task.Plain(d.Name(), exts) {
			return nil
		}
		// A name that cannot be stat'd is one being moved out of the queue as this walk
		// goes past it, which is a file that is not here.
		if _, err := d.Info(); err != nil {
			return nil
		}
		found = true
		return fs.SkipAll
	})
	return found
}

// settledPriority is the priority the scan compares with: 5, the default, when
// the header carries nothing, zero or a negative, so every comparison sees one
// value rather than sorting a missing priority at the front as a zero.
func settledPriority(p int) int {
	if p < 1 {
		return 5
	}
	return p
}

// nextTick does one pass over the active directory: it walks the eligible
// tasks in order and starts the first whose agent has a slot free, whose agent
// has room on the machine and whose depends-on are all finished. It answers with
// the claimResult the walk ended on, which is what the caller uses to decide what
// the tick did to the server's rotation: a claim moves the pick past this project,
// a machine that said no leaves it where it was, and a walk that ran out of tickets
// for reasons of its own spends the look. See rotation.go.
//
// A ticket it cannot start is left exactly where it is and the walk goes on to the
// next one, because the answer that stopped it is usually this ticket's own: a plan
// that could not be made, a create the daemon turned down for this task, a claim
// that found the file gone. A queue does not stop behind any of those, and the
// ticket behind is asked its own question in the same walk.
//
// Two answers end a walk. A run having started is the ordinary one - one run per
// tick, as it has always been - and the machine having said no to anything it could
// be asked for is the other: agent.max reached, its lock held by a server that would
// not give it up, its containers not countable, or the same create refusal having been
// heard twice from two different tickets. One answer stops the walk for a single
// agent: its room being gone on the count that decides, which is what its next ticket
// would be told as well, so asking again on its behalf would cost a lock, a count and
// maybe a create to be told what is already known.
//
// A task whose agent is at its max is read to learn that and touched for nothing
// else; a task whose dependencies are not finished waits, bare and logged once per
// change of the set it waits on; a task that cannot be resolved at all, or that
// depends on itself or on a cycle, is refused, because nothing else will ever
// decide it.
//
// Alongside the claimResult it answers what the walk saw, which is a second question and not a
// fourth value of the first: whether this queue still holds something that could start, or
// whether what is left in it cannot. See scanLook.
func nextTick(ctx context.Context, cfg *OrcAiConfig, root string, gates *agentGateSet, submissions *submissions, waits *waitLog, caps *capacity, plans *planFailures, rec *claimedRuns) (claimResult, scanLook) {
	// noRoom is the agents this walk has already been told have no room, on an answer
	// their next ticket would get too. Only the polling goroutine writes it, the way
	// waitLog is its own.
	noRoom := map[string]bool{}
	var seen scanLook

	// What the walk left waiting on dependencies is decided after the walk, because the ticket one
	// ticket waits on may be a ticket this walk has not come to yet. See heldWalk.
	held := newHeldWalk(cfg.Mailbox.TaskExt)

	// What the walk passed over speaks for the queue before its ordering is even reached: a
	// save still landing is a ticket arriving, and a file nothing can read is a ticket nobody
	// can run until a person edits it.
	ready, passed := eligibleTasks(root, cfg.Mailbox.TaskExt, cfg.Mailbox.Poll)
	if passed.young > 0 {
		seen.waiting = true
	}
	for _, path := range passed.unreadable {
		seen.heldBy(path, "which has frontmatter nothing can read")
		// And it is a dead end for anything that waits on it: a ticket behind a file nothing can
		// read is no nearer starting than that file is.
		held.finishedWith(path)
	}
	// Every ticket the walk read is one whose prospects it knows better than a listing does, so a
	// dependency that is one of them is judged by what this walk found rather than by the directory
	// its file happens to be in.
	held.readEvery(ready)

	for _, path := range ready {
		// This walk's project came off the machine's list between the tick starting and this
		// ticket. Asked first, above the two branches that move a ticket out of active for reasons
		// of its own: the promise a pending removal makes is that the mailbox is left exactly as it
		// stands, and a walk that renamed one of a removed project's tickets on its way past would
		// break it even though it claimed nothing. This ticket, and every one behind it, stays
		// exactly where it is.
		//
		// The tick's own reading above it does not stand in for this one. That reading was made
		// before this walk started; the removal lands while the walk is halfway through it, which is
		// the moment only this check covers, and taking it out leaves
		// TestARemovedProjectMidWalkLeavesEvenTheTicketsTheWalkWouldHaveMoved failing with the ticket
		// behind the claim carried out of active and into blocked by a walk that claimed nothing.
		// Neither reading is the other's spare.
		//
		// claimTickOver is the answer that fits a walk cut off this way: it books no claim, so the
		// server's pick stays where it was, and it is one of the two answers that says nothing about
		// what the queue holds - which is right, because a walk stopped halfway never read to the end
		// of it and cannot report a drained queue. See the switch in serveMailbox and claimTurn.scanned.
		if rec.claimsStopped() {
			return claimTickOver, seen
		}

		agent, ok := taskAgent(cfg, path)
		if !ok {
			// Nothing watches the blocked directory, so this waits for a person
			// instead of arriving again in a loop. The move is from the name the
			// file was picked up under, and nothing ran, so nothing is stamped.
			if _, err := moveTask(path, cfg.Mailbox.Blocked, cfg.Mailbox.TaskExt); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Printf("mailbox: %v", err)
			}
			held.finishedWith(path) // no agent to run it, whatever directory it ends up in
			continue
		}

		unmet, err := dependencyGate(cfg, path)
		if err != nil {
			// A self-dependency or a cycle is a task the graph will never let
			// run, refused like an unnamed agent: the whole loop is named, and
			// nothing ran, so the ticket goes back under the name it arrived
			// with.
			log.Printf("mailbox: %v", err)
			if _, merr := moveTask(path, cfg.Mailbox.Blocked, cfg.Mailbox.TaskExt); merr != nil && !errors.Is(merr, fs.ErrNotExist) {
				log.Printf("mailbox: %v", merr)
			}
			waits.forget(path)
			held.finishedWith(path) // the graph will never let this one run, nor anything behind it
			continue
		}
		if len(unmet) > 0 {
			// Not all of the dependencies are finished: the task waits, bare,
			// holding no slot and blocking nothing, and the line says which
			// dependencies it is waiting on.
			waits.note(path, unmet)
			// Whether that wait ends by itself is not asked here. It used to be, of where the
			// dependency's file sits - in the queue, or parked in blocked/ - and where a file sits
			// says nothing about whether it can ever start: a bare ticket in this same queue may be
			// one no tick will ever start, and then this ticket is stuck the same way. The dependency
			// may also be a ticket further down this walk, so the answer waits for the walk to be
			// over and is settled once, over everything the walk saw. See heldWalk.
			held.waitingOn(path, unmet)
			continue
		}

		// Held by an agent with no room this tick, which frees when one of that agent's runs
		// ends: the wait that ends by itself, and the queue above not drained.
		if noRoom[agent.Name] {
			seen.waiting = true
			// This walk has already been told this agent has no room for another of its
			// containers. Its next ticket would be asked the same question and get the same
			// answer from the same count, and every asking costs the machine lock and a
			// create the daemon would refuse. A create that was turned down is not this
			// answer - it may well be that ticket's own - which is why it marks nothing
			// here. The wait for the next walk is stretched by whichever of them it was.
			continue
		}
		if !gates.free(agent.Name) {
			// The agent is at its max - or has left the config, and has no gate to
			// take: the task stays where it is, bare, and is looked at again when a
			// later tick finds its agent free.
			seen.waiting = true
			continue
		}
		if caps.agentFull(cfg, agent.Name) {
			// The same limit, counted across the machine this gate cannot see: another
			// server may hold this agent's last slot. A wait and not a failure, so the
			// task keeps its bare name and its turn, and the capacity gate has said as
			// much in the log with the count behind it.
			seen.waiting = true
			continue
		}
		switch claimAndStart(ctx, cfg, root, gates, submissions, path, agent, caps, plans, rec) {
		case claimStarted:
			return claimStarted, seen
		case claimTickOver:
			return claimTickOver, seen
		case claimAgentWaits:
			noRoom[agent.Name] = true
			seen.waiting = true
		case claimLookOn:
			// The reason was this ticket's own and says nothing about the ones behind
			// it, and the ticket is still a bare file with its turn in a later walk - a turn
			// it will be offered again and refuse again, since a plan that will not build
			// stays refused however many ticks go by. That is the shape of failure this walk
			// must not mistake for a drained queue, so it is named and not waited on. A
			// create turned down and a claim that found the file gone are booked as their own
			// reasons when they happened, and this names the ticket either way.
			seen.heldBy(path, "which was refused a run")
			held.finishedWith(path)
		}
	}
	// The tickets left waiting on dependencies are settled now that the walk has seen every one of
	// them: which of these waits something here will finish, and which of them is waiting behind a
	// dead end. A walk that stopped partway - at a claim or at the machine - never reads this, and
	// says nothing about a queue it did not finish reading.
	held.report(cfg, &seen)

	// The walk saw everything this queue had and nothing stopped it at the machine: whatever the
	// reasons were one by one, the machine was never the answer, so this look counts as a look.
	return claimLookOn, seen
}

// claimResult is what one attempt at one ticket leaves the walk with, and it exists
// because the walk has to know how far to go. A yes or no would make every failure at
// the head of the queue the whole mailbox's: the ticket that could not start stayed
// bare, in first position, and nothing behind it was ever looked at.
type claimResult int

const (
	// claimStarted: the ticket is a .wip name and its run is going. One run per tick.
	claimStarted claimResult = iota

	// claimLookOn: no run, for a reason that belongs to this ticket - a plan that could
	// not be made, a create the daemon turned down for the first time in this walk, a
	// claim that found the file gone. The tickets behind it are somebody else's question.
	//
	// The create the daemon turned down is the one of those three that may not be this ticket's
	// doing at all: the first refusal in a walk is the daemon having a bad second as easily as it
	// is the bind source that exists only for this ticket, and roomLookOn hedges its own answer the
	// same way. It is booked as the ticket's anyway, because the answers that really are the
	// machine's have paths of their own - roomAgentFull, roomMachineFull - and a walk that treated a
	// create refusal as one of them would stop at a hiccup with every ticket behind it unread.
	//
	// What that costs is on the record: a walk that ends this way reports the ticket as one its
	// scan could not start, so a solo over that queue ends on that tick and names a ticket that
	// would have run a second later - unless something else in the same walk is waiting, which
	// holds the solo. Ending is the chosen direction, since a solo that waits on every bad answer
	// is a machine held by one. See scanLook.heldBy and claimTurn.scanned.
	claimLookOn

	// claimAgentWaits: this agent has no room for another of its containers, on the
	// count that decides. Its next ticket would be told the same; another agent's might
	// not be.
	claimAgentWaits

	// claimTickOver: the machine said no to anything this walk could ask it - it is at
	// agent.max, its lock is held and nobody gave it up, its containers could not be
	// counted, or no run id could be minted at all.
	claimTickOver
)

// scanLook is what a walk over a queue knows about that queue beside the claimResult that says
// what stopped it: whether anything here could ever start, or only start later.
//
// It exists because those two questions come apart, and the rotation is what needs them apart.
// A claimResult says nothing about whether a queue is drained: claimLookOn is the same answer
// for a directory with no files in it as for a directory holding one ticket whose dependency
// sits in the blocked directory, and those are not the same queue to whoever is deciding
// whether every project on the machine may claim again. See claimTurn.scanned.
type scanLook struct {
	// waiting says this queue holds something that may yet start with nobody touching it: a
	// save still landing, a ticket whose agent has no room this tick, a ticket every dependency
	// of which may itself yet be finished. A queue with something waiting in it has not been
	// drained. A ticket waiting behind something that will never start is not in this set,
	// however far down the chain the thing that will never start is: see heldWalk.
	waiting bool

	// stuck names one ticket the walk refused for a reason no tick will fix, with the reason
	// after it. It is for the line that ends a solo: a queue pronounced drained while a bare
	// file sits in it has to say what it is holding. Where a chain of tickets is stuck this is
	// the front of it, because the end of a chain is what a person has to go and move, and the
	// first named is enough - the reason a solo ends is not a list.
	stuck string
}

// heldBy names the first ticket this walk could not start and would not fix by waiting, in the
// words that finish the sentence `solo: over` starts: the name, and what is the matter with it.
// A file gone by the time the walk comes to report on it is not reported on: it is no longer in
// the queue, which is the answer this name exists to support.
func (l *scanLook) heldBy(path, why string) {
	if l.stuck != "" {
		return
	}
	if _, err := os.Stat(path); err != nil {
		return
	}
	l.stuck = filepath.Base(path) + ", " + why
}

// mailboxDirs is where a depends-on reference can point: the whole mailbox,
// active, blocked and complete. A reference is resolved the same way in every
// command, and the gate must see a task wherever it sits, because the wait
// ends only when the ticket is in complete/.
func mailboxDirs(cfg *OrcAiConfig) []string {
	return []string{cfg.Mailbox.Active, cfg.Mailbox.Blocked, cfg.Mailbox.Complete}
}

// finished says what done means, written once here: the ticket is in the
// complete directory. A ticket that ran and went back to blocked is not
// finished, because its work is not in main yet, and a ticket in active is not
// finished either, bare or running. It is the same end the complete command's
// last step produces, so the gate and the completion agree about where
// finished work lands.
func finished(m task.Match, complete string) bool {
	return filepath.Clean(m.Dir) == filepath.Clean(complete)
}

// dependencyMatches resolves every reference in refs - task.Resolve across the
// whole mailbox, the resolver every command uses - and answers, per task id a
// reference matched, whether that ticket is finished. A reference that
// matches nothing names work that does not exist yet: it contributes no id,
// holds the waiting task to no one, and nothing is refused or logged for it.
// A reference that matches several tasks contributes all of them, so a
// pattern waits for everything it touches. One reference is not asked about at
// all: a `<project>:` on the front of it can match nothing in this mailbox by
// construction, and dependencyGate refuses that ticket before it gets here, so
// "matches nothing" keeps meaning "that ticket is not written yet" rather than
// "that ticket was written against another project".
func dependencyMatches(cfg *OrcAiConfig, refs []string) map[string]bool {
	done := map[string]bool{}
	for _, ref := range refs {
		matches, err := task.Resolve(mailboxDirs(cfg), ref, cfg.Mailbox.TaskExt)
		if err != nil {
			continue // a ref the resolver refuses cannot name a ticket: nothing to hold on to
		}
		for _, m := range matches {
			done[m.ID] = done[m.ID] || finished(m, cfg.Mailbox.Complete)
		}
	}
	return done
}

// dependencyParked says whether one unmet dependency id is a ticket this project will never finish
// because it is not in this project's hands any more: it resolves to files, and not one of them is
// in the active queue. A dependency in the queue is the project doing its own work - bare and
// waiting its turn behind its own dependent, being frozen onto a run, or running right now - and
// one that resolves only to blocked/ is a ticket somebody parked where nothing watches it.
//
// It is half of the question heldWalk asks, and only half: a dependency in the queue is a wait that
// ends by itself only if that ticket can itself ever start, which is what the walk knows and a
// listing does not. A dependency matching nothing is not parked and not stuck either - it holds the
// waiting ticket to nobody, which is this mailbox's answer for work that is not written yet.
//
// It costs a resolve, so it is asked once per dependency id per walk that started nothing and
// memoised across that walk's tickets: a chain of three asks three questions, not nine.
func dependencyParked(cfg *OrcAiConfig, dirs []string, id string) bool {
	matches, err := task.Resolve(dirs, id, cfg.Mailbox.TaskExt)
	if err != nil || len(matches) == 0 {
		// Not parked, and nothing else to be stuck on either. An id in an unmet set came out of a
		// resolve that did find files, so this is a dependency whose file went away between the gate
		// asking and this answer - and a queue misread for one tick is misread no more, while a solo
		// ended on a misreading holds nothing up but says it did.
		return false
	}
	for _, m := range matches {
		if projectIdentity(m.Dir) == projectIdentity(cfg.Mailbox.Active) {
			return false // in the queue, in one of the names the queue wears
		}
	}
	return true
}

// heldWalk is the part of a walk that cannot be decided while the walk is running, because the
// dependency a ticket is waiting on may be a ticket this same walk has not come to yet.
//
// A ticket held by an unmet dependency is one of two things: a wait that ends by itself, or a wait
// no tick of this project will ever end. Where the dependency's file sits does not answer which.
// "In the queue" is the answer that used to be given, and a bare ticket in the queue whose own
// frontmatter nothing can read, or whose own dependency somebody parked in blocked/, is in the
// queue and never starts - and then every ticket behind it is the same wait wearing a longer chain.
// Read that as work still going and a solo over the project never ends, with every other project on
// the machine held behind a chain that comes to nothing, which is the one thing this rotation
// refuses everywhere else; and a queue whose tickets are only waiting on a slot is still work going,
// so the other reading is wrong the other way.
//
// So the walk records and the end of the walk decides, once, over everything it saw. The decision
// is a fixed point rather than a pass, because the walk's order is priority then mtime then name,
// which is nobody's dependency order: a dependent is met before its dependency as often as after,
// and the front of a chain looks like a wait on a ticket nobody has found stuck yet until the last
// link of it has been looked at.
type heldWalk struct {
	// exts are the mailbox's, so an id is taken off a name the same way every other command takes
	// it off.
	exts []string

	// read holds every ticket this walk read and ordered, by id. A dependency that is one of them
	// is judged by what this walk found out about it; one that is not is judged by where its files
	// are, which is all anybody knows about it.
	read map[string]bool

	// deadEnds holds the ids this walk finished with: no later tick of this project starts them.
	// Frontmatter nothing can read, an agent the config does not have, a dependency loop, a run
	// that was refused - and, as the fixed point runs, every ticket waiting behind one of them.
	deadEnds map[string]bool

	// held is every ticket the walk left bare because of a dependency, in the order it met them.
	held []heldTicket
}

// heldTicket is one ticket the walk left waiting: the file, the id its name stands for, and the ids
// it is waiting on.
type heldTicket struct {
	path  string
	id    string
	unmet []string
}

func newHeldWalk(exts []string) heldWalk {
	return heldWalk{exts: exts, read: map[string]bool{}, deadEnds: map[string]bool{}}
}

// readEvery names the tickets the walk read, before any of them was moved out or refused: they are
// the queue as this walk saw it, and a dependency among them is a ticket with a known history.
func (w *heldWalk) readEvery(paths []string) {
	for _, path := range paths {
		w.read[task.Stem(path, w.exts)] = true
	}
}

// finishedWith marks a ticket an id no tick of this project will start. It is how a ticket that
// leaves the walk with nothing to wait for - unreadable, unagentable, in a loop, refused a run -
// speaks for the tickets behind it as well as for itself.
func (w *heldWalk) finishedWith(path string) { w.deadEnds[task.Stem(path, w.exts)] = true }

// waitingOn records a ticket the walk left bare because of a dependency, with the ids it waits on,
// and asks nothing of them yet.
func (w *heldWalk) waitingOn(path string, unmet []string) {
	w.held = append(w.held, heldTicket{path: path, id: task.Stem(path, w.exts), unmet: unmet})
}

// report tells the scan's look, of every ticket the walk left waiting, whether something in this
// queue will yet finish it or nothing will. One walk calls it once, at its end: a walk that claimed
// a ticket or was stopped by the machine never saw the rest of the queue, and what it would say
// about these tickets is about a queue it did not read to the bottom.
//
// A ticket with a dependency nothing will finish is named, with the set it waits on after it, and
// a ticket whose every dependency may yet be finished is the queue waiting - which is the same two
// answers the walk used to reach for each dependency's directory, asked now of the whole chain.
func (w *heldWalk) report(cfg *OrcAiConfig, l *scanLook) {
	if len(w.held) == 0 {
		return
	}

	dirs := mailboxDirs(cfg)
	parked := map[string]bool{} // one resolve per dependency id, whatever number of tickets name it
	w.settle(cfg, dirs, parked)

	// The blocker is the dependency that decides it, and whether that dependency is itself a ticket
	// in this queue decides who hears about it first: the line that ends a solo should name the end
	// of a chain, not a ticket three links up it waiting on a ticket that waits on it.
	type answer struct {
		path    string
		unmet   []string
		blocker string // a dependency no tick here will finish, empty when every one of them may be
		queued  bool   // whether that blocker is a ticket in this same queue
	}
	answers := make([]answer, 0, len(w.held))
	for _, h := range w.held {
		a := answer{path: h.path, unmet: h.unmet}
		for _, dep := range h.unmet {
			if !w.deadEnd(cfg, dirs, parked, dep) {
				continue
			}
			a.blocker, a.queued = dep, w.read[dep]
			break
		}
		answers = append(answers, a)
	}

	// Out of the queue first, then behind a ticket in this same one: heldBy keeps the first name it
	// is given, and the name a person can act on is the end of the chain rather than a ticket three
	// links up it.
	for _, queued := range []bool{false, true} {
		for _, a := range answers {
			if a.blocker == "" || a.queued != queued {
				continue
			}
			l.heldBy(a.path, "which waits on a dependency nothing here will finish: "+strings.Join(a.unmet, ", "))
		}
	}
	// And the tickets with nothing dead in front of them are the queue saying it still has work.
	for _, a := range answers {
		if a.blocker == "" {
			l.waiting = true
		}
	}
}

// settle runs the fixed point: a ticket waiting on a dead end is one itself. It grows one set and
// never shrinks it, which is what ends the loop. This is not cycle detection - a ticket whose
// dependencies come round on themselves is refused by the gate before it gets here - it is what a
// chain of two or more means for the ticket at the front of it.
func (w *heldWalk) settle(cfg *OrcAiConfig, dirs []string, parked map[string]bool) {
	for changed := true; changed; {
		changed = false
		for _, h := range w.held {
			if w.deadEnds[h.id] {
				continue
			}
			for _, dep := range h.unmet {
				if w.deadEnd(cfg, dirs, parked, dep) {
					w.deadEnds[h.id] = true
					changed = true
					break
				}
			}
		}
	}
}

// deadEnd answers whether one dependency id is something no scan of this project will finish:
// either this walk finished with that ticket, or it is not a ticket this walk read at all and every
// file it resolves to is out of the queue. A ticket the walk read and did not finish with waits on
// a slot, and a slot comes free; a dependency that resolves to nothing is the file having gone
// away, which dependencyParked says why it is no reason to call a queue drained either.
func (w *heldWalk) deadEnd(cfg *OrcAiConfig, dirs []string, parked map[string]bool, id string) bool {
	if w.deadEnds[id] {
		return true
	}
	if w.read[id] {
		return false // read, and still a ticket this project has work to do with
	}
	if got, ok := parked[id]; ok {
		return got
	}
	got := dependencyParked(cfg, dirs, id)
	parked[id] = got
	return got
}

// unmetIDs is the ids a task's dependencies have resolved to that are not
// finished, in sorted order for the log line: the wait is over when the set
// is empty.
func unmetIDs(done map[string]bool) []string {
	var unmet []string
	for id, isDone := range done {
		if !isDone {
			unmet = append(unmet, id)
		}
	}
	sort.Strings(unmet)
	return unmet
}

// dependencyGate is the depends-on check for a task the claim is about to
// make, before the run gets a slot: it answers what the ticket waits on -
// the ids its references resolve to that are not yet finished - or an error
// when the ticket will never become claimable: a self-dependency, a cycle in
// the graph, or a reference with another project's name on the front of it,
// which matches nothing here and so would wait for nobody. A ticket with no
// depends-on waits on nothing, and the check reads the mailbox only: it moves
// no file and starts no run.
func dependencyGate(cfg *OrcAiConfig, path string) (unmet []string, err error) {
	data, rerr := os.ReadFile(path)
	if rerr != nil {
		return nil, rerr
	}
	header, _, perr := task.Parse(data)
	if perr != nil {
		return nil, perr
	}
	if len(header.DependsOn) == 0 {
		return nil, nil
	}
	// A reference with a `<project>:` on the front of it can never be answered here: a task
	// id holds no colon, and a dependency reaches only this project's mailbox. Left to the
	// resolver it matches nothing, and "matches nothing" is this gate's answer for "waits on
	// nobody" - the ticket would run early, with no word said about the wait it was written
	// to have. So it is refused where the reason can be given, the way a self-dependency is
	// refused below, and the ticket goes back to blocked for a person to fix.
	for _, ref := range header.DependsOn {
		if strings.Contains(ref, refProjectSep) {
			return nil, impossibleDependency(task.Stem(path, cfg.Mailbox.TaskExt), ref)
		}
	}
	if loop := dependencyLoop(cfg, task.Stem(path, cfg.Mailbox.TaskExt)); loop != nil {
		return nil, loopError(loop)
	}
	return unmetIDs(dependencyMatches(cfg, header.DependsOn)), nil
}

// impossibleDependency is a depends-on reference that no ticket in this mailbox can ever
// answer, because it carries another project's name on the front of it. The refusal says
// what to do instead - name the ticket here, or drop the line - because the alternative,
// letting a reference that matches nothing stand, is not an answer anyone reads: the gate
// would wait for nobody and the ticket would run as though it had no dependency at all.
func impossibleDependency(id, ref string) error {
	return fmt.Errorf("%s: depends-on %q has a project on the front of it, and a dependency reaches no other project: no ticket here can ever match it, so the line would hold %s to nothing. Drop the project from the reference and name a ticket in this mailbox, or drop the line - see \"orc.ai task help\"",
		id, ref, id)
}

// dependencyLoop reports the loop the expanded depends-on graph holds that
// keeps self from ever becoming claimable - self depending on itself, or a
// chain that comes back on itself somewhere among its dependencies - naming
// the whole loop, starting where it is and closed on it. It is nil when the
// graph lets self run once its dependencies are finished.
//
// The graph is the mailbox as it stands. A caller that wants to ask about a
// mailbox as it would be builds a depGraph of its own and walks that, which is
// what `task rename` does before it renames anything.
func dependencyLoop(cfg *OrcAiConfig, self string) []string {
	return (&depGraph{cfg: cfg, edges: map[string][]string{}}).loopFrom(self)
}

// loopError is how a loop a dependency holds is refused: the whole loop
// named, the way it is walked.
func loopError(loop []string) error {
	if len(loop) == 2 && loop[0] == loop[1] {
		return fmt.Errorf("task %s depends on itself", loop[0])
	}
	return fmt.Errorf("dependency cycle: %s", strings.Join(loop, " -> "))
}

// depGraph is the depends-on graph read off the mailbox: a task id to the set
// of ids its own ticket's depends-on resolves to. Edges are read on demand as
// the walk reaches a node; a ticket that is gone or will not parse has no
// edges, which is all its file says.
//
// match, when set, is how one reference becomes tickets. The watcher leaves it
// nil and reads the mailbox as it stands; a caller asking about a mailbox as it
// would be - `task rename`, which wants the graph a rename would leave before it
// makes any of it - supplies its own, and the walk below never notices the
// difference. It is the resolver either way, so no caller re-spells what a
// reference matches.
type depGraph struct {
	cfg   *OrcAiConfig
	edges map[string][]string
	match func(ref string) []task.Match
}

// resolve is the graph's one look at a reference: the caller's match when there
// is one, the mailbox when there is not. A reference the resolver refuses, or
// that matches nothing, names no ticket and so adds no edge - which is what lets
// a ticket name work nobody has written yet.
func (g *depGraph) resolve(ref string) []task.Match {
	if g.match != nil {
		return g.match(ref)
	}
	matches, err := task.Resolve(mailboxDirs(g.cfg), ref, g.cfg.Mailbox.TaskExt)
	if err != nil {
		return nil
	}
	return matches
}

// out is the graph's edges for one id: every id the ticket's own depends-on
// references resolve to, in sorted order so the walk sees a stable one.
func (g *depGraph) out(id string) []string {
	if es, ok := g.edges[id]; ok {
		return es
	}
	var refs []string
	for _, m := range g.resolve(id) {
		data, rerr := os.ReadFile(m.Path)
		if rerr != nil {
			continue
		}
		header, _, perr := task.Parse(data)
		if perr != nil {
			continue
		}
		refs = append(refs, header.DependsOn...)
	}

	next := map[string]bool{}
	for _, ref := range refs {
		for _, m := range g.resolve(ref) {
			next[m.ID] = true
		}
	}
	var es []string
	for dep := range next {
		es = append(es, dep)
	}
	sort.Strings(es)
	g.edges[id] = es
	return es
}

// loopFrom is the walk over a graph: the loop it holds that keeps self from ever
// becoming claimable - self depending on itself, or a chain that comes back on
// itself somewhere among its dependencies - naming the whole loop, starting where
// it is and closed on it. It is nil when the graph lets self run once its
// dependencies are finished.
//
// The walk is transitive, over the graph with the references expanded to ids,
// with a visited set rather than a depth limit: a limit would turn a legitimate
// chain of six into a false cycle and stop it, and the graph is bounded by the
// number of task files anyway.
func (g *depGraph) loopFrom(self string) []string {
	const (
		unseen = 0
		open   = 1
		closed = 2
	)
	state := map[string]int{self: open}
	var stack []string
	var loop []string

	var walk func(id string) bool
	walk = func(id string) bool {
		stack = append(stack, id)
		for _, next := range g.out(id) {
			switch state[next] {
			case open:
				// A back edge onto the path here: the loop is the stack from
				// next, and it closes on next.
				from := slices.Index(stack, next)
				loop = append(append([]string{}, stack[from:]...), next)
				return true
			case unseen:
				state[next] = open
				if walk(next) {
					return true
				}
			}
		}
		state[id] = closed
		stack = stack[:len(stack)-1]
		return false
	}
	walk(self)
	return loop
}

// waitLog is what the poll remembers about the tasks it is holding back on
// unmet depends-on: per task, the dependencies it last said it was waiting
// on, so the log line appears when the answer changes - a dependency found,
// one finishing - rather than on every scan. Only the polling goroutine
// writes it, so it takes no lock.
type waitLog struct {
	waiting map[string][]string
}

func newWaitLog() *waitLog {
	return &waitLog{waiting: map[string][]string{}}
}

// note says what a task is waiting on now: the line is logged when the set
// has changed and not at all when it has not.
func (w *waitLog) note(path string, unmet []string) {
	if prev, seen := w.waiting[path]; seen && slices.Equal(prev, unmet) {
		return // the line already says this
	}
	w.waiting[path] = unmet
	log.Printf("mailbox: %s is waiting on %s", filepath.Base(path), strings.Join(unmet, ", "))
}

// forget drops a task whose waiting is over: it was claimed, refused or
// moved, and the note no longer applies to it.
func (w *waitLog) forget(path string) {
	delete(w.waiting, path)
}

// claimAndStart does the rest of the job for one task whose agent has a slot
// free: take the slot, mint a run id, work out what the run will be, take the
// machine's room for it, freeze, publish as in flight, and start
// the run. Everything up to the publish is the claim, and it happens on the
// polling goroutine, where it cannot race itself: from the moment the file is
// a .wip name, the run owns it, and the bare name nothing is queued under is
// gone.
//
// The machine's room is taken before the claim and handed back if the claim then
// fails, which is the only order that works: the reservation is the run's own
// container, created under the machine lock, so a create that fails - or an agent
// whose slots a neighbouring server filled in the meantime - leaves a bare ticket
// behind rather than a .wip nothing is running. A claim that succeeds hands the
// reservation to the run, which is what hands it back if it gives up before the
// container is started; see runPlan.giveBack.
//
// The cfg the claim hands the run is the tick's snapshot of the config, and the
// run keeps it to the end: a prompt, a model or a timeout a reload changes while
// the run is up belongs to the runs that start after it, not to this one.
//
// It answers a claimResult, which is how the walk knows whether to go on: every way
// this can fail leaves the ticket exactly as it found it, bare and first in the order,
// and a walk that stopped at the first of them would never reach the tickets behind it.
func claimAndStart(ctx context.Context, cfg *OrcAiConfig, root string, gates *agentGateSet, submissions *submissions, path string, agent AgentSpec, caps *capacity, plans *planFailures, rec *claimedRuns) claimResult {
	// The slot comes before the mint, because the run id and the .wip name
	// belong to a run that is about to happen: a task that never gets a slot
	// never gets a run id, and stays a bare file. The slot was found free a
	// line above, and only this goroutine takes slots, so the take cannot wait -
	// which is why it is a claim rather than a blocking acquire: a tick that
	// waited on one agent's gate would hold every other agent's queue with it.
	release, ok := gates.claim(agent.Name)
	if !ok {
		// The limit moved or the agent left the config between the check and the
		// take. The file is left bare, and a later tick, or a restart's backlog,
		// picks it up again. The agent is the one with no slot, so it is the agent the
		// rest of this walk stops asking for.
		return claimAgentWaits
	}

	run, err := task.NewRunID()
	if err != nil {
		// A run id is minted for every claim there is, so a mint that fails is not this
		// ticket's bad luck - nothing can be claimed this tick, and asking for the next
		// id costs the same line for the same reason.
		log.Printf("mailbox: %v", err)
		release()
		return claimTickOver
	}

	// What the run is going to be - its tree, its prompt, its container - settled
	// before anything is claimed, because a ticket that cannot be given those must not
	// be claimed in order to find that out, and a slot reserved for it costs the
	// machine a container. planRun logs the reason and, for the ones that need it,
	// sends the ticket to the blocked directory.
	plan, ok := planRun(cfg, agent, run, path, plans)
	if !ok {
		// planRun said why, and sent the ticket to the blocked directory if that is what
		// the reason called for. Either way the reason is this task's and the walk goes
		// on: a ticket that plans fine behind it is not held by it.
		release()
		return claimLookOn
	}

	// The machine's room, taken by creating this run's container. The tick's count is
	// stale by now; the one taken under the lock is the one that decides.
	reserved, where := caps.reserve(ctx, cfg, agent, task.Stem(path, cfg.Mailbox.TaskExt), plan.spec)
	if where != roomTaken {
		// Full, or a lock nobody gave up, or a create that failed: reserve said which,
		// and the ticket is still a bare file with its turn in a later tick. Room for
		// this agent is its answer and the walk stops asking on its behalf; the machine
		// having no room, or not being askable at all, is the walk's answer too.
		release()
		if where == roomLookOn {
			return claimLookOn
		}
		if where == roomAgentFull {
			return claimAgentWaits
		}
		return claimTickOver
	}
	plan.spec.ContainerID = reserved
	// From here the reservation belongs to the run, and the run is responsible for
	// handing it back if it never gets as far as starting that container. The two
	// failures below are the claim's own, made before the run exists, so they hand the
	// slot back themselves.
	plan.giveBack = func() { caps.releaseReservation(reserved) }

	frozen, err := freeze(path, root, run, cfg.Mailbox.TaskExt)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("mailbox: %v", err)
		}
		release()                         // gone before the slot came
		caps.releaseReservation(reserved) // and the container holding its room goes too
		// Mostly another server winning the same rename, whose ticket is gone from this
		// directory and whose agent may well have room for more. Go on.
		return claimLookOn
	}

	// The file keeps the extension it arrived with: renaming a .task into a
	// .md would change its identity out from under it.
	claimed, err := unfreeze(frozen, task.Stem(frozen, cfg.Mailbox.TaskExt)+"."+run+taskFileExt(frozen, cfg.Mailbox.TaskExt)+task.WIPSuffix)
	if err != nil {
		log.Printf("mailbox: %v", err)
		release()
		caps.releaseReservation(reserved)
		return claimLookOn
	}
	log.Printf("mailbox: claimed %s", claimed)

	// The claim is recorded against this project before the run starts, because from the
	// moment the file carries the run id the answer to "which project is this run in" has to
	// be this one - an agent can submit before the next tick would have noticed it.
	rec.record(run)

	// The run is its own goroutine, holding the slot until it is over, so the
	// poll keeps ticking while it takes minutes and another agent's task can
	// start in the same moment.
	go func() {
		defer release()
		// The record is the run's, and goes back with it: after this there is no run to
		// find, and a submission that arrives for it is told so rather than being appended
		// to a ticket that has long since moved on.
		defer rec.finish(run)
		runAgent(ctx, cfg, agent, run, submissions, claimed, plan)
	}()
	return claimStarted
}

// taskForRun is the file a run belongs to, and its header, which is where the
// agent's name comes from. The run id sits in the name of every file in progress,
// <task id>.<run id>.md.wip, so finding it is one glob and no file is opened. A
// token nothing is running under is refused, which covers an attempt that has
// finished, one that never started, and a token copied out of an old run.
func taskForRun(cfg *OrcAiConfig, token string) (string, task.Header, error) {
	if !task.ValidRunID(token) {
		return "", task.Header{}, fmt.Errorf("nothing is running as %q", token)
	}

	// One pattern per extension: the file keeps its own through a run, and glob
	// has no way to say either of them.
	var matches []string
	for _, ext := range cfg.Mailbox.TaskExt {
		m, err := filepath.Glob(filepath.Join(cfg.Mailbox.Active, "*."+token+ext+task.WIPSuffix))
		if err != nil {
			return "", task.Header{}, err
		}
		matches = append(matches, m...)
	}

	switch len(matches) {
	case 0:
		return "", task.Header{}, fmt.Errorf("nothing is running as %q", token)
	case 1:
	default:
		// Only possible if someone copied a file by hand into the active directory.
		return "", task.Header{}, fmt.Errorf("run %q is in progress as %d files: %s",
			token, len(matches), strings.Join(matches, ", "))
	}

	data, err := os.ReadFile(matches[0])
	if err != nil {
		return "", task.Header{}, err
	}

	header, _, err := task.Parse(data)
	if err != nil {
		return "", task.Header{}, fmt.Errorf("%s: %w", matches[0], err)
	}
	return matches[0], header, nil
}

// submissions remembers which runs have already handed back results, and what each
// of them said about its own work. A run gets one submission: a second call is a
// model that lost track of what it did, and the task is better off with one clear
// answer than two. It also means nothing can append to a running task twice at once.
//
// The claim is kept here because the two writes it belongs to are not one moment: the
// submission arrives during the run, and the run's history entry is written when the
// run ends. has answers "submitted or not" for the nudge loop, and goalCompleted
// answers the same question for the entry writer.
//
// The map lasts exactly as long as the runs it tracks, so a restart, which leaves
// nothing in flight to submit, starts clean - and a run that submitted before a
// restart ends with no claim to record, which is why the submission's own heading in
// the body carries it independently.
type submissions struct {
	mu   sync.Mutex
	seen map[string]claim
}

// claim is one run's answer to goal_completed, kept for the length of the run. Its
// presence in the map is what "submitted" means.
type claim struct {
	goalCompleted bool
}

func newSubmissions() *submissions {
	return &submissions{seen: map[string]claim{}}
}

// take reports whether this is the run's first submission, and claims it if so,
// recording what the run said about its own work alongside the claim.
func (s *submissions) take(run string, goalCompleted bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.seen[run]; ok {
		return false
	}
	s.seen[run] = claim{goalCompleted: goalCompleted}
	return true
}

// release gives a run its submission back when the write failed and lets go of a
// run that is over, so the map does not grow for ever.
func (s *submissions) release(run string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.seen, run)
}

// has reports whether this run has already submitted, without claiming anything. It
// is how the supervisor knows whether a turn that has just ended did the one thing the
// run exists for, before deciding to nudge it.
func (s *submissions) has(run string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.seen[run]
	return ok
}

// goalCompleted reports what a run said about its own work when it submitted:
// goalCompleted is the goal_completed it sent, and submitted says whether it sent
// anything at all. A run that never submitted, and a run whose submission predates a
// restart of the server, both answer submitted false, so their history entry says
// nothing about the goal - the body is where a restart leaves the claim.
func (s *submissions) goalCompleted(run string) (goalCompleted, submitted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	c, ok := s.seen[run]
	return c.goalCompleted, ok
}

// recordHistory appends one attempt to a task file's header, in place. One run at
// a time can hold a file, because the .wip suffix keeps anyone else from claiming
// it, so reading, appending and writing back needs no lock. A file that arrived as
// plain markdown gains the frontmatter it was missing: from the first run on, the
// server owns these fields.
func recordHistory(path string, entry task.HistoryEntry) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	header, body, err := task.Parse(data)
	if err != nil {
		return err
	}

	header.History = append(header.History, entry)

	out, err := task.Encode(header, body)
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o644)
}

// appendResults adds one submission to the end of a task file: a rule, a heading
// naming the agent and the run that wrote it, then the results as given. The file
// is opened for appending only, so there is no way for this to rewrite what is
// already there.
//
// The heading carries the run id because it is the only link between a paragraph in
// the body and the history entry, the log file and the container that produced it.
// It is the write side of the submission contract: the MCP handler appends an
// agent's results through it, and the supervisor appends its own entries - a nudge
// that went unheard, a run that timed out - through the same call, so a live file
// never has two writers.
//
// goalNotCompleted is the run's own claim, and the only entry that carries it is one
// the run wrote: a submission that said its work was incomplete is marked in the
// heading, where a person reading the file sees it without reading prose. The
// supervisor's entries pass false, because they are not a run's claim about its work -
// a run that timed out said nothing - and a finished submission passes false, because
// the common case stays quiet.
func appendResults(path, agent, run, results string, goalNotCompleted bool) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	heading := fmt.Sprintf("# %s - %s", agent, run)
	if goalNotCompleted {
		heading += " (goal not completed)"
	}

	// The newline goes first because "---" under a line of text is a setext
	// heading, and the file may or may not end with a newline of its own.
	text := fmt.Sprintf("\n---\n\n%s\n\n%s\n", heading, strings.TrimRight(results, "\n"))
	if _, err := io.WriteString(f, text); err != nil {
		return err
	}
	// This is the work product; don't leave it sitting in a page cache.
	return f.Sync()
}

// freeze takes a task file out of circulation by renaming it to
// <task id>[.<run id>].md.frozen in dir, the editing name: the watcher ignores it,
// so nothing can claim the file, and anyone else looking sees contents being worked
// on rather than a task to pick up. Whatever is changed, is changed here, so a
// half-written file never sits under a name anyone acts on. Unfreeze is the other
// half.
//
// run is the id this file is being prepared to run under, empty when the move has no
// run behind it. It is part of the name only while a run owns the file, and Stem
// drops it again, so a move back out of the pipeline loses it.
//
// The file keeps the extension it arrived with: a .task file freezes and unfreezes
// as a .task, so the name never claims an identity it does not have.
//
// .frozen never combines with .wip: the file is either being edited or being worked,
// and the publish below is what switches one off and the other on.
func freeze(from, dir, run string, exts []string) (string, error) {
	stem := task.Stem(from, exts)
	if run != "" {
		if !task.ValidRunID(run) {
			return "", fmt.Errorf("%q is not a run id", run)
		}
		stem += "." + run
	}

	frozen := filepath.Join(dir, stem+taskFileExt(from, exts)+task.FrozenSuffix)

	if _, err := os.Stat(frozen); err == nil {
		return "", fmt.Errorf("%s is already being edited", frozen)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}

	if err := os.Rename(from, frozen); err != nil {
		if !errors.Is(err, errCrossDevice) {
			return "", err
		}
		// Different filesystems: copy in under the frozen name, then remove the
		// original. Publishing below is still a local rename.
		if err := copyFile(from, frozen); err != nil {
			return "", err
		}
		if err := os.Remove(from); err != nil {
			return "", err
		}
	}
	return frozen, nil
}

// unfreeze publishes a frozen file under name, in the directory it is frozen in.
// That rename is the one moment a task becomes visible as something to act on, and
// within one directory it is atomic: a reader sees the file absent, then whole.
//
// name is a bare name rather than a path on purpose. Publishing into a different
// directory would be a copy, and a half-copied task under a live name is exactly
// what freezing exists to prevent.
func unfreeze(frozen, name string) (string, error) {
	if name == "" || filepath.Base(name) != name {
		return "", fmt.Errorf("%s: %q is not a name to publish under", frozen, name)
	}

	to := filepath.Join(filepath.Dir(frozen), name)
	if _, err := os.Stat(to); err == nil {
		return "", fmt.Errorf("%s already exists", to)
	}
	if err := os.Rename(frozen, to); err != nil {
		return "", err
	}
	return to, nil
}

// taskFileExt is the extension a task file has from the mailbox's list, .md when
// it has none. The none case only happens if a file outlived a config change that
// stopped accepting its extension, and renaming it to the default keeps the name
// well formed rather than stranding a <stem>.wip nobody would ever match.
func taskFileExt(path string, exts []string) string {
	if ext := task.ExtOf(path, exts); ext != "" {
		return ext
	}
	return task.MarkdownSuffix
}

// plainName is what a task file is called with nothing on it: .wip, .frozen and the
// run id are all gone, which is what it means for no agent to own the file.
func plainName(path string, exts []string) string {
	return task.Stem(path, exts) + taskFileExt(path, exts)
}

// moveTask moves a task file into dir under its plain name: frozen on the way in,
// unfrozen on the way out. Two renames and no way to see it half done. Any claim
// suffix and any run id on the source is gone from the name it arrives with.
func moveTask(from, dir string, exts []string) (string, error) {
	frozen, err := freeze(from, dir, "", exts)
	if err != nil {
		return "", err
	}
	return unfreeze(frozen, plainName(frozen, exts))
}

// copyFile copies src to dst for the cross-filesystem case in moveTask.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
