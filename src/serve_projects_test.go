package main

// One `orc.ai serve` serving every project the machine's list holds.
//
// The tests here are of the server's own bookkeeping rather than of a tick: how many mailbox
// loops a list starts, where each project's agent files end up, which project a run id belongs
// to when a submission arrives naming nothing else, what a reload does when one project's file
// has gone bad, and what a panic inside one project's queue costs the others. The poll itself is
// reached through `runMailboxLoop` so a test can count loops and make one panic; what the poll
// does with a ticket is mailbox_test.go's business.
//
// Two things about that seam shape the tests. A loop reads it once, when its project starts, so a
// stub has to be installed before the watch that starts the loop - and `newServedPair` stops every
// loop its server started when the test ends, because a loop that outlives its test goes on calling
// the stub that test installed, in directories that have been deleted, telling a *testing.T that is
// closed about everything it finds.
//
// The run ids these tests record go through `runMap.forProject`, which is the same call
// `claimAndStart` makes when it takes a ticket: the map is the server's answer to a submission,
// and a test that set its own table would not be testing that answer.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CalebFrench/task"
)

// servedPair is a machine whose list holds two projects, the directory a server would be started
// in, and that server - read, and watching nothing until the test says watch.
type servedPair struct {
	// root is where the two projects and the plain directory live.
	root string
	// plain is the working directory. It holds no config.yaml, and several tests below are
	// about nothing having been read from it or written to it.
	plain string
	// alpha and beta are the two projects on the list, each a directory holding its own
	// config.yaml whose queue is its own ./tickets.
	alpha, beta string
	// machineFile is the machine's config, listing both projects and naming the one port.
	machineFile string
	// port is the machine's, so it is the same port in both projects' agent files.
	port int

	ps          *projectServer
	submissions *submissions

	// cancel ends the context the server and its loops were built on, which is what Ctrl-C
	// does to `serve` - seconds before `stop` is reached, behind the listener's drain. A test
	// that wants the difference between the two asks for this rather than calling `stop`.
	cancel context.CancelFunc
}

