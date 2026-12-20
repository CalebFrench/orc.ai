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
func serveMailbox(ctx context.Context, holder *configHolder, root string, submissions *submissions, runs *runMap) {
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

		// A slot free somewhere is the condition for any work at all. With
		// none, the directory is not even listed, let alone read from.
		if !gates.anyFree(cfg) {
			continue
		}

		// Then the machine's own cap, counted from the containers the daemon says are
		// up. A docker that will not answer skips the tick rather than counting
		// nothing: a scan cannot tell an empty machine from an unreachable one, and
		// starting a run on a count it does not have is the failure that distinction
		// exists to avoid.
		if _, err := caps.beginScan(ctx); err != nil {
			continue
		}
		if caps.machineFull(cfg) {
			continue
		}

		nextTick(ctx, cfg, root, gates, submissions, waits, caps, plans, rec)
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
func eligibleTasks(root string, exts []string, poll time.Duration) []string {
	type found struct {
		path string
		mod  time.Time
		prio int
	}
	var files []found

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
		// not read, either.
		if time.Since(info.ModTime()) <= 2*poll {
			return nil
		}
		files = append(files, found{path: path, mod: info.ModTime()})
		return nil
	})

	// The read and parse: a file that is gone or cannot be read cleanly is out
	// of the ordering and tried again on a later tick, like one still landing.
	var ready []found
	for _, f := range files {
		data, err := os.ReadFile(f.path)
		if err != nil {
			continue
		}
		header, _, err := task.Parse(data)
		if err != nil {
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
	return out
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
// has room on the machine and whose depends-on are all finished.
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
func nextTick(ctx context.Context, cfg *OrcAiConfig, root string, gates *agentGateSet, submissions *submissions, waits *waitLog, caps *capacity, plans *planFailures, rec *claimedRuns) {
	// noRoom is the agents this walk has already been told have no room, on an answer
	// their next ticket would get too. Only the polling goroutine writes it, the way
	// waitLog is its own.
	noRoom := map[string]bool{}
	for _, path := range eligibleTasks(root, cfg.Mailbox.TaskExt, cfg.Mailbox.Poll) {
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
		if rec.claimsStopped() {
			return
		}

		agent, ok := taskAgent(cfg, path)
		if !ok {
			// Nothing watches the blocked directory, so this waits for a person
			// instead of arriving again in a loop. The move is from the name the
			// file was picked up under, and nothing ran, so nothing is stamped.
			if _, err := moveTask(path, cfg.Mailbox.Blocked, cfg.Mailbox.TaskExt); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Printf("mailbox: %v", err)
			}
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
			continue
		}
		if len(unmet) > 0 {
			// Not all of the dependencies are finished: the task waits, bare,
			// holding no slot and blocking nothing, and the line says which
			// dependencies it is waiting on.
			waits.note(path, unmet)
			continue
		}

		if noRoom[agent.Name] {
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
			continue
		}
		if caps.agentFull(cfg, agent.Name) {
			// The same limit, counted across the machine this gate cannot see: another
			// server may hold this agent's last slot. A wait and not a failure, so the
			// task keeps its bare name and its turn, and the capacity gate has said as
			// much in the log with the count behind it.
			continue
		}
		switch claimAndStart(ctx, cfg, root, gates, submissions, path, agent, caps, plans, rec) {
		case claimStarted, claimTickOver:
			return
		case claimAgentWaits:
			noRoom[agent.Name] = true
		case claimLookOn:
			// The reason was this ticket's own and says nothing about the ones behind
			// it, and the ticket is still a bare file with its turn in a later walk.
		}
	}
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
