package main

// Serving every project in the machine's list from one process.
//
// A person lists three checkouts with `orc.ai project add` and starts one server. What they
// asked for is three queues watched and one port: the runs a project starts come back to this
// process through the mcp.json written into that project's own agent directory, and each of
// them names itself by its run id and nothing else. So a list needs two things a single
// project never did, and this file holds both:
//
//   - one config holder per project, each reading the machine's file as its defaults and that
//     project's config.yaml over it, each with its own set of agent gates, so one project's runs
//     no longer wait behind the slots another project's runs are holding;
//   - a record of which project each run id was claimed under, which is how a submission that
//     arrives with nothing but a run id finds the ticket it belongs to.
//
// A list changes who waits for whose gates, not what the numbers mean. `agent.max` is the
// machine's cap, counted from the containers. `agents.<name>.max` is still enforced from that
// agent's containers machine-wide as well - `capacity.reserve` refuses a claim at the count, and
// a container carries no label saying which project started it - so two projects each saying
// `coder: 2` get two coder containers between them, not two each.
//
// What the gates leave open is who takes the next free slot, and that is decided here rather
// than left to which loop happens to be awake: the server holds a rotation cursor over the
// projects it watches, so the pick moves to the project behind the one that claimed, a queue
// with nothing claimable in it is passed without spending a turn, and a claim that failed moves
// nothing. One project named with `orc.ai project solo` is claimed from alone until its queue has
// nothing left that a scan of it could start from - empty, or holding only what no tick will ever
// start, which is why the ending comes from the walk over the queue rather than from its names.
// Both are this process's memory - rotation.go is the rule and the reason.
//
// The working directory is not one of these projects. It used to be the project a server ran,
// and it is still what a command without `-C` reads; for a server it is only where a person
// happened to stand, and a process that runs for days cannot take its idea of what is running
// from that - `status` would then disagree with the server that is actually running the work.
// Every config here is read through one of the two paths the machine's file gives: its own, or
// a listed project's. Nothing here reads ./config.yaml.
//
// A project that will not load is set aside with a line in the log naming it and the fault,
// and the rest are served. That replaces what one unparseable file used to do, which was stop
// every other queue on the machine by stopping the process - silently, since a server that is
// not running polls nothing and says nothing. At reload the rule is the same and the consequence
// is different: there the project keeps the config it loaded with, and the runs it started under
// it, and is refused by name. Either way the file is read again at the next reload, so a typo is
// an edit rather than a restart.
//
// Set aside is a state the server keeps rather than a moment that passes: the entry stays on the
// server's list with its fault on it, claiming nothing and polled not at all, so there is an
// answer to "is the machine watching X" that is not "no" said silently. The same entry is what
// the next reload re-reads, and what `project list` and `status` print with `!` in front of the
// path. Two faults are about the machine's set of projects rather than about one project - two
// projects with one directory name, and two projects naming one agent directory or one log
// directory - and they are derived by the same walk over the list here and in the commands, so
// the server's warning and the command's mark are one fault and not two opinions.
//
// A project that comes off the list while a run of it is up is the other end of the same
// question: the runs already going are not anything this server may stop on a person's behalf.
// It stops claiming there, leaves that project's mailbox exactly where it is, says the removal is
// pending, and ends the loop when the last of the project's runs is over - deleting nothing, ever.
//
// And one project's mailbox poll cannot stop another's: each project is polled on its own
// goroutine, and a panic inside one is caught, logged against it, and answered by starting that
// loop again rather than by leaving the process without its listener. What is caught is the poll.
// A panic inside a run that the poll started is a different goroutine and still ends the process,
// every queue and the one listener with it; that one is a question of its own.
//
// What ends the loops is `stop`, which `serve` calls once its listener has gone: it ends every
// project's loop, waits for it, and refuses to start another one afterwards.

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// servedProject is one project a running server watches.
type servedProject struct {
	// dir is the project's directory, absolute: its identity, and the base every path in
	// its config was resolved against.
	dir string

	// watching says this project's mailbox loop has been started. It is set under ps.mu, by
	// the same call that starts the loop, because two calls can want to start it: `watch`
	// goes over the projects loaded at startup, and a reload that finds a project new to the
	// list starts that project's loop itself - and a SIGHUP can land between the two, so the
	// reload's project is in the list by the time `watch` snapshots it.
	//
	// Two loops over one mailbox are the fault `listed` describes for a list that spells one
	// directory twice: two sets of gates for one project, doubling what its maxima allow, and
	// two claimers guessing about each other's renames. Marking it here rather than ordering
	// the two calls is the fix that stays true when a third call wants a loop.
	watching bool

	// holder publishes the project's config - the machine's file, then this project's
	// config.yaml over it - and with it the project's own set of agent gates. A reload
	// publishes here, so a project's runs pick up its new prompt, model or per-agent max
	// at the next claim.
	holder *configHolder

	// root is the active directory this project's loop polls. It is taken once, at load,
	// because the mailbox directories are restart-only: a reload that moves them moves the
	// next server, not a loop that is halfway through a claim.
	root string

	// turn is this project's standing in the server's rotation: the same cursor for every
	// project, and this project's place in it. Taken at the watch beside poll, for the same
	// reason - one loop reads it, and it is the loop's for as long as it runs. A project is
	// put in the rotation here rather than at its load, because a project in the rotation with
	// no loop holds a first pick that nobody is there to take.
	turn *projectTurn

	// poll is this project's mailbox poll, read off the package's seam at the watch and kept.
	// Kept, not read again each tick: the seam is where a test puts a queue that blocks or
	// panics, and a test replaces it without any way to reach the loops already running, so a
	// loop that went back for another reading would be racing with whichever test was swapping
	// it. A loop running the poll it started with is also what a loop is.
	poll mailboxLoopFunc

	// stop ends this project's loop, and is nil until the loop has been started - there is
	// nothing to stop before then. projectServer.stop is the way to it.
	stop context.CancelFunc

	// fault is why this project is on the machine's list and is not being served: its config
	// will not read, another listed project has its name, or another listed project holds its
	// agent or log directory. It is set and cleared under ps.mu, by whoever walked the list.
	//
	// A project with a fault has no holder, no queue and no loop: the entry is the server's
	// knowledge that the machine holds a project it cannot serve, which is what the next reload
	// re-reads and what `project list` marks with `!`. What it is not is a removal - the entry
	// stays on the list because a person put it there, and the fault is theirs to fix.
	fault error

	// removalHadRuns says whether this project had a run up at the moment it came off the
	// machine's list, which is the only thing that tells the line ending its loop *with the last of
	// its runs* from the line ending it because nothing of it was running. The count is no help at
	// the moment the loop ends: it has been zero throughout an idle removal, and back to zero by the
	// time the last run of a busy one ends. Set under ps.mu by pendingRemoval, read by the loop on
	// its way out, and asked of no project that is still on the list.
	removalHadRuns bool
}

