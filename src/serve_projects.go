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
// `coder: 2` get two coder containers between them, not two each. Splitting that number per
// project, and saying which project takes the next free slot, is the ticket after this one; until
// it lands, what the per-project gates do is keep one project's queue from being the reason
// another project's agent cannot start.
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

	// poll is this project's mailbox poll, read off the package's seam at the watch and kept.
	// Kept, not read again each tick: the seam is where a test puts a queue that blocks or
	// panics, and a test replaces it without any way to reach the loops already running, so a
	// loop that went back for another reading would be racing with whichever test was swapping
	// it. A loop running the poll it started with is also what a loop is.
	poll mailboxLoopFunc

	// stop ends this project's loop, and is nil until the loop has been started - there is
	// nothing to stop before then. projectServer.stop is the way to it.
	stop context.CancelFunc
}

// projectServer is one server's side of the machine's list: the projects it holds, the loops
// it has started, and the run ids those loops have claimed.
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
	ctx context.Context

	// submissions is the process's one tracker of runs that have handed back results,
	// shared by every project because a run id is unique across them all.
	submissions *submissions

	// runs records which project each run id was claimed under.
	runs *runMap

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
	var out []string
	seen := map[string]bool{}
	for _, entry := range ps.machine.current().Server.Projects {
		id := projectIdentity(entry)
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, entry)
	}
	return out
}

// load is the startup pass: every project on the list is read, has the two files its agents
// read written into its own agent directory, and is set down ready to watch. Nothing is polled
// yet, and a project that will not load is not here.
//
// The pass goes over the whole list rather than one project at a time so that the server that
// comes up is serving exactly the set it reports: a project that cannot be read is written off
// before any loop starts rather than between two of them.
func (ps *projectServer) load() {
	for _, dir := range ps.listed() {
		p, err := ps.loadProject(dir)
		if err != nil {
			logProjectFault(dir, err)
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
func (ps *projectServer) watchProject(p *servedProject) {
	// Everything the loop needs is decided here, under the list lock, before the goroutine
	// exists: the poll it runs, the context it ends on, its entry in the count of loops that are
	// running. That one project has one loop, and no loop after the stop, is the lock's doing -
	// it answers "already watched, or already stopped" to every caller after the first - and the
	// lock is given back before the goroutine starts rather than held across it.
	ps.mu.Lock()
	if p.watching || ps.stopped {
		ps.mu.Unlock()
		return
	}
	p.watching = true
	p.poll = runMailboxLoop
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
// tracker and run map in hand.
type mailboxLoopFunc = func(ctx context.Context, holder *configHolder, root string,
	submissions *submissions, runs *runMap)

// runMailboxLoop is the poll every project's loop runs, reached through a variable so a test can
// make a queue block, or panic, or say nothing at all. Nothing else assigns it, and a loop reads it
// once, at the watch that starts it - see servedProject.poll for what reading it afresh every tick
// would race with.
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
	for {
		fault := ps.pollProject(ctx, p)
		if fault != nil {
			log.Printf("warning: project %s: its mailbox loop panicked: %v. it is polled again in %s\n%s",
				p.dir, fault, pollInterval(p.holder.current()), debug.Stack())
		}
		// The end of this project's watch is the only other way out of a poll, and it leaves
		// nothing to say: the loop stopped because it was asked to, or because everything did.
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval(p.holder.current())):
		}
	}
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
	p.poll(ctx, p.holder, p.root, ps.submissions, ps.runs)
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
func (ps *projectServer) loadProject(dir string) (*servedProject, error) {
	proj, err := openProject(ps.machineFile, dir, projectConfigRequired)
	if err != nil {
		return nil, err
	}
	cfg := proj.cfg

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

	return &servedProject{
		dir:    dir,
		holder: newProjectConfigHolder(ps.machineFile, dir, cfg),
		root:   cfg.Mailbox.Active,
	}, nil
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

// serving is the projects being watched right now, in the order they were taken on.
func (ps *projectServer) serving() []*servedProject {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return append([]*servedProject(nil), ps.projects...)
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
// startup read it. A project that has left the list keeps its loop: taking a watched project away,
// with whatever it has in flight, is a question of its own and not this one's to guess at - see
// TestAProjectThatLeavesTheListKeepsItsLoop.
func (ps *projectServer) reload() (reloadResult, error) {
	ps.reloadMu.Lock()
	defer ps.reloadMu.Unlock()

	machine, err := ps.machine.reload()
	if err != nil {
		return reloadResult{}, err
	}

	res := reloadResult{Changed: append([]string(nil), machine.Changed...)}

	for _, dir := range ps.listed() {
		if p := ps.find(dir); p != nil {
			changed, err := p.holder.reload()
			if err != nil {
				logProjectFault(dir, err)
				res.Faults = append(res.Faults, projectFault{Project: dir, Err: err})
				continue
			}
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
			continue
		}

		p, err := ps.loadProject(dir)
		if err != nil {
			logProjectFault(dir, err)
			res.Faults = append(res.Faults, projectFault{Project: dir, Err: err})
			continue
		}
		ps.add(p)
		ps.watchProject(p)
		res.Watched = append(res.Watched, dir)
	}

	return res, nil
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
	for _, p := range ps.serving() {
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

func (c *claimedRuns) record(run string) {
	if c == nil {
		return
	}
	c.runs.record(run, c.home)
}

func (c *claimedRuns) finish(run string) {
	if c == nil {
		return
	}
	c.runs.finish(run)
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
