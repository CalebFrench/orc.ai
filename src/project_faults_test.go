// A project the machine cannot watch is a fact the machine has to live with, not a reason to
// stop: it is kept on the list a person wrote, marked where the list is printed, told about once
// in the log, and read again every time the settings are. And a project that leaves the list with
// runs in flight stops claiming and keeps what it had, ending with the last of them rather than
// taking any of them down.
//
// serve_projects.go holds the code; this file is the acceptance of it, in the order a person would
// meet the things: two projects that want one directory, a project that comes back once its fault
// is mended, the settings that would move a project onto another project's directory mid-run, the
// machine's own config being the only one whose failure stops the reload, and then the four places
// a fault is spoken of - the log, `project list`, `project add` and `status`.
//
// The second half is the same question from the side of a project that is no longer on the list,
// which is where a removal leaves things a person can still change: two runs up means the loop
// ends with the last of them and not the first, a run that outlives the removal does not end the
// project that came back, a project put back on the list while its loop is on its way out is
// watched again, a project off the list still holds its own directories against a newcomer, the
// tickets under it are left exactly where they stand even halfway through a walk that is already
// going, and a project restored to the list is claimed from even when its own file still will not
// read - because a fault in a file is that file being wrong, not the server having lost the
// project.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/CalebFrench/docker"
)

// projectFileWithDirs writes a project's config.yaml with a queue, one agent, and the two
// directories two projects may not share. An empty one is left out of the file, because a setting
// that names nothing is nothing to fight over - agent.logDir unset means logs under the project.
func projectFileWithDirs(t *testing.T, dir, model, agentDir, logDir string) {
	t.Helper()

	// The image first, and beside it the agent directory when the test names one: a
	// project has to say the image itself, and one `docker:` block is the only way to say
	// both.
	body := "docker:\n  image: " + defaultProjectImage + "\n"
	if agentDir != "" {
		body += "  agentDir: " + agentDir + "\n"
	}
	body += "mailbox:\n" +
		"  blocked: ./tickets/blocked\n" +
		"  active: ./tickets/active\n" +
		"  complete: ./tickets/complete\n" +
		"agents:\n" +
		"  coder:\n" +
		"    provider: proxy\n" +
		"    model: " + model + "\n"
	if logDir != "" {
		body += "agent:\n  logDir: " + logDir + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, projectConfigName), []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", dir, err)
	}
}

// invalidOf is the project a server set aside, failing the test when it holds no such project or
// holds it watching: the assertion these tests start from is "this one is not claimed for".
func invalidOf(t *testing.T, ps *projectServer, dir string) *servedProject {
	t.Helper()

	p := ps.find(dir)
	if p == nil {
		t.Fatalf("the server forgot %s, which is on its list; it holds %s", dir, heldDirs(ps))
	}
	if p.fault == nil {
		t.Fatalf("%s is served, and this test wants it set aside: %s", dir, heldDirs(ps))
	}
	return p
}

// The machine's list as it stands in the file, with the tests' own separator: what `project list`
// prints is a report, and the file is the answer to "did the report change anything".
func machineProjectLines(t *testing.T, path string) []string {
	t.Helper()

	machine, err := openMachineConfig()
	if err != nil {
		t.Fatalf("read the machine's config %s: %v", path, err)
	}
	if machine.path != path {
		t.Fatalf("the machine's config is %q, not the test's %q", machine.path, path)
	}

	dirs, err := machine.projects()
	if err != nil {
		t.Fatalf("server.projects of %s: %v", path, err)
	}
	return dirs
}

// Two projects naming one docker.agentDir is a pair that cannot be watched: each would write its
// own mcp.json and models.json into it, and the second write would leave the first project's
// containers reading a second project's settings. Neither project is dropped and neither person's
// list is edited; the one that came second on the list is the one that does not get watched.
func TestTwoProjectsNamingOneAgentDirectoryShareItAndOneIsSetAside(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	shared := filepath.Join(pair.root, "shared-orc-agent")
	projectFileWithDirs(t, pair.alpha, "model-in-alpha", shared, "")
	projectFileWithDirs(t, pair.beta, "model-in-beta", shared, "")

	pair.ps.load()

	// The first on the list keeps the directory and is watched.
	alpha := servedOf(t, pair.ps, pair.alpha)
	if alpha.holder.current().Docker.AgentDir != shared {
		t.Errorf("%s holds agent dir %s, want the shared %s", pair.alpha, alpha.holder.current().Docker.AgentDir, shared)
	}
	beta := invalidOf(t, pair.ps, pair.beta)
	// The fault names the directory, the setting it is, and who has it.
	for _, want := range []string{"docker.agentDir", shared, pair.alpha} {
		if !strings.Contains(beta.fault.Error(), want) {
			t.Errorf("the fault %v does not name %s", beta.fault, want)
		}
	}
	if got := pair.ps.serving(); len(got) != 1 {
		t.Fatalf("a server with one project set aside serves %d: %s", len(got), heldDirs(pair.ps))
	}

	// One warning, naming the project and the fault, and not one per setting it shares.
	var warned []string
	for _, line := range logs.lines() {
		if strings.Contains(line, "warning:") {
			warned = append(warned, line)
		}
	}
	if len(warned) != 1 {
		t.Errorf("a shared agent dir was warned about %d times, want once; the log was:\n%s",
			len(warned), strings.Join(logs.lines(), "\n"))
	}
	if len(warned) == 1 {
		for _, want := range []string{"project " + pair.beta, "docker.agentDir", shared} {
			if !strings.Contains(warned[0], want) {
				t.Errorf("the warning %q does not name %s", warned[0], want)
			}
		}
	}

	// The list is the one a person wrote, in the order they wrote it: the mark is on the report,
	// not in the file, so a reload that changes nothing changes nothing here either.
	before := machineProjectLines(t, pair.machineFile)
	if _, err := pair.ps.reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	after := machineProjectLines(t, pair.machineFile)
	if strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Errorf("a reload that could not watch a project changed the machine's list from %v to %v", before, after)
	}
	// ...and the fault was said again, because the next one is a new warning.
	invalidOf(t, pair.ps, pair.beta)
	if !logs.has("warning:", "project "+pair.beta, "docker.agentDir") {
		t.Errorf("nothing warned about %s; the log was:\n%s", pair.beta, strings.Join(logs.lines(), "\n"))
	}
}

// agent.logDir is the other directory two projects may not point at one another: every run's
// transcript lands there, and one project reading another's logs is the confusion.
func TestTwoProjectsNamingOneLogDirectoryAreNotBothWatched(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	shared := filepath.Join(pair.root, "shared-logs")
	projectFileWithDirs(t, pair.alpha, "model-in-alpha", "", shared)
	projectFileWithDirs(t, pair.beta, "model-in-beta", "", shared)

	pair.ps.load()

	servedOf(t, pair.ps, pair.alpha)
	beta := invalidOf(t, pair.ps, pair.beta)
	for _, want := range []string{"agent.logDir", shared, pair.alpha} {
		if !strings.Contains(beta.fault.Error(), want) {
			t.Errorf("the fault %v does not name %s", beta.fault, want)
		}
	}
	if !logs.has("warning:", "project "+pair.beta, "agent.logDir") {
		t.Errorf("nothing warned that %s shares its log dir; the log was:\n%s",
			pair.beta, strings.Join(logs.lines(), "\n"))
	}
}

