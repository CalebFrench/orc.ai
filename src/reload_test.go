package main

// Reloading a running server's config: SIGHUP and POST /reload doing the same thing,
// the work already in flight left on the config it claimed its ticket with, and the
// settings a running process cannot move refused with the setting named.
//
// The fixture is queuedCfg's, with the one thing queuedCfg cannot be: the config
// written down as a file, since that is what a reload reads. The runs are the fake's -
// a container that takes the prompt it is given and then says nothing, held up until
// the test lets it go - so a test can be certain a run is in flight at the moment it
// reloads rather than hoping a timer was kind.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
)

// reloadFixture is a server's worth of machinery pointed at a config file: a project
// directory with the file in it, a repository to cut worktrees from, the three mailbox
// directories, and a holder publishing the config the server started on.
//
// The fields are the settings a test writes a different value of to make a reload move
// one - which is how the refusals are made to happen rather than imagined.
type reloadFixture struct {
	cfg    *OrcAiConfig // what the server started on, and what keeps serving a refused reload
	holder *configHolder

	path      string // the config file, the one a reload re-reads
	repo      string
	worktrees string
	logs      string
	blocked   string
	active    string
	complete  string
	port      int
	poll      string // the scan interval as the file spells it

	// operatorPort and operatorTokenFile are the machine's operator endpoint, which
	// a test turns on to watch a reload refuse it: the port is a bound socket like
	// the run-facing one, and no reload opens a listener. The token file is a path
	// of its own, outside every directory a run reaches; it is named, not written -
	// load checks a path's shape, and the refusal the test wants lands before any
	// listener would have opened the file anyway.
	operatorPort      int
	operatorTokenFile string

	// machinePath is the machine's own layer, the file that holds the server's
	// settings - the port and the scan interval above all - since a project's file is
	// refused for naming them. A test moves one of those two by moving the field and
	// writing again, exactly as it moves a project setting.
	machinePath string
}

// reloadFixtureFor leaves that on disk with the agents block the test asks for, and
// loads it the way the server does, so what the fixture holds is a config the file
// really says.
func reloadFixtureFor(t *testing.T, agents string) *reloadFixture {
	t.Helper()
	return reloadFixturePollFor(t, agents, "10ms")
}

// reloadFixturePollFor is that with the scan interval the server started waiting out,
// which is the one setting a test of the poll's being live has to choose.
func reloadFixturePollFor(t *testing.T, agents, poll string) *reloadFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	// The daemon's capacity stub, not a config layer: a fixture that runs the poll with no
	// docker daemon behind it has to answer the capacity calls, or every tick is skipped
	// and nothing is claimed. The machine's own config layer is written below.
	emptyMachine(t)

	_, active, blocked, complete := newMailbox(t)
	f := &reloadFixture{
		path:      filepath.Join(t.TempDir(), "config.yaml"),
		repo:      t.TempDir(),
		worktrees: filepath.Join(t.TempDir(), "worktrees"),
		logs:      filepath.Join(t.TempDir(), "logs"),
		blocked:   blocked,
		active:    active,
		complete:  complete,
		port:      8765,
		poll:      poll,

		// Somewhere of its own for the key, wherever a test turns the endpoint on; a
		// fixture that never sets operatorPort writes neither line.
		operatorTokenFile: filepath.Join(t.TempDir(), "operator.token"),
	}
	gitRepo(t, f.repo)

	// The machine's layer holds the server's settings and nothing else, so what these
	// tests write to the project's file is only ever a project's own.
	f.machinePath = writeGlobal(t, f.machineConfigYaml())
	f.write(t, agents)
	cfg, err := loadConfig(f.path)
	if err != nil {
		t.Fatalf("loadConfig %s: %v", f.path, err)
	}
	f.cfg = cfg
	f.holder = newConfigHolder(f.path, cfg)
	return f
}

// configYaml is the project's file: the paths the fixture made and the agents block
// the test asked for. The server's settings are not in it - the port and the scan
// interval are the process's, and machineConfigYaml is where the fixture keeps them.
func (f *reloadFixture) configYaml(agents string) string {
	return fmt.Sprintf(`docker:
  image: orc.ai
  workDir: %s

git:
  worktreeDir: %s

agent:
  logDir: %s

mailbox:
  blocked: %s
  active: %s
  complete: %s

%s`, f.repo, f.worktrees, f.logs, f.blocked, f.active, f.complete, agents)
}

// machineConfigYaml is the machine's layer: the port this server listens on and the
// cadence it scans on, which are the settings a process can only have one of.
func (f *reloadFixture) machineConfigYaml() string {
	endpoint := ""
	if f.operatorPort != 0 {
		endpoint = fmt.Sprintf("  operatorPort: %d\n  operatorTokenFile: %s\n", f.operatorPort, f.operatorTokenFile)
	}
	return fmt.Sprintf(`server:
  port: %d
%s
mailbox:
  poll: %s
`, f.port, endpoint, f.poll)
}

// write leaves the config file saying this. It is the edit a person makes in an editor;
// what happens next is the reload's job. The machine's layer is written from the same
// fields, so it says the same thing every time and adds nothing to the diff.
func (f *reloadFixture) write(t *testing.T, agents string) {
	t.Helper()
	if err := os.WriteFile(f.machinePath, []byte(f.machineConfigYaml()), 0o644); err != nil {
		t.Fatalf("write %s: %v", f.machinePath, err)
	}
	f.writeRaw(t, f.configYaml(agents))
}

// writeRaw is the edit for a test that wants a file of its own, broken or otherwise.
func (f *reloadFixture) writeRaw(t *testing.T, text string) {
	t.Helper()
	if err := os.WriteFile(f.path, []byte(text), 0o644); err != nil {
		t.Fatalf("write %s: %v", f.path, err)
	}
}

// agentsBlock is the two agents most of these tests start from: a coder, whose prompt
// and max are what the tests move, and a review that hands its work back to a person.
// Both are one at a time, which is what makes a max the thing a test has to change for
// anything to start.
func agentsBlock(coderPrompt string, coderMax int) string {
	return fmt.Sprintf(`agents:
  coder:
    provider: p
    model: m
    max: %d
    prompt: %s
    next:
      blocked: ""
  review:
    provider: p
    model: m
    max: 1
    next:
      blocked: ""
`, coderMax, coderPrompt)
}