// newServedPair leaves a machine with two projects on it and a server over them, with the
// mailbox loop stubbed out: a test counts what the server started rather than waits on what a
// real tick would do with a ticket. The context the loops were started under ends with the test.
//
// extra is appended to the machine's config, for the test that wants a router to read a model
// catalog from or a poll shorter than the default.
func newServedPair(t *testing.T, extra string) *servedPair {
	t.Helper()

	p := &servedPair{root: t.TempDir()}
	p.alpha = filepath.Join(p.root, "alpha")
	p.beta = filepath.Join(p.root, "beta")
	p.plain = filepath.Join(p.root, "plain")
	for _, dir := range []string{p.alpha, p.beta, p.plain} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	// The server's working directory. A machine-level relative path is measured from here,
	// which is the point of the assertions that this directory stays empty: a machine has no
	// directory of its own, and a server that runs for days does not take its idea of what is
	// running from wherever a person happened to stand when they started it.
	t.Chdir(p.plain)

	// No docker daemon behind the capacity calls: a test that stubs the loop counts no
	// containers, and a test that does not wants a tick to reach its queue rather than stop at
	// a count the machine would not answer.
	emptyMachine(t)

	p.port = freePort(t)
	p.machineFile = writeGlobal(t, fmt.Sprintf(
		"server:\n  port: %d\n  projects:\n    - %s\n    - %s\n%s", p.port, p.alpha, p.beta, extra))

	// Each project's own config, with a model that says which project it is: the same setting
	// name moving in two projects is two changes, and a report has to tell them apart.
	writeServedProjectFile(t, p.alpha, "model-in-alpha")
	writeServedProjectFile(t, p.beta, "model-in-beta")

	cfg, err := serveConfig(p.machineFile)
	if err != nil {
		t.Fatalf("serveConfig %s: %v", p.machineFile, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	p.cancel = cancel

	p.submissions = newSubmissions()
	p.ps = newProjectServer(p.machineFile, newServerConfigHolder(p.machineFile, cfg), ctx, p.submissions)
	// Ended with the test, before the directories it polls are deleted. Done here rather than in
	// the tests, because every loop these tests start belongs to this server and none of them
	// should have to remember.
	t.Cleanup(p.ps.stop)
	return p
}

// writeServedProjectFile makes a directory a project with a queue of its own and one agent.
//
// It writes no directories on purpose: a project the server takes on has its queue made ready
// under it, so a test that wants to know whether that happened writes none and then looks.
func writeServedProjectFile(t *testing.T, dir, model string) {
	t.Helper()

	const body = "docker:\n  image: " + defaultProjectImage + "\n" +
		"mailbox:\n" +
		"  blocked: ./tickets/blocked\n" +
		"  active: ./tickets/active\n" +
		"  complete: ./tickets/complete\n" +
		"agents:\n" +
		"  coder:\n" +
		"    provider: proxy\n" +
		"    model: %s\n"
	if err := os.WriteFile(filepath.Join(dir, projectConfigName), []byte(fmt.Sprintf(body, model)), 0o644); err != nil {
		t.Fatalf("write %s: %v", dir, err)
	}
}

// stubMailboxLoop replaces the poll every project's loop runs and puts it back when the test
// ends. The replacement is what a test counts, blocks or panics.
//
// The seam carries each project's place in the server's rotation, and this drops it: what these
// replacements check is which queue was polled, with whose tracker, and whether the loop can be
// stopped - none of which a cursor is part of. A stub that claims nothing moves the rotation
// nowhere, so an unused turn stays unused. A test that wants the rotation itself does not go
// through this seam at all: rotation_test.go drives claimTurn directly.
func stubMailboxLoop(t *testing.T, poll func(ctx context.Context, holder *configHolder, root string, submissions *submissions, runs *runMap)) {
	t.Helper()

	previous := runMailboxLoop
	runMailboxLoop = func(ctx context.Context, holder *configHolder, root string,
		submissions *submissions, runs *runMap, turn *projectTurn) {
		poll(ctx, holder, root, submissions, runs)
	}
	t.Cleanup(func() { runMailboxLoop = previous })
}

// blockingMailboxLoop replaces the poll with a count of the queue it was asked for and a wait for
// the watch to be stopped. A poll that never comes back makes the count a count of loops: a queue
// ticked once has one loop watching it, and a queue ticked twice has two, which is the fault this
// file's tests are about - two sets of gates for one project and two claimers guessing about each
// other's renames. A test that has to see a queue still being polled wants the coming-back kind of
// stub instead, and writes it for itself.
//
// Either kind has to be installed before the project is watched, because a loop keeps the poll it
// started with - see servedProject.poll - and a stub put in afterwards is one no loop will run.
func blockingMailboxLoop(t *testing.T, poll *polling) {
	t.Helper()

	stubMailboxLoop(t, func(ctx context.Context, holder *configHolder, root string, _ *submissions, _ *runMap) {
		poll.saw(root, holder)
		<-ctx.Done()
	})
}

// servedOf is the project this server holds for a directory, failing the test when it holds
// none - which is the whole of "is this project being watched", and the place most of the
// assertions below start.
func servedOf(t *testing.T, ps *projectServer, dir string) *servedProject {
	t.Helper()

	p := ps.find(dir)
	if p == nil {
		var got []string
		for _, one := range ps.serving() {
			got = append(got, one.dir)
		}
		t.Fatalf("the server holds %d projects (%s), and %s is not one of them", len(got), strings.Join(got, ", "), dir)
	}
	// A project the server set aside holds its entry and its fault and no loop, so a test that
	// asked for the served project of one of those is asking about the wrong project. The fault
	// has tests of its own; every other caller of this wants a project being watched.
	if p.fault != nil {
		t.Fatalf("the server holds %s set aside with the fault %v, and is not watching it", dir, p.fault)
	}
	return p
}

// watched says whether this project's mailbox loop is running.
//
// It lives here rather than with the server because only these tests ask: production asks "is a
// loop running for this project" at the one place that starts a loop (`watchProject`, which cannot
// tell a loop that ended from one that was never started without the flag), and every other
// question about a pending removal is asked of the holder, which knows the runs it has up.
func (ps *projectServer) watched(dir string) bool {
	ps.mu.RLock()
	defer ps.mu.RUnlock()

	want := projectIdentity(dir)
	for _, p := range ps.projects {
		if projectIdentity(p.dir) == want {
			return p.watching
		}
	}
	return false
}

// writeTicketFile leaves a ticket at a path, with the header a walk would read. A test that has
// to show a mailbox was left alone puts one somewhere the server would have moved it, since an
// empty directory proves nothing about a server that stopped looking at it.
func writeTicketFile(t *testing.T, path string) string {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	id := filepath.Base(path)
	id = strings.TrimSuffix(strings.TrimSuffix(id, ".md"), task.WIPSuffix)
	data, err := task.Encode(task.Header{ID: id, Agent: "coder", Priority: 5}, []byte("## Plan\n\n- leave me be\n"))
	if err != nil {
		t.Fatalf("encode %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// runningTicket leaves one of a project's tickets in the state a run in flight has it - frozen
// under <task id>.<run id>.md.wip in that project's active directory - and answers the run id
// and the path. That name is all a submission has to go on once the run map cannot place the
// run, and the agent in its header is what the heading of the submitted entry names.
func runningTicket(t *testing.T, cfg *OrcAiConfig, id string) (run, path string) {
	t.Helper()

	run, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}

	path = filepath.Join(cfg.Mailbox.Active, id+"."+run+".md"+task.WIPSuffix)
	data, err := task.Encode(task.Header{ID: id, Agent: "planner", Priority: 5}, []byte("## Plan\n\n- restart auth\n"))
	if err != nil {
		t.Fatalf("encode %s: %v", id, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return run, path
}

// listener is the server's one MCP endpoint, served the way an agent container reaches it. One
// per server, whichever project the call is about: which project it belongs to comes from the
// run id in the header, not from where it was sent.
func listener(t *testing.T, ps *projectServer, submissions *submissions) string {
	t.Helper()

	httpServer := httptest.NewServer(newMCPServer(ps, submissions).Handler)
	t.Cleanup(httpServer.Close)
	return httpServer.URL + "/mcp"
}

// polling is a test's count of what a stubbed loop was asked for: how many ticks per queue, and
// which config each queue's loop was started with. The mutex keeps it honest under -race: the
// loops run on their own goroutines and the assertions run on the test's.
type polling struct {
	mu      sync.Mutex
	ticks   map[string]int
	holders map[string]*configHolder
}

func newPolling() *polling {
	return &polling{ticks: map[string]int{}, holders: map[string]*configHolder{}}
}

func (p *polling) saw(root string, holder *configHolder) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ticks[root]++
	p.holders[root] = holder
}

func (p *polling) count(root string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ticks[root]
}

func (p *polling) dirs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.ticks))
	for dir := range p.ticks {
		out = append(out, dir)
	}
	return out
}

func (p *polling) holderFor(root string) *configHolder {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.holders[root]
}

// One list, two queues, one listener: the three halves of the ticket, which are only true
// together. The loops are per project and the endpoint is not, so a run of either project
// reaches this process, and the submission that reaches it has to find its own ticket.
func TestOneServerWatchesEveryProjectOnTheList(t *testing.T) {
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	poll := newPolling()
	blockingMailboxLoop(t, poll)

	pair.ps.load()

	// Both projects read and taken on, each behind its own holder: a reload of one project's
	// file moves that project's config and not the other's.
	alpha := servedOf(t, pair.ps, pair.alpha)
	beta := servedOf(t, pair.ps, pair.beta)
	if alpha.holder == beta.holder {
		t.Fatalf("both projects publish one config holder, so a reload of either would move the other")
	}

	// The queue each project is polled from is that project's own, and not the machine's
	// ./tickets measured from the directory the server was started in.
	if want := filepath.Join(pair.alpha, "tickets", "active"); alpha.root != want {
		t.Errorf("alpha is polled from %s, want %s", alpha.root, want)
	}
	if want := filepath.Join(pair.beta, "tickets", "active"); beta.root != want {
		t.Errorf("beta is polled from %s, want %s", beta.root, want)
	}

	// The one listener, up before any loop starts: an agent of either project reaches this
	// endpoint, and it is the same endpoint no matter who queued the ticket.
	url := listener(t, pair.ps, pair.submissions)

	// Two tickets, one per project, each with a run in flight and recorded by the project that
	// claimed it - the way a claim records it.
	alphaRun, alphaTicket := runningTicket(t, alpha.holder.current(), "login-crash-aaaaaaaa")
	betaRun, betaTicket := runningTicket(t, beta.holder.current(), "print-css-bbbbbbbb")
	pair.ps.runs.forProject(alpha.holder).record(alphaRun)
	pair.ps.runs.forProject(beta.holder).record(betaRun)

	if out := mcpSubmit(t, url, alphaRun, "alpha: the token had expired", true); !strings.Contains(out, `"success":true`) {
		t.Fatalf("a submission for alpha's run was refused through the one listener: %s", out)
	}
	if out := mcpSubmit(t, url, betaRun, "beta: the stylesheet was cached", true); !strings.Contains(out, `"success":true`) {
		t.Fatalf("a submission for beta's run was refused through the one listener: %s", out)
	}

	// Each run's results on its own project's ticket, and nothing of the other's: which
	// project a run belongs to is the only question a submission asks, and this is the answer.
	if body := readFile(t, alphaTicket); !strings.HasSuffix(body, submitted(alphaRun, "alpha: the token had expired")) {
		t.Errorf("alpha's ticket does not carry alpha's submission:\n%s", body)
	} else if strings.Contains(body, "stylesheet") {
		t.Errorf("beta's submission was written into alpha's ticket:\n%s", body)
	}
	if body := readFile(t, betaTicket); !strings.HasSuffix(body, submitted(betaRun, "beta: the stylesheet was cached")) {
		t.Errorf("beta's ticket does not carry beta's submission:\n%s", body)
	} else if strings.Contains(body, "token had expired") {
		t.Errorf("alpha's submission was written into beta's ticket:\n%s", body)
	}

	// Two loops, one per project, both running at once: each blocks in the stub until the
	// test's context ends, so the second only gets that far if the first is not holding the
	// process for itself.
	pair.ps.watch()
	eventually(t, 3*time.Second, "both projects' queues being polled", func() bool {
		return len(poll.dirs()) == 2
	})
	for _, want := range []string{alpha.root, beta.root} {
		if poll.count(want) == 0 {
			t.Errorf("the queue %s is not among those polled: %v", want, poll.dirs())
		}
	}

	// Each loop was started with its own project's live config - the config its claims, gates
	// and paths are read from - rather than the machine's or the other project's.
	if got := poll.holderFor(alpha.root); got != alpha.holder {
		t.Errorf("alpha's loop was started with a holder that is not alpha's")
	}
	if got := poll.holderFor(beta.root); got != beta.holder {
		t.Errorf("beta's loop was started with a holder that is not beta's")
	}
	if strings.Contains(strings.Join(poll.dirs(), " "), filepath.Join(pair.plain, "tickets")) {
		t.Errorf("the server polls the directory it was started in (%v); that directory is nobody's queue, and a server runs for days", poll.dirs())
	}

	// And a submission that arrives while both loops are up still finds its own project - a
	// second run of alpha, since one run submits once and the tracker would refuse a second
	// answer out of the first.
	laterRun, laterTicket := runningTicket(t, alpha.holder.current(), "login-crash-aaaaaaaa")
	pair.ps.runs.forProject(alpha.holder).record(laterRun)
	if out := mcpSubmit(t, url, laterRun, "alpha, while beta is being polled too", true); !strings.Contains(out, `"success":true`) {
		t.Fatalf("a submission while both loops run was refused: %s", out)
	}
	if body := readFile(t, laterTicket); !strings.HasSuffix(body, submitted(laterRun, "alpha, while beta is being polled too")) {
		t.Errorf("the submission while both loops were up is not on alpha's second ticket:\n%s", body)
	}
	if body := readFile(t, betaTicket); strings.Contains(body, "while beta is being polled") {
		t.Errorf("alpha's submission landed on beta's ticket:\n%s", body)
	}
}

// One mailbox loop per project, whichever call got there first. `watch` starts the loops of the
// projects read at startup and a reload starts the loop of a project the list gained, and a SIGHUP
// that lands while the server is still coming up has the two of them after the same project: the
// reload takes it on, and `watch` then finds it in the list it snapshots.
//
// Two loops over one queue are the fault of a list that spells one directory twice - see listed:
// two sets of gates for one project, doubling what its maxima allow, and two claimers guessing
// about each other's renames. So the answer is a project marked watched by the call that starts
// its loop, rather than an order between the two calls that no startup can promise.
func TestOneMailboxLoopPerProjectHoweverTheReloadAndStartupOverlap(t *testing.T) {
	pair := newServedPair(t, "")
	poll := newPolling()
	blockingMailboxLoop(t, poll)

	pair.ps.load()

	gamma := newListProject(t, pair, "gamma", "model-in-gamma")
	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n    - %s\n",
		pair.port, pair.alpha, pair.beta, gamma))

	// The reload first - the signal landing before the queues start. It takes gamma on and
	// starts gamma's own loop, because a project the list gained is a project to watch.
	if _, err := pair.ps.reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	// Then the startup pass, whose snapshot of the list holds gamma as well by now.
	pair.ps.watch()
	// And the reload again, so a project already watched is asked about twice.
	if _, err := pair.ps.reload(); err != nil {
		t.Fatalf("reload of a watched project: %v", err)
	}

	for _, dir := range []string{pair.alpha, pair.beta, gamma} {
		root := filepath.Join(dir, "tickets", "active")
		eventually(t, 3*time.Second, "the queue of "+dir+" being polled", func() bool {
			return poll.count(root) >= 1
		})
	}
	// Every loop that was going to start has started by now - the stub registers and then waits
	// for the process to end, so a queue counted twice here has two loops on it and nothing else
	// to explain the second.
	time.Sleep(200 * time.Millisecond)
	for _, dir := range []string{pair.alpha, pair.beta, gamma} {
		if got := poll.count(filepath.Join(dir, "tickets", "active")); got != 1 {
			t.Errorf("%s is polled by %d loops, want the one it may have", dir, got)
		}
	}
}