// claimsNothing says this project is off the machine's list, so nothing more is claimed under
// it and its loop is kept alive only by the runs that were already up. A project set aside with
// a fault claims nothing either, and for a different reason: see servedProject.fault.
func (p *servedProject) claimsNothing() bool {
	return p.holder == nil || p.holder.claimsStopped()
}

// projectServer is one server's side of the machine's list: the projects it holds, the loops it
// has started, the run ids those loops have claimed, and the rotation - and solo - that decides
// which of them claims next.
//
// It is also what the MCP listener asks its two questions: which project a run belongs to,
// and what a reload does. Both are answered from here because both are answers about the list
// rather than about one config.
type projectServer struct {
	// machineFile is the machine's config as -config named it, kept so every project is
	// read over the same layer the server started on - the one its port came from.
	machineFile string

	// machine is the machine's own config: the port the listener was built on, the
	// agent.max every project's containers count against, and the list itself.
	machine *configHolder

	// ctx is the process's own: every project's loop runs on a context derived from it, so the
	// loops stop with the process. Taking one project's queue away while the server goes on,
	// with the runs it may have in flight, is a question of its own; `stop` ends the loops of
	// every project the server holds, which is the whole of the mechanism there is for now.
	//
	// It ends before `stopped` is set, by however long the listener takes to drain, and a loop
	// made after it ends is one that ends the moment it is made - so `watchProject` asks this
	// context as well as the flag. See projectServer.endWatch for what refuses to notice.
	ctx context.Context

	// submissions is the process's one tracker of runs that have handed back results,
	// shared by every project because a run id is unique across them all.
	submissions *submissions

	// runs records which project each run id was claimed under.
	runs *runMap

	// turns is the rotation over the projects this server watches, and the solo it may be
	// running: the answer to "which queue claims next", held by the one process that has to
	// decide it. Nothing on disk holds either, and a restart starts the round over.
	turns *claimTurn

	// loops counts the mailbox loops that have been started and not returned, which is what
	// lets stop report "no poll is running" rather than "I asked them to stop".
	loops sync.WaitGroup

	// mu guards the projects and, with reloadMu held, the list itself - and the stopped flag,
	// which is what makes that list's count of running loops something `stop` may wait on.
	mu       sync.RWMutex
	projects []*servedProject

	// stopped says this server has been shut down, so nothing may start another mailbox loop.
	// It is what lets `stop` wait on the count of loops honestly: a reload in flight while the
	// process goes away would otherwise `Add` to a WaitGroup its `Wait` is parked on, which is
	// the WaitGroup's own complaint, and would start a loop polling a queue after `serve`
	// returned - a claim halfway through, its `.wip` whose container nobody starts.
	//
	// What it does not stop is a reload taking a project on. That leaves a holder on a list
	// nobody will look at again; what it must not leave is a loop, and a loop is what this
	// refuses.
	stopped bool

	// reloadMu serialises reloads. Two of them at once - a SIGHUP and a POST, or two
	// signals - would publish two generations of the list over each other, and each one's
	// report would describe neither.
	reloadMu sync.Mutex
}

func newProjectServer(machineFile string, machine *configHolder, ctx context.Context, submissions *submissions) *projectServer {
	return &projectServer{
		machineFile: machineFile,
		machine:     machine,
		ctx:         ctx,
		submissions: submissions,
		runs:        newRunMap(),
		turns:       newClaimTurn(),
	}
}

// current is the machine's config, which is the only config the listener itself needs: the
// port it was built on does not move, and the cap it enforces is counted from containers.
func (ps *projectServer) current() *OrcAiConfig { return ps.machine.current() }

// listed is the machine's list as this process works it: every entry in the order the file
// holds it, and every directory once.
//
// Once is not a detail. Two entries that resolve to one directory - /work and a symlink to it,
// or the same path spelled twice by hand - would be watched twice, and two loops over one
// mailbox are two sets of gates for one project, which doubles the runs its
// agents.<name>.max allows and leaves the two of them guessing about each other's claims.
func (ps *projectServer) listed() []string {
	return onceEach(ps.machine.current().Server.Projects)
}

// load is the startup pass: every project on the list is read, has the two files its agents
// read written into its own agent directory, and is set down ready to watch. Nothing is polled
// yet, and a project that cannot be taken on is kept off this list of watched projects and put
// on the server's list with its fault on it instead.
//
// The pass goes over the whole list rather than one project at a time so that the server that
// comes up is serving exactly the set it reports: a project that cannot be read is written off
// before any loop starts rather than between two of them. It is one pass with one memory of
// which project holds which shared directory and which project has which name, because two of
// the faults are about the set - and because the project that names an agent directory first is
// the one that keeps it, which cannot be decided project by project.
func (ps *projectServer) load() {
	claim := newListClaim()
	for _, dir := range ps.listed() {
		p, err := ps.loadProject(dir, claim)
		if err != nil {
			logProjectFault(dir, err)
			ps.markInvalid(dir, err)
			continue
		}
		ps.add(p)
	}
}

// watch starts one mailbox loop for every loaded project, and one only: the loop is the
// project's, and so is the goroutine it dies on.
func (ps *projectServer) watch() {
	for _, p := range ps.serving() {
		ps.watchProject(p)
	}
}