// heldRun is one run the fake is holding up: the prompt command it was started with,
// and what the test closes to let it end.
type heldRun struct {
	command string
	release chan struct{}
	once    sync.Once
}

// prompt is the text the run was given, which is the agent's prompt as the config it
// was claimed with rendered it.
func (r *heldRun) prompt(t *testing.T) string {
	t.Helper()
	var cmd struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(r.command), &cmd); err != nil {
		t.Fatalf("the prompt command is not one JSON object: %v (%s)", err, r.command)
	}
	if cmd.Type != "prompt" {
		t.Fatalf("the first command the run sent is %q, want prompt", cmd.Type)
	}
	return cmd.Message
}

// finish lets the run end. Twice is the same as once: a test that releases a run it
// also released in its cleanup does not close the channel twice.
func (r *heldRun) finish() { r.once.Do(func() { close(r.release) }) }

// heldRunBook is the ledger of the fake's runs: how many are up, the next to arrive,
// and whether the test is winding down.
type heldRunBook struct {
	mu       sync.Mutex
	runs     []*heldRun
	stopping bool
	started  chan *heldRun
}

// heldRuns replaces the container with a run that says nothing: it takes the one prompt
// command the supervisor writes, keeps it, and sits there - a run demonstrably in
// flight, holding its gate, on the config it was claimed with - until the test lets it
// go. Let go, it ends the way a container that hung up ends, so the ticket goes back to
// blocked and its gate comes free. Like the real one it ends when the context is
// cancelled too, which is what lets a test stop the mailbox around a run it never
// released.
func heldRuns(t *testing.T) *heldRunBook {
	t.Helper()
	book := &heldRunBook{started: make(chan *heldRun, 16)}
	real := runContainer
	runContainer = func(ctx context.Context, spec docker.ContainerSpec, _, _ io.Writer) (int64, error) {
		command, err := bufio.NewReader(spec.Stdin).ReadString('\n')
		if err != nil {
			return -1, fmt.Errorf("fake run: the prompt command never came: %w", err)
		}
		if book.isStopping() {
			return -1, errors.New("fake run: the test is over")
		}
		run := &heldRun{command: command, release: make(chan struct{})}
		book.add(run)
		select {
		case <-run.release:
			return -1, errors.New("fake run: the container hung up")
		case <-ctx.Done():
			return -1, fmt.Errorf("fake run: %w", ctx.Err())
		}
	}
	t.Cleanup(func() { runContainer = real })
	return book
}

func (b *heldRunBook) isStopping() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stopping
}

// stop lets every held run end and stops the fake waiting on any that start from now
// on. A test calls it before the poll is cancelled, so nothing is inside a run - or
// writing into a worktree - when the fixture's directories are removed under it.
func (b *heldRunBook) stop() {
	b.mu.Lock()
	b.stopping = true
	runs := append([]*heldRun(nil), b.runs...)
	b.mu.Unlock()
	for _, run := range runs {
		run.finish()
	}
}

func (b *heldRunBook) add(run *heldRun) {
	b.mu.Lock()
	b.runs = append(b.runs, run)
	b.mu.Unlock()
	select {
	case b.started <- run:
	default: // a test counting rather than waiting has no use for it
	}
}

// next is the run that started next, failing the test if none does within d.
func (b *heldRunBook) next(t *testing.T, d time.Duration) *heldRun {
	t.Helper()
	select {
	case run := <-b.started:
		return run
	case <-time.After(d):
		t.Fatalf("no run started within %s; %d are up", d, b.up())
		return nil
	}
}

// up is how many runs the fake has started and is holding.
func (b *heldRunBook) up() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.runs)
}

// startMailbox runs the poll for a fixture's mailbox until the test ends, in the order
// ending needs: the runs the fake holds are let go, the poll is cancelled, and the
// goroutine is waited for - all before the fixture's directories are removed under it,
// and all before the fake is put back.
func (f *reloadFixture) startMailbox(t *testing.T, runs *heldRunBook) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveMailbox(ctx, f.holder, f.active, newSubmissions(), nil, nil)
	}()
	t.Cleanup(func() {
		runs.stop()
		cancel()
		<-done
		waitIdle(t, f.holder.gates(), 15*time.Second)
	})
}

// waitIdle blocks until no run holds a slot. A run is its own goroutine, outliving the
// poll that started it by design, and the last thing it does is give the slot back - so
// an empty set of holders is the point at which nothing is still writing into the
// directories a test is about to have removed.
func waitIdle(t *testing.T, gates *agentGateSet, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		var busy []string
		for _, name := range gates.namesOf() {
			if n := gates.holdersOf(name); n > 0 {
				busy = append(busy, fmt.Sprintf("%s=%d", name, n))
			}
		}
		if len(busy) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("runs still holding slots at the end of the test: %v", busy)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// postReload is POST /reload against a fresh handler for the holder, from the address
// the test names - which is the whole of the reload's idea of who is calling.
func postReload(t *testing.T, rl reloader, from string) (int, reloadBody) {
	t.Helper()
	req := httptest.NewRequest("POST", "/reload", nil)
	req.RemoteAddr = from
	rec := httptest.NewRecorder()
	reloadHandler(rl)(rec, req)

	var body reloadBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("the reload answer is not JSON: %v (%s)", err, rec.Body)
	}
	return rec.Code, body
}