// The two projects naming one directory through a symlink name one directory: the comparison that
// decides who loses it is made of what a directory is, which is where it resolves to, not of the
// spelling a file happens to hold. The directory need not exist yet for this to be true, since a
// project's agent dir is created by the run that first needs it.
func TestOneDirectorySpelledTwoWaysIsStillOneDirectory(t *testing.T) {
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	real := filepath.Join(pair.root, "real-orc-agent")
	link := filepath.Join(pair.root, "link-orc-agent")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, real, err)
	}
	projectFileWithDirs(t, pair.alpha, "model-in-alpha", real, "")
	projectFileWithDirs(t, pair.beta, "model-in-beta", link, "")

	pair.ps.load()

	servedOf(t, pair.ps, pair.alpha)
	beta := invalidOf(t, pair.ps, pair.beta)
	if !strings.Contains(beta.fault.Error(), pair.alpha) {
		t.Errorf("the fault %v does not say %s holds the directory first", beta.fault, pair.alpha)
	}

	// The same two directories, with the list reversed, is the other project losing it: what
	// decides is the order of the walk, and the order is the one a person wrote. A fresh read of
	// the list is what a restart does and what `project list` does, which is why the reversed list
	// goes to a second server rather than to the one with alpha already running out of the
	// directory: a running server does not take a directory away from a project to hand it to
	// another, whatever the list now says.
	projectFileWithDirs(t, pair.alpha, "model-in-alpha", link, "")
	projectFileWithDirs(t, pair.beta, "model-in-beta", real, "")
	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n",
		pair.port, pair.beta, pair.alpha))

	cfg, err := serveConfig(pair.machineFile)
	if err != nil {
		t.Fatalf("serveConfig %s: %v", pair.machineFile, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	other := newProjectServer(pair.machineFile, newServerConfigHolder(pair.machineFile, cfg), ctx, pair.submissions)
	t.Cleanup(other.stop)
	other.load()

	servedOf(t, other, pair.beta)
	bad := invalidOf(t, other, pair.alpha)
	if !strings.Contains(bad.fault.Error(), pair.beta) {
		t.Errorf("the fault %v does not say %s holds the directory first", bad.fault, pair.beta)
	}
}

// Two project directories with one base name are two projects no one can name: the name is the
// base name of the directory through every symlink, and `status beta` could mean either. The one
// that came second on the list is set aside with the name and the other path in its fault, which
// is what a refusal that lets a person fix it has to be made of.
func TestTwoProjectsWithOneDirectoryBaseNameAreNotBothWatched(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	left := newProjectDir(t, filepath.Join(pair.root, "left"), "shared")
	right := newProjectDir(t, filepath.Join(pair.root, "right"), "shared")
	projectFileWithDirs(t, left, "model-in-left", "", "")
	projectFileWithDirs(t, right, "model-in-right", "", "")
	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n",
		pair.port, left, right))
	if _, err := pair.ps.machine.reload(); err != nil {
		t.Fatalf("reload the machine's config: %v", err)
	}

	pair.ps.load()

	servedOf(t, pair.ps, left)
	bad := invalidOf(t, pair.ps, right)
	for _, want := range []string{"shared", "name", left} {
		if !strings.Contains(bad.fault.Error(), want) {
			t.Errorf("the fault %v does not name %s", bad.fault, want)
		}
	}
	if !logs.has("warning:", "project "+right, "shared") {
		t.Errorf("nothing warned that two projects share the name shared; the log was:\n%s",
			strings.Join(logs.lines(), "\n"))
	}
}

// A project that was set aside is read again every time the settings are, and mending the fault is
// enough: the file is the only place the fix has to be made, and a reload that has to be a restart
// is the thing this ticket is here to remove.
func TestAProjectSetAsideAtStartupIsTakenOnWhenItsFaultIsMended(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	poll := newPolling()
	blockingMailboxLoop(t, poll)

	// A file that will not parse, on the list, at startup.
	broken := "mailbox: [this, is, not, a, mapping\n"
	if err := os.WriteFile(filepath.Join(pair.beta, projectConfigName), []byte(broken), 0o644); err != nil {
		t.Fatalf("write %s: %v", pair.beta, err)
	}
	pair.ps.load()
	pair.ps.watch()
	invalidOf(t, pair.ps, pair.beta)
	if pair.ps.watched(pair.beta) {
		t.Errorf("a project set aside at startup is being polled")
	}
	if !logs.has("warning:", "project "+pair.beta) {
		t.Errorf("nothing warned about %s at startup; the log was:\n%s",
			pair.beta, strings.Join(logs.lines(), "\n"))
	}

	// The file is mended, and nothing else about the machine says anything changed.
	writeServedProjectFile(t, pair.beta, "model-in-beta")
	res, err := pair.ps.reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !slices.Contains(res.Watched, pair.beta) {
		t.Errorf("the reload that mended %s did not report taking it on: %v", pair.beta, res.Watched)
	}
	beta := servedOf(t, pair.ps, pair.beta)
	if beta.fault != nil {
		t.Errorf("%s is still set aside with %v", pair.beta, beta.fault)
	}
	pair.ps.watch()
	eventually(t, 3*time.Second, "the mended project's queue being polled", func() bool {
		return poll.count(filepath.Join(pair.beta, "tickets", "active")) >= 1
	})
}

// A project is a mailbox watcher, a set of gates, a directory of agent settings and a set of
// tickets. A project whose file fails partway through - after the mailbox is there but with a
// setting nothing else will accept - is set aside like any other, and the project next to it keeps
// its queue, its gates and its runs.
func TestAProjectFaultCostsTheProjectNextToItNothing(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	poll := newPolling()
	blockingMailboxLoop(t, poll)
	shared := filepath.Join(pair.root, "shared-orc-agent")
	projectFileWithDirs(t, pair.beta, "model-in-beta", shared, "")
	projectFileWithDirs(t, pair.alpha, "model-in-alpha", shared, "")

	pair.ps.load()
	pair.ps.watch()

	// Alpha is watched, polled, and holds its own settings; beta is held and polled by nobody.
	alpha := servedOf(t, pair.ps, pair.alpha)
	eventually(t, 3*time.Second, "alpha's queue being polled", func() bool {
		return poll.count(filepath.Join(pair.alpha, "tickets", "active")) >= 1
	})
	invalidOf(t, pair.ps, pair.beta)
	if got := poll.count(filepath.Join(pair.beta, "tickets", "active")); got != 0 {
		t.Errorf("beta's queue is being polled %d times over, though it was set aside", got)
	}
	if got := alpha.holder.current().Docker.AgentDir; got != shared {
		t.Errorf("alpha holds agent dir %s, want the one its own file names %s", got, shared)
	}

	// The directory both projects named was written by the one that kept it and not by the one
	// that lost it: the fault comes before the agent files are written, which is the whole reason
	// the fault exists - a loser's mcp.json in a shared directory is the winner's runs reading
	// settings somebody else wrote.
	if !logs.has("project "+pair.alpha, "wrote the agent MCP config", shared) {
		t.Errorf("the project that kept %s wrote nothing there; the log was:\n%s",
			shared, strings.Join(logs.lines(), "\n"))
	}
	if logs.has("project "+pair.beta, "wrote the agent MCP config") {
		t.Errorf("the project that lost the shared directory wrote its agent files anyway; the log was:\n%s",
			strings.Join(logs.lines(), "\n"))
	}
}

// The settings being re-read can move a project onto another project's agent directory, and a
// reload is not a restart: the project already holding the directory has containers running out of
// it. So the reload is refused for the mover and the mover says so, and the project that moved
// keeps running the settings it had - the file on disk holding the settings it will pick up at a
// restart, when nobody is running out of anywhere.
func TestAReloadThatWouldMoveAProjectOntoAnotherProjectsDirectoryIsRefused(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	alphaDir := filepath.Join(pair.root, "alpha-orc-agent")
	betaDir := filepath.Join(pair.root, "beta-orc-agent")
	projectFileWithDirs(t, pair.alpha, "model-in-alpha", alphaDir, "")
	projectFileWithDirs(t, pair.beta, "model-in-beta", betaDir, "")

	pair.ps.load()

	// Beta edits its own file to name alpha's directory, and the settings are re-read.
	projectFileWithDirs(t, pair.beta, "model-in-beta", alphaDir, "")
	res, err := pair.ps.reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(res.Faults) != 1 || !sameProject(res.Faults[0].Project, pair.beta) {
		t.Fatalf("the reload that would have moved beta onto alpha's agent dir reported %+v", res.Faults)
	}
	if !strings.Contains(res.Faults[0].Err.Error(), "docker.agentDir") {
		t.Errorf("the fault %v does not name the setting at issue", res.Faults[0].Err)
	}

	// Beta keeps running what it was running. A reload that cannot be published is refused, and a
	// refused project keeps the settings it loaded with - the alternative is a server cancelling
	// the runs of a project whose only fault is an edit somebody is still making. What the refusal
	// costs beta is the edit: the file on disk holds the settings a restart will refuse, which the
	// warning has already said.
	beta := servedOf(t, pair.ps, pair.beta)
	if got := beta.holder.current().Docker.AgentDir; got != betaDir {
		t.Errorf("beta is running agent dir %s, want the one it was loaded on %s", got, betaDir)
	}
	if _, err := os.Stat(filepath.Join(betaDir, "mcp.json")); err != nil {
		t.Errorf("beta's own settings went missing when its reload was refused: %v", err)
	}
	if !logs.has("docker.agentDir", pair.beta) {
		t.Errorf("the refused reload said nothing about the directory; the log was:\n%s",
			strings.Join(logs.lines(), "\n"))
	}

	// Alpha is untouched and still served.
	if got := pair.ps.find(pair.alpha); got == nil || got.fault != nil {
		t.Errorf("the project that already had the directory was disturbed by the other's reload: %+v", got)
	}
}