// What `stop` promises, from the outside: the loops are gone when it returns, and nothing starts
// another one afterwards.
//
// The case that matters is a reload in flight while the process goes away. It takes on any project
// the list gained, and taking one on means a mailbox loop - so without the flag it would add to the
// count of loops `stop` is parked waiting on, which is what `sync.WaitGroup` exists to complain
// about, and start a queue being polled by a server that has already returned from `serve`: a claim
// caught halfway, its ticket a `.wip` whose container nobody starts.
func TestNothingIsPolledAfterTheServerHasStopped(t *testing.T) {
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	poll := newPolling()
	// A stub that comes back, so a count that has stopped moving is a loop that has.
	stubMailboxLoop(t, func(ctx context.Context, holder *configHolder, root string, _ *submissions, _ *runMap) {
		poll.saw(root, holder)
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Millisecond):
		}
	})

	pair.ps.load()
	pair.ps.watch()
	eventually(t, 3*time.Second, "both queues being polled", func() bool { return len(poll.dirs()) == 2 })

	// A project the list gained after the watch, so the reload below has a loop it would like
	// to start and cannot.
	gamma := newListProject(t, pair, "gamma", "model-in-gamma")
	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n    - %s\n",
		pair.port, pair.alpha, pair.beta, gamma))

	// The way out of `serve`: the queues are ended and waited for.
	pair.ps.stop()

	// The loops that were running are gone rather than asked to go.
	settled := map[string]int{}
	for _, dir := range poll.dirs() {
		settled[dir] = poll.count(dir)
	}

	// A reload, and a startup pass, after the stop. Both ask for loops; neither may have one.
	if _, err := pair.ps.reload(); err != nil {
		t.Fatalf("reload after stop: %v", err)
	}
	pair.ps.watch()

	time.Sleep(200 * time.Millisecond)
	for dir, ticks := range settled {
		if got := poll.count(dir); got != ticks {
			t.Errorf("%s was polled %d times after stop returned, having been polled %d times before it: the loop did not end, or a new one started",
				dir, got-ticks, ticks)
		}
	}
	if got := poll.count(filepath.Join(gamma, "tickets", "active")); got != 0 {
		t.Errorf("the project a reload took on after the stop is polled %d times, want not at all", got)
	}
}

// A signal is the beginning of the end of `serve` and not the end of it. The process's context is
// cancelled the moment Ctrl-C lands, and `stop` - the call that refuses another loop - is not
// reached until the listener has drained, seconds later. Every project's loop ends on that
// cancelled context, and a loop's own ending offers the watch again, because a project put back on
// the list must not be left unwatched by a watch flag nobody cleared (see projectServer.endWatch).
// So a refusal that asked only "already watched, or already stopped" takes the returning loop at
// its word: starts a loop on a context that is already over, watches it return at once, and is
// offered it again - a flood of dead loops and of `polling` lines, at full CPU, for the whole of
// the drain window, at every Ctrl-C and every service restart. The refusal asks the context the
// same question it asks the stopped flag, and `endWatch`'s promise holds because this is true.
func TestNoMailboxLoopIsStartedBetweenTheSignalAndTheStop(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")

	var (
		mu     sync.Mutex
		starts int
		ends   int
	)
	stubMailboxLoop(t, func(ctx context.Context, _ *configHolder, _ string, _ *submissions, _ *runMap) {
		mu.Lock()
		starts++
		mu.Unlock()
		<-ctx.Done()
		mu.Lock()
		ends++
		mu.Unlock()
	})

	pair.ps.load()
	pair.ps.watch()
	eventually(t, 3*time.Second, "both projects having a loop each", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return starts == 2 && ends == 0
	})

	// The signal, and not the stop: the context is over, and `stopped` is not yet set.
	pair.cancel()
	eventually(t, 3*time.Second, "both loops having returned", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return starts == 2 && ends == 2
	})

	// Whatever asks for a loop in this window - a SIGHUP that landed beside the signal, the watch
	// being gone over again - is refused with the loop's own context.
	pair.ps.watch()
	if _, err := pair.ps.reload(); err != nil {
		t.Fatalf("reload in the drain window: %v", err)
	}
	pair.ps.watch()

	// The settle is the assertion: the wrong answer is a loop that starts again in microseconds.
	time.Sleep(250 * time.Millisecond)
	mu.Lock()
	gotStarts, gotEnds := starts, ends
	mu.Unlock()
	if gotStarts != 2 || gotEnds != 2 {
		t.Errorf("%d mailbox loops have been started and %d have ended, want the two the watch made: a loop "+
			"that ended because the process is ending was offered a replacement, which ended for the same "+
			"reason, and offered one again", gotStarts, gotEnds)
	}
	said := 0
	for _, line := range logs.lines() {
		if strings.Contains(line, ": polling ") {
			said++
		}
	}
	if said != 2 {
		t.Errorf("the log says %d polls have started, want the two the watch started before the signal - a "+
			"server on its way out is logging a queue starting faster than anyone can read", said)
	}
}