// watchProject starts one project's loop and says where it is polling from - the two facts a
// person wondering why an agent has not started needs.
//
// A project already being watched is left alone, which is what lets `watch` and a reload say
// "watch this" in any order and any number of times - see servedProject.watching - and so is a
// server that has been stopped, which is what lets `stop` wait on its loops and mean it. See
// projectServer.stopped.
//
// A server whose own context has ended is on its way out too, and says so seconds before the
// stopped flag does: `serve` cancels the process context on the signal and reaches `stop` only
// once its listener has drained, so a loop started in between is dead on arrival - and its own
// `endWatch` would offer it again the moment it returned, which is a loop of starts for the whole
// of the drain window. The stopped flag and the context are therefore both asked, here and
// nowhere else, so that whoever ends a loop can offer the watch back without checking.
func (ps *projectServer) watchProject(p *servedProject) {
	// Everything the loop needs is decided here, under the list lock, before the goroutine
	// exists: the poll it runs, the context it ends on, its entry in the count of loops that are
	// running. That one project has one loop, and no loop after the stop, is the lock's doing -
	// it answers "already watched, or already stopped" to every caller after the first - and the
	// lock is given back before the goroutine starts rather than held across it.
	ps.mu.Lock()
	// A project set aside with a fault has no holder and no queue to poll, and a project that
	// has come off the list is not to be started up again by whatever else is starting loops -
	// it ends with its runs, and comes back only by coming back onto the list.
	if p.watching || ps.stopped || ps.ctx.Err() != nil || p.fault != nil || p.claimsNothing() {
		ps.mu.Unlock()
		return
	}
	p.watching = true
	p.poll = runMailboxLoop
	// The loop's place in the rotation, and the rotation's way of asking this queue whether it
	// has anything to claim. The probe reads the project's live config rather than the one this
	// watch logged, so a reload that moves mailbox.poll or the task extensions moves the answer
	// with it - and it answers for a project whose loop is running, which is the only kind of
	// project the rotation is allowed to hold.
	p.turn = &projectTurn{server: ps.turns, dir: p.dir}
	ps.turns.watch(p.dir, func() bool { return queueHasClaimable(p.holder.current(), p.root) })
	ctx, stop := context.WithCancel(ps.ctx)
	p.stop = stop
	ps.loops.Add(1)
	ps.mu.Unlock()

	cfg := p.holder.current()
	log.Printf("project %s: polling %s every %s (max runs at once per agent: %s)",
		p.dir, p.root, pollInterval(cfg), agentSlots(cfg))
	go ps.loop(ctx, p)
}

// stop ends every project's mailbox loop and waits for the loops to be gone.
//
// `serve` calls it on the way out, and the wait is the point of it: a loop caught halfway through a
// claim leaves a ticket renamed to a `.wip` whose container was never started, which the next server
// to look finds by its mtime and nothing else. A test needs the same guarantee for a different
// reason - a loop outlives the test that started it and goes on calling the poll that test
// installed, in directories `t.TempDir` has deleted, telling a closed *testing.T about everything
// it finds - which is why every server these tests build stops itself when the test ends.
//
// What stop does not end is the runs those loops already started: they wait on containers, and
// ending a loop does not touch them. Nor is it a stop for one project, which is a question of its
// own - see projectServer.ctx.
//
// Nothing watches a project while this is waiting: `stopped` is set here, under the same lock
// `watchProject` asks before it starts a loop, so nothing joins the count of loops after the count
// starts being waited on - which is the WaitGroup's own complaint, and the thing this function's
// promise turned on.
func (ps *projectServer) stop() {
	ps.mu.Lock()
	ps.stopped = true
	var stops []context.CancelFunc
	for _, p := range ps.projects {
		if p.stop != nil {
			stops = append(stops, p.stop)
		}
	}
	ps.mu.Unlock()

	for _, stop := range stops {
		stop()
	}
	ps.loops.Wait()
}

// mailboxLoopFunc is one project's poll: one look at one queue, with the server's submissions
// tracker, its run map and this project's place in its rotation in hand.
type mailboxLoopFunc = func(ctx context.Context, holder *configHolder, root string,
	submissions *submissions, runs *runMap, turn *projectTurn)

// runMailboxLoop is the poll every project's loop runs, reached through a variable so a test can
// make a queue block, or panic, or say nothing at all. Nothing else assigns it, and a loop reads it
// once, at the watch that starts it - see servedProject.poll for what reading it afresh every tick
// would race with.
//
// It is serveMailbox itself, and not a closure over it: the seam's shape and the poll's are the
// same now that every mailbox loop is one project's loop with a place in the rotation. What a
// mailbox polled with no server behind it - a task command's, a mailbox test's - does without a
// rotation is answered where it has always been answered, by the nil *projectTurn whose every
// method says "go ahead, you are the only one here". See projectTurn.
var runMailboxLoop mailboxLoopFunc = serveMailbox

// loop is one project's mailbox poll, run so that nothing the poll itself does can reach the
// others: it is its own goroutine, and a panic that would have taken the process down is caught,
// logged against this project, and answered by starting the loop again.
//
// The runs the poll starts are goroutines of their own, over in claimAndStart, and are not
// covered here: a panic inside one still ends the process, and every queue with it. Catching that
// one means deciding what happens to the ticket and the slot it had in hand, which is not this
// loop's to decide.
//
// The restart waits one of the project's own poll intervals rather than going straight back in,
// because a fault that repeats - a directory it cannot read, a config that panics on the same
// field every tick - would otherwise spin the process at full speed, and a full-speed spin is a
// worse version of the queue that stopped. What the restart cannot put back is what the panic
// had in hand: a slot claimed and never released, a ticket frozen mid-rename. That is why the
// line is a warning rather than nothing, and why the other projects are the ones left running.
func (ps *projectServer) loop(ctx context.Context, p *servedProject) {
	defer ps.loops.Done()

	// ended is the way out of a loop that is not coming back. It says nothing when the loop
	// stopped because it was asked to, or because everything did; a project that came off the
	// machine's list is the one case where a loop ending is news, and whoever removed it has to
	// be able to see that the queue stopped on purpose with the last of its runs over, rather
	// than quietly.
	//
	// Two readings have to be made in this order, and neither is the flag alone. `endWatch` first:
	// it clears this loop's claim on the project and hands the watch to a fresh loop when the
	// project came back on the list while this one was on its way out - see projectServer.endWatch.
	// And the line is only the removal's when the claims are still stopped and the server itself is
	// still running: a `serve` that is shutting down cancels every project's loop, including one
	// whose runs are still going, and a log saying that a pending removal had ended would send a
	// person to look for a queue that in fact stopped because the whole server did. The server is
	// running until its own context is over, which is the signal and not the `stop` that follows
	// it, so both are asked: the flag for the stop that has been reached, the context for the one
	// that is on its way.
	ended := func() {
		ps.endWatch(p)
		if p.holder.claimsStopped() && !ps.stoppedNow() && ps.ctx.Err() == nil {
			// The two ways a removed project's loop ends are two different facts, and the line says
			// the one that happened: a project with a run up ended with that run, and a project that
			// had none never had a run to be over. Saying the first about the second sends a person to
			// look for a run that was never claimed.
			why := "with nothing of it running"
			if ps.removalHadRuns(p) {
				why = "and its last run is over"
			}
			log.Printf("project %s: off the machine's list, %s: its mailbox loop has ended. Nothing of it was deleted: its tickets, worktrees, branches and logs are where they were",
				p.dir, why)
		}
	}

	for {
		fault := ps.pollProject(ctx, p)
		if fault != nil {
			log.Printf("warning: project %s: its mailbox loop panicked: %v. it is polled again in %s\n%s",
				p.dir, fault, pollInterval(p.holder.current()), debug.Stack())
		}
		if ctx.Err() != nil {
			ended()
			return
		}
		select {
		case <-ctx.Done():
			ended()
			return
		case <-time.After(pollInterval(p.holder.current())):
		}
	}
}