// The machine's own config is the only file whose failure ends a server, so a reload that cannot
// read it says so and leaves every project it was watching running: the settings a person is
// editing are one file, and a typo in it has never been a reason to stop a queue.
func TestTheMachinesOwnConfigIsTheOnlyFaultThatStopsAReload(t *testing.T) {
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	blockingMailboxLoop(t, newPolling())
	pair.ps.load()
	pair.ps.watch()

	// The machine's file stops being a config.
	if err := os.WriteFile(pair.machineFile, []byte("server: [this, is, not, a, mapping\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", pair.machineFile, err)
	}
	res, err := pair.ps.reload()
	if err == nil {
		t.Fatalf("a reload of a machine's config that will not parse came back with %+v and no error", res)
	}
	// Both projects keep their loops, on the settings they had.
	for _, dir := range []string{pair.alpha, pair.beta} {
		if !pair.ps.watched(dir) {
			t.Errorf("%s stopped being watched when the machine's own config failed: %s", dir, heldDirs(pair.ps))
		}
		if p := pair.ps.find(dir); p == nil || p.holder.current().Mailbox.Active == "" {
			t.Errorf("%s lost the settings it was loaded on", dir)
		}
	}
}

// The last of the four places a fault is spoken of is the project that came off the list while a
// run of it was in flight: it claims nothing new, the run is left alone, and the loop ends when
// that run ends. A hand-edit to the machine's file is the way to get here, since `project remove`
// refuses a project with runs in flight.
func TestAProjectThatLeavesTheListWithARunUpClaimsNothingAndEndsAfterIt(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	poll := newPolling()

	// The loop of the project this test removes holds one run: it records the claim the way a real
	// claim records it - on that project's own recorder, which is the only thing that knows the
	// project has a run up - and stands where the run stands until the test ends it.
	var heldRun string
	running := make(chan struct{})
	endRun := make(chan struct{})
	loopOver := make(chan struct{})
	stubMailboxLoop(t, func(ctx context.Context, holder *configHolder, root string, _ *submissions, runs *runMap) {
		poll.saw(root, holder)
		if !sameProject(filepath.Dir(filepath.Dir(root)), pair.beta) || heldRun == "" {
			<-ctx.Done()
			return
		}
		rec := runs.forProject(holder)
		rec.record(heldRun)
		close(running)
		select {
		case <-endRun:
			rec.finish(heldRun)
		case <-ctx.Done():
		}
		close(loopOver)
	})

	pair.ps.load()
	beta := servedOf(t, pair.ps, pair.beta)
	// A ticket in the state a run in flight has it, under the run the loop is going to hold.
	betaRun, betaTicket := runningTicket(t, beta.holder.current(), "in-flight-dddddddd")
	heldRun = betaRun
	pair.ps.watch()
	eventually(t, 3*time.Second, "beta having one run up", func() bool {
		return beta.holder.howManyRunsUp() == 1
	})
	betaQueue := filepath.Join(pair.beta, "tickets", "active")
	betaBefore := treeSnapshot(t, pair.beta)

	// Beta comes off the list.
	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n", pair.port, pair.alpha))
	res, err := pair.ps.reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(res.Faults) != 0 {
		t.Errorf("a project that left the list was reported as refused: %v", res.Faults)
	}

	// It is held and not served: it claims nothing new, and its loop is still running because a
	// run of it is.
	invalid := servedOf(t, pair.ps, pair.beta)
	if invalid.fault != nil {
		t.Errorf("a project that left the list was set aside with a fault: %v", invalid.fault)
	}
	for _, p := range pair.ps.serving() {
		if sameProject(p.dir, pair.beta) {
			t.Errorf("a project off the list is still served: %s", heldDirs(pair.ps))
		}
	}
	if !pair.ps.watched(pair.beta) {
		t.Errorf("beta's mailbox loop ended while %s was running", betaRun)
	}
	if _, err := os.Stat(betaTicket); err != nil {
		t.Errorf("the ticket of the run in flight moved: %v", err)
	}
	// The run still resolves to its own project, which is what its submissions need.
	if got, err := pair.ps.configForRun(betaRun); err != nil {
		t.Fatalf("configForRun for a run of the project that left the list: %v", err)
	} else if got.Mailbox.Active != betaQueue {
		t.Errorf("the run resolved to %s, want beta's queue %s", got.Mailbox.Active, betaQueue)
	}
	if !logs.has("warning:", "pending removal", "project "+pair.beta) {
		t.Errorf("nothing warned that %s came off the list with a run up; the log was:\n%s",
			pair.beta, strings.Join(logs.lines(), "\n"))
	}

	// A second reload says the same thing and does not start claiming again.
	if _, err := pair.ps.reload(); err != nil {
		t.Fatalf("reload while a removed project has a run up: %v", err)
	}
	if !pair.ps.watched(pair.beta) {
		t.Errorf("a reload ended the loop of a removed project that still has a run up")
	}

	// The run ends, and with it the loop - and the log says both halves, that the loop ended and
	// that nothing was deleted.
	close(endRun)
	select {
	case <-loopOver:
	case <-time.After(5 * time.Second):
		t.Fatalf("beta's mailbox loop did not return when its run ended")
	}
	eventually(t, 3*time.Second, "beta's watch ending with its last run", func() bool {
		return !pair.ps.watched(pair.beta)
	})
	if !logs.has("its last run is over", "project "+pair.beta) {
		t.Errorf("the loop ended without saying that the last run was over; the log was:\n%s",
			strings.Join(logs.lines(), "\n"))
	}
	if after := treeSnapshot(t, pair.beta); after != betaBefore {
		t.Errorf("a project coming off the machine's list changed its mailbox:\nbefore:\n%s\nafter:\n%s",
			betaBefore, after)
	}
}

// The way back from a removal: put the directory on the list again and the same project is
// watched again, on the same entry the server never forgot. It matters because the way back is the
// one a person who removed a project by mistake takes, and because the flag the removal sets is
// the only thing left behind - a resume that does not happen is a project listed and never polled.
func TestAProjectThatComesBackOnTheListIsWatchedAgain(t *testing.T) {
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	poll := newPolling()
	blockingMailboxLoop(t, poll)
	pair.ps.load()
	pair.ps.watch()
	betaQueue := filepath.Join(pair.beta, "tickets", "active")
	eventually(t, 3*time.Second, "beta's queue being polled", func() bool {
		return poll.count(betaQueue) >= 1
	})
	both := fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n", pair.port, pair.alpha, pair.beta)

	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n", pair.port, pair.alpha))
	if _, err := pair.ps.reload(); err != nil {
		t.Fatalf("reload that takes beta off: %v", err)
	}
	eventually(t, 3*time.Second, "beta's loop ending", func() bool { return !pair.ps.watched(pair.beta) })

	rewriteMachine(t, pair, both)
	res, err := pair.ps.reload()
	if err != nil {
		t.Fatalf("reload that puts beta back: %v", err)
	}
	if !slices.Contains(res.Watched, pair.beta) {
		t.Errorf("the reload that put %s back did not report taking it on: %v", pair.beta, res.Watched)
	}
	if p := pair.ps.find(pair.beta); p == nil || p.fault != nil {
		t.Fatalf("%s is not served again: %s", pair.beta, heldDirs(pair.ps))
	}
	pair.ps.watch()
	eventually(t, 3*time.Second, "beta's queue being polled again", func() bool {
		return poll.count(betaQueue) >= 2
	})
}

// The report half: `project list` marks the line of a project it cannot watch, says the fault on
// the same line, and leaves the file it read alone - the order and the comments a person wrote are
// theirs, and the mark is a fact about the machine right now.
func TestProjectListMarksAProjectItCannotWatchAndWritesNothingBack(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared-orc-agent")
	first := newProjectDir(t, root, "alpha")
	second := newProjectDir(t, root, "beta")
	projectFileWithDirs(t, first, "model-in-alpha", shared, "")
	projectFileWithDirs(t, second, "model-in-beta", shared, "")
	machine := projectTestMachine(t, "server:\n  port: 7\n  projects:\n    - "+first+"\n    - "+second+"\n")

	code, stdout, stderr := runCommand(t, "project", "list")
	if code != 0 {
		t.Fatalf("`project list` = %d: %s", code, stderr)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("`project list` printed %d lines, want two - one per project, in the order of the list:\n%s",
			len(lines), stdout)
	}
	if lines[0] != first {
		t.Errorf("the project the machine can watch is printed %q, want the path alone", lines[0])
	}
	if !strings.HasPrefix(lines[1], invalidMark+" "+second) {
		t.Errorf("the project it cannot watch is printed %q, want %q before its path", lines[1], invalidMark)
	}
	if !strings.Contains(lines[1], "docker.agentDir") || !strings.Contains(lines[1], shared) {
		t.Errorf("the marked line %q does not say the fault", lines[1])
	}

	// The file holds the two paths and no mark: a report is not an edit.
	body := readMachineConfig(t, machine)
	if strings.Contains(body, invalidMark) {
		t.Errorf("`project list` wrote the mark into the machine's config:\n%s", body)
	}
	if got := machineProjectLines(t, machine); len(got) != 2 || got[0] != first || got[1] != second {
		t.Errorf("the machine's list after a `project list` is %v, want %v", got, []string{first, second})
	}
}