// Each project's agents are told where the one listener is by a file under that project, since
// that directory is what a run of that project is mounted on and the machine has no directory of
// its own. Both files name the one port, and neither project's file is the other's.
func TestEachProjectWritesItsOwnAgentFilesForTheOnePort(t *testing.T) {
	pair := newServedPair(t, "")
	pair.ps.load()

	for _, dir := range []string{pair.alpha, pair.beta} {
		mcp := filepath.Join(dir, "orc-agent", "mcp.json")
		body := readFile(t, mcp)
		if !strings.Contains(body, fmt.Sprintf(":%d/mcp", pair.port)) {
			t.Errorf("the agent MCP config of %s does not name the machine's port %d:\n%s", dir, pair.port, body)
		}
	}

	// Two files, not one: the machine has no agent directory, so a pair of writes measured from
	// the working directory would be one project's file landing in nobody's place, and two
	// projects writing to one file is the same fault spelled the other way.
	if sameFile(t, filepath.Join(pair.alpha, "orc-agent", "mcp.json"), filepath.Join(pair.beta, "orc-agent", "mcp.json")) {
		t.Errorf("both projects' agent MCP configs are one file, so the second write overwrote the first")
	}
	if entries, err := os.ReadDir(pair.plain); err != nil {
		t.Fatalf("read %s: %v", pair.plain, err)
	} else if len(entries) != 0 {
		t.Errorf("the server wrote %d entries under %s, the directory it was started in: %v", len(entries), pair.plain, entries)
	}
}

// The same rule as the startup one, at the moment a reload could break it. The machine's config has
// no agent directory of its own, because it has no project to measure a relative
// `docker.agentDir` against; the base it does have is the working directory, which is the one
// directory `cd /srv/orc.ai && orc.ai serve` made a home for a process that runs for days. So a
// reload of the machine's file rewrites nobody's files, and the projects get theirs from their own
// reloads, measured from themselves.
func TestReloadOfTheMachineConfigWritesNoAgentFilesUnderfoot(t *testing.T) {
	pair := newServedPair(t, "")
	pair.ps.load()

	for _, dir := range []string{pair.alpha, pair.beta} {
		readFile(t, filepath.Join(dir, "orc-agent", "mcp.json"))
	}

	// The machine's file moves the agent directory. Relative, which is the point: it is the
	// setting that resolves against whatever base the holder reading it has, and the machine's
	// holder has none.
	rewriteMachine(t, pair, fmt.Sprintf(
		"server:\n  port: %d\n  projects:\n    - %s\n    - %s\ndocker:\n  agentDir: ./elsewhere\n",
		pair.port, pair.alpha, pair.beta))

	res, err := pair.ps.reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}

	// The setting moved, once for the machine and once for each project that inherits it.
	for _, want := range []string{
		"docker.agentDir",
		"project " + pair.alpha + ": docker.agentDir",
		"project " + pair.beta + ": docker.agentDir",
	} {
		if !slices.Contains(res.Changed, want) {
			t.Errorf("the reload does not report %q as changed: %v", want, res.Changed)
		}
	}

	// And the pair each run reads landed under the project that reads it, in the directory the
	// machine named measured from that project.
	for _, dir := range []string{pair.alpha, pair.beta} {
		body := readFile(t, filepath.Join(dir, "elsewhere", "mcp.json"))
		if !strings.Contains(body, fmt.Sprintf(":%d/mcp", pair.port)) {
			t.Errorf("the agent MCP config %s moved to names neither the machine's port %d nor anything else useful:\n%s", dir, pair.port, body)
		}
	}

	// Nothing landed where the server stands. This is the whole of the test for a person who
	// starts a server from a checkout: the reload would otherwise overwrite that checkout's own
	// agent files with the machine's config, and its runs would read a file no project wrote.
	if entries, err := os.ReadDir(pair.plain); err != nil {
		t.Fatalf("read %s: %v", pair.plain, err)
	} else if len(entries) != 0 {
		t.Errorf("reloading the machine's config wrote %d entries under %s, the directory the server was started in: %v",
			len(entries), pair.plain, entries)
	}
}

// The model catalog is written from each project's own agents, over the router the machine names:
// a project whose agent wants a model that router does not serve is that project's fault, named,
// and the other project is watched with its catalog written.
func TestTheModelCatalogOfEachProjectIsWrittenFromItsOwnConfig(t *testing.T) {
	logs := captureLog(t)

	// The router serves one of the two projects' models. Which one it serves is the whole of
	// the test: the machine's router is both projects', and the model each agent wants comes
	// out of that project's own file.
	router := httptest.NewServer(modelRouter{ids: []string{"model-in-alpha"}})
	t.Cleanup(router.Close)

	pair := newServedPair(t, "docker:\n  modelBaseURL: "+router.URL+"\n")
	pair.ps.load()

	alpha := servedOf(t, pair.ps, pair.alpha)
	if dir := alpha.holder.current().Docker.AgentDir; dir != filepath.Join(pair.alpha, "orc-agent") {
		t.Errorf("alpha's agent directory is %s, measured somewhere but not at alpha", dir)
	}
	catalog := readFile(t, filepath.Join(pair.alpha, "orc-agent", "models.json"))
	if !strings.Contains(catalog, "model-in-alpha") {
		t.Errorf("alpha's catalog is not the router's model list:\n%s", catalog)
	}
	if !strings.Contains(catalog, strings.TrimPrefix(router.URL, "http://")) {
		t.Errorf("alpha's catalog does not name the router it was read from:\n%s", catalog)
	}

	// beta wants a model the shared router does not serve, so a run of it would start with a
	// catalog that cannot answer for the model its own config named. The project is set aside,
	// named, and for the model rather than for anything about the machine.
	if got := pair.ps.find(pair.beta); got == nil || got.fault == nil {
		t.Errorf("beta was watched, or was forgotten outright, although its agent's model is one the router does not serve: %+v", got)
	}
	if got := pair.ps.serving(); len(got) != 1 {
		t.Errorf("a server whose router refused one of two projects serves %d: %s", len(got), heldDirs(pair.ps))
	}
	if !logs.has("warning:", "project "+pair.beta, "model-in-beta") {
		t.Errorf("the log does not say which project the router refused, or for which model; it was:\n%s",
			strings.Join(logs.lines(), "\n"))
	}
	if _, err := os.Stat(filepath.Join(pair.beta, "orc-agent", "models.json")); err == nil {
		t.Errorf("a catalog was written for the project whose model the router refused")
	}
}

// modelRouter is a router that serves the model ids a test names, which is what a catalog is
// written from and what every agent's model is checked against.
type modelRouter struct {
	ids []string
}

func (r modelRouter) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path != "/v1/models" {
		http.NotFound(w, req)
		return
	}
	served := make([]string, 0, len(r.ids))
	for _, id := range r.ids {
		served = append(served, fmt.Sprintf(`{"id":%q}`, id))
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(served, ","))
}

// The queue is made ready under a project the server takes on, which is what a listed directory
// nobody has run a command against needs: a queue that does not exist is polled and says nothing,
// which is indistinguishable from a queue that is empty.
func TestWatchingAProjectMakesItsQueue(t *testing.T) {
	pair := newServedPair(t, "")

	// writeServedProjectFile wrote no directories, so this is a project listed and configured
	// and never touched by a command.
	for _, dir := range []string{pair.alpha, pair.beta} {
		for _, name := range []string{"blocked", "active", "complete"} {
			if isDir(filepath.Join(dir, "tickets", name)) {
				t.Fatalf("the fixture made %s/tickets/%s, which this test is about", dir, name)
			}
		}
	}

	pair.ps.load()

	for _, dir := range []string{pair.alpha, pair.beta} {
		for _, name := range []string{"blocked", "active", "complete"} {
			want := filepath.Join(dir, "tickets", name)
			if !isDir(want) {
				t.Errorf("watching %s left no %s, so a ticket filed there has nowhere to be found", dir, want)
			}
		}
	}
	if served := servedOf(t, pair.ps, pair.beta); served.root != filepath.Join(pair.beta, "tickets", "active") {
		t.Errorf("beta is polled from %s, want the queue that was just made", served.root)
	}
}