// removalHadRuns is the project's own answer to whether it had a run up when it came off the
// list, read under the list lock by the loop that is ending - see servedProject.removalHadRuns.
func (ps *projectServer) removalHadRuns(p *servedProject) bool {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return p.removalHadRuns
}

// stoppedNow says whether this server has been stopped. It is what tells a loop that ended from a
// project that was taken off the list, which is news, from a loop that ended because everything
// did, which is not: `stopped` is ps.mu's, and the loop is not the one goroutine that reads it.
func (ps *projectServer) stoppedNow() bool {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.stopped
}

// endWatch says this project's loop has returned, which is what lets a project that comes back
// onto the list be watched again: `watchProject` starts a loop for a project that has none, and
// cannot tell one that ended from one that was never started without this.
//
// The hand-back is made here rather than trusted to whoever resumed the project, because this is
// the one moment that knows the old loop is gone. A removal ends the loop with a cancelled context
// and a pending removal that has no runs to wait for; if the directory is put back on the list in
// the moments between that cancel and this return, the reload's `watchProject` finds `watching`
// still up and does nothing, and this return would then be the thing that left a served, unmarked
// project with nothing polling it. So the flag goes down and the watch is offered again, in the
// same order every other caller offers it; a project still off the list, still set aside, or a
// server on its way out, is refused by `watchProject` itself - and "on its way out" is the context
// ending rather than the stopped flag being set, which is the reading that is true during the
// drain, and the one this call would otherwise spin on.
func (ps *projectServer) endWatch(p *servedProject) {
	ps.mu.Lock()
	p.watching = false
	ps.mu.Unlock()

	ps.watchProject(p)
}

// pollProject runs one project's poll and hands back a panic instead of letting it reach the top
// of its goroutine. A panic there was never this project's business alone: the other projects'
// queues, and the one listener every agent on this machine submits through, are in the same
// process, and a process that has stopped polls nothing and answers nothing.
func (ps *projectServer) pollProject(ctx context.Context, p *servedProject) (fault any) {
	defer func() {
		if r := recover(); r != nil {
			fault = r
		}
	}()
	p.poll(ctx, p.holder, p.root, ps.submissions, ps.runs, p.turn)
	return nil
}

// loadProject reads one project and prepares it to be watched: its config over the machine's,
// the two files its agent containers read written into its own agent directory, and its mounts
// checked while there is still no run to fail on.
//
// Every step of that is loading, which is why a fault anywhere in it means the project is not
// watched rather than watched with half of it missing. An mcp.json that was not written is a
// project whose runs cannot submit; a models.json the router refused is a run that starts
// without the catalog it was meant to choose from; a mount whose source does not exist is a
// container that fails to start after its ticket has been claimed. The line that says which is
// a warning naming the project, and the queue is left alone until the next server.
//
// `claim` is the walk's memory of the projects dealt with before this one, and the two faults
// that are about the machine's set rather than about a project are asked of it before anything
// of this project is written: a project that may not hold the agent directory it names must not
// write its mcp.json into it, and a project that borrows another's name is refused before its
// own files are made under it. The walk decides who holds what, in the order the list is walked
// - which for a reload is seeded with the projects already serving, so that a newcomer is asked
// the question of the set this machine is running and not of the file as it now reads.
func (ps *projectServer) loadProject(dir string, claim *listClaim) (*servedProject, error) {
	if err := claim.note(dir); err != nil {
		return nil, err
	}

	proj, err := openProject(ps.machineFile, dir, projectConfigRequired)
	if err != nil {
		return nil, err
	}
	cfg := proj.cfg

	if err := claim.dirsFault(cfg, dir); err != nil {
		return nil, err
	}
	claim.hold(cfg, dir)

	log.Printf("project %s: read %s", dir, filepath.Join(dir, projectConfigName))

	// The queue is made ready under the project, the way `orc.ai project add` makes it for a
	// project it lists. A server that takes a project on without this watches a directory
	// that may not exist, which is the one fault of a list nobody sees: the poll finds no
	// ticket in a place there is no place, says nothing, and looks exactly like a queue that
	// is empty. The loader cannot do this itself - it makes no directories, and the one
	// default it has to resolve needs a home it is not given - and this is the first moment
	// the project's own config has been read, with a home to resolve against.
	if err := prepareProjectMailbox(cfg); err != nil {
		return nil, err
	}

	if err := writeMCPConfig(cfg); err != nil {
		return nil, err
	}
	if path := mcpConfigPath(cfg); path != "" {
		log.Printf("project %s: wrote the agent MCP config to %s", dir, path)
	}

	if err := writeModelsConfig(cfg); err != nil {
		return nil, err
	}
	if path := modelsConfigPath(cfg); path != "" {
		log.Printf("project %s: wrote the agent model catalog to %s from %s", dir, path, cfg.Docker.ModelBaseURL)
	}

	// The mounts a run would need, checked now: see serveConfig, which asks the same
	// question of the machine's own config for the same reason.
	if err := cfg.checkMountSources(); err != nil {
		return nil, err
	}

	p := &servedProject{
		dir:    dir,
		holder: newProjectConfigHolder(ps.machineFile, dir, cfg),
		root:   cfg.Mailbox.Active,
	}
	// The project's holder asks this server before it publishes a re-read config, so that a
	// reload of one project cannot move its agent or log directory onto another's: those two
	// settings are reloadable, and the only thing that knows the rest of the list is the server.
	p.holder.guard = ps.dirGuard(p)
	return p, nil
}

