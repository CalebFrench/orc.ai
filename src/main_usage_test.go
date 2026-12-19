// These tests are the dispatch's answers to the lines that name no command: the
// bare run, a run that stops after its flags, a command word stuck behind its
// flags, the command word `serve` itself, and a word that is no command at all.
//
// Each line is run in a second copy of this test binary rather than in process.
// What is under test is which path a line takes and what it leaves behind - the
// port, the generated agent files, a ticket still sitting in the mailbox - and the
// regression these tests exist for is a line that starts the server and never
// comes back. Called in process, that line blocks in srv.Serve: the witnesses
// below are never reached, the test binary is itself an MCP server polling a
// fixture mailbox, and the run ends ten minutes later on the package timeout with
// nothing said about the port. Out here the parent puts a deadline on the line,
// reads the witnesses while it is still up, and gets the code the line ended with
// - including the code of a line that ends in the flag package's own os.Exit,
// which in process would take the whole binary down with it.
package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/CalebFrench/task"
)

// serveTicketID is the queued ticket the fixture leaves: an id that starts with
// the command word, so a line that read `serve` as a task reference has something
// to be caught reading, and something to be caught claiming.
//
// It waits on holdOpenID rather than on nothing, which is what makes the fixture
// safe as well as readable: the poll never claims a ticket whose depends-on is not
// in the complete directory, and the ticket it waits on sits in blocked, where the
// poll never looks. So the server a regressed test starts walks this mailbox, finds
// this ticket unclaimable, and never asks Docker for a container: the witness stays
// a file that should not have moved, never a run plan.
const (
	serveTicketID = "serve-a-task-9f8e7d6c"
	holdOpenID    = "held-open-for-the-usage-tests-1a2b3c4d"
)

// What the child half is told: the command line to run, as one JSON array so no
// word has to survive a second round of splitting, and the fixture directory to
// run it in - which is what makes a relative -config, the ./orc-agent a server
// writes its files into and the mailbox in the config mean the same thing on both
// sides of the exec.
const (
	usageChildArgsEnv = "ORC_USAGE_CHILD_ARGS"
	usageChildRootEnv = "ORC_USAGE_CHILD_ROOT"

	// usageChildTest is the child half below, named here so the -test.run pattern
	// that picks it out of this binary is anchored on both ends and cannot pick up
	// one of the tests above with a similar name.
	usageChildTest = "TestUsageChildHelper"
)

// childDeadline is how long a command line gets to come back before the parent
// calls it a server and stops it. Every line here answers in well under a second;
// the only one that does not is one that went into serve, and its witnesses are
// read the moment this runs out rather than at the package timeout ten minutes on.
const childDeadline = 45 * time.Second

// usageMailbox is one test mailbox a command line can be pointed at, and the
// sibling of newApproveMailbox in main_test.go: its own working directory, a
// config file to name with -config, and that config as loadConfig hands it over,
// with the mailbox directories absolute and inside the directory. Two things are
// added because the tests here ask about a server rather than about approve: a
// port nothing else holds, named in the machine's config - the port is the server's
// setting, so a project's file may not say it - so a test can say the line under
// test left it alone, and one queued ticket in the active directory.
//
// The port, the default agent directory (./orc-agent, so under that same root) a
// server writes its two generated files into as it comes up, and that ticket are
// the three witnesses of a run that served when it was not asked to.
type usageMailbox struct {
	cfg     *OrcAiConfig
	cfgPath string
	port    int
	root    string

	// before is the tree as newUsageMailbox left it, for assertServedNothing to
	// compare the run's doing against.
	before string
}