// A run the map never heard of - one claimed by a server that has since stopped, whose frozen
// ticket outlived it - is placed by asking every watched project whether the run is in progress
// in it. Two projects answering is a refusal rather than a coin toss.
func TestASubmissionFindsItsProjectByTheRunItNames(t *testing.T) {
	pair := newServedPair(t, "")
	pair.ps.load()

	alpha := servedOf(t, pair.ps, pair.alpha)
	beta := servedOf(t, pair.ps, pair.beta)

	// The record a claim left answers first, and it answers with the project that claimed.
	mapped, _ := runningTicket(t, beta.holder.current(), "mapped-run-cccccccc")
	pair.ps.runs.forProject(beta.holder).record(mapped)
	got, err := pair.ps.configForRun(mapped)
	if err != nil {
		t.Fatalf("configForRun for a run this server claimed: %v", err)
	}
	if got.Mailbox.Active != beta.holder.current().Mailbox.Active {
		t.Errorf("the run %s resolved to %s, want beta's queue %s", mapped, got.Mailbox.Active, beta.holder.current().Mailbox.Active)
	}

	// And the map answers where the file search cannot. A run whose frozen ticket has left the
	// active directory - moved aside by hand, or by a reload that re-filed the queue - is still
	// a run up, still this project's, and no longer findable by the glob: the record the claim
	// left is the only thing that places it, so the two answers are asked apart here to say that
	// the first is not the second one with extra steps.
	moved, movedTicket := runningTicket(t, alpha.holder.current(), "moved-run-ffffffff")
	pair.ps.runs.forProject(alpha.holder).record(moved)
	gone := filepath.Join(alpha.holder.current().Mailbox.Complete, filepath.Base(movedTicket))
	if err := os.Rename(movedTicket, gone); err != nil {
		t.Fatalf("move %s out of alpha's active directory: %v", movedTicket, err)
	}
	got, err = pair.ps.configForRun(moved)
	if err != nil {
		t.Errorf("configForRun for a run whose ticket has been moved away: %v", err)
	} else if got.Mailbox.Active != alpha.holder.current().Mailbox.Active {
		t.Errorf("the moved run resolved to %s, want alpha's queue %s", got.Mailbox.Active, alpha.holder.current().Mailbox.Active)
	}
	if _, err := pair.ps.searchForRun(moved); err == nil {
		t.Errorf("the search across the projects placed a run whose ticket is in no active directory, so the case above proved nothing about the map")
	}

	// A run nobody here started, which the map cannot place, is placed by the ticket it froze:
	// one project has it, so that project's config answers, and the submission lands through
	// the endpoint on the ticket the search named.
	orphan, orphanTicket := runningTicket(t, alpha.holder.current(), "orphan-run-dddddddd")
	if pair.ps.runs.lookup(orphan) != nil {
		t.Fatalf("the map knows about a run it was never told")
	}
	got, err = pair.ps.configForRun(orphan)
	if err != nil {
		t.Fatalf("configForRun for a run the map never saw: %v", err)
	}
	if got.Mailbox.Active != alpha.holder.current().Mailbox.Active {
		t.Errorf("the orphan run resolved to %s, want alpha's queue %s", got.Mailbox.Active, alpha.holder.current().Mailbox.Active)
	}

	url := listener(t, pair.ps, pair.submissions)
	if out := mcpSubmit(t, url, orphan, "found by the file it froze", true); !strings.Contains(out, `"success":true`) {
		t.Fatalf("a submission for a run the map never saw was refused: %s", out)
	}
	if body := readFile(t, orphanTicket); !strings.HasSuffix(body, submitted(orphan, "found by the file it froze")) {
		t.Errorf("the orphan run's results are not on its ticket:\n%s", body)
	}

	// One run id in two projects is a refusal that names both. A file copied by hand, or two
	// servers on one mailbox: either way, guessing writes someone's results into somebody
	// else's ticket, which is worse than the refusal.
	shared, alphaCopy := runningTicket(t, alpha.holder.current(), "shared-run-eeeeeeee")
	_, betaCopy := runningTicket(t, beta.holder.current(), "shared-run-eeeeeeee")
	if err := os.Rename(betaCopy, filepath.Join(filepath.Dir(betaCopy), filepath.Base(alphaCopy))); err != nil {
		t.Fatalf("give beta's ticket the run id alpha's carries: %v", err)
	}
	if _, err := pair.ps.configForRun(shared); err == nil {
		t.Errorf("a run in progress in both projects resolved to one of them")
	} else if !strings.Contains(err.Error(), pair.alpha) || !strings.Contains(err.Error(), pair.beta) {
		t.Errorf("the refusal of an unplaceable run %q names neither project: %v", shared, err)
	}

	// A run nobody has is refused too, in the words every other refusal here uses.
	if _, err := pair.ps.configForRun("000000000000"); err == nil || !strings.Contains(err.Error(), "nothing is running as") {
		t.Errorf("a run no project has = %v, want the refusal that says nothing is running as it", err)
	}
}

// The record a claim leaves, on its own: which project a run id belongs to while the run is up,
// nothing afterwards, and no panic for a recorder with no server behind it - a task command's
// poll, or a mailbox test's, notes nothing because there is nobody to ask.
func TestTheRunMapHoldsTheProjectUntilTheRunIsOver(t *testing.T) {
	pair := newServedPair(t, "")
	pair.ps.load()

	alpha := servedOf(t, pair.ps, pair.alpha)
	beta := servedOf(t, pair.ps, pair.beta)

	claimed := pair.ps.runs.forProject(alpha.holder)
	claimed.record("a1b2c3d4e5f6")
	if got := pair.ps.runs.lookup("a1b2c3d4e5f6"); got != alpha.holder {
		t.Errorf("a run claimed under alpha looks up to %v, want alpha's holder", got)
	}

	// Two recorders, one per project, writing the one map: each run belongs to the project that
	// claimed it, whatever the other recorder wrote.
	other := pair.ps.runs.forProject(beta.holder)
	other.record("f6e5d4c3b2a1")
	if got := pair.ps.runs.lookup("f6e5d4c3b2a1"); got != beta.holder {
		t.Errorf("a run claimed under beta looks up to %v, want beta's holder", got)
	}
	if got := pair.ps.runs.lookup("a1b2c3d4e5f6"); got != alpha.holder {
		t.Errorf("beta's claim moved alpha's run: %v", got)
	}

	// The run ends and the entry goes with it: a server that runs for weeks would otherwise
	// remember every run it ever started.
	claimed.finish("a1b2c3d4e5f6")
	if got := pair.ps.runs.lookup("a1b2c3d4e5f6"); got != nil {
		t.Errorf("a finished run still looks up to a project: %v", got)
	}
	if got := pair.ps.runs.lookup("f6e5d4c3b2a1"); got != beta.holder {
		t.Errorf("alpha's run finishing took beta's with it: %v", got)
	}

	// A run id that is not there is no project, and neither is a blank one - which is what a
	// request that arrived without the header carries.
	if got := pair.ps.runs.lookup("0f0f0f0f0f0f"); got != nil {
		t.Errorf("an unknown run looks up to a project: %v", got)
	}
	if got := pair.ps.runs.lookup("   "); got != nil {
		t.Errorf("a blank run looks up to a project: %v", got)
	}

	// A recorder with no map behind it notes nothing and does not fall over, which is what
	// every mailbox test runs: a poll with no server passes no map.
	var none *runMap
	none.forProject(alpha.holder).record("111122223333")
	none.forProject(alpha.holder).finish("111122223333")
	if got := none.lookup("111122223333"); got != nil {
		t.Errorf("a map that is not there returned a project: %v", got)
	}
}