// dirGuard is the one question a project's holder is not equipped to ask on its own: whether
// the directories the new config names are still its own among the projects this server serves.
//
// A project can move its agent directory with a reload, and the harm of two projects naming one
// directory is done by the write that publishes the second one's files, not by the config that
// names it. Refusing that reload is the whole of the answer: the project keeps the config it
// loaded with, the fault is reported, and nobody's mcp.json is overwritten.
func (ps *projectServer) dirGuard(p *servedProject) func(*OrcAiConfig) error {
	return func(next *OrcAiConfig) error {
		return ps.claimOf(p).dirsFault(next, p.dir)
	}
}

// claimOf is the walk's memory of every directory and every name the projects this server holds
// have taken, for the question a newcomer or a re-read config is asked. The project asking is left
// out of the set it is measured against: a project holds its own directories already, and is not
// in conflict with itself.
//
// The set is what the server holds rather than what it is serving, which includes a project that
// has come off the list with a run of its own still up. Its containers are still mounting the
// directories of the config it loaded with, so a newcomer given one of them in the same reload
// would have its agent files written under a run that is reading them; a removal that stops
// claiming frees no directory with a container in it.
//
// A removal that has settled holds nothing, and is skipped. Once its last run is over there is no
// container of it mounting anything, and the claim would outlive the only reason it was taken:
// a newcomer naming that directory, or even that directory's base name, would be refused with a
// sentence telling the person to take the other one off the list with `orc.ai project remove`,
// which they already have done and which would then refuse to help them. A server that runs for
// days cannot keep refusing a directory for the sake of a container that stopped on the first
// day. What a settled removal keeps is its entry on the server's list, which is what `held` is
// for and what a run of that project finds its ticket by.
//
// A project set aside with a fault holds nothing either, and is skipped for the other reason: it
// was refused before it wrote anything, and it has no holder whose config could say what it named.
func (ps *projectServer) claimOf(except *servedProject) *listClaim {
	claim := newListClaim()
	for _, one := range ps.held() {
		if one == except || one.holder == nil || one.holder.settledRemoval() {
			continue
		}
		claim.note(one.dir)
		claim.hold(one.holder.current(), one.dir)
	}
	return claim
}

// prepareProjectMailbox makes the three directories of a project this server has taken on.
//
// It is `ensureProjectMailbox`'s job read off a config rather than off a directory: that one
// works out where a project's mailbox is by reading the project itself, because the commands
// that call it have a directory and no config, and it falls back to the ./tickets three when
// the config will not say. Here the project's config has just been read and resolved against
// the project, so the directories to make are the ones it names - including the ones it names
// instead of the defaults, which are the reason this is not left to the fallback. Making them
// is the shared half of the two, and it is `makeMailboxDirs`.
func prepareProjectMailbox(cfg *OrcAiConfig) error {
	_, err := makeMailboxDirs([]string{cfg.Mailbox.Blocked, cfg.Mailbox.Active, cfg.Mailbox.Complete})
	return err
}

// newProjectConfigHolder is the holder one watched project keeps. Its load is the same read
// startup did - the machine's file, then this project's config.yaml over it, every relative
// path measured against the project's own directory - so a reload re-reads the project the
// server is watching rather than whatever directory the process happens to be standing in.
func newProjectConfigHolder(machineFile, dir string, cfg *OrcAiConfig) *configHolder {
	return &configHolder{
		load: func() (*OrcAiConfig, error) {
			proj, err := openProject(machineFile, dir, projectConfigRequired)
			if err != nil {
				return nil, err
			}
			return proj.cfg, nil
		},
		cur:  cfg,
		hold: newAgentGateSet(cfg),
		wake: make(chan struct{}),
	}
}

// serving is the projects this server took on and has not been told to stop claiming, in the
// order they were taken on. A project on the list with a fault on it is not one of them, and so
// is a project that has come off the list and is waiting out its runs: both claim nothing, which
// is the question every caller of this asks.
func (ps *projectServer) serving() []*servedProject {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	var out []*servedProject
	for _, p := range ps.projects {
		if p.fault != nil || p.claimsNothing() {
			continue
		}
		out = append(out, p)
	}
	return out
}

// held is every project this server has an entry for: the ones it serves, the ones its list
// holds that it could not take on, and the ones that have come off the list with a run of theirs
// still up. The last two are the reason this is not `serving`: a run that reaches this server
// with a run id has to be able to find its ticket whatever the machine's list says now, and a
// fault has to be readable off the server that refused it.
func (ps *projectServer) held() []*servedProject {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return append([]*servedProject(nil), ps.projects...)
}

// markInvalid keeps a listed project this server could not take on, with the fault that says
// why, on the server's list of projects rather than off it.
//
// Nothing is removed and the machine's file is not touched: a fault is a fact about the set of
// projects a machine holds, and the list is what a person wrote. An entry that already exists is
// given the new fault rather than a second entry, so a project that stays broken across reloads
// is one project with one fault rather than a pile of refusals.
func (ps *projectServer) markInvalid(dir string, err error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	want := projectIdentity(dir)
	for _, p := range ps.projects {
		if projectIdentity(p.dir) == want {
			p.fault = err
			return
		}
	}
	ps.projects = append(ps.projects, &servedProject{dir: dir, fault: err})
}

// takeOn replaces the entry of a project that had a fault and does not have one now, in the
// place in the list it already had: a project that was set aside at startup and fixed by the
// next reload is one project, and the order the machine holds its projects in is the file's.
func (ps *projectServer) takeOn(dir string, p *servedProject) {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	want := projectIdentity(dir)
	for i, one := range ps.projects {
		if projectIdentity(one.dir) == want {
			ps.projects[i] = p
			return
		}
	}
	ps.projects = append(ps.projects, p)
}