// `project add` adds the directory and reports what the list it just made cannot be watched by,
// rather than refusing the add or saying nothing: the edit is done and correct, and the fault is
// the server's answer to a different question.
func TestProjectAddReportsTheProjectTheListCannotWatch(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared-orc-agent")
	first := newProjectDir(t, root, "alpha")
	second := newProjectDir(t, root, "beta")
	projectFileWithDirs(t, first, "model-in-alpha", shared, "")
	projectFileWithDirs(t, second, "model-in-beta", shared, "")
	machine := projectTestMachine(t, "server:\n  port: 7\n  projects:\n    - "+first+"\n")

	code, stdout, stderr := runCommand(t, "project", "add", second)
	if code != 0 {
		t.Fatalf("`project add` of a directory that joins the list is %d and %q, want 0; stderr %q",
			code, stdout, stderr)
	}
	if !strings.Contains(stdout, second) || !strings.Contains(stdout, "orc.ai project add: watching "+second) {
		t.Errorf("`project add` stdout %q, want the directory it added named", stdout)
	}
	if !strings.Contains(stderr, "warning:") || !strings.Contains(stderr, second) ||
		!strings.Contains(stderr, "docker.agentDir") {
		t.Errorf("`project add` said nothing about the project it added not being watchable; stderr %q", stderr)
	}

	// The list holds both, in order, unmarked.
	if got := machineProjectLines(t, machine); len(got) != 2 || got[0] != first || got[1] != second {
		t.Errorf("the machine's list after the add is %v, want %v", got, []string{first, second})
	}
}