// TestReloadedPromptReachesTheNextRunAndNotTheOneRunning is the criterion the whole
// design turns on: a prompt edited and reloaded while a run is up belongs to the runs
// that start after it, and the run already going finishes on the one it was given.
func TestReloadedPromptReachesTheNextRunAndNotTheOneRunning(t *testing.T) {
	f := reloadFixtureFor(t, agentsBlock("the prompt the server started on", 1))
	runs := heldRuns(t)
	f.startMailbox(t, runs)

	queuedTask(t, f.active, "prompt-one-1a2b3c4d", "coder")
	first := runs.next(t, 15*time.Second)
	if got := first.prompt(t); !strings.Contains(got, "the prompt the server started on") {
		t.Errorf("the run was not given the configured prompt: %s", got)
	}

	// The edit, and the reload, while that run is up.
	f.write(t, agentsBlock("the prompt a reload published", 1))
	res, err := f.holder.reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !slices.Contains(res.Changed, "agents.coder.prompt") {
		t.Errorf("the reload reported %v, want agents.coder.prompt among them", res.Changed)
	}

	// The run in flight is the same run, on the same config, and the agent's only slot
	// is still its own: nothing new starts, and nothing is re-prompted.
	queuedTask(t, f.active, "prompt-two-4d5e6f70", "coder")
	time.Sleep(250 * time.Millisecond)
	if got := runs.up(); got != 1 {
		t.Fatalf("%d runs up at max 1: the second started while the first was still held", got)
	}
	if got := first.prompt(t); !strings.Contains(got, "the prompt the server started on") ||
		strings.Contains(got, "the prompt a reload published") {
		t.Errorf("the run in flight was given the reloaded prompt: %s", got)
	}

	// Let the first end and the queued ticket is claimed on the new prompt.
	first.finish()
	second := runs.next(t, 15*time.Second)
	if got := second.prompt(t); !strings.Contains(got, "the prompt a reload published") {
		t.Errorf("the run after the reload never got its prompt: %s", got)
	}
	if got := second.prompt(t); strings.Contains(got, "the prompt the server started on") {
		t.Errorf("the run after the reload still carries the prompt it started with: %s", got)
	}
}

// TestReloadRaisingMaxStartsAQueuedTicket is the counted gate's reason to exist: with
// the limit raised, a ticket that was waiting bare starts on a later tick without
// anything else being restarted, because the limit is a number the reload moved rather
// than a channel capacity the process was born with.
func TestReloadRaisingMaxStartsAQueuedTicket(t *testing.T) {
	f := reloadFixtureFor(t, agentsBlock("one prompt", 1))
	runs := heldRuns(t)
	f.startMailbox(t, runs)

	const firstTicket, secondTicket = "raise-one-1a2b3c4d", "raise-two-4d5e6f70"
	queuedTask(t, f.active, firstTicket, "coder")
	queuedTask(t, f.active, secondTicket, "coder")
	runs.next(t, 15*time.Second)

	// Max 1: one run, and the other ticket still a bare file.
	time.Sleep(200 * time.Millisecond)
	if got := runs.up(); got != 1 {
		t.Fatalf("%d runs up at max 1", got)
	}
	if names := taskNames(f.active, secondTicket); len(names) != 1 || strings.HasSuffix(names[0], task.WIPSuffix) {
		t.Fatalf("the queued ticket is not a bare file at max 1: %v", names)
	}

	f.write(t, agentsBlock("one prompt", 3))
	code, body := postReload(t, f.holder, "127.0.0.1:5555")
	if code != http.StatusOK || !body.Reloaded {
		t.Fatalf("reload of the max: %d %s", code, body.Error)
	}
	if !slices.Contains(body.Changed, "agents.coder.max") {
		t.Errorf("the reload reported %v, want agents.coder.max among them", body.Changed)
	}

	// The raise is what started it: the held run never gave its slot back.
	eventually(t, 15*time.Second, "the queued ticket to be claimed once the max was raised", func() bool {
		return len(wipOf(f.active, secondTicket)) == 1 && runs.up() == 2
	})
	if len(wipOf(f.active, firstTicket)) != 1 {
		t.Error("the run that was up before the raise stopped being in flight")
	}
}

// TestReloadLoweringMaxHoldsTheNextClaimAndLeavesTheRunsUp is the same move the other
// way: two runs up, the max cut to one, and the answer is that both runs are
// undisturbed while the third ticket waits - until the running count is under the new
// limit, which takes both of them ending.
func TestReloadLoweringMaxHoldsTheNextClaimAndLeavesTheRunsUp(t *testing.T) {
	f := reloadFixtureFor(t, agentsBlock("one prompt", 2))
	runs := heldRuns(t)
	f.startMailbox(t, runs)

	// Named so the one that has to wait is the last the poll comes to: tickets are
	// offered in name order, and which two got the slots must not be a surprise.
	const third = "lower-c-7a8b9c0d"
	queuedTask(t, f.active, "lower-a-1a2b3c4d", "coder")
	queuedTask(t, f.active, "lower-b-4d5e6f70", "coder")
	queuedTask(t, f.active, third, "coder")

	eventually(t, 15*time.Second, "two runs at max 2", func() bool { return runs.up() == 2 })
	time.Sleep(100 * time.Millisecond)
	if got := f.holder.gates().holdersOf("coder"); got != 2 {
		t.Fatalf("the gates hold %d runs, want the two the agent started", got)
	}
	if names := taskNames(f.active, third); len(names) != 1 || strings.HasSuffix(names[0], task.WIPSuffix) {
		t.Fatalf("the third ticket is not waiting bare at max 2: %v", names)
	}

	f.write(t, agentsBlock("one prompt", 1))
	code, body := postReload(t, f.holder, "127.0.0.1:5555")
	if code != http.StatusOK || !body.Reloaded {
		t.Fatalf("reload of the max: %d %s", code, body.Error)
	}

	// Lowering evicts nobody: the two runs are still up, still in flight, and the
	// agent's gate still counts them.
	if got := runs.up(); got != 2 {
		t.Errorf("%d runs after the lowered max, want the two it found running", got)
	}
	if got := f.holder.gates().holdersOf("coder"); got != 2 {
		t.Errorf("the lowered max left %d holders, want the two runs it found running", got)
	}
	time.Sleep(200 * time.Millisecond)
	if names := taskNames(f.active, third); len(names) != 1 || strings.HasSuffix(names[0], task.WIPSuffix) {
		t.Fatalf("a new ticket was claimed over the lowered max: %v", names)
	}

	// One run ending is not enough: the count has to come under the new limit.
	runs.releaseOne(t, 0)
	eventually(t, 15*time.Second, "the first run to be over", func() bool {
		return f.holder.gates().holdersOf("coder") == 1
	})
	time.Sleep(200 * time.Millisecond)
	if runs.up() != 2 {
		t.Errorf("the next ticket was claimed with a run still up at max 1: %d runs", runs.up())
	}
	if names := taskNames(f.active, third); len(names) != 1 {
		t.Fatalf("the third ticket started with the agent still at its new max: %v", names)
	}

	// Both gone, the count is under the limit and the wait is over.
	runs.releaseOne(t, 1)
	eventually(t, 15*time.Second, "the third ticket once the agent is under its max", func() bool {
		return len(wipOf(f.active, third)) == 1
	})
}