// A project the server cannot read is set aside with a line naming it and the rest of the list
// served. This is what replaced the one unparseable file stopping every queue on the machine by
// stopping the process - silently, since a server that is not running polls nothing and says
// nothing.
func TestAProjectThatWillNotLoadIsSetAsideAndNamed(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "")

	// Three ways a listed directory is not a project this server can take on: the file the tool
	// itself leaves un-written, the file that will not parse, and the directory that is not
	// there because the entry was typed from memory.
	empty := filepath.Join(pair.root, "noconfig")
	broken := filepath.Join(pair.root, "broken")
	gone := filepath.Join(pair.root, "typo")
	for _, dir := range []string{empty, broken} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(broken, projectConfigName), []byte("mailbox: [this, is, not, a, mapping\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", broken, err)
	}

	// The list, rewritten to hold all five: the two projects and the three it cannot read.
	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n    - %s\n    - %s\n    - %s\n",
		pair.port, pair.alpha, empty, broken, gone, pair.beta))
	if _, err := pair.ps.machine.reload(); err != nil {
		t.Fatalf("reload the machine's config: %v", err)
	}

	pair.ps.load()

	// The two readable projects, in the order the file holds them, and nothing else.
	if got := len(pair.ps.serving()); got != 2 {
		var dirs []string
		for _, p := range pair.ps.serving() {
			dirs = append(dirs, p.dir)
		}
		t.Fatalf("the server took on %d projects (%s), want the 2 it could read", got, strings.Join(dirs, ", "))
	}
	servedOf(t, pair.ps, pair.alpha)
	servedOf(t, pair.ps, pair.beta)

	// Each fault is a warning naming the directory it could not read. A project that is not
	// being watched is otherwise invisible: its tickets stay where they were filed and nothing
	// about the server says so.
	for _, dir := range []string{empty, broken, gone} {
		if !logs.has("warning:", "project "+dir) {
			t.Errorf("nothing in the log warns about the project %s being unreadable; the log was:\n%s",
				dir, strings.Join(logs.lines(), "\n"))
		}
	}
	// And a warning rather than a refusal: the server came up, and the projects that read are
	// here.
	if logs.has("warning:", "project "+pair.alpha) || logs.has("warning:", "project "+pair.beta) {
		t.Errorf("a project that read is reported as a fault:\n%s", strings.Join(logs.lines(), "\n"))
	}
}

// Reload on a list: the report says which project changed which setting, a project whose file
// went bad keeps the config it is running on and is refused by name, the other projects are
// reloaded as though it had said nothing, and a project added to the list since the server came
// up is read and watched here.
func TestReloadReloadsEveryProjectAndNamesTheOneThatFailed(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	poll := newPolling()
	// A stub that comes back, so the count of ticks says whether a queue is still being
	// watched: the assertion this test needs at the end is about a loop that kept going after
	// its project's reload was refused. That two loops are up at once is the other test's.
	stubMailboxLoop(t, func(ctx context.Context, holder *configHolder, root string, _ *submissions, _ *runMap) {
		poll.saw(root, holder)
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Millisecond):
		}
	})
	pair.ps.load()
	pair.ps.watch()
	eventually(t, 3*time.Second, "both queues being polled", func() bool { return len(poll.dirs()) == 2 })

	alpha := servedOf(t, pair.ps, pair.alpha)
	beta := servedOf(t, pair.ps, pair.beta)

	// A run of beta in flight, so the test can say what a faulted reload leaves running: the
	// queue beta was watching, and the ticket a submission for that run lands on.
	betaRun, betaTicket := runningTicket(t, beta.holder.current(), "beta-run-gggggggg")
	pair.ps.runs.forProject(beta.holder).record(betaRun)

	// alpha changes its agent's model, beta's file goes bad, and a third project appears on the
	// list - which is `orc.ai project add` or an edit, followed by SIGHUP or POST /reload.
	writeServedProjectFile(t, pair.alpha, "model-in-alpha-now")
	if err := os.WriteFile(filepath.Join(pair.beta, projectConfigName), []byte("agents: {oops\n"), 0o644); err != nil {
		t.Fatalf("break %s: %v", pair.beta, err)
	}
	gamma := filepath.Join(pair.root, "gamma")
	if err := os.MkdirAll(gamma, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", gamma, err)
	}
	writeServedProjectFile(t, gamma, "model-in-gamma")
	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n    - %s\n",
		pair.port, pair.alpha, pair.beta, gamma))

	res, err := pair.ps.reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}

	// The change is reported with its project on the front of it: the same setting moving in two
	// projects is two changes, and which project to go and look at is the useful half.
	report := describeReload(res)
	if !strings.Contains(report, "project "+pair.alpha) || !strings.Contains(report, "agents.coder.model") {
		t.Errorf("the reload report does not name alpha's changed setting:\n%s", report)
	}

	// gamma was not here when the server came up and is now: read, watched, and polling its own
	// queue with its own config.
	if len(res.Watched) != 1 || res.Watched[0] != gamma {
		t.Errorf("the reload reports watching %v, want just %s", res.Watched, gamma)
	}
	eventually(t, 3*time.Second, "the new project's queue being polled", func() bool {
		return poll.count(filepath.Join(gamma, "tickets", "active")) > 0
	})
	if model := servedOf(t, pair.ps, gamma).holder.current().Agents["coder"].Model; model != "model-in-gamma" {
		t.Errorf("the project taken on at reload runs model %q, want model-in-gamma", model)
	}

	// beta's file will not read, so the fault is reported with beta named - in the log, where a
	// server's account of itself is, and in the report a person asked for.
	if len(res.Faults) != 1 || res.Faults[0].Project != pair.beta {
		t.Errorf("the reload reports faults %v, want the one on %s", res.Faults, pair.beta)
	}
	if !logs.has("warning:", "project "+pair.beta) {
		t.Errorf("the log does not warn about beta; it was:\n%s", strings.Join(logs.lines(), "\n"))
	}

	// And beta is still serving: the same holder, the config it loaded with, the queue it was
	// polling, and the run it claimed still placed. A fault in a file is not a hole in the
	// server, and a run in flight under beta still has somewhere to submit to.
	if again := servedOf(t, pair.ps, pair.beta); again.holder != beta.holder {
		t.Errorf("beta's holder was replaced by a reload that could not read it")
	}
	if model := beta.holder.current().Agents["coder"].Model; model != "model-in-beta" {
		t.Errorf("beta is running model %q, want the model its last good config said", model)
	}
	if again := servedOf(t, pair.ps, pair.beta); again.root != beta.root {
		t.Errorf("beta's queue moved to %s on a reload that failed", again.root)
	}
	got, err := pair.ps.configForRun(betaRun)
	if err != nil {
		t.Errorf("a submission cannot place beta's run after beta's reload failed: %v", err)
	}
	if got.Mailbox.Active != beta.root {
		t.Errorf("beta's run resolved to %s, want beta's queue", got.Mailbox.Active)
	}

	url := listener(t, pair.ps, pair.submissions)
	if out := mcpSubmit(t, url, betaRun, "beta still running", true); !strings.Contains(out, `"success":true`) {
		t.Errorf("a submission for beta's run was refused after its reload failed: %s", out)
	}
	if body := readFile(t, betaTicket); !strings.Contains(body, "beta still running") {
		t.Errorf("the submission did not reach beta's ticket:\n%s", body)
	}

	// alpha's change is published, beta's failure having not stopped it: the model a run reads
	// at claim time, so the next run of alpha chooses with the name its file now says.
	if model := alpha.holder.current().Agents["coder"].Model; model != "model-in-alpha-now" {
		t.Errorf("alpha is running model %q, want the model its file now says", model)
	}

	// The loops kept running throughout: a reload that refused one project stopped none of them.
	before := poll.count(beta.root)
	eventually(t, 3*time.Second, "beta's queue still being polled after its fault", func() bool {
		return poll.count(beta.root) > before
	})
}