// What the suppression beside that test is for. `add` makes a project's three mailbox directories
// and writes no config.yaml at all, so the entry most likely to come back from the re-walk unread is
// the one this command added a moment ago. Warning about it would mark a fresh directory as a project
// the machine refused, which is not what happened: nothing was refused, because there was no file to
// refuse. `project list` and the server say it once there is a file to say it about.
func TestProjectAddOfADirectoryWithNoConfigWarnsOfNothing(t *testing.T) {
	root := t.TempDir()
	listed := newProjectDir(t, root, "alpha")
	projectFileWithDirs(t, listed, "model-in-alpha", "", "")
	machine := projectTestMachine(t, "server:\n  port: 7\n  projects:\n    - "+listed+"\n")

	// A directory that exists and holds nothing: what `add` is asked to list most often.
	bare := newProjectDir(t, root, "fresh")
	code, stdout, stderr := runCommand(t, "project", "add", bare)
	if code != 0 {
		t.Fatalf("`project add` of a directory with no config is %d and %q; stderr %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "orc.ai project add: watching "+bare) {
		t.Errorf("`project add` stdout %q, want the directory it added named", stdout)
	}
	// Nothing warned. A directory with no config in it is not a project the machine refused - it is a
	// project whose file has not been written yet, which is the state `add` itself leaves most of the
	// directories it is asked to list in. `!` on a report means the machine would not take it; here
	// there is nothing for the machine to have taken or refused, and a mark on a fresh directory is a
	// person being told to mend a file the tool knows is not part of the command they just ran.
	if strings.Contains(stderr, "warning:") {
		t.Errorf("`project add` warned of the directory it added having no config to read; stderr %q", stderr)
	}
	// The mailbox it did make is the news, and it is said on stdout.
	if !strings.Contains(stdout, filepath.Join(bare, "tickets", "active")) {
		t.Errorf("`project add` did not say the mailbox it made under %s; stdout %q", bare, stdout)
	}
	if got := machineProjectLines(t, machine); len(got) != 2 || got[1] != bare {
		t.Errorf("the machine's list after the add is %v, want %v last", got, bare)
	}
}

// The other side of that suppression, and the reason it asks where a fault came from as well as what
// the entry holds: a name two listed directories share is decided before either directory's file is
// opened, so it reaches the report with no config in hand - which is exactly what the added
// directory looks like when it has not been written yet. Swallowed by the suppression, `project add`
// would list a second `beta` beside a `beta`, say nothing, and leave the refusal to be found in
// `project list` or in the server's log, by whoever least expects it. It is the fault of the set, and
// the set is the only thing this re-walk is here to ask about.
func TestProjectAddReportsTheNameAnotherListedProjectAlreadyHas(t *testing.T) {
	root := t.TempDir()
	first := newProjectDir(t, root, "beta")
	projectFileWithDirs(t, first, "model-in-beta", "", "")
	machine := projectTestMachine(t, "server:\n  port: 7\n  projects:\n    - "+first+"\n")

	// The second `beta`, under another parent, and with no config of its own - so that the directory
	// is the very shape the suppression was written for, and only the source of the fault tells the
	// two apart.
	second := newProjectDir(t, filepath.Join(root, "second"), "beta")
	code, stdout, stderr := runCommand(t, "project", "add", second)
	if code != 0 {
		t.Fatalf("`project add` of a directory whose name another project has is %d and %q; stderr %q",
			code, stdout, stderr)
	}
	if !strings.Contains(stderr, "warning:") || !strings.Contains(stderr, `called "beta"`) {
		t.Errorf("`project add` said nothing about the name the directory it added already had; stderr %q", stderr)
	}
	if !strings.Contains(stderr, second) {
		t.Errorf("the warning does not say which project carries the fault: %q", stderr)
	}
	// Listed, unmarked, and the fault said instead.
	if got := machineProjectLines(t, machine); len(got) != 2 || got[1] != second {
		t.Errorf("the machine's list after the add is %v, want %v last", got, second)
	}
	if body := readMachineConfig(t, machine); strings.Contains(body, invalidMark) {
		t.Errorf("`project add` wrote the mark into the machine's config:\n%s", body)
	}
	// And the report agrees, which is what `project list` will hold the entry to.
	if code, out, stderr := runCommand(t, "project", "list"); code != 0 {
		t.Fatalf("`project list` = %d: %s", code, stderr)
	} else if !strings.Contains(out, invalidMark+" "+second) {
		t.Errorf("`project list` does not mark the entry `add` warned about:\n%s", out)
	}
}

// `status -all` reports each project the machine's list holds, and a project it cannot watch is
// reported with the fault rather than being missing from the report: the question that gets asked
// of `status` is "what is not running", and a project that silently is not there is no answer.
func TestStatusAllReportsAProjectTheMachineDoesNotWatch(t *testing.T) {
	root := t.TempDir()
	// A directory that holds no config.yaml: the report is of the machine's list, and a command
	// run in some other project has no business being the one underfoot here.
	if err := os.MkdirAll(filepath.Join(root, "nowhere"), 0o755); err != nil {
		t.Fatalf("mkdir nowhere: %v", err)
	}
	t.Chdir(filepath.Join(root, "nowhere"))
	shared := filepath.Join(root, "shared-orc-agent")
	first := newProjectDir(t, root, "alpha")
	second := newProjectDir(t, root, "beta")
	projectFileWithDirs(t, first, "model-in-alpha", shared, "")
	projectFileWithDirs(t, second, "model-in-beta", shared, "")
	machine := projectTestMachine(t, "server:\n  port: 7\n  projects:\n    - "+first+"\n    - "+second+"\n")

	code, stdout, stderr := runCommand(t, "status", "-config", machine, "-all")
	if code != 0 {
		t.Fatalf("status -all = %d: %s", code, stderr)
	}
	block := statusBlock(t, stdout, second)
	if !strings.Contains(block, invalidMark) {
		t.Errorf("status -all does not mark the project it cannot watch:\n%s", block)
	}
	if !strings.Contains(block, "not served") || !strings.Contains(block, "docker.agentDir") {
		t.Errorf("status -all does not say why %s is not watched:\n%s", second, block)
	}
	// The project it can watch reports its buckets, markless.
	good := statusBlock(t, stdout, first)
	if strings.Contains(good, invalidMark) {
		t.Errorf("status -all marks the project it watches:\n%s", good)
	}
}

// statusBlock is the part of a -all report that speaks of one project: from its heading to the
// next project's heading, or the end. The report of a project that cannot be watched is one block,
// and the tests want to say things about that block and not about the other projects' rows.
func statusBlock(t *testing.T, out, dir string) string {
	t.Helper()

	var block []string
	started := false
	for _, line := range strings.Split(out, "\n") {
		if !started {
			if strings.Contains(line, dir) {
				started = true
				block = append(block, line)
			}
			continue
		}
		// A blank line is where -all puts one project's report from the next, so the block
		// this test speaks about ends there and says nothing about its neighbours.
		if strings.TrimSpace(line) == "" {
			break
		}
		block = append(block, line)
	}
	if !started {
		t.Fatalf("status -all never named %s:\n%s", dir, out)
	}
	return strings.Join(block, "\n")
}

// The order the two set-level faults are asked in is the machine's file's, and it is what decides
// who keeps a contested directory: the first entry to name one holds it. `-all` prints the project
// under foot first, which is a report's order and not the file's, so asking the questions of the
// report would mark whichever project a person happened to be standing in - and would let a
// directory that is a project only because somebody is standing in it, listed nowhere, take a claim
// out from under a project the machine does watch. Here all three projects name one agent
// directory, the list holds alpha and beta in that order, and the command is run in gamma.
func TestStatusAllMarksTheProjectTheListRefusesAndNotTheOneUnderFoot(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared-orc-agent")
	alpha := newProjectDir(t, root, "alpha")
	beta := newProjectDir(t, root, "beta")
	gamma := newProjectDir(t, root, "gamma")
	projectFileWithDirs(t, alpha, "model-in-alpha", shared, "")
	projectFileWithDirs(t, beta, "model-in-beta", shared, "")
	projectFileWithDirs(t, gamma, "model-in-gamma", shared, "")
	// Gamma has a queue with something in it, so its block is a report of a project rather
	// than a heading over nothing - which is what a project that is served but unlisted is.
	for _, dir := range []string{gamma + "/tickets/blocked", gamma + "/tickets/active", gamma + "/tickets/complete"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	body := "---\nid: waiting-in-gamma\nagent: coder\npriority: 5\n---\n\n## waiting-in-gamma\n"
	if err := os.WriteFile(filepath.Join(gamma, "tickets", "active", "waiting-in-gamma.md"), []byte(body), 0o644); err != nil {
		t.Fatalf("write gamma's ticket: %v", err)
	}
	projectTestMachine(t, "server:\n  port: 7\n  projects:\n    - "+alpha+"\n    - "+beta+"\n")
	t.Chdir(gamma)

	code, stdout, stderr := runCommand(t, "status", "-all")
	if code != 0 {
		t.Fatalf("status -all = %d: %s", code, stderr)
	}
	if strings.Index(stdout, gamma) > strings.Index(stdout, alpha) {
		t.Fatalf("the report does not put the project under foot first, so this test proves nothing:\n%s", stdout)
	}

	// The project the list holds first keeps the directory it named first, and is reported as
	// the served project it is.
	if a := statusBlock(t, stdout, alpha); strings.Contains(a, invalidMark) || strings.Contains(a, "not served") {
		t.Errorf("status -all marks the project the list holds first, which is the one that keeps %s:\n%s", shared, a)
	}
	// The project the list refuses is the later one, whoever it is standing beside.
	b := statusBlock(t, stdout, beta)
	if !strings.Contains(b, invalidMark) || !strings.Contains(b, "not served") {
		t.Errorf("status -all does not mark the project the list refuses:\n%s", b)
	}
	if !strings.Contains(b, shared) {
		t.Errorf("the marked block does not name the directory at issue:\n%s", b)
	}
	// And the project under foot is on no list, so no list refuses it: it claims nothing over
	// the projects a server is actually watching, and it is reported as the ordinary project it
	// is - tickets and all - rather than as a fault the command's own directory has caused.
	g := statusBlock(t, stdout, gamma)
	if strings.Contains(g, invalidMark) || strings.Contains(g, "not served") {
		t.Errorf("status -all marks the unlisted project under foot, and so reports the watched project that shares its directory as unserved:\n%s", g)
	}
	if !strings.Contains(g, "queued") {
		t.Errorf("the unlisted project under foot is not reported as a project with a queue:\n%s", g)
	}
}

// `status <project>` is how a person reaches the one project they think is broken, so the mark and
// the reason belong on its heading exactly as they belong on a block of `-all`: a heading there that
// reads the same as a watched project's is the silence this whole ticket exists to end. The reason is
// the same two answers, and the reading is of the list in the file's order, so naming one of two
// projects cannot change which of them lost a directory they share.
func TestStatusOfANamedProjectMarksItAndSaysWhyWhenTheMachineCannotServeIt(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared-orc-agent")
	first := newProjectDir(t, root, "alpha")
	second := newProjectDir(t, root, "beta")
	projectFileWithDirs(t, first, "model-in-alpha", shared, "")
	projectFileWithDirs(t, second, "model-in-beta", shared, "")
	machine := projectTestMachine(t, "server:\n  port: 7\n  projects:\n    - "+first+"\n    - "+second+"\n")

	// Standing in the project that kept the directory, so the marked one is the one a person has to
	// ask about by name - and so that a mark reaching the plain report would be this test's business
	// rather than another one's.
	t.Chdir(first)

	code, stdout, stderr := runCommand(t, "status", "-config", machine, "beta")
	if code != 0 {
		t.Fatalf("status beta = %d, want the report of a project the machine refuses to serve: %s", code, stderr)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("status beta printed:\n%s", stdout)
	}
	if want := "beta  " + second; !strings.HasPrefix(lines[0], invalidMark+" "+want) {
		t.Errorf("status beta is headed %q, want %q in front of %q", lines[0], invalidMark, want)
	}
	if !strings.Contains(lines[1], "not served") || !strings.Contains(lines[1], "docker.agentDir") ||
		!strings.Contains(lines[1], shared) {
		t.Errorf("the line under the heading is %q, want it to say the project is not served, naming "+
			"docker.agentDir and %s", lines[1], shared)
	}

	// The project that is served says nothing of the kind, and neither does a plain `status`: its
	// report holds no path at all, so it has nothing to mark and no reason to give for a project it
	// is serving. The file is written to by neither.
	for _, args := range [][]string{{"status", "-config", machine, "alpha"}, {"status", "-config", machine}} {
		code, stdout, stderr := runCommand(t, args...)
		if code != 0 {
			t.Fatalf("%v = %d: %s", args, code, stderr)
		}
		if strings.Contains(stdout, invalidMark) || strings.Contains(stdout, "not served") {
			t.Errorf("%v marks a project the machine serves:\n%s", args, stdout)
		}
	}
	if body := readMachineConfig(t, machine); strings.Contains(body, invalidMark) {
		t.Errorf("the mark has been written into the machine's config, where only a path belongs:\n%s", body)
	}
}

// A fault of the list is said in the list's voice. Two projects with one directory name is a fault of
// the machine's whole set rather than of one file, and it is found before the later project's file is
// opened - so a report that took its voice from the absence of a config in hand would say `cannot be
// read`, and send a person to open a file with nothing whatever wrong in it. A mark and a reason that
// lie are worse than the silence they replaced.
func TestStatusAllSaysAPartOfTheListIsNotServedRatherThanUnreadable(t *testing.T) {
	root := t.TempDir()
	left := newProjectDir(t, filepath.Join(root, "left"), "shared")
	right := newProjectDir(t, filepath.Join(root, "right"), "shared")
	projectFileWithDirs(t, left, "model-in-left", "", "")
	projectFileWithDirs(t, right, "model-in-right", "", "")
	projectTestMachine(t, "server:\n  port: 7\n  projects:\n    - "+left+"\n    - "+right+"\n")
	t.Chdir(root)

	code, stdout, stderr := runCommand(t, "status", "-all")
	if code != 0 {
		t.Fatalf("status -all = %d, want the report of a project the machine refuses to watch: %s", code, stderr)
	}
	block := statusBlock(t, stdout, right)
	if !strings.Contains(block, invalidMark) {
		t.Errorf("status -all does not mark the project with another project's name:\n%s", block)
	}
	if strings.Contains(block, "cannot be read") {
		t.Errorf("status -all calls a name another project has a fault of the project's own file:\n%s\n"+
			"that config reads perfectly well, and sending a person to it is worse than saying nothing", block)
	}
	if !strings.Contains(block, "not served") || !strings.Contains(block, "shared") {
		t.Errorf("status -all does not say the project is not served, or name the name it shares:\n%s", block)
	}

	// The project that kept the name is served, and says nothing of a fault.
	if keep := statusBlock(t, stdout, left); strings.Contains(keep, invalidMark) ||
		strings.Contains(keep, "not served") {
		t.Errorf("status -all marks the project whose name nobody else has:\n%s", keep)
	}
}

// howManyRunsUp is the count of the runs this holder's project has up, read for a test that has just
// put one up and cannot tell from the mailbox that the claim has been counted yet.
//
// It lives on the test side rather than with the holder because the holder has no use for it: whoever
// sets a project aside is told the count by `stopClaims` itself, which is the only decision production
// makes with it - see configHolder.stopClaims. A getter production never calls is a question production
// never asks, and the number it would answer with is the holder's own either way.
func (h *configHolder) howManyRunsUp() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runsUp
}

// A pending removal ends a mailbox loop with the last of the project's runs. Two of them are the
// case the one-run test cannot see: a count going down is not the count reaching zero, and a
// notice let off at the first of two endings ends a loop with a container of that project still
// running against this server - which is the one thing the pending removal promises not to do.
func TestARemovedProjectEndsItsLoopWithTheLastOfTwoRunsAndNotTheFirst(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	poll := newPolling()
	blockingMailboxLoop(t, poll)
	pair.ps.load()
	beta := servedOf(t, pair.ps, pair.beta)
	pair.ps.watch()
	betaQueue := filepath.Join(pair.beta, "tickets", "active")
	eventually(t, 3*time.Second, "beta's queue being polled", func() bool {
		return poll.count(betaQueue) >= 1
	})

	// Two runs up, recorded the way a claim records them: on the project's own recorder, which
	// is the only thing that knows the project has anything running. The run map beside it is the
	// server's business and nothing here asks it a question; the holder's count is what a pending
	// removal reads.
	rec := newRunMap().forProject(beta.holder)
	rec.record("run-one")
	rec.record("run-two")

	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n", pair.port, pair.alpha))
	if _, err := pair.ps.reload(); err != nil {
		t.Fatalf("reload that takes beta off: %v", err)
	}
	if !logs.has("pending removal", "2 run(s) are up") {
		t.Errorf("the pending removal did not say it had two runs up; the log was:\n%s",
			strings.Join(logs.lines(), "\n"))
	}

	// The first run ends. Nothing is idle yet, so nothing ends.
	rec.finish("run-one")
	eventually(t, 3*time.Second, "one run of the removed project being over", func() bool {
		return beta.holder.howManyRunsUp() == 1
	})
	// A settle, because the wrong answer is asynchronous: the notice would cancel the loop and
	// the loop would report its own ending, and both in less time than an assertion takes to make
	// if it only looks.
	time.Sleep(250 * time.Millisecond)
	if !pair.ps.watched(pair.beta) {
		t.Errorf("beta's mailbox loop ended with the first of its two runs over")
	}
	if logs.has("its last run is over") {
		t.Errorf("the loop of a project with a run still up said it had ended; the log was:\n%s",
			strings.Join(logs.lines(), "\n"))
	}

	// The last one ends, and it ends with it.
	rec.finish("run-two")
	eventually(t, 3*time.Second, "beta's watch ending with its last run", func() bool {
		return !pair.ps.watched(pair.beta)
	})
	if !logs.has("its last run is over", "project "+pair.beta) {
		t.Errorf("the last run ended without the loop saying so; the log was:\n%s",
			strings.Join(logs.lines(), "\n"))
	}
}

// The way back from a removal has to leave the project working, and one flag is not the only thing
// a removal leaves set: the notice armed for the last run is armed against the loop. A run that
// stood when the project came off the list is still standing when it goes back on, and it ends
// whenever the agent in it gets there - which may be long after the project is served again. Left
// armed, that run ends the loop of a project this server has just taken on, and a served, unmarked
// project that nothing polls is the exact fault this whole file exists to make impossible.
func TestARestoredProjectIsNotEndedByARunThatStoodWhenItWasRemoved(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	poll := newPolling()
	blockingMailboxLoop(t, poll)
	pair.ps.load()
	beta := servedOf(t, pair.ps, pair.beta)
	pair.ps.watch()
	betaQueue := filepath.Join(pair.beta, "tickets", "active")
	eventually(t, 3*time.Second, "beta's queue being polled", func() bool {
		return poll.count(betaQueue) >= 1
	})

	rec := newRunMap().forProject(beta.holder)
	rec.record("the-run-that-outlives-the-removal")

	only := fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n", pair.port, pair.alpha)
	both := fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n", pair.port, pair.alpha, pair.beta)
	rewriteMachine(t, pair, only)
	if _, err := pair.ps.reload(); err != nil {
		t.Fatalf("reload that takes beta off: %v", err)
	}
	rewriteMachine(t, pair, both)
	res, err := pair.ps.reload()
	if err != nil {
		t.Fatalf("reload that puts beta back: %v", err)
	}
	if !slices.Contains(res.Watched, pair.beta) {
		t.Fatalf("the reload that put beta back did not say it took it on again: %v", res.Watched)
	}

	// The run that stood through the removal is over now, some time after the project came back.
	rec.finish("the-run-that-outlives-the-removal")
	eventually(t, 3*time.Second, "that run being over", func() bool {
		return beta.holder.howManyRunsUp() == 0
	})
	// The settle is the assertion: nothing is supposed to happen.
	time.Sleep(250 * time.Millisecond)
	if !pair.ps.watched(pair.beta) {
		t.Errorf("a run that predated the removal ended the mailbox loop of the project that came back on the list: %s",
			heldDirs(pair.ps))
	}
	if logs.has("its last run is over") {
		t.Errorf("the restored project's loop said it had ended with a run; the log was:\n%s",
			strings.Join(logs.lines(), "\n"))
	}
	// The watch is still the one this project has had since it was first watched: it was never
	// ended, so nothing had to start a second loop on the queue, and the project is no longer
	// flagged as one that claims nothing.
	if got := poll.count(betaQueue); got != 1 {
		t.Errorf("beta's queue has been taken on by %d loops, want the one it started with: %s",
			got, heldDirs(pair.ps))
	}
	if beta.holder.claimsStopped() {
		t.Errorf("beta is back on the list and still flagged as claiming nothing")
	}
}

// The window a removal opens between cancelling a loop and that loop actually returning, when the
// loop is blocked in a poll that cannot be interrupted. If the project is put back on the list
// inside it, the reload finds the watch still up and starts nothing - correctly, since starting a
// second loop on one queue is the fault the watch flag exists to prevent - and then the old loop
// returns and would leave a served project with nothing polling it. So the returning loop hands
// the watch over, and whoever is on the list when it does is watched.
func TestAProjectPutBackOnTheListAsItsLoopWasEndingIsWatchedAgain(t *testing.T) {
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	// A poll that says when it was entered, and when it has been told to leave and is standing on
	// its way out. That second moment is the window, and it stays open until the test shuts it.
	entered := make(chan string, 8)
	leaving := make(chan string, 8)
	release := make(chan struct{})
	stubMailboxLoop(t, func(ctx context.Context, _ *configHolder, root string, _ *submissions, _ *runMap) {
		entered <- root
		<-ctx.Done()
		leaving <- root
		<-release
	})

	pair.ps.load()
	pair.ps.watch()
	only := fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n", pair.port, pair.alpha)
	both := fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n", pair.port, pair.alpha, pair.beta)

	for _, dir := range []string{pair.alpha, pair.beta} {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s's mailbox loop never started", dir)
		}
	}

	// Take it off the list with nothing running: its loop is cancelled, and it is on its way out
	// but not out - the stub is standing between the cancel and the loop's own ending.
	rewriteMachine(t, pair, only)
	if _, err := pair.ps.reload(); err != nil {
		t.Fatalf("reload that takes beta off: %v", err)
	}
	select {
	case <-leaving:
	case <-time.After(3 * time.Second):
		t.Fatalf("beta's loop never noticed it had been cancelled")
	}

	// Back on the list while that loop is still in the window. The reload cannot start another
	// one: the watch is held, and two loops on one queue is what the held watch says no to.
	rewriteMachine(t, pair, both)
	res, err := pair.ps.reload()
	if err != nil {
		t.Fatalf("reload that puts beta back: %v", err)
	}
	if !slices.Contains(res.Watched, pair.beta) {
		t.Fatalf("the reload that put beta back did not say it took it on again: %v", res.Watched)
	}
	if !pair.ps.watched(pair.beta) {
		t.Fatalf("the restored project is not watched while its old loop is on its way out: %s", heldDirs(pair.ps))
	}

	// The old loop returns. From here the project has to be polled again, by whichever loop is
	// the one holding the watch now.
	close(release)
	eventually(t, 3*time.Second, "beta's queue being polled after its old loop returned", func() bool {
		for {
			select {
			case root := <-entered:
				if sameProject(filepath.Dir(filepath.Dir(root)), pair.beta) {
					return true
				}
			default:
				return false
			}
		}
	})
	if !pair.ps.watched(pair.beta) {
		t.Errorf("beta is on the list and served, and holds no watch: %s", heldDirs(pair.ps))
	}
}