// find is the project a path names, if this server holds it. It answers by identity rather
// than by spelling, the way the list is deduplicated and `project remove` matches entries.
func (ps *projectServer) find(dir string) *servedProject {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	want := projectIdentity(dir)
	for _, p := range ps.projects {
		if projectIdentity(p.dir) == want {
			return p
		}
	}
	return nil
}

func (ps *projectServer) add(p *servedProject) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.projects = append(ps.projects, p)
}

// projectDirs is every project this server holds, in the order it took them on: the list a
// `project solo` argument has to be a name from.
func (ps *projectServer) projectDirs() []string {
	serving := ps.serving()
	out := make([]string, 0, len(serving))
	for _, p := range serving {
		out = append(out, p.dir)
	}
	return out
}

// The three solo calls a running server answers, and the reason they are here rather than in
// claimTurn: a solo names one of this server's projects, and only this server knows which those
// are. The rotation holds the state; deciding what a word names is the list's job.
//
// None of it touches a config file. Solo is this process's memory, so `orc.ai project solo` is
// an instruction to a running server rather than an edit to a file - and so a server that is not
// running cannot be told, which the command says rather than pretending to write it down.

// soloOn names one of this server's projects to be claimed from alone, by the name a ticket
// reference spells it or by a path. An unknown name is refused, listing what is on the list.
//
// A project on the list whose loop is not running is refused too, which is the difference between
// the projects this server holds and the queues it is rotating. A solo ends when the named queue
// says it has nothing left to claim, and a queue with no loop never says anything: every other
// project would wait for new claims behind a mailbox nothing polls, with nothing on the machine to
// end it. `claimTurn.nextIs` ends a solo it finds in that state - a project whose loop came down
// after the solo was set is not something the command can know about - and the refusal here is the
// same rule told to the person rather than found in the log.
func (ps *projectServer) soloOn(word string) error {
	dir, err := soloTarget(ps.projectDirs(), word)
	if err != nil {
		return err
	}
	if !ps.turns.watched(dir) {
		return fmt.Errorf("project %s is on the list but is not being polled by this server, so a solo over it could never end: it ends when that project's queue has nothing left to claim, and a queue with no loop is never asked", dir)
	}
	ps.turns.soloOn(dir)
	return nil
}

// soloOff ends solo, and says whether there was one to end.
func (ps *projectServer) soloOff() bool { return ps.turns.soloOff() }

// soloState is the solo: the directory of the project it names, and whether it is on.
func (ps *projectServer) soloState() (string, bool) { return ps.turns.soloState() }

// reload is what SIGHUP and POST /reload do on a server that serves a list: the machine's
// config, then the list it holds, then every project's config over the machine's.
//
// The machine's layer goes first, and a reload of it that is refused stops there. Every
// project is merged onto that layer, so publishing project configs read against a machine layer
// this process has refused would leave the server running on configs it never loaded and cannot
// name.
//
// A project whose file will not read keeps what it had: its holder publishes the config it
// loaded with, its loop is polling the directory it started on, the runs it claimed are still
// counted against its own gates, and a submission for one of them still finds its ticket. The
// report names it as refused, and the other projects are reloaded as though it had said
// nothing - which is the whole point of a list.
//
// A project that was not here when the server came up is read and watched here, the same way
// startup read it - including the two faults that are about the machine's set of projects, which
// are asked of a walk seeded with the projects already serving.
//
// A project that was here and is still listed but was set aside with a fault is read again, and
// the fault is said again when the file is still broken: a person who fixed it gets the project
// taken on, and a person who did not gets the same warning a second time, which is the only way
// a reload says "still broken".
//
// A project whose own file will not reload is a fault in the report and nothing more: it keeps
// serving the config it loaded with, and it is still watched, still claimed from. A refused reload
// is a person's file being wrong, not the server having lost the project, and the two are answered
// differently - see the fault's own comment on servedProject.
//
// A project that has left the list is taken off serving and left running: nothing new is claimed
// there, its mailbox is not touched, and its loop ends with the last of its runs. The runs it has
// up are not nothing's, and a server that stopped the loop of a project a person removed with a
// container running against it would leave that run with nowhere to submit to. See
// projectServer.pendingRemoval. Putting that directory back on the list is the way back: the same
// entry is claimed from again, and the report names it among the projects taken on, because from
// here it is one - the reload before stopped it and this one starts it.
func (ps *projectServer) reload() (reloadResult, error) {
	ps.reloadMu.Lock()
	defer ps.reloadMu.Unlock()

	// The machine's own config first, and a reload of it that is refused stops there: that one
	// fault is fatal, because every project is read over it. Nothing about a project is this
	// fatal, which is what the three passes below are each free to answer with a fault.
	machine, err := ps.machine.reload()
	if err != nil {
		return reloadResult{}, err
	}

	res := reloadResult{Changed: append([]string(nil), machine.Changed...)}
	listed := ps.listed()

	// One: the projects this server serves and the list still holds. Their own reloads happen
	// first, so that the set the second pass is measured against is the set this machine is
	// running now rather than the one it came up with.
	for _, dir := range listed {
		p := ps.find(dir)
		if p == nil || p.fault != nil {
			continue
		}
		// A reload of one project's own file that is refused is a fault and not a reason to leave
		// the project where it was: it keeps serving the config it loaded with, and a project that
		// came back onto the list is claimed from on that config all the same. Answering a fault
		// here by moving on would leave a directory the list holds, unmarked and not polled, which
		// is the state this whole file exists to make impossible.
		changed, err := p.holder.reload()
		if err != nil {
			logProjectFault(dir, err)
			res.Faults = append(res.Faults, projectFault{Project: dir, Err: err})
		} else {
			for _, path := range changed.Changed {
				// A server setting inside a project's diff is the machine's own change showing
				// through, because every project is merged onto that layer and no project may say
				// one: server.projects differs here only because the machine's list differs, and
				// the machine's half of this report has already said so. Naming it once per project
				// would tell a person four projects changed what only the machine can change.
				if settingLevel(path) == serverLevel {
					continue
				}
				res.Changed = append(res.Changed, projectChange(dir, path))
			}
		}
		// A project that had come off the list and is on it again is claimed from: the flag that
		// stopped it is the only thing the removal left set, and its loop may already have ended.
		// Reported as taken on, because that is what it is from here: the reload before this one
		// stopped it claiming, and this one starts it up again.
		if p.holder.claimsStopped() {
			p.holder.resumeClaims()
			log.Printf("project %s: back on the machine's list: it is claimed from again", dir)
			res.Watched = append(res.Watched, dir)
		}
		ps.watchProject(p)
	}

	// Two: the projects the list holds that this server does not serve - never read, or set
	// aside with a fault and now read again. The walk is seeded with what the server holds, so a
	// newcomer that wants a directory a running project holds is faulted rather than given the
	// directory out from under the project using it - including a project that has just come off
	// the list with a run up, whose containers are still mounting it.
	claim := ps.claimOf(nil)
	for _, dir := range listed {
		if p := ps.find(dir); p != nil && p.fault == nil {
			continue
		}
		p, err := ps.loadProject(dir, claim)
		if err != nil {
			logProjectFault(dir, err)
			res.Faults = append(res.Faults, projectFault{Project: dir, Err: err})
			ps.markInvalid(dir, err)
			continue
		}
		ps.takeOn(dir, p)
		ps.watchProject(p)
		res.Watched = append(res.Watched, dir)
	}

	// Three: the projects this server serves that the list no longer holds.
	for _, p := range ps.held() {
		if p.fault != nil || p.holder.claimsStopped() {
			continue
		}
		if listedEntry(listed, p.dir) {
			continue
		}
		ps.pendingRemoval(p)
	}

	return res, nil
}