// releaseOne lets the run a test names, in the order they started, end.
func (b *heldRunBook) releaseOne(t *testing.T, n int) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if n >= len(b.runs) {
		t.Fatalf("only %d run(s) have started, so there is no %dth to release", len(b.runs), n+1)
	}
	b.runs[n].finish()
}

// TestReloadRefusesABrokenConfigWithTheOldOneServing is the 400: a config that does not
// parse, and one that parses and does not validate, each refused with the reason in the
// answer and in the log, the live config unchanged, and the mailbox still working on it.
func TestReloadRefusesABrokenConfigWithTheOldOneServing(t *testing.T) {
	f := reloadFixtureFor(t, agentsBlock("the prompt that keeps serving", 1))
	runs := heldRuns(t)
	logged := captureLog(t)

	for _, broken := range []struct {
		what   string
		text   string
		says   string
		status int
	}{
		{
			what:   "a file that does not parse",
			text:   "agents: [this is not a mapping\n",
			says:   "does not load",
			status: http.StatusBadRequest,
		},
		{
			what:   "an agent with no model",
			text:   "docker:\n  image: " + defaultProjectImage + "\nagents:\n  coder:\n    provider: p\n    model: \"\"\n",
			says:   "model",
			status: http.StatusBadRequest,
		},
		{
			what:   "a next map naming nobody",
			text:   "docker:\n  image: " + defaultProjectImage + "\nagents:\n  coder:\n    provider: p\n    model: m\n    next:\n      ghost: \"\"\n",
			says:   "ghost",
			status: http.StatusBadRequest,
		},
	} {
		f.writeRaw(t, broken.text)
		code, body := postReload(t, f.holder, "127.0.0.1:5555")
		if code != broken.status || body.Reloaded {
			t.Errorf("%s: %d %s, want %d and not reloaded", broken.what, code, body.Error, broken.status)
		}
		if body.Error == "" {
			t.Errorf("%s: the answer says nothing about why", broken.what)
		}
		if !strings.Contains(body.Error, broken.says) {
			t.Errorf("%s: the reason says %q, want it to name %q", broken.what, body.Error, broken.says)
		}
		if !logged.has("reload: refused") {
			t.Errorf("%s: nothing was logged about the refusal", broken.what)
		}
		if !logged.has("reload: refused", broken.says) {
			t.Errorf("%s: the log does not carry the reason: %s", broken.what, strings.Join(logged.lines(), "\n"))
		}

		// The live config is the one the server started on, field for field.
		if got := f.holder.current(); got != f.cfg {
			t.Errorf("%s: the refused reload published something anyway", broken.what)
		}
	}

	// And the config that kept serving is still serving: a ticket is claimed by the
	// coder the old config describes, on the prompt it has had all along.
	f.startMailbox(t, runs)
	queuedTask(t, f.active, "serving-after-refusal-1a2b3c4d", "coder")
	run := runs.next(t, 15*time.Second)
	if got := run.prompt(t); !strings.Contains(got, "the prompt that keeps serving") {
		t.Errorf("the mailbox is not running on the config that survived the refusals: %s", got)
	}
}

// TestReloadRefusesAProjectFileThatSetsAServerSetting is the level check arriving in a
// running server: the project's file has gained the machine's scan interval, and the
// reload answers it the way it answers any config that would not have loaded at all -
// 400, the setting and the file both named, the line in the log - with the config that
// was serving still serving.
func TestReloadRefusesAProjectFileThatSetsAServerSetting(t *testing.T) {
	f := reloadFixtureFor(t, agentsBlock("the prompt that keeps serving", 1))
	logged := captureLog(t)

	// The edit a person makes when they want this project scanned faster. The scan
	// cadence is the process's, so this file is not where it goes.
	f.writeRaw(t, "mailbox:\n  poll: 10ms\n")

	code, body := postReload(t, f.holder, "127.0.0.1:5555")
	if code != http.StatusBadRequest || body.Reloaded {
		t.Fatalf("reload: %d %+v, want 400 and not reloaded", code, body)
	}
	for _, want := range []string{"does not load", "mailbox.poll", f.path, "project's config"} {
		if !strings.Contains(body.Error, want) {
			t.Errorf("the reason says %q, want it to name %q", body.Error, want)
		}
	}
	if !logged.has("reload: refused", "mailbox.poll") {
		t.Errorf("the log does not carry the refusal: %s", strings.Join(logged.lines(), "\n"))
	}
	if got := f.holder.current(); got != f.cfg {
		t.Errorf("the refused reload published something anyway")
	}
	if got, want := f.holder.current().Mailbox.Poll, f.cfg.Mailbox.Poll; got != want {
		t.Errorf("the live mailbox.poll = %s, want the %s the server started on", got, want)
	}
}