// A project that has come off the list with a run of its own still up is still holding its
// containers' agent directory: that run is mounting the files that were written there, and the
// entry is on the server's list because its submissions still have to find their tickets. So a
// newcomer that names that directory is refused in the same reload, rather than having its own
// mcp.json written under a run that is reading someone else's. The claim is what the server holds
// while the removal has something to hold it for - see the test beside this one for the moment it
// stops, which is the moment the run is over.
func TestAProjectOffTheListStillHoldsItsOwnDirectoriesAgainstANewcomer(t *testing.T) {
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	blockingMailboxLoop(t, newPolling())
	pair.ps.load()
	beta := servedOf(t, pair.ps, pair.beta)
	pair.ps.watch()

	// One run up, recorded the way a claim records it, so that the hold below is the hold the
	// reasoning above is about: a container of beta's mounting beta's agent directory.
	rec := newRunMap().forProject(beta.holder)
	rec.record("the-run-that-outlives-the-removal")

	// Beta comes off the list. Its run is up, so its loop goes on turning and its entry stays.
	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n", pair.port, pair.alpha))
	if _, err := pair.ps.reload(); err != nil {
		t.Fatalf("reload that takes beta off: %v", err)
	}
	if !beta.holder.claimsStopped() || beta.holder.howManyRunsUp() != 1 {
		t.Fatalf("beta is not a pending removal with one run up: stopped=%v runs=%d",
			beta.holder.claimsStopped(), beta.holder.howManyRunsUp())
	}
	if p := pair.ps.find(pair.beta); p == nil || p.fault != nil {
		t.Fatalf("the project that came off the list is not held as a pending removal: %s", heldDirs(pair.ps))
	}

	// Gamma joins the list wanting the agent directory the removed project named - which is
	// where a newcomer would write its own agent files over a project the server has not
	// finished with.
	gamma := newProjectDir(t, pair.root, "gamma")
	projectFileWithDirs(t, gamma, "model-in-gamma", filepath.Join(pair.beta, "orc-agent"), "")
	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n",
		pair.port, pair.alpha, gamma))
	res, err := pair.ps.reload()
	if err != nil {
		t.Fatalf("reload that adds a newcomer wanting a removed project's directory: %v", err)
	}
	if len(res.Faults) != 1 || !sameProject(res.Faults[0].Project, gamma) {
		t.Errorf("the newcomer that wants a removed project's agent directory was not refused: %v (%s)",
			res.Faults, heldDirs(pair.ps))
	}
	if got := invalidOf(t, pair.ps, gamma); !strings.Contains(got.fault.Error(), pair.beta) {
		t.Errorf("the fault on %s does not say whose directory it took: %v", gamma, got.fault)
	}
	// The project the list still holds is untouched by any of this.
	if p := pair.ps.find(pair.alpha); p == nil || p.fault != nil {
		t.Errorf("the project still on the list was unseated by the newcomer: %s", heldDirs(pair.ps))
	}
}