func newUsageMailbox(t *testing.T) usageMailbox {
	t.Helper()

	root := t.TempDir()
	t.Chdir(root)

	const body = `agents:
  coder:
    provider: fake
    model: fake-model
`
	cfgPath := "config.yaml"
	port := freePort(t)
	// The port is the server's setting, so the machine's layer is what names it: a
	// project's file that does is refused.
	writeGlobal(t, fmt.Sprintf("server:\n  port: %d\n", port))
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if int(cfg.Server.Port) != port {
		t.Fatalf("the fixture's config says port %d, want %d", cfg.Server.Port, port)
	}

	writeTask(t, cfg.Mailbox.Active,
		task.Header{ID: serveTicketID, Agent: "coder", Priority: 5, DependsOn: []string{holdOpenID}},
		"# "+serveTicketID+"\n")
	writeTask(t, cfg.Mailbox.Blocked,
		task.Header{ID: holdOpenID, Agent: "coder", Priority: 5},
		"# "+holdOpenID+"\n")

	return usageMailbox{cfg: cfg, cfgPath: cfgPath, port: port, root: root, before: treeOf(t, root)}
}

// freePort answers a port nothing is holding right now, for a test that wants to
// name one in a config and then check that the line under test left it alone. The
// kernel's ephemeral range is out of reach: server.port is an int16, so the scan
// has to stay under 32768 and takes the first number that binds and unbinds.
//
// It starts somewhere in that range chosen by process id, so two suites running on
// one machine do not settle on the same port and read each other's holding of it
// as "the run under test bound it".
func freePort(t *testing.T) int {
	t.Helper()

	first := 20000 + os.Getpid()%2000
	for port := first; port < first+200; port++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue
		}
		if err := ln.Close(); err != nil {
			t.Fatalf("close the probe listener on %d: %v", port, err)
		}
		return port
	}
	t.Fatal("no free port below 32768 to name in a config")
	return 0
}