// TestReloadRefusesWhatARunningServerCannotMove is the 409: each of the settings the
// process is committed to, named, with a reason that says a restart is what moves it -
// and the live config left alone to serve.
func TestReloadRefusesWhatARunningServerCannotMove(t *testing.T) {
	f := reloadFixtureFor(t, agentsBlock("the prompt that stays", 1))

	other := t.TempDir()
	gitRepo(t, other)
	// A directory of its own for each move: the mailbox refuses a config whose
	// directories are the same directory, and that answer would arrive before the
	// refusal the test is about.
	elsewhere := func(name string) string {
		path := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}

	for _, c := range []struct {
		what  string
		path  string
		move  func()
		says  string
		says2 string
	}{
		{
			what: "the port the server is listening on",
			path: "server.port",
			move: func() { f.port = f.port + 1 },
			says: "server.port",
		},
		{
			what: "the repository every worktree is cut from",
			path: "docker.workDir",
			move: func() { f.repo = other },
			says: "docker.workDir",
		},
		{
			what:  "the directory the queued tickets are in",
			path:  "mailbox.active",
			move:  func() { f.active = elsewhere("active-elsewhere") },
			says:  "mailbox.active",
			says2: "restart",
		},
		{
			what: "the directory the parked tickets are in",
			path: "mailbox.blocked",
			move: func() { f.blocked = elsewhere("blocked-elsewhere") },
			says: "mailbox.blocked",
		},
		{
			what: "the directory the finished tickets are in",
			path: "mailbox.complete",
			move: func() { f.complete = elsewhere("complete-elsewhere") },
			says: "mailbox.complete",
		},
	} {
		c.move()
		f.write(t, agentsBlock("the prompt that stays", 1))

		code, body := postReload(t, f.holder, "127.0.0.1:5555")
		if code != http.StatusConflict || body.Reloaded {
			t.Errorf("%s: %d %s, want 409 and not reloaded", c.what, code, body.Error)
		}
		if !slices.Contains(body.Structural, c.path) {
			t.Errorf("%s: the answer names %v, want %s among them", c.what, body.Structural, c.path)
		}
		for _, want := range []string{c.path, "restart"} {
			if !strings.Contains(body.Error, want) {
				t.Errorf("%s: the reason %q does not say %s", c.what, body.Error, want)
			}
		}
		// The values on both sides, so the refusal says what it refused.
		if !strings.Contains(body.Error, "changes from") {
			t.Errorf("%s: the reason %q does not say what changed from what", c.what, body.Error)
		}
		if got := f.holder.current(); got != f.cfg {
			t.Errorf("%s: the refused reload published something anyway", c.what)
		}
		if got := f.holder.current().Server.Port; got != f.cfg.Server.Port {
			t.Errorf("%s: the live port moved to %d anyway", c.what, got)
		}
	}
}

// server.operatorPort is restart-only like server.port, and the holder that answers for
// it is the machine's, not a project's: every project config is stripped of the two
// operator settings as it loads - they must not reach anything a run is built from - so a
// project's reload cannot even see the setting move. The server's holder reads the machine
// layer as the machine wrote it, and that is where the refusal lives: a file now naming an
// operator socket is refused with the setting named, because no reload opens a listener,
// and the live config keeps serving with the sockets the process came up on.
func TestMachineReloadRefusesAnOperatorPortThatWouldMove(t *testing.T) {
	f := reloadFixtureFor(t, agentsBlock("the prompt that stays", 1))

	started, err := serveConfig(f.machinePath)
	if err != nil {
		t.Fatalf("serveConfig: %v", err)
	}
	if started.Server.OperatorPort != 0 {
		t.Fatalf("the fixture came up with an operator port, want the refusal made from nothing")
	}
	side := newServerConfigHolder(f.machinePath, started)

	f.operatorPort = f.port + 1
	f.write(t, agentsBlock("the prompt that stays", 1))

	res, err := side.reload()
	if err == nil || res.Changed != nil || res.Watched != nil || res.Faults != nil {
		t.Fatalf("the reload of a machine that gained an operator port = %+v, %v, want a refusal that published nothing", res, err)
	}
	if code := reloadStatus(err); code != http.StatusConflict {
		t.Errorf("the refusal was %d (%v), want 409: a moved bound socket is a restart, not a bad file", code, err)
	}
	for _, want := range []string{"server.operatorPort", "restart", "changes from"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal %q does not say %s", err, want)
		}
	}
	if got := side.current().Server.OperatorPort; got != 0 {
		t.Errorf("the refused reload moved the live operator port to %d anyway", got)
	}
}

// TestReloadListsThePathsThatChanged is the answer a person reads: the config paths, in
// the shape the config spells them, and nothing else.
func TestReloadListsThePathsThatChanged(t *testing.T) {
	f := reloadFixtureFor(t, `agents:
  coder:
    provider: p
    model: m
    max: 1
    prompt: the first prompt
  review:
    provider: p
    model: m
    max: 1
    next:
      blocked: ""
`)
	f.write(t, `agents:
  coder:
    provider: p
    model: m
    max: 3
    prompt: the second prompt
  review:
    provider: p
    model: m
    max: 1
    next:
      coder: ""
`)

	code, body := postReload(t, f.holder, "127.0.0.1:5555")
	if code != http.StatusOK || !body.Reloaded {
		t.Fatalf("reload: %d %s", code, body.Error)
	}
	want := []string{"agents.coder.max", "agents.coder.prompt", "agents.review.next"}
	if !slices.Equal(body.Changed, want) {
		t.Errorf("changed = %v, want %v", body.Changed, want)
	}
}

// A mount list is a struct that carries a setting rather than two of them: its entries
// and the merge tag they arrived under, which is a config's `docker.mounts` and nothing
// a person reads as `docker.mounts.entries`. The diff says one path per list, the way a
// list has always been one path, and it is the entries that decide it.
func TestConfigDiffNamesAMountListAsOneSetting(t *testing.T) {
	live := &OrcAiConfig{Agents: map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Mounts: mountListOf(Mount{Source: "/one", Target: "/one"})},
	}}
	live.Docker.Mounts = mountListOf(Mount{Type: mountTypeTmpfs, Target: "/tmp/one"})

	next := &OrcAiConfig{Agents: map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Mounts: mountListOf(Mount{Source: "/two", Target: "/one"})},
	}}
	next.Docker.Mounts = mountListOf(Mount{Type: mountTypeTmpfs, Target: "/tmp/two"})

	want := []string{"agents.coder.mounts", "docker.mounts"}
	if got := configDiff(live, next); !slices.Equal(got, want) {
		t.Errorf("changed = %v, want %v", got, want)
	}

	// Of the two halves, only the entries are the setting. The merge kind is how the
	// layer wrote the list, and it stays on the loaded one, so comparing the whole
	// struct would have a person who deleted !override and changed nothing else be
	// told their mounts reloaded.
	untagged := *live
	untagged.Agents = map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Mounts: mountListOf(Mount{Source: "/one", Target: "/one"})},
	}
	untagged.Docker.Mounts = MountList{Merge: MergeOverride, Entries: live.Docker.Mounts.Entries}
	if got := configDiff(live, &untagged); len(got) != 0 {
		t.Errorf("changed = %v, want nothing: the same entries under another tag are the same mounts", got)
	}
}