// The other half of the same claim, and the half the test above cannot see because its run never
// ends: a removal that has settled holds nothing. Once the last of the project's runs is over there
// is no container of it mounting anything, and the claim has outlived the only thing it was taken
// for. Keeping it would refuse a newcomer with a sentence telling the person to take the other
// project off the list with `orc.ai project remove` - which they have already done, and which now
// refuses to help them - and a server that runs for days would go on refusing a directory for the
// sake of a container that stopped on the first day.
//
// Both halves of the claim are given up at once, so the newcomer here is the awkward one of the
// review: a directory named `beta` under another parent, wanting the agent directory of the beta
// that came off the list. Neither the name nor the directory is anyone's to refuse it for now.
func TestAProjectOffTheListThatHasSettledHandsItsDirectoriesToTheNextProject(t *testing.T) {
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	blockingMailboxLoop(t, newPolling())
	pair.ps.load()
	beta := servedOf(t, pair.ps, pair.beta)
	rec := newRunMap().forProject(beta.holder)
	rec.record("the-run-that-ends")
	pair.ps.watch()

	// Beta comes off the list with a run up, so its claim is held at that moment - the assertion
	// the test beside this one makes of the same instant.
	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n", pair.port, pair.alpha))
	if _, err := pair.ps.reload(); err != nil {
		t.Fatalf("reload that takes beta off: %v", err)
	}

	// And then the run is over, which is the removal settling.
	rec.finish("the-run-that-ends")
	eventually(t, 3*time.Second, "beta's mailbox loop ending with its last run", func() bool {
		return !pair.ps.watched(pair.beta)
	})
	if p := pair.ps.find(pair.beta); p == nil {
		t.Fatalf("the settled removal was forgotten, and its run has nowhere to submit to: %s", heldDirs(pair.ps))
	}

	// A second beta, under another parent, wanting the agent directory the first one named.
	second := newProjectDir(t, filepath.Join(pair.root, "second"), "beta")
	projectFileWithDirs(t, second, "model-in-second-beta", filepath.Join(pair.beta, "orc-agent"), "")
	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n",
		pair.port, pair.alpha, second))
	res, err := pair.ps.reload()
	if err != nil {
		t.Fatalf("reload that adds the second beta: %v", err)
	}
	if len(res.Faults) != 0 {
		t.Errorf("a settled removal still refused a newcomer for its directory and its name: %v (%s)",
			res.Faults, heldDirs(pair.ps))
	}
	if !slices.Contains(res.Watched, second) {
		t.Errorf("the newcomer was not taken on: watched %v, faults %v", res.Watched, res.Faults)
	}
	// Taken on means polled, not merely listed. `servedOf` is the assertion that the newcomer is
	// held with no fault on it, and the watch is what a claim given up for the right reason has to
	// end in. The settled project keeps its entry either way - see the check above - so a submission
	// from a run of it that was already away still finds its ticket.
	servedOf(t, pair.ps, second)
	if !pair.ps.watched(second) {
		t.Errorf("the newcomer was taken on and never polled: %s", heldDirs(pair.ps))
	}
}