// treeOf lists every path under root, sorted and relative, so a test can say what
// a run left behind is exactly what it found. Serving would add to it: the agent
// directory with mcp.json and models.json, a claimed ticket renamed to .wip,
// anything else a server writes on its way up.
func treeOf(t *testing.T, root string) string {
	t.Helper()

	var paths []string
	err := filepath.Walk(root, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel != "." {
			paths = append(paths, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	sort.Strings(paths)
	return strings.Join(paths, "\n")
}

// childLine is what one command line came back with.
type childLine struct {
	// code is the exit code the line ended with, or -1 if it never ended and the
	// parent stopped it.
	code   int
	stdout string
	stderr string

	// returned is false for a line still running at the deadline, which for this
	// dispatch can only mean it went into serve.
	returned bool

	// heldPort is what the port witness said at the moment the parent gave up on
	// the line - the only moment that answer means anything, since after the kill
	// the kernel hands the number back. Unset for a line that came back, which
	// assertServedNothing checks for itself.
	heldPort bool
}

// runLine runs one command line in a child copy of this test binary, in the
// fixture's directory, and waits childDeadline for it to finish.
func (m usageMailbox) runLine(t *testing.T, args ...string) childLine {
	t.Helper()

	line, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("encode the command line %v for the child: %v", args, err)
	}

	// The two streams go to files rather than pipes, which is what runCommand does
	// for the same reason: a pipe nobody is reading fills, and a line that has
	// started a server has a log to write. Files also let the parent read what is
	// there the moment it gives up on the child, with no copying goroutine in the
	// way of it.
	dir := t.TempDir()
	outPath, errPath := filepath.Join(dir, "stdout"), filepath.Join(dir, "stderr")
	out, err := os.Create(outPath)
	if err != nil {
		t.Fatalf("create the stdout capture: %v", err)
	}
	errf, err := os.Create(errPath)
	if err != nil {
		t.Fatalf("create the stderr capture: %v", err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^"+usageChildTest+"$", "-test.timeout=2m")
	cmd.Env = append(os.Environ(),
		usageChildArgsEnv+"="+string(line),
		usageChildRootEnv+"="+m.root)
	cmd.Stdout, cmd.Stderr = out, errf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start a child on %v: %v", args, err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var (
		got     childLine
		heldNow bool
	)
	select {
	case <-done:
		got.returned = true
		got.code = cmd.ProcessState.ExitCode()
	case <-time.After(childDeadline):
		// Still up, so read the witnesses that need a live process before stopping
		// it. The rest - the tree, the ticket - are read afterwards like every
		// other test's, and they are what says whether this line wrote anything.
		heldNow = !m.portFree()
		_ = cmd.Process.Kill()
		<-done
	}

	// Closed before the read, so what is on disk is all there was.
	if err := out.Close(); err != nil {
		t.Fatalf("close the stdout capture: %v", err)
	}
	if err := errf.Close(); err != nil {
		t.Fatalf("close the stderr capture: %v", err)
	}
	got.stdout, got.stderr = readCapture(t, outPath), readCapture(t, errPath)
	got.heldPort = heldNow
	return got
}

// TestUsageChildHelper is the child half of every command line in this file: with
// ORC_USAGE_CHILD_ARGS set it moves to the fixture the parent made, runs the line
// through the same dispatch main calls, and ends the process with the code that
// came back. Run on its own - by `go test ./...`, or by a person - it is skipped.
//
// The code goes out by way of os.Exit rather than a t.Errorf because it is the
// code that is being tested: a line that ends in the flag package's own os.Exit,
// `serve -h` among them, ends this process on the spot with the code a terminal
// would see. In process that same line ends the whole test binary. The parent
// reads the two streams off files, so this prints nothing of its own.
func TestUsageChildHelper(t *testing.T) {
	line := os.Getenv(usageChildArgsEnv)
	if line == "" {
		t.Skip("the child half of the command lines in this file, run with " + usageChildArgsEnv + " set")
	}
	var args []string
	if err := json.Unmarshal([]byte(line), &args); err != nil {
		t.Fatalf("%s = %q: %v", usageChildArgsEnv, line, err)
	}
	root := os.Getenv(usageChildRootEnv)
	if root == "" {
		t.Fatalf("%s is not set: the child has to run in the parent's fixture, or its"+
			" relative config path and its ./orc-agent mean somewhere else", usageChildRootEnv)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatalf("chdir to the parent's fixture %s: %v", root, err)
	}

	os.Exit(run(args))
}

// portFree answers whether the fixture's port can still be had. A server the line
// started is the only thing that would be holding it.
func (m usageMailbox) portFree() bool {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", m.port))
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

// assertServedNothing checks the three witnesses after a line that must not have
// started a server: the port is free, the tree is exactly what it was, and the
// queued ticket is still queued - not claimed, not frozen, not logged next to.
//
// A line the parent had to stop gets its port witness from what the parent saw
// while it was up, for the reason on childLine.heldPort.
func (m usageMailbox) assertServedNothing(t *testing.T, got childLine) {
	t.Helper()

	if !got.returned {
		if got.heldPort {
			t.Errorf("the line was still running %s on and it holds port %d: that is a server, and this line did not ask for one",
				childDeadline, m.port)
		}
	} else if !m.portFree() {
		t.Errorf("port %d should still be free, and the line did not leave it that way", m.port)
	}

	if after := treeOf(t, m.root); after != m.before {
		t.Errorf("the line wrote something; the tree went from:\n%s\nto:\n%s", m.before, after)
	}

	plain := filepath.Join(m.cfg.Mailbox.Active, serveTicketID+task.MarkdownSuffix)
	data, err := os.ReadFile(plain)
	if err != nil {
		t.Errorf("the queued ticket should be untouched at %s: %v", plain, err)
		return
	}
	if header, _, err := task.Parse(data); err != nil {
		t.Errorf("the ticket no longer parses: %v", err)
	} else if header.ID != serveTicketID {
		t.Errorf("the ticket is now task %q, want %q", header.ID, serveTicketID)
	}
}

// assertHelped checks what a line that names no command owes a person: the help on
// stdout, byte for byte what `orc.ai help` prints, one short line on stderr saying
// what the run found, and 0 - with the usage on one stream and not on both.
//
// Each failure says what the stream should have been and how far off it is, rather
// than quoting it: stdout is the whole usage, and echoing it once per check buries
// the reason under four screens. A stream that is not empty gets its first line.
func assertHelped(t *testing.T, got childLine) {
	t.Helper()

	if !got.returned {
		t.Errorf("the line was still running %s on, so it did not answer and return; for this dispatch that means it served."+
			" its stderr, log lines and all, was:\n%s", childDeadline, got.stderr)
		return
	}
	if got.code != 0 {
		t.Errorf("exit code = %d, want 0: a line asking what the program does is not an error. its stderr starts %q",
			got.code, firstLine(got.stderr))
	}
	if got.stdout != usage {
		t.Errorf("stdout is not the help: %d bytes, want the %d that usage holds. it starts %q",
			len(got.stdout), len(usage), firstLine(got.stdout))
	}
	notice := strings.TrimSpace(got.stderr)
	if notice == "" || strings.Contains(notice, "\n") {
		t.Errorf("stderr = %d bytes, want exactly one short line; its first line is %q",
			len(got.stderr), firstLine(got.stderr))
	} else if !strings.Contains(notice, "no command given") {
		t.Errorf("stderr = %q, want it to say that no command was given", notice)
	}
	// Checked apart from the length, because a line that answered with the usage on
	// both streams fails the one above too, and this is the half that says why.
	if strings.Contains(got.stderr, "Usage:") {
		t.Errorf("the usage belongs on stdout once; stderr carries it as well, from %q on",
			firstLine(got.stderr))
	}
}

// A bare run is a person typing the program's name to find out what it does. It
// gets the help and the exit code of a run that did what was asked, and it does
// not get a server: no port bound, no agent files written, no ticket claimed. The
// server is what `serve` says, and nothing else.
func TestBareRunPrintsTheHelpAndServesNothing(t *testing.T) {
	m := newUsageMailbox(t)

	got := m.runLine(t)

	assertHelped(t, got)
	m.assertServedNothing(t, got)
}

// Flags are not a command either. Naming the config you would serve from still
// does not say serve, so the line gets the same help, the same 0, and the same
// untouched mailbox. Note what it does not get: a read of that config. Naming a
// file is not reading it, and the answer to "what does this program do?" does not
// depend on what is in it.
func TestFlagsWithoutACommandPrintTheHelpAndServeNothing(t *testing.T) {
	m := newUsageMailbox(t)

	got := m.runLine(t, "-config", m.cfgPath)

	assertHelped(t, got)
	m.assertServedNothing(t, got)
}

// A flag takes a value, and a value is not a command word: `orc.ai -config serve`
// names a config file called "serve" and still no command. This is the case a
// lexical scan of the line gets wrong, which is why the no-command answer is
// reached by parsing the flags rather than by looking for a word that does not
// start with a dash.
func TestAFlagValueIsNotACommandWord(t *testing.T) {
	m := newUsageMailbox(t)

	got := m.runLine(t, "-config", "serve")

	assertHelped(t, got)
	m.assertServedNothing(t, got)
}

// `-h` with nothing but flags in front of it is the same question the bare run
// asks, asked out loud, and gets the same answer. It is written down because it
// used to be answered inside the flag package, which printed the usage on stderr
// and exited the process itself.
func TestHelpFlagWithNoCommandPrintsTheHelp(t *testing.T) {
	m := newUsageMailbox(t)

	for _, form := range []string{"-h", "-help", "--help"} {
		t.Run(form, func(t *testing.T) {
			got := m.runLine(t, form)

			assertHelped(t, got)
			m.assertServedNothing(t, got)
		})
	}
}

// `orc.ai help` is the same answer without the notice, and the bare run's help is
// the same bytes: one usage text, printed by both, on stdout.
func TestHelpAndBareRunPrintTheSameUsage(t *testing.T) {
	m := newUsageMailbox(t)

	help := m.runLine(t, "help")
	if help.code != 0 {
		t.Errorf("help: exit code = %d, want 0. its stderr starts %q", help.code, firstLine(help.stderr))
	}
	if help.stderr != "" {
		t.Errorf("help says nothing but the usage, so stderr should be empty: %d bytes, starting %q",
			len(help.stderr), firstLine(help.stderr))
	}

	bare := m.runLine(t)
	if bare.stdout != help.stdout {
		t.Errorf("a bare run prints different bytes from help: %d on stdout against %d. the bare run starts %q",
			len(bare.stdout), len(help.stdout), firstLine(bare.stdout))
	}
}

// A word that is no command keeps what it had: the line names it, the usage comes
// with it, and the run ends 2 - the code for a command line nobody can act on.
// That is the code a line with no command at all does not end with, and the whole
// difference: one person asked something, the other typed something unreadable.
func TestUnknownCommandNamesItselfAndExitsTwo(t *testing.T) {
	m := newUsageMailbox(t)

	got := m.runLine(t, "nosuchcommand")

	if got.code != 2 {
		t.Errorf("exit code = %d, want 2. its stderr starts %q", got.code, firstLine(got.stderr))
	}
	if !strings.Contains(got.stderr, `unknown command "nosuchcommand"`) {
		t.Errorf("stderr should name the command it did not know; it starts %q", firstLine(got.stderr))
	}
	if !strings.Contains(got.stderr, usage) {
		t.Errorf("stderr should carry the usage so the next line can be right; it is %d bytes, starting %q",
			len(got.stderr), firstLine(got.stderr))
	}
	if got.stdout != "" {
		t.Errorf("a command line nobody can act on prints nothing on stdout: %d bytes, starting %q",
			len(got.stdout), firstLine(got.stdout))
	}
	m.assertServedNothing(t, got)
}

// `serve` is a command word: it is stripped, and the rest of the line goes to the
// server's own flag set - which is where a word that set does not want is refused
// as an unexpected argument. That refusal is the whole proof in one line, and it
// is reached after `serve` has been stripped and before the server starts, so it
// says where the word went without calling a function that never returns. Both
// mistakes are checked for - being read as an unknown command, and being read as a
// task named serve, which the fixture leaves one of in the active directory.
func TestServeIsACommandAndNotATaskName(t *testing.T) {
	m := newUsageMailbox(t)

	got := m.runLine(t, "serve", "-config", m.cfgPath, "leftover")

	if got.code != 2 {
		t.Errorf("exit code = %d, want 2 for the word the server's flags refused. its stderr starts %q",
			got.code, firstLine(got.stderr))
	}
	if !strings.Contains(got.stderr, `unexpected argument "leftover"`) {
		t.Errorf("stderr should be the server's flag set refusing a leftover word; it starts %q", firstLine(got.stderr))
	}
	if strings.Contains(got.stderr, "unknown command") {
		t.Errorf("`serve` is a command; stderr says otherwise, and starts %q", firstLine(got.stderr))
	}
	if got.stdout != "" {
		t.Errorf("nothing is printed on stdout here: %d bytes, starting %q", len(got.stdout), firstLine(got.stdout))
	}
	m.assertServedNothing(t, got)
}

// `serve -h` is the server command's own help: the usage on stderr, from the flag
// set that answers it, and 0. Unchanged by this ticket, and unchanged in how it
// ends - the server's flag set is ExitOnError, so for -h the flag package prints
// and exits the process, which is the reason these lines run in a child. In
// process that exit would take the whole test binary with it and report a pass.
func TestServeHelpIsTheServersOwnAnswer(t *testing.T) {
	m := newUsageMailbox(t)

	for _, form := range []string{"-h", "--help"} {
		t.Run(form, func(t *testing.T) {
			got := m.runLine(t, "serve", form)

			if got.code != 0 {
				t.Errorf("exit code = %d, want 0: asking a command for its help is not an error. its stderr starts %q",
					got.code, firstLine(got.stderr))
			}
			if got.stderr != usage {
				t.Errorf("the server's help is the usage on stderr, once: got %d bytes, want the %d that usage holds. it starts %q",
					len(got.stderr), len(usage), firstLine(got.stderr))
			}
			if got.stdout != "" {
				t.Errorf("help on stderr prints nothing on stdout: %d bytes, starting %q", len(got.stdout), firstLine(got.stdout))
			}
			m.assertServedNothing(t, got)
		})
	}
}

// A command word behind its flags is not a line this dispatch reads - and it is
// not a line that gets the help and a 0 either, because a supervisor or an &&
// chain cannot tell that from a server that came up and stopped. It names the word
// the flags ran into, says where a command goes, and ends 2 like the other lines
// nobody can act on.
func TestFlagsBeforeTheCommandAreRefused(t *testing.T) {
	m := newUsageMailbox(t)

	got := m.runLine(t, "-config", m.cfgPath, "serve")

	if got.code != 2 {
		t.Errorf("exit code = %d, want 2: the line named a command and put it after its flags. its stderr starts %q",
			got.code, firstLine(got.stderr))
	}
	if !strings.Contains(got.stderr, `"serve"`) {
		t.Errorf("stderr should name the word the flags ran into; it starts %q", firstLine(got.stderr))
	}
	if !strings.Contains(got.stderr, "command comes before its flags") {
		t.Errorf("stderr should say where a command goes; it starts %q", firstLine(got.stderr))
	}
	if !strings.Contains(got.stderr, usage) {
		t.Errorf("stderr should carry the usage so the next line can be right; it is %d bytes, starting %q",
			len(got.stderr), firstLine(got.stderr))
	}
	if got.stdout != "" {
		t.Errorf("a refused line prints nothing on stdout: %d bytes, starting %q", len(got.stdout), firstLine(got.stdout))
	}
	m.assertServedNothing(t, got)
}

// A flag the program does not have, and one that lost its value, are a broken line
// rather than a person asking what the program does. They keep the refusal the flag
// package makes of them - the same words this program printed before `serve`
// became a command, and the same 2 - and they do not get the help, which would
// read as an answer to a question they did not ask.
func TestABrokenFlagIsStillRefused(t *testing.T) {
	m := newUsageMailbox(t)

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"a flag there is no such thing as", []string{"-nope"}, "flag provided but not defined: -nope"},
		{"a flag with no value", []string{"-config"}, "flag needs an argument: -config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := m.runLine(t, tc.args...)

			if got.code != 2 {
				t.Errorf("exit code = %d, want 2. its stderr starts %q", got.code, firstLine(got.stderr))
			}
			if !strings.Contains(got.stderr, tc.want) {
				t.Errorf("stderr should carry the flag package's refusal %q; it starts %q", tc.want, firstLine(got.stderr))
			}
			if got.stdout != "" {
				t.Errorf("a broken line is refused on stderr, not answered on stdout: %d bytes, starting %q",
					len(got.stdout), firstLine(got.stdout))
			}
			m.assertServedNothing(t, got)
		})
	}
}

// The usage text has to say what the commands are, and since this change that
// means the server's line names `serve`: there is no default command, and a line
// that read `orc.ai [flags]` would be pointing at a run that now prints help.
func TestUsagePresentsServeAsTheServerCommand(t *testing.T) {
	if !strings.Contains(usage, "orc.ai serve [flags]") {
		t.Errorf("the usage should show `orc.ai serve [flags]`, got:\n%s", usage)
	}
	if strings.Contains(usage, "orc.ai [flags]") {
		t.Errorf("the usage should no longer offer a bare `orc.ai [flags]`:\n%s", usage)
	}
	for _, line := range strings.Split(usage, "\n") {
		if strings.Contains(line, "serve the MCP server") && strings.Contains(line, "(default)") {
			t.Errorf("the server's line should not call anything the default, got %q", line)
		}
	}
	// The flag's own default is a different thing and stays: -config really does
	// read ./config.yaml when it is not given a path.
	if !strings.Contains(usage, "-config path           config file (default: ./config.yaml)") {
		t.Errorf("the -config line should still say what it defaults to, got:\n%s", usage)
	}
}