// A project the server wrote off at startup is tried again at the next reload, and a file that
// has been fixed is taken on then: read, its agent files written, its queue polled, its own
// config published. Otherwise a typo in one project's config would be a server restart, which is
// the thing a reload exists to avoid - and the warning that named the project at startup is the
// only thing that told anyone to go and fix it.
func TestAProjectRefusedAtStartupIsTakenOnWhenItsFileReadsAgain(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	poll := newPolling()
	// A stub that comes back, so a count says a queue is still being watched.
	stubMailboxLoop(t, func(ctx context.Context, holder *configHolder, root string, _ *submissions, _ *runMap) {
		poll.saw(root, holder)
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Millisecond):
		}
	})

	// delta is on the list and its file will not parse, so startup writes it off and keeps going.
	delta := filepath.Join(pair.root, "delta")
	if err := os.MkdirAll(delta, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", delta, err)
	}
	if err := os.WriteFile(filepath.Join(delta, projectConfigName), []byte("mailbox: [this, is, not, a, mapping\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", delta, err)
	}
	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n    - %s\n",
		pair.port, pair.alpha, pair.beta, delta))
	if _, err := pair.ps.machine.reload(); err != nil {
		t.Fatalf("reload the machine's config: %v", err)
	}

	pair.ps.load()

	// Set aside is not the same as forgotten: the entry stays on the server with its fault, so
	// `status` and the next reload know there is a project there to speak of, and so a run of it
	// still finds its ticket. What startup did not do is watch it - see the serving count below.
	if got := pair.ps.find(delta); got == nil || got.fault == nil {
		t.Fatalf("startup took on a project whose config will not parse, or forgot it: %+v", got)
	}
	if got := pair.ps.serving(); len(got) != 2 {
		t.Fatalf("a server watching two projects and setting one aside says %d are served: %s",
			len(got), heldDirs(pair.ps))
	}
	if !logs.has("warning:", "project "+delta) {
		t.Errorf("nothing warns that %s was set aside at startup; the log was:\n%s", delta,
			strings.Join(logs.lines(), "\n"))
	}

	// The edit that fixes it, and the reload that reads the list again. The two projects that
	// were watched all along are still watched, and are not reported as new.
	writeServedProjectFile(t, delta, "model-in-delta")
	res, err := pair.ps.reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(res.Faults) != 0 {
		t.Errorf("the reload still refuses a project whose file now reads: %v", res.Faults)
	}
	if len(res.Watched) != 1 || res.Watched[0] != delta {
		t.Errorf("the reload reports watching %v, want just %s", res.Watched, delta)
	}

	// Taken on the way startup would have taken it on: its own config published, its own queue
	// polled, and the file its runs submit through written under it - which startup never wrote.
	served := servedOf(t, pair.ps, delta)
	if model := served.holder.current().Agents["coder"].Model; model != "model-in-delta" {
		t.Errorf("the project taken on at reload runs model %q, want model-in-delta", model)
	}
	if served.root != filepath.Join(delta, "tickets", "active") {
		t.Errorf("the project taken on at reload is polled from %s, want its own queue", served.root)
	}
	eventually(t, 3*time.Second, "the project that was set aside being polled", func() bool {
		return poll.count(filepath.Join(delta, "tickets", "active")) > 0
	})
	if body := readFile(t, filepath.Join(delta, "orc-agent", "mcp.json")); !strings.Contains(body, fmt.Sprintf(":%d/mcp", pair.port)) {
		t.Errorf("the project taken on at reload has no agent MCP config naming the machine's port:\n%s", body)
	}
}

// heldDirs is what a server holds, for the failure message: every project entry it has, in the
// order it holds them, with the ones it set aside saying so. A test that says "the server does not
// hold this project" has to say what it does hold, and the set aside ones are the answer half the
// time.
func heldDirs(ps *projectServer) string {
	var out []string
	for _, p := range ps.held() {
		if p.fault != nil {
			out = append(out, p.dir+" (set aside: "+p.fault.Error()+")")
			continue
		}
		if p.claimsNothing() {
			out = append(out, p.dir+" (off the list)")
			continue
		}
		out = append(out, p.dir)
	}
	return strings.Join(out, ", ")
}

// What the machine's list losing a project does to the server that was watching it, with nothing
// of that project running: it stops claiming there, ends the loop, and touches nothing on disk.
// `project remove` refuses a project with runs in flight, so a hand-edit to the machine's file is
// the path where the server has to be careful by itself - and careful means the claiming stops and
// the mailbox stays. Tickets, worktrees, branches and logs are not this server's to delete;
// `task remove` is the command that takes a task's pieces away. The run that is already up is the
// other half of this, and has a test of its own.
func TestAProjectThatLeavesTheListEndsItsLoopAndKeepsItsMailbox(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "")
	poll := newPolling()
	blockingMailboxLoop(t, poll)

	pair.ps.load()
	pair.ps.watch()
	betaQueue := filepath.Join(pair.beta, "tickets", "active")
	for _, dir := range []string{pair.alpha, pair.beta} {
		root := filepath.Join(dir, "tickets", "active")
		eventually(t, 3*time.Second, "the queue of "+dir+" being polled", func() bool {
			return poll.count(root) >= 1
		})
	}

	// Beta's mailbox before the removal, with a ticket standing in each of its queues: the
	// removal of a project from a list is not the removal of what is in it, and a test whose
	// mailbox was empty could not tell "left alone" from "cleared out".
	for _, sub := range []string{"blocked", "complete"} {
		path := filepath.Join(pair.beta, "tickets", sub, "left-behind-bbbbbbbb.md")
		writeTicketFile(t, path)
	}
	betaBefore := treeSnapshot(t, pair.beta)

	// Beta is off the list. Alpha is, and keeps its loop.
	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n", pair.port, pair.alpha))
	res, err := pair.ps.reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(res.Faults) != 0 {
		t.Errorf("a project that left the list was reported as refused: %v", res.Faults)
	}
	// `watched` is the projects this reload took on, and it took on none: beta is not new, and
	// alpha was watched before the signal. A project that left is in neither half of the report.
	if len(res.Watched) != 0 {
		t.Errorf("the reload took on %v, having been asked to take on nothing", res.Watched)
	}

	// Held, and not served. The entry is what a run of that project finds its ticket by, and what
	// `status` and the next reload speak of; what is gone is the queue, which is the whole of what
	// "no longer watched" has to mean.
	held := servedOf(t, pair.ps, pair.beta)
	if held.root != betaQueue {
		t.Errorf("beta is polled from %s, which is not where it was polled from before", held.root)
	}
	if got := poll.holderFor(betaQueue); got != held.holder {
		t.Errorf("beta's queue was polled with %v, not with the config its loop was started on", got)
	}
	eventually(t, 3*time.Second, "beta's mailbox loop ending, it having no run up", func() bool {
		return !pair.ps.watched(pair.beta)
	})
	for _, p := range pair.ps.serving() {
		if sameProject(p.dir, pair.beta) {
			t.Errorf("a project off the machine's list is still served: %s", heldDirs(pair.ps))
		}
	}
	if !pair.ps.watched(pair.alpha) {
		t.Errorf("the project still on the list stopped being polled when the other one came off it")
	}

	// Nothing of the project that went was deleted, moved or renamed: the removal is a fact about
	// the machine's list and stops at the list.
	if after := treeSnapshot(t, pair.beta); after != betaBefore {
		t.Errorf("taking a project off the machine's list changed its mailbox:\nbefore:\n%s\nafter:\n%s",
			betaBefore, after)
	}
	// And the removal was said, once, in a line that says both what stops and what does not.
	if !logs.has("warning:", "pending removal", "project "+pair.beta) {
		t.Errorf("nothing logged that %s came off the machine's list; the log was:\n%s",
			pair.beta, strings.Join(logs.lines(), "\n"))
	}
	// The line that ends the loop says what ended it. This project never had a run, so the line must
	// not send a person looking for one: "its last run is over" is the wording for a project that
	// came off the list with a container running against it, and this one came off with nothing.
	if !logs.has("with nothing of it running", "its mailbox loop has ended", "project "+pair.beta) {
		t.Errorf("the loop of %s ended without saying that it ended with nothing running; the log was:\n%s",
			pair.beta, strings.Join(logs.lines(), "\n"))
	}
	if logs.has("its last run is over") {
		t.Errorf("the loop of a project that never had a run said it ended with its last run; the log was:\n%s",
			strings.Join(logs.lines(), "\n"))
	}

	// And a run of the project that is off the list still resolves to its own ticket, through the
	// one listener - which is what a run already up needs, since it started under the project
	// this server has stopped pretending is not here.
	runid, ticket := runningTicket(t, held.holder.current(), "left-run-bbbbbbbb")
	if got, err := pair.ps.configForRun(runid); err != nil {
		t.Fatalf("configForRun for a run of the project that left the list: %v", err)
	} else if got.Mailbox.Active != betaQueue {
		t.Errorf("the run resolved to %s, want beta's queue %s", got.Mailbox.Active, betaQueue)
	}
	url := listener(t, pair.ps, pair.submissions)
	if out := mcpSubmit(t, url, runid, "still mine", true); !strings.Contains(out, `"success":true`) {
		t.Fatalf("a submission from the project that left the list was refused: %s", out)
	}
	if body := readFile(t, ticket); !strings.HasSuffix(body, submitted(runid, "still mine")) {
		t.Errorf("the run's results are not on its own project's ticket:\n%s", body)
	}
}