// listedEntry says whether this list holds a directory, by identity rather than by spelling -
// the same way `project remove` matches an entry and `listed` drops a duplicate.
func listedEntry(listed []string, dir string) bool {
	for _, entry := range listed {
		if sameProject(entry, dir) {
			return true
		}
	}
	return false
}

// pendingRemoval is what a project coming off the machine's list costs, and it is nothing on
// disk: nothing more is claimed there, that project's mailbox is left exactly where it is, and
// its mailbox loop ends when the last of the project's runs is over. Tickets, worktrees, branches
// and logs are not this server's to delete, and `project remove` says as much; ending a run that
// is going is not this reload's to decide either.
//
// The runs counted here are the ones this process claimed. A run a previous server claimed is
// invisible to the count - it is a `.wip` file and a container, with nothing in this process
// pointing at it - so a project with only such a run up has its loop ended at once. Its
// submission still finds its ticket: the entry stays on the server's list, and `searchForRun`
// reads it from there.
//
// The claim on its two shared directories goes by the same count rather than by the entry: held
// while a run of the project is up, because those containers are mounting the files that were
// written there, and given up once the removal has settled - see projectServer.claimOf. A run a
// previous server claimed is invisible to that count for the reason just said, so such a project
// hands its directories over as it comes off the list. The harm is the narrow one: a container
// that old server started reads its agent files as it comes up and not afterwards, so what a
// newcomer can overwrite is a file a run that has already read it is not going to read again.
//
// Putting the directory back on the list is the way back, and it is the reason the notice armed
// below is disarmed by the resume: a run of the removed project that finishes after the project is
// served again ends nothing, because the project it belongs to is here again.
func (ps *projectServer) pendingRemoval(p *servedProject) {
	up := p.holder.stopClaims()

	ps.mu.Lock()
	// Kept for the line the loop says on its way out, which is the only moment that knows the loop
	// ended - and which cannot tell, from a count that reads zero both when nothing was ever up and
	// when the last of two has just gone, which of the two it is reporting.
	p.removalHadRuns = up > 0
	// Out of the rotation, and under the same lock that guards a watch starting: a queue nothing
	// polls must not hold first pick, and its mailbox is left exactly as it stands, so it would look
	// claimable for as long as this server ran. See claimTurn.unwatch.
	ps.turns.unwatch(p.dir)
	ps.mu.Unlock()

	when := fmt.Sprintf("%d run(s) are up, so its mailbox loop ends when the last of them does", up)
	if up == 0 {
		when = "nothing of it is running, so its mailbox loop ends now"
	}
	log.Printf("warning: project %s: pending removal: it is off the machine's list, so nothing more is claimed there and nothing of it is deleted - its tickets, worktrees, branches and logs stay where they are. %s",
		p.dir, when)

	if up == 0 {
		ps.endLoop(p)
		return
	}
	// The notice is armed rather than polled: whichever run turns out to be the last ends the
	// loop, and nothing between now and then is asked of the queue. A loop blocked in a poll
	// cannot be told to leave by the poll, which is why the ending is done from the run.
	p.holder.onQuiet(func() { ps.endLoop(p) })
}

// endLoop ends one project's mailbox loop and nothing else: the runs that loop already started
// are not touched, and neither is anything on disk. Calling it twice is calling it once.
func (ps *projectServer) endLoop(p *servedProject) {
	ps.mu.RLock()
	stop := p.stop
	ps.mu.RUnlock()

	if stop != nil {
		stop()
	}
}

// configForRun is the config of the project a run belongs to, which is the whole of what a
// submission has to go on: SubmitResults carries a run id and nothing else, and one listener
// answers for every project on this machine.
//
// The record written when the ticket was claimed answers first, and it answers for as long as
// the run is up. The search across every project's active directory is the fallback for a run
// that record does not know - one claimed before this process started, whose .wip file outlived
// the server that made it - and it is what makes a submission from a run nobody here started
// still land on a ticket rather than in an error.
func (ps *projectServer) configForRun(run string) (*OrcAiConfig, error) {
	if h := ps.runs.lookup(run); h != nil {
		return h.current(), nil
	}
	return ps.searchForRun(run)
}