// What "claims nothing" means at the queue itself. The loop is stopped from ticking at all while a
// project is off the list, but a removal can land in the middle of a walk that is already going,
// and the walk is what touches tickets: it stamps a claim, moves a finished run, and - for a
// ticket whose agent the config no longer names - renames it into the blocked directory for reasons
// of its own that have nothing to do with the machine's list. The promise a removal makes is that
// the mailbox under it is left exactly as it stands, so the walk asks whether it still has a
// project before every ticket, above those moves and not below them.
func TestARemovedProjectMidWalkLeavesEvenTheTicketsTheWalkWouldHaveMoved(t *testing.T) {
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})
	// aaa is the ticket this walk gets as far as the container for, and bbb the one behind it
	// whose agent no config names - the ticket a walk moves out of active whatever the machine's
	// list says, and the one a removal has to leave where it is.
	first := queuedTask(t, active, "aaa-planned-11112222", "coder")
	unnamed := queuedTask(t, active, "bbb-unnamed-33334444", "nobody-in-the-config")

	holder := holderOf(cfg)
	m := newFakeMachine()
	m.ignoreWhatItHolds = true
	m.install(t)

	// The container is the moment the machine's list moves: the refusal is the daemon's, and the
	// walk goes on to the next ticket - which is where it learns it has no project any more.
	reached := make(chan struct{}, 1)
	m.setCreateRefusal(func(docker.ContainerSpec) error {
		holder.stopClaims()
		select {
		case reached <- struct{}{}:
		default:
		}
		return errors.New("no daemon behind this test")
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveMailbox(ctx, holder, active, newSubmissions(), nil, nil)

	select {
	case <-reached:
	case <-time.After(15 * time.Second):
		t.Fatalf("the walk never asked for a container, so this test never had a walk to interrupt")
	}
	// The wrong answer happens in the rest of this same walk, in microseconds; the settle is for
	// the ticks behind it.
	time.Sleep(200 * time.Millisecond)

	if names := taskNames(active, "aaa-planned-11112222"); len(names) != 1 || names[0] != first {
		t.Errorf("the ticket this walk was starting is now %v, want the bare file it was: %v", names, first)
	}
	if names := taskNames(active, "bbb-unnamed-33334444"); len(names) != 1 || names[0] != unnamed {
		t.Errorf("the ticket behind it was moved by a walk that claimed nothing: %v, want %s", names, unnamed)
	}
	if entries, err := os.ReadDir(blocked); err == nil && len(entries) != 0 {
		var got []string
		for _, e := range entries {
			got = append(got, e.Name())
		}
		t.Errorf("a walk of a project that has come off the list left %v in %s, want it empty", got, blocked)
	}
}

// The way back onto the list is a directory coming back, and what else changed in the meantime is
// not part of it. A project whose own file went bad while it was off the list is the awkward case:
// its reload is refused, and the rule a refused reload answers with is that the project keeps the
// config it loaded with - not that it stops being watched. A reload that reported the fault and
// then moved on would leave a directory the machine's list holds, unmarked, with no loop: the
// fault would be said once and the project would be silently unserved from then on, which is what
// `status -all` and `project list` are supposed to make impossible to have.
func TestARestoredProjectIsClaimedFromEvenWhenItsOwnFileStillWillNotRead(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	poll := newPolling()
	blockingMailboxLoop(t, poll)
	pair.ps.load()
	beta := servedOf(t, pair.ps, pair.beta)
	pair.ps.watch()
	betaQueue := filepath.Join(pair.beta, "tickets", "active")
	eventually(t, 3*time.Second, "beta's queue being polled", func() bool {
		return poll.count(betaQueue) >= 1
	})

	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n", pair.port, pair.alpha))
	if _, err := pair.ps.reload(); err != nil {
		t.Fatalf("reload that takes beta off: %v", err)
	}
	// The file goes bad while the project is off the list, which is when a person editing it has
	// nothing telling them the server disagrees.
	bad := "mailbox: [this, is, not, a, mapping]\n"
	if err := os.WriteFile(filepath.Join(pair.beta, projectConfigName), []byte(bad), 0o644); err != nil {
		t.Fatalf("write %s: %v", filepath.Join(pair.beta, projectConfigName), err)
	}

	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n", pair.port, pair.alpha, pair.beta))
	res, err := pair.ps.reload()
	if err != nil {
		t.Fatalf("reload that puts beta back: %v", err)
	}
	if !slices.Contains(res.Watched, pair.beta) {
		t.Errorf("the reload that put beta back did not say it took it on again: %v (%s)", res.Watched, heldDirs(pair.ps))
	}
	faulted := false
	for _, f := range res.Faults {
		if sameProject(f.Project, pair.beta) {
			faulted = true
		}
	}
	if !faulted {
		t.Errorf("the reload did not say what is wrong with beta's own file: %v", res.Faults)
	}
	if !pair.ps.watched(pair.beta) {
		t.Errorf("beta is on the list, and nothing holds its watch: %s", heldDirs(pair.ps))
	}
	if beta.holder.claimsStopped() {
		t.Errorf("beta is back on the list and still flagged as claiming nothing")
	}
	if p := pair.ps.find(pair.beta); p.fault != nil {
		t.Errorf("a project the server serves is marked with a fault, which is what a refused reload is not: %v", p.fault)
	}
	// The config it serves is the one it loaded with, which is what a refused reload keeps.
	if got := beta.holder.current().Mailbox.Active; !sameProject(got, betaQueue) {
		t.Errorf("beta serves %s after a refused reload, want the queue it loaded with", got)
	}
	if !logs.has("back on the machine's list") {
		t.Errorf("the restore was not said in the log; the log was:\n%s", strings.Join(logs.lines(), "\n"))
	}
}

// The two readings a mailbox tick makes of "my project is off the list" are two moments, and this
// is the other one from the walk's. Here the removal landed before the tick started work, so what
// must not happen is the work itself: the queue is not listed, the gates are not asked for room,
// and the daemon is not asked what is up. The walk's reading cannot stand in for this one, because
// by the time a walk is running the tick has already counted the machine; this one cannot stand in
// for the walk's, which is what
// TestARemovedProjectMidWalkLeavesEvenTheTicketsTheWalkWouldHaveMoved holds. Taking either out
// leaves the other test passing, which is why both are written down.
//
// The daemon's count is what the assertion reads, because it is the one thing a stopped tick
// demonstrably does not do: it is asked on every tick that has a slot to look for, and it is the
// last thing asked before a walk begins. Asking it is also how the test knows a tick ran at all -
// the first half waits for the count to climb, so the freeze in the second half is a fact about the
// removal and not about a loop that stopped waking for a reason of its own. A ticket is planted
// afterwards for the other half of the promise: a live loop would have taken it on its next tick,
// and a removed project's queue is not even listed.
func TestARemovedProjectAsksForNoCountOnTheTicksItStillWakesFor(t *testing.T) {
	cfg, active, _ := queuedCfg(t, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 2},
	})

	holder := holderOf(cfg)
	m := newFakeMachine()
	m.install(t)
	// A run that goes on until the test ends it, rather than one handed to a docker daemon that is
	// not here. It is only ever reached by the second half failing.
	m.holdRuns(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveMailbox(ctx, holder, active, newSubmissions(), nil, nil)

	eventually(t, 15*time.Second, "a live tick asking the machine what is up", func() bool {
		return m.countsMade() >= 2
	})
	asked := m.countsMade()

	holder.stopClaims()

	// Planting the ticket behind the removal is what keeps the two halves apart: the live half above
	// never had a claim to make, so everything the second half finds - or does not find - is the
	// removal's.
	ticket := queuedTaskPrio(t, active, "aaa-untouched-11112222", "coder", 5, time.Now().Add(-time.Minute))

	// The loop goes on waking: a removed project's loop is kept alive by the runs it has up, and
	// this bare loop has no watch to end it, so it ticks until the context does. What it must stop
	// doing on each waking is asking anything of the queue or of the machine. The wait is some thirty
	// of these 10ms ticks.
	time.Sleep(300 * time.Millisecond)
	if got := m.countsMade(); got != asked {
		t.Errorf("a project off the list asked the machine what is up %d more time(s): the tick is supposed to stop before the count, not at the claim",
			got-asked)
	}
	if got := m.up(); got != 0 {
		t.Errorf("the project that came off the list put a container on the machine: %d up, want none", got)
	}
	if names := taskNames(active, "aaa-untouched-11112222"); len(names) != 1 || names[0] != ticket {
		t.Errorf("the ticket of a project off the list is now %v, want the bare file it was: %s", names, ticket)
	}
}

// A project that comes off the machine's list leaves the rotation as well as the watch list, and a
// solo naming it ends there. The two tickets meet at this one point: a removal leaves the project's
// mailbox exactly as it stands, so its queue goes on answering "do you have anything claimable" yes
// for as long as this server runs, to anyone who asks it, while nothing ever asks it. A queue in that
// state holds first pick for ever - the round cannot close over a queue that neither spends its look
// nor claims - so every project still being polled waits on a mailbox nobody reads, which is the one
// thing the rotation exists to prevent. Before a removal could happen with the server going on there
// was no such state to leave, and the rotation had no way out of it: watch was called at the loop
// starting and nowhere else.
func TestARemovedProjectLeavesTheRotationAndTheSoloThatNamedIt(t *testing.T) {
	logs := captureLog(t)
	pair := newServedPair(t, "mailbox:\n  poll: 10ms\n")
	blockingMailboxLoop(t, newPolling())
	pair.ps.load()
	pair.ps.watch()
	for _, dir := range []string{pair.alpha, pair.beta} {
		if !pair.ps.turns.watched(dir) {
			t.Fatalf("%s is not in the rotation, so this says nothing about a project leaving it", dir)
		}
	}

	// A solo naming the project that is about to go, because that is the case with nothing else to
	// end it: what ends a solo is its own queue's scan saying it has run out, and a queue whose loop
	// has ended runs no scan. Left alone it holds the machine for good.
	pair.ps.turns.soloOn(pair.beta)
	if _, on := pair.ps.turns.soloState(); !on {
		t.Fatal("the solo did not go on, so this says nothing about a project leaving under one")
	}

	rewriteMachine(t, pair, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n", pair.port, pair.alpha))
	if _, err := pair.ps.reload(); err != nil {
		t.Fatalf("reload that takes beta off: %v", err)
	}

	if pair.ps.turns.watched(pair.beta) {
		t.Error("beta is in the rotation after coming off the list, so its queue holds first pick with nothing polling it")
	}
	if _, on := pair.ps.turns.soloState(); on {
		t.Error("the solo still names a project nothing watches, and nothing ever will again")
	}
	if !logs.has("solo: over", "taken off the machine's list") {
		t.Errorf("the solo that went with its project said nothing; the log was:\n%s",
			strings.Join(logs.lines(), "\n"))
	}
	// alpha is what all of this was for: one queue left is a queue with the pick, and the removal of
	// another project must not have cost it the running of its own tickets.
	if !pair.ps.turns.nextIs(pair.alpha) {
		t.Error("the one project left was told to wait")
	}
}