// TestReloadOfNothingChangedSaysSo keeps an empty answer distinguishable from a failed
// one: it reloaded, and there was nothing to report.
func TestReloadOfNothingChangedSaysSo(t *testing.T) {
	f := reloadFixtureFor(t, agentsBlock("a prompt nobody edited", 1))
	logged := captureLog(t)

	code, body := postReload(t, f.holder, "127.0.0.1:5555")
	if code != http.StatusOK || !body.Reloaded {
		t.Fatalf("reload of an unchanged config: %d %s", code, body.Error)
	}
	if len(body.Changed) != 0 {
		t.Errorf("an unchanged config reported %v", body.Changed)
	}
	if !logged.has("reload:", "nothing changed") {
		t.Errorf("the log says nothing about it: %s", strings.Join(logged.lines(), "\n"))
	}
}

// TestReloadSharesTheMCPListener is where the endpoint lives: the same http.Server as
// /mcp, so the same port and bind address it was started with, and a reload of that
// server's own config.
func TestReloadSharesTheMCPListener(t *testing.T) {
	f := reloadFixtureFor(t, agentsBlock("the prompt before the reload", 1))
	srv := newMCPServer(f.holder, newSubmissions())
	if want := fmt.Sprintf(":%d", f.cfg.Server.Port); srv.Addr != want {
		t.Errorf("the MCP server listens on %q, want the configured %q", srv.Addr, want)
	}

	// One handler, two routes: the listener a container talks to is the listener a
	// person reloads on.
	https := httptest.NewServer(srv.Handler)
	defer https.Close()

	// An edit, and the reload over the listener, which is the whole of what a person
	// far from the machine can do to it.
	f.write(t, agentsBlock("the prompt after the reload", 1))

	resp, err := https.Client().Post(https.URL+"/reload", "", nil)
	if err != nil {
		t.Fatalf("POST /reload: %v", err)
	}
	var body reloadBody
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode the reload answer: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !body.Reloaded {
		t.Fatalf("POST /reload: %d %+v", resp.StatusCode, body)
	}
	if !slices.Equal(body.Changed, []string{"agents.coder.prompt"}) {
		t.Errorf("changed = %v, want the prompt the file moved", body.Changed)
	}
	// The holder the MCP handler reads is the one it reloaded: one server, one live
	// config, however it was reached.
	if got := f.holder.current().Agents["coder"].Prompt; got != "the prompt after the reload" {
		t.Errorf("the server is running on %q", got)
	}

	// /mcp is served by the same listener and is still itself: a session opens, and a
	// submission from a run nobody started is refused the way it always was.
	if out := mcpSubmit(t, https.URL+"/mcp", "run-1a2b3c4d", "the work", true); !strings.Contains(out, "nothing is running") {
		t.Errorf("the listener serving /reload did not answer as the MCP endpoint: %s", out)
	}

	// The method is part of the pattern: reloading is a POST, and a GET is not one.
	if resp, err := https.Client().Get(https.URL + "/reload"); err != nil {
		t.Fatalf("GET /reload: %v", err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("GET /reload = %d, want 405: a reload is a POST", resp.StatusCode)
		}
	}
}

// TestOnlyLoopbackMayReload is the check on RemoteAddr: the reload rewrites what every
// future run will do, so it is allowed from the machine the server is on and from
// nowhere else - a server bound to an address other machines can reach included.
func TestOnlyLoopbackMayReload(t *testing.T) {
	f := reloadFixtureFor(t, agentsBlock("the prompt nobody else may change", 1))
	logged := captureLog(t)

	for _, from := range []string{
		"203.0.113.7:44555",   // a machine down the road
		"10.1.2.3:5555",       // a machine next door
		"192.168.1.77:8192",   // the router, which has no business reloading anything
		"[fd00::1]:1234",      // the same, in sixes
		"not-an-address:1234", // a peer we cannot read is not a peer we reload for
		"",                    // no address at all
	} {
		f.port = f.port + 1 // an edit that would otherwise be refused as structural
		f.write(t, agentsBlock("the prompt nobody else may change", 1))

		code, body := postReload(t, f.holder, from)
		if code != http.StatusForbidden || body.Reloaded {
			t.Errorf("from %q: %d %+v, want 403 and not reloaded", from, code, body)
		}
		if !strings.Contains(body.Error, "loopback") {
			t.Errorf("from %q: the answer says %q, want it to say where a reload is allowed from", from, body.Error)
		}
		if got := f.holder.current(); got != f.cfg {
			t.Errorf("from %q: the refused request changed the live config anyway", from)
		}
		if !logged.has("reload: refused a request from") {
			t.Errorf("from %q: nothing was logged about the refusal", from)
		}
	}

	// Loopback is the whole of the address space that may: v4, v6, the v4-in-v6
	// spelling a dual-stack listener hands out, and a peer named rather than numbered.
	// The config is left as it is, so the only thing these requests can trip over is
	// the check itself.
	for _, from := range []string{"127.0.0.1:5555", "127.0.0.53:1", "[::1]:5555", "::1", "localhost:4321", "[::ffff:127.0.0.1]:80"} {
		// The file back to what the live config says, so a request that gets through
		// the check has nothing to be refused for but the check itself.
		f.port = int(f.cfg.Server.Port)
		f.write(t, agentsBlock("the prompt nobody else may change", 1))

		code, body := postReload(t, f.holder, from)
		if code == http.StatusForbidden {
			t.Errorf("from %q: refused a request from the loopback interface: %s", from, body.Error)
		}
		if code != http.StatusOK || !body.Reloaded {
			t.Errorf("from %q: %d %+v, want 200 and reloaded", from, code, body)
		}
	}
}