// What POST /reload answers with, on a server that serves a list: not only the settings that
// moved but the projects this reload took on and the projects it could not read. `changed` cannot
// say either of those, and a 200 that quietly left a project out is the worst kind of yes to
// whoever typed it, because they are the one deciding whether a restart follows.
func TestReloadAnswersWithTheProjectsItWatchedAndRefused(t *testing.T) {
	pair := newServedPair(t, "")
	blockingMailboxLoop(t, newPolling())
	pair.ps.load()

	// One project edits a setting, one goes bad, one joins the list - the three things a reload
	// can find, in one reload.
	writeServedProjectFile(t, pair.alpha, "model-in-alpha-now")
	if err := os.WriteFile(filepath.Join(pair.beta, projectConfigName), []byte("agents: {oops\n"), 0o644); err != nil {
		t.Fatalf("break %s: %v", pair.beta, err)
	}
	gamma := newListProject(t, pair, "gamma", "model-in-gamma")
	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n    - %s\n",
		pair.port, pair.alpha, pair.beta, gamma))

	code, body := postReload(t, pair.ps, "127.0.0.1:5555")
	if code != http.StatusOK {
		t.Fatalf("POST /reload over a list that read three projects of three, one of them badly, = %d (%+v), want 200",
			code, body)
	}

	// The setting that moved, spelled with its project on the front of it - the same spelling the
	// log line and the machine's own settings are given.
	if !slices.Contains(body.Changed, "project "+pair.alpha+": agents.coder.model") {
		t.Errorf("the answer's changed list does not name alpha's setting: %v", body.Changed)
	}
	if len(body.Watched) != 1 || body.Watched[0] != gamma {
		t.Errorf("the answer reports watching %v, want just %s", body.Watched, gamma)
	}
	if len(body.Refused) != 1 || body.Refused[0].Project != pair.beta {
		t.Errorf("the answer reports refused %v, want the one on %s", body.Refused, pair.beta)
	} else if body.Refused[0].Error == "" {
		t.Errorf("the answer refuses %s without saying what its config said: %+v", pair.beta, body.Refused[0])
	}

	// And the answer matches what the server is now doing: gamma watched with the config its own
	// file names, beta still here with the one it loaded with.
	if model := servedOf(t, pair.ps, gamma).holder.current().Agents["coder"].Model; model != "model-in-gamma" {
		t.Errorf("the project the answer says it watches runs model %q, want model-in-gamma", model)
	}
	if model := servedOf(t, pair.ps, pair.beta).holder.current().Agents["coder"].Model; model != "model-in-beta" {
		t.Errorf("the project the answer refuses is running model %q, want the one it loaded with", model)
	}
}

// A panic inside one project's poll is caught, logged against that project with the stack that
// says where it came from, and answered by polling that project again - while the other projects
// keep running, with the listener they all submit through.
//
// A panic at the top of a goroutine used to end the process, which was never this project's
// business alone: the other queues, and the one endpoint every agent on this machine submits to,
// are in the same process. What the restart cannot put back is what the panic had in hand, which
// is why the line is a warning rather than nothing.
func TestAPanicInOneProjectsLoopLeavesTheOthersRunning(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")

	alphaActive := filepath.Join(pair.alpha, "tickets", "active")
	betaActive := filepath.Join(pair.beta, "tickets", "active")

	poll := newPolling()
	stubMailboxLoop(t, func(ctx context.Context, holder *configHolder, root string, _ *submissions, runs *runMap) {
		poll.saw(root, holder)
		if root == alphaActive {
			// One project's own fault, on its own goroutine, with the submissions and
			// the run map of the whole server reachable from where it happens.
			panic("the queue of this project broke something")
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Millisecond):
		}
	})

	pair.ps.load()
	// A run in flight in the healthy project, to submit through once the other has panicked.
	beta := servedOf(t, pair.ps, pair.beta)
	betaRun, betaTicket := runningTicket(t, beta.holder.current(), "beta-run-hhhhhhhh")
	pair.ps.runs.forProject(beta.holder).record(betaRun)
	url := listener(t, pair.ps, pair.submissions)

	pair.ps.watch()

	// The panic is reported against the project it happened in, in the words a person can act
	// on: which project, what it was, and that the queue is polled again.
	eventually(t, 3*time.Second, "the panic being logged against its project", func() bool {
		return logs.has("warning:", "project "+pair.alpha, "mailbox loop panicked", "the queue of this project broke something")
	})

	// That project is polled again rather than left dead: a fault that repeats is a queue that
	// stopped, and the warning says so, but the server does not give up on it.
	eventually(t, 3*time.Second, "the panicking project being polled again", func() bool {
		return poll.count(alphaActive) >= 3
	})

	// The other project kept polling throughout, and the process is still serving: the run it
	// claimed still finds its ticket through the one endpoint.
	before := poll.count(betaActive)
	eventually(t, 3*time.Second, "the other project still being polled", func() bool {
		return poll.count(betaActive) > before+1
	})
	if out := mcpSubmit(t, url, betaRun, "unaffected by the other project's panic", true); !strings.Contains(out, `"success":true`) {
		t.Errorf("a submission was refused after another project's loop panicked: %s", out)
	}
	if body := readFile(t, betaTicket); !strings.Contains(body, "unaffected by the other project") {
		t.Errorf("the submission did not reach the ticket:\n%s", body)
	}

	// Nothing about the healthy project is reported as a fault.
	if logs.has("warning:", "project "+pair.beta) {
		t.Errorf("the project that did not panic is reported as a fault:\n%s", strings.Join(logs.lines(), "\n"))
	}
}

// newListProject makes a directory holding a project's config, for a test about a project the list
// gained while the server was running; rewriteMachine puts it on the list. It writes no
// directories, the way writeServedProjectFile does, so the queue is there only if the server made
// it.
func newListProject(t *testing.T, pair *servedPair, name, model string) string {
	t.Helper()

	dir := filepath.Join(pair.root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	writeServedProjectFile(t, dir, model)
	return dir
}

// rewriteMachine replaces the machine's config, which is how a project gets onto and off a
// running server's list between reloads: `orc.ai project add`, or an edit to the file.
func rewriteMachine(t *testing.T, pair *servedPair, body string) {
	t.Helper()

	if err := os.WriteFile(pair.machineFile, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", pair.machineFile, err)
	}
}

// readFile is a test's read of a file whose contents it is checking, failing the test rather
// than answering with a partial answer.
func readFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// sameFile asks whether two paths are one file, which is what two projects' agent files being one
// file would look like: the second project's write landing on the first's.
func sameFile(t *testing.T, one, two string) bool {
	t.Helper()

	first, err := os.Stat(one)
	if err != nil {
		t.Fatalf("stat %s: %v", one, err)
	}
	second, err := os.Stat(two)
	if err != nil {
		t.Fatalf("stat %s: %v", two, err)
	}
	return os.SameFile(first, second)
}