// searchForRun asks every watched project whether the run is in progress in it, by the one
// thing that says so: a ticket in its active directory frozen under that run id.
//
// Two projects answering is a refusal rather than a coin toss. A run id is minted from the same
// random source in every process, so two of them colliding means either a file copied by hand
// or a machine with two servers on one mailbox; either way, appending a run's results to the
// wrong ticket is worse than saying nothing.
func (ps *projectServer) searchForRun(run string) (*OrcAiConfig, error) {
	if strings.TrimSpace(run) == "" {
		return nil, errNoRunID
	}

	var (
		one  *OrcAiConfig
		dirs []string
	)
	// Every project this server took on, including one that has since come off the list: a run
	// that reaches this server with nothing but its id has to find its ticket whatever the
	// machine's list says now. The projects it never took on are the ones with no holder - a
	// project set aside with a fault has loaded no config, written no agent files and claimed no
	// run - and a project with nothing to read its queue with has no run of anyone's to place.
	for _, p := range ps.held() {
		if p.holder == nil {
			continue
		}
		cfg := p.holder.current()
		if _, _, err := taskForRun(cfg, run); err != nil {
			// This project has no such run in it. taskForRun's own refusal - a file that
			// will not parse, an active directory it cannot read - is not an answer to
			// "which project is this run in", and the run that cannot be placed ends
			// without its submission rather than on a guess about a ticket.
			continue
		}
		one = cfg
		dirs = append(dirs, p.dir)
	}

	switch len(dirs) {
	case 1:
		return one, nil
	case 0:
		return nil, fmt.Errorf("nothing is running as %q", run)
	default:
		return nil, fmt.Errorf("run %q is in progress in %d of the watched projects (%s), so this submission cannot say which ticket it belongs to",
			run, len(dirs), strings.Join(dirs, ", "))
	}
}

// runMap is the server's record of which project each run id was claimed under.
//
// It exists because the run's own report carries nothing else: SubmitResults is given a run id,
// and one listener takes the calls of every project. The entry is written when a ticket is
// claimed and given back when the run is over, so the map holds the runs that are up rather
// than every run this server has ever started.
type runMap struct {
	mu   sync.Mutex
	home map[string]*configHolder
}

func newRunMap() *runMap { return &runMap{home: map[string]*configHolder{}} }

// record says: this run was claimed under h. h is the project's holder rather than the config
// the tick ran on, because the answer has to outlive the tick - it is asked when the agent
// submits, which is whenever the agent gets there - and a holder is the project's live config,
// which is where its ticket is.
func (m *runMap) record(run string, h *configHolder) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.home[run] = h
}

// finish gives back the entry when the run is over, so the map does not grow for ever on a
// server that runs for weeks.
func (m *runMap) finish(run string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.home, run)
}

// lookup is the project a run was claimed under, or nil for a run this server did not start.
func (m *runMap) lookup(run string) *configHolder {
	if m == nil || strings.TrimSpace(run) == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.home[run]
}

// forProject is one project's way of telling the server what it claimed: the map, plus the
// holder the map hands back for the runs recorded here. A mailbox loop with no server behind it
// - a test's, or a task command's - has no map, and a nil recorder notes nothing.
func (m *runMap) forProject(h *configHolder) *claimedRuns {
	return &claimedRuns{runs: m, home: h}
}

// claimedRuns is one project's recorder.
type claimedRuns struct {
	runs *runMap
	home *configHolder
}

// record says this project has a run up under this run id, both to the server's map - so a
// submission can find its ticket - and to the project's own holder, which is what knows whether
// the project has anything left running when it comes off the machine's list.
func (c *claimedRuns) record(run string) {
	if c == nil {
		return
	}
	c.runs.record(run, c.home)
	if c.home != nil {
		c.home.upRuns()
	}
}

// finish is the run over: the map forgets the id, and the project's holder finds out whether
// that was the last run it had up. This is the only way a project that came off the list is told
// its last run has ended, and the only thing that can end a mailbox loop that is blocked inside
// its own poll.
func (c *claimedRuns) finish(run string) {
	if c == nil {
		return
	}
	c.runs.finish(run)
	if c.home != nil {
		c.home.downRuns()
	}
}

// claimsStopped says whether this recorder's project is off the list its server watches, which
// is the question a walk has to ask itself before it claims the next ticket. Nil is a recorder of
// nobody's project - a task command's poll, or a test's - and nothing has taken one of those off
// a list.
func (c *claimedRuns) claimsStopped() bool {
	if c == nil || c.home == nil {
		return false
	}
	return c.home.claimsStopped()
}

// projectFault is one project a reload could not read: the directory, and what it said.
type projectFault struct {
	Project string
	Err     error
}

// String is the fault as the log spells it - the project named in the words a person would use
// to point at it, and the fault after it - which is what logProjectFault prints through %v, at
// startup and at reload alike. The reload's summary names the projects it refused by directory
// only, so a signal does not say one fault twice, and POST /reload answers with the two halves
// apart.
func (f projectFault) String() string { return projectChange(f.Project, f.Err.Error()) }

// projectChange is a changed setting with the project it belongs to on the front of it, which
// is what makes a report about a list readable: `agents.coder.model` changed is one fact, and
// which of the four projects changed it is the other half of it.
func projectChange(dir, path string) string { return "project " + dir + ": " + path }

// logProjectFault is the line a project that will not load leaves behind: the project named,
// the fault quoted, and nothing else stopped. A list this process cannot fully read is still a
// list the rest of the machine is running, and the one way for that to go unnoticed is for the
// server to come up quietly without it.
//
// It is the fault's own spelling rather than a line of its own, so that the warning a startup
// leaves and the warning a reload leaves are one sentence - and so the report of the reload
// (`describeReload`) can name the project it refused without saying the fault a second time.
func logProjectFault(dir string, err error) {
	log.Printf("warning: %v", projectFault{Project: dir, Err: err})
}

// The two questions the MCP listener asks about a run and a reload, answered by the process
// that serves them. Both are interfaces because the listener is built before the listener knows
// how many projects there are: a holder pointed at one project is a one-project server, and a
// projectServer is a list of them.
type (
	// runIndex answers which project's config a run id belongs to.
	runIndex interface {
		configForRun(run string) (*OrcAiConfig, error)
	}

	// reloader is what SIGHUP and POST /reload call.
	reloader interface {
		reload() (reloadResult, error)
	}

	// serverSide is the whole of what a listener needs from the process it is serving: the
	// machine's live config, the project a run belongs to, and the reload.
	serverSide interface {
		current() *OrcAiConfig
		runIndex
		reloader
	}
)

// configForRun is a holder's answer to which project a run belongs to: its own, whoever asks.
// A holder is one project's config, and a listener pointed at one holder is a one-project
// server - every run it accepts is that project's, and the ticket is found in its active
// directory the way it always was. A process that serves a list answers through projectServer,
// which has more than one to choose between.
func (h *configHolder) configForRun(run string) (*OrcAiConfig, error) {
	if strings.TrimSpace(run) == "" {
		return nil, errNoRunID
	}
	return h.current(), nil
}