// TestSIGHUPReloadsWhatTheEndpointReloads: the two entry points are the same call. The
// edited file is published, and the line the signal leaves in the log is the line the
// endpoint leaves for the same change.
func TestSIGHUPReloadsWhatTheEndpointReloads(t *testing.T) {
	f := reloadFixtureFor(t, agentsBlock("the prompt a signal replaces", 1))
	logged := captureLog(t)

	// A test that signals its own process keeps a sink for that signal for the rest of
	// the binary, and never stands it down: standing a handler down puts the signal's
	// disposition back to the default, the default for SIGHUP is to terminate, and a
	// signal still queued at that moment takes the test binary down with everything in
	// flight - including the tests that were only on their way.
	sink := make(chan os.Signal, 1)
	signal.Notify(sink, syscall.SIGHUP)

	// The signal's way: one server, one edit, one subscription.
	want := "reload: 1 setting(s) changed: agents.coder.prompt"
	{
		ctx, cancel := context.WithCancel(context.Background())
		go reloadOnSIGHUP(ctx, f.holder)

		f.write(t, agentsBlock("the prompt a SIGHUP published", 1))

		// The signal is sent until it takes effect: the subscription is installed by
		// the goroutine above, and a SIGHUP that arrives before it is caught and
		// ignored by the process, which is exactly why the reload survives one.
		eventually(t, 15*time.Second, "SIGHUP to publish the edited config", func() bool {
			if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
				t.Fatalf("SIGHUP: %v", err)
			}
			return f.holder.current().Agents["coder"].Prompt == "the prompt a SIGHUP published"
		})
		// The handler is stood down before anything else is asserted, so no signal
		// still queued in the channel reloads a later edit behind the test's back.
		cancel()

		if !logged.has(want) {
			t.Errorf("the signal left no record of what it did. log:\n%s", strings.Join(logged.lines(), "\n"))
		}
		if got := f.holder.current(); got == f.cfg {
			t.Error("SIGHUP said it reloaded and published nothing")
		}
	}

	// The endpoint's way, on a server of its own that started on the same config and
	// was given the same edit. That it leaves the identical record is what makes these
	// one operation reached two ways rather than two similar ones.
	{
		other := reloadFixtureFor(t, agentsBlock("the prompt a SIGHUP published", 1))
		other.write(t, agentsBlock("the prompt the endpoint published", 1))
		logged := captureLog(t)

		code, body := postReload(t, other.holder, "127.0.0.1:5555")
		if code != http.StatusOK || !slices.Equal(body.Changed, []string{"agents.coder.prompt"}) {
			t.Fatalf("POST /reload: %d %+v", code, body)
		}
		if got := other.holder.current().Agents["coder"].Prompt; got != "the prompt the endpoint published" {
			t.Errorf("the endpoint published %q", got)
		}
		if !logged.has(want) {
			t.Errorf("the endpoint left no record of what it did. log:\n%s", strings.Join(logged.lines(), "\n"))
		}
	}
}

// TestReloadOfThePollIsTheNextTick is mailbox.poll being live rather than merely
// reloadable: a server waiting out an interval of an hour has no reason to look at the
// directory until a reload says it need not wait that long.
func TestReloadOfThePollIsTheNextTick(t *testing.T) {
	// The server started on an hour's poll, so the ticket below would sit there for an
	// hour if nothing but the timer decided when the directory was next read.
	f := reloadFixturePollFor(t, agentsBlock("one prompt", 1), "1h")
	if got := f.cfg.Mailbox.Poll; got != time.Hour {
		t.Fatalf("the server started on a poll of %s, want an hour", got)
	}
	runs := heldRuns(t)
	f.startMailbox(t, runs)

	queuedTask(t, f.active, "slow-poll-1a2b3c4d", "coder")
	time.Sleep(200 * time.Millisecond)
	if got := runs.up(); got != 0 {
		t.Fatalf("the poll ran before its hour was up: %d runs", got)
	}

	// The edit says ten milliseconds; the wait says an hour; the reload is what
	// reconciles them, and it is the reason the ticket is claimed now.
	f.poll = "10ms"
	f.write(t, agentsBlock("one prompt", 1))
	code, body := postReload(t, f.holder, "127.0.0.1:5555")
	if code != http.StatusOK || !body.Reloaded {
		t.Fatalf("reload: %d %s", code, body.Error)
	}
	if !slices.Contains(body.Changed, "mailbox.poll") {
		t.Errorf("the reload reported %v, want mailbox.poll among them", body.Changed)
	}
	eventually(t, 15*time.Second, "the ticket to be claimed on the shortened poll", func() bool {
		return runs.up() == 1
	})
}

// TestReloadAddsAnAgentAndRemovesOneThatIsRunning is both halves of the set of agents
// moving: a new one is claimable from the tick that reads it, and one that goes stops
// being claimable without disturbing the run already up - its gate stays until the run
// gives its slot back.
func TestReloadAddsAnAgentAndRemovesOneThatIsRunning(t *testing.T) {
	f := reloadFixtureFor(t, `agents:
  coder:
    provider: p
    model: m
    max: 1
    prompt: the coder
  intern:
    provider: p
    model: m
    max: 1
    prompt: the intern
`)
	runs := heldRuns(t)
	f.startMailbox(t, runs)

	const runningTicket, secondIntern = "intern-running-1a2b3c4d", "intern-second-4d5e6f70"
	queuedTask(t, f.active, runningTicket, "intern")
	held := runs.next(t, 15*time.Second)
	if got := held.prompt(t); !strings.Contains(got, "the intern") {
		t.Errorf("the intern's run was not given the intern's prompt: %s", got)
	}

	// The intern is gone and a planner has appeared; the coder is untouched.
	f.write(t, `agents:
  coder:
    provider: p
    model: m
    max: 1
    prompt: the coder
  planner:
    provider: p
    model: m
    max: 1
    prompt: the planner
`)
	code, body := postReload(t, f.holder, "127.0.0.1:5555")
	if code != http.StatusOK || !body.Reloaded {
		t.Fatalf("reload: %d %s", code, body.Error)
	}
	for _, want := range []string{"agents.intern", "agents.planner"} {
		if !slices.Contains(body.Changed, want) {
			t.Errorf("changed = %v, want %s among them", body.Changed, want)
		}
	}
	if got := len(body.Changed); got != 2 {
		t.Errorf("changed = %v, want the two agents that moved and nothing else", body.Changed)
	}

	// The run that was already up is undisturbed: still in flight, still holding the
	// gate the removed agent had.
	if len(wipOf(f.active, runningTicket)) != 1 {
		t.Errorf("removing the agent disturbed the run in flight: %v", listing(f.active))
	}
	if got := f.holder.gates().holdersOf("intern"); got != 1 {
		t.Errorf("the removed agent's gate holds %d runs, want the one still running", got)
	}

	// Nothing else may claim it, and a task naming it goes where a task naming an
	// agent the config does not have goes: back to blocked, under the name it came with.
	queuedTask(t, f.active, secondIntern, "intern")
	eventually(t, 15*time.Second, "the ticket naming a removed agent to be refused", func() bool {
		return mailboxHas(f.blocked, secondIntern+".md")
	})
	if got := len(wipOf(f.active, secondIntern)); got != 0 {
		t.Errorf("a removed agent was claimed %d time(s)", got)
	}

	// The agent that appeared is claimed as any other, with a gate of its own.
	const plannerTicket = "planner-added-7a8b9c0d"
	queuedTask(t, f.active, plannerTicket, "planner")
	eventually(t, 15*time.Second, "the new agent's ticket to be claimed", func() bool {
		return len(wipOf(f.active, plannerTicket)) == 1
	})
	if got := f.holder.gates().holdersOf("planner"); got != 1 {
		t.Errorf("the added agent's gate holds %d runs, want 1", got)
	}

	// Let the intern's run end: its gate has nothing left to keep, and the next sweep
	// drops it.
	held.finish()
	eventually(t, 15*time.Second, "the retired gate to be dropped once its run is over", func() bool {
		return !slices.Contains(f.holder.gates().namesOf(), "intern")
	})
}

// The notice that a removed project's last run is over belongs to the removal, and it goes when the
// removal goes. Two guards keep it honest: `resumeClaims` clears it along with the flag it was armed
// against, and `downRuns` reads one only while the claims are still stopped and only at zero. The
// pair is what makes a notice that has outlived its removal unable to end the loop of a project this
// server has taken on again.
//
// It is asked of the holder here rather than of a running server on purpose. An end-to-end test of
// the outcome - remove, bring back, let an old run end, see the loop alive - passes with either
// guard in place, so it cannot tell a reader which of the two it is holding, and the notes of the
// stage before this one claimed it held both. Each half is asked where it lives; the outcome belongs
// to TestARemovedProjectEndsItsLoopWithTheLastOfTwoRunsAndNotTheFirst, which holds the ending with
// the runs, and to TestARestoredProjectIsNotEndedByARunThatStoodWhenItWasRemoved, which holds the
// run that outlived a removal that was undone.
func TestAResumedProjectCarriesNoNoticeOfTheRemovalThatWasUndone(t *testing.T) {
	cfg, _, _, _ := newMailbox(t)
	h := holderOf(cfg)

	// armed is whether a notice is waiting for the count of runs to reach zero, read under the lock
	// the holder reads it under. Production keeps no accessor for it and needs none: whoever arms a
	// notice and whoever reads one are both inside the holder, and this is the only caller that asks
	// - the same reason the count of runs up is counted here rather than through a method of its own.
	armed := func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.quiet != nil
	}

	// plant arms a notice by hand, which is how the second of the two guards is asked about on its
	// own: the state it reads is one the first guard refuses to leave behind, so the only way to ask
	// what `downRuns` makes of an armed notice and resumed claims is to make that state. A watch
	// arms one through `onQuiet`, which writes the same field under the same lock.
	plant := func(fn func()) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.quiet = fn
	}

	fired := 0
	notice := func() { fired++ }

	// A project set aside with one run up, which is the state that arms a notice at all - the
	// watcher arms it when the count `stopClaims` answers with is not zero, and a project idle when
	// it came off the list had its loop ended on the spot instead.
	h.upRuns()
	if up := h.stopClaims(); up != 1 {
		t.Fatalf("stopClaims answers %d runs up, want the one put up", up)
	}
	h.onQuiet(notice)
	if !armed() {
		t.Fatal("the notice a pending removal arms never reached the holder, so nothing below is read")
	}

	// One of two runs ending is not the last one ending: a count going down is not a count reaching
	// zero, and a notice spent at the first of them leaves the last one silent.
	h.upRuns()
	h.downRuns()
	if fired != 0 {
		t.Errorf("the notice fired with a run of that project still up")
	}
	if !armed() {
		t.Errorf("a count that has not reached zero spent the notice, so the last run ending says nothing")
	}

	// The project comes back onto the list, and the notice goes with the flag it was armed against:
	// a project this server is claiming from again has no removal pending, and the run that was up
	// when it left is a run of a project that stays.
	h.resumeClaims()
	if armed() {
		t.Errorf("resumeClaims left the pending-removal notice armed, so that run ending would end this " +
			"server's loop of a project it has taken on again")
	}

	// The run goes, with the claims resumed: nothing is said about a queue, and nothing is said
	// about the removal either.
	h.downRuns()
	if fired != 0 {
		t.Errorf("the notice fired while the project's claims were resumed")
	}

	// The other guard, by itself: a notice that has outlived its removal, and the last run of the
	// project going. This is the state the guard above exists to prevent; what makes it harmless is
	// `downRuns` reading a notice only while the claims are stopped.
	plant(notice)
	if h.claimsStopped() {
		t.Fatal("the claims were not resumed, so this asks the wrong question")
	}
	h.upRuns()
	h.downRuns()
	if fired != 0 {
		t.Errorf("a notice was fired as the removal's while the project's claims were resumed, which ends "+
			"the loop of a project this server serves - %d firings in all", fired)
	}

	// Set aside once more with a run up - a second edit to the file, which a spent or a discarded
	// notice does not forbid - and the next run's end is the one that says so, once.
	h.upRuns()
	if up := h.stopClaims(); up != 1 {
		t.Fatalf("stopClaims answers %d runs up, want the one put up again", up)
	}
	h.onQuiet(notice)
	h.downRuns()
	if fired != 1 {
		t.Errorf("the notice fired %d times, want once, when the last run of a project set aside ended", fired)
	}

	// A count that has already reached zero says nothing further.
	h.downRuns()
	if fired != 1 {
		t.Errorf("the notice fired again at a count of nothing, %d times in all", fired)
	}
}
