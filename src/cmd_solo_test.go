package main

// Tests for the two ends of `orc.ai project solo`: the endpoints on the running server, and the
// command that talks to them. rotation_test.go is the rule itself - who is next, what spends a
// turn, when a solo ends - and this file is the wire that carries a word from a shell to the one
// process that holds the answer, and the two reports that read it back.
//
// The wire is worth testing apart from the rule because its failures are of a different kind: a
// name resolved against the wrong list, a report that hangs because the server is down, a command
// that wrote a file it promised not to write. None of those can be seen in a rotation of two
// queues and a fake machine.

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// stubSolo is a soloSwitch over a fixed list of directories, with a record of what was asked. The
// resolution is the real soloTarget, because the point of these tests is which directory a word
// became and what came back when it became nothing; the state behind it is a bool and a path, since
// rotation_test.go already drives the real one through every case it has.
type stubSolo struct {
	mu    sync.Mutex
	dirs  []string
	asked []string // the words it was told, in order
	dir   string
	on    bool
}

func (s *stubSolo) soloOn(word string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.asked = append(s.asked, word)
	dir, err := soloTarget(s.dirs, word)
	if err != nil {
		return err
	}
	s.dir, s.on = dir, true
	return nil
}

func (s *stubSolo) soloOff() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.asked = append(s.asked, soloOffWord)
	was := s.on
	s.dir, s.on = "", false
	return was
}

func (s *stubSolo) soloState() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dir, s.on
}
func (s *stubSolo) words() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.asked...)
}

// newStubSolo is the switch over two projects named the way projects are: by directory.
func newStubSolo(dirs ...string) *stubSolo {
	return &stubSolo{dirs: append([]string(nil), dirs...)}
}

// postSolo is POST /solo, from an address that says which interface it came in on, with the body a
// person would type with curl. The answer is decoded rather than compared as text because the CLI
// reads it as JSON too, and a field renamed here is a CLI that prints an empty sentence.
func postSolo(t *testing.T, sw soloSwitch, from, body string) (int, soloBody) {
	t.Helper()

	req := httptest.NewRequest("POST", "/solo", strings.NewReader(body))
	req.RemoteAddr = from
	rec := httptest.NewRecorder()
	soloHandler(sw)(rec, req)

	var out soloBody
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("the solo answer is not JSON: %v (%s)", err, rec.Body)
	}
	return rec.Code, out
}

// getSolo is GET /solo, which is what `project list` and `status` send.
func getSolo(t *testing.T, sw soloSwitch, from string) (int, soloBody) {
	t.Helper()

	req := httptest.NewRequest("GET", "/solo", nil)
	req.RemoteAddr = from
	rec := httptest.NewRecorder()
	soloStateHandler(sw)(rec, req)

	var out soloBody
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("the solo answer is not JSON: %v (%s)", err, rec.Body)
	}
	return rec.Code, out
}

const loopback = "127.0.0.1:44444"

// TestSoloEndpointSetsOneProjectAndEndsIt is the two halves of the verb on one socket: a name turns
// it on and answers the project it picked, and either spelling of ending it turns it off - the word
// and the empty body, which are the same instruction and have to reach the same place.
func TestSoloEndpointSetsOneProjectAndEndsIt(t *testing.T) {
	alpha, beta := "/srv/projects/alpha", "/srv/projects/beta"
	sw := newStubSolo(alpha, beta)

	code, body := postSolo(t, sw, loopback, `{"project":"beta"}`)
	if code != http.StatusOK {
		t.Fatalf("POST /solo beta answered %d: %+v", code, body)
	}
	if !body.Solo || body.Project != beta {
		t.Errorf("the answer is solo=%v project=%q, want solo on and %s", body.Solo, body.Project, beta)
	}
	if !strings.Contains(body.Message, "solo is on") || !strings.Contains(body.Message, beta) {
		t.Errorf("message = %q, want it to say solo is on and name the project", body.Message)
	}

	// The word off, then the empty body: both end it, and only the first of them has something to
	// end.
	code, body = postSolo(t, sw, loopback, `{"project":"off"}`)
	if code != http.StatusOK || body.Solo || body.Project != "" {
		t.Fatalf("POST /solo off answered %d %+v, want solo off", code, body)
	}
	if !strings.Contains(body.Message, "claimed from again") {
		t.Errorf("message = %q, want it to say every project is claimed from again", body.Message)
	}

	code, body = postSolo(t, sw, loopback, "")
	if code != http.StatusOK || body.Error != "" {
		t.Fatalf("an empty body answered %d %+v, want 200 and no error", code, body)
	}
	if !strings.Contains(body.Message, "nothing to end") {
		t.Errorf("message = %q, want it to say there was nothing to end rather than to invent a fault",
			body.Message)
	}

	want := []string{"beta", soloOffWord, soloOffWord}
	words := sw.words()
	if len(words) != len(want) {
		t.Fatalf("the switch was told %v, want %v", words, want)
	}
	for i := range want {
		if words[i] != want[i] {
			t.Errorf("asked %d = %q, want %q", i, words[i], want[i])
		}
	}
}

// TestSoloEndpointRefusesANameTheListDoesNotHold is the typo case, and it is the reason the command
// checks the list before it sends anything: whoever typed the word has a name to fix, and the answer
// has to carry the list they should have chosen from.
func TestSoloEndpointRefusesANameTheListDoesNotHold(t *testing.T) {
	sw := newStubSolo("/srv/projects/alpha", "/srv/projects/beta")

	code, body := postSolo(t, sw, loopback, `{"project":"gamm"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("POST /solo gamm answered %d, want 400: %+v", code, body)
	}
	if body.Solo {
		t.Errorf("solo is on after a refused name: %+v", body)
	}
	for _, want := range []string{"gamm", "/srv/projects/alpha", "/srv/projects/beta"} {
		if !strings.Contains(body.Error, want) {
			t.Errorf("error = %q, want it to name %q", body.Error, want)
		}
	}
	if _, on := sw.soloState(); on {
		t.Errorf("the switch holds a solo after the refusal")
	}

	// A name two projects share is refused the same way, and says both directories: the name is
	// not enough to act on, and only the path is.
	twin := filepath.Join(t.TempDir(), "beta")
	if err := os.MkdirAll(twin, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", twin, err)
	}
	both := newStubSolo("/srv/projects/beta", twin)
	code, body = postSolo(t, both, loopback, `{"project":"beta"}`)
	if code != http.StatusBadRequest || !strings.Contains(body.Error, twin) {
		t.Fatalf("two projects named beta answered %d %+v, want a 400 naming both directories", code, body)
	}
}

// TestSoloEndpointsAnswerOnlyTheLoopback is the same rule POST /reload already keeps, for the same
// reason: what these change is what every project on this machine does next, and a server bound to a
// routable address must not have that open to the network.
func TestSoloEndpointsAnswerOnlyTheLoopback(t *testing.T) {
	sw := newStubSolo("/srv/projects/alpha")

	for _, from := range []string{"203.0.113.9:51234", "[2001:db8::1]:51234", "not-an-address:9"} {
		code, body := postSolo(t, sw, from, `{"project":"alpha"}`)
		if code != http.StatusForbidden || !strings.Contains(body.Error, "loopback") {
			t.Errorf("POST /solo from %s answered %d %+v, want 403 and the loopback rule said", from, code, body)
		}
		if code, _ := getSolo(t, sw, from); code != http.StatusForbidden {
			t.Errorf("GET /solo from %s answered %d, want 403", from, code)
		}
	}
	if len(sw.words()) != 0 {
		t.Errorf("a refused request still reached the switch: %v", sw.words())
	}

	// The loopback, spelled rather than numbered, is the same machine and is let through.
	if code, _ := postSolo(t, sw, "localhost:51234", `{"project":"alpha"}`); code != http.StatusOK {
		t.Errorf("POST /solo from localhost answered %d, want 200", code)
	}
}

// TestSoloStateEndpointIsWhatTheReportsAsk is the read half: off answers off, on answers the project,
// and nothing about it changes the state.
func TestSoloStateEndpointIsWhatTheReportsAsk(t *testing.T) {
	sw := newStubSolo("/srv/projects/alpha")

	code, body := getSolo(t, sw, loopback)
	if code != http.StatusOK || body.Solo || body.Project != "" {
		t.Fatalf("GET /solo with nothing soloed answered %d %+v", code, body)
	}

	if _, err := soloTellTo(t, sw, "alpha"); err != nil {
		t.Fatalf("solo on: %v", err)
	}
	code, body = getSolo(t, sw, loopback)
	if code != http.StatusOK || !body.Solo || body.Project != "/srv/projects/alpha" {
		t.Fatalf("GET /solo after the solo answered %d %+v", code, body)
	}
	if got := soloOnMessage(body.Project); !strings.Contains(got, "alpha") {
		t.Errorf("the line a report prints is %q, want the project named in it", got)
	}
}

// soloTellTo is the switch call the endpoint would make, for the tests that need state set up
// without a second handler in the way.
func soloTellTo(t *testing.T, sw soloSwitch, word string) (soloBody, error) {
	t.Helper()
	if word == soloOffWord {
		sw.soloOff()
		return soloBody{}, nil
	}
	if err := sw.soloOn(word); err != nil {
		return soloBody{}, err
	}
	dir, on := sw.soloState()
	return soloBody{Solo: on, Project: dir}, nil
}

// TestSoloRoutesAreMountedOnlyOnAServerWithAListOfProjects: solo answers a question about a list of
// projects, so a server side that is one config and no list does not mount it - and a request for it
// there is a 404, which is what an endpoint that does not exist is.
func TestSoloRoutesAreMountedOnlyOnAServerWithAListOfProjects(t *testing.T) {
	cfg, _, _, _ := newMailbox(t)
	single := httptest.NewServer(newMCPServer(holderOf(cfg), newSubmissions()).Handler)
	t.Cleanup(single.Close)

	resp, err := single.Client().Get(single.URL + "/solo")
	if err != nil {
		t.Fatalf("GET %s/solo: %v", single.URL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("a one-config server answered /solo with %d, want 404: solo needs a list of projects",
			resp.StatusCode)
	}
}

// TestTheServerSolosOneOfTheProjectsItWatches is the resolution against a real list: a server
// watching two projects takes the name a ticket reference would spell, refuses a name it does not
// hold, and answers its own state - through the endpoint, which is the only way anyone reaches it.
func TestTheServerSolosOneOfTheProjectsItWatches(t *testing.T) {
	f := newServedPair(t, "")
	stubMailboxLoop(t, func(ctx context.Context, holder *configHolder, root string,
		subs *submissions, runs *runMap) {
		<-ctx.Done()
	})
	f.ps.load()
	f.ps.watch()

	code, body := postSolo(t, f.ps, loopback, `{"project":"beta"}`)
	if code != http.StatusOK || !body.Solo {
		t.Fatalf("solo beta answered %d %+v", code, body)
	}
	if projectIdentity(body.Project) != projectIdentity(f.beta) {
		t.Errorf("solo is on over %q, want %s", body.Project, f.beta)
	}

	// The path is the other spelling, and the one that works when two projects share a name.
	code, body = postSolo(t, f.ps, loopback, fmt.Sprintf(`{"project":%q}`, f.alpha))
	if code != http.StatusOK || projectIdentity(body.Project) != projectIdentity(f.alpha) {
		t.Fatalf("solo by path answered %d %+v, want %s", code, body, f.alpha)
	}

	code, body = postSolo(t, f.ps, loopback, `{"project":"gamma"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("solo gamma answered %d, want 400: %+v", code, body)
	}

	code, body = postSolo(t, f.ps, loopback, `{"project":"off"}`)
	if code != http.StatusOK || body.Solo {
		t.Fatalf("solo off answered %d %+v", code, body)
	}
	if dir, on := f.ps.soloState(); on || dir != "" {
		t.Errorf("the server still holds a solo over %s", dir)
	}

	// And the read half, which is what `project list` and `status` send.
	if code, body = getSolo(t, f.ps, loopback); code != http.StatusOK || body.Solo {
		t.Fatalf("GET /solo answered %d %+v, want off", code, body)
	}
}

// soloStub is a stand-in server bound to the port the machine's config will name, so a CLI test can
// point a command at it and see what it sends and what it prints of the answer.
//
// It is bound to a port the test chose rather than one httptest picked, because the port in the
// config is an int16 and the ports httptest picks are in the ephemeral range above it: a fixture that
// wrote one down would fail on the config rather than on the thing being tested. The port comes from
// freePort, which is the range this suite's servers already live in.
func soloStub(t *testing.T, port int, answer func(word string) (int, soloBody)) func() []string {
	t.Helper()

	var mu sync.Mutex
	var got []string

	mux := http.NewServeMux()
	mux.HandleFunc("POST /solo", func(w http.ResponseWriter, r *http.Request) {
		var body soloBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeSoloJSON(w, http.StatusBadRequest, soloBody{Error: err.Error()})
			return
		}
		mu.Lock()
		got = append(got, body.Project)
		mu.Unlock()

		code, out := answer(body.Project)
		writeSoloJSON(w, code, out)
	})
	// The read half, which is what the reports send. It answers the same function with no word,
	// since what a report asks is not which project but whether one is soloed at all.
	mux.HandleFunc("GET /solo", func(w http.ResponseWriter, r *http.Request) {
		code, out := answer("")
		writeSoloJSON(w, code, out)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatalf("listen on 127.0.0.1:%d: %v", port, err)
	}
	httpServer := httptest.NewUnstartedServer(mux)
	httpServer.Listener = ln
	httpServer.Start()
	t.Cleanup(httpServer.Close)

	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

// machineWithPort is a machine's config listing these projects on that port, and the file path -
// the file every project command reads through $XDG_CONFIG_HOME.
func machineWithPort(t *testing.T, port int, dirs ...string) string {
	t.Helper()

	var b strings.Builder
	fmt.Fprintf(&b, "server:\n  port: %d\n", port)
	if len(dirs) > 0 {
		b.WriteString("  projects:\n")
		for _, dir := range dirs {
			fmt.Fprintf(&b, "    - %s\n", dir)
		}
	}
	return projectTestMachine(t, b.String())
}

// TestProjectSoloTellsTheServerAndSaysNothingWasWritten is the command end to end: the name is
// checked against the machine's own list, sent to the port that list's server listens on, and the
// answer is printed with the one thing the answer cannot say by itself - that no file changed.
func TestProjectSoloTellsTheServerAndSaysNothingWasWritten(t *testing.T) {
	root := t.TempDir()
	alpha, beta := namedProject(t, root, "alpha"), namedProject(t, root, "beta")

	port := freePort(t)
	asked := soloStub(t, port, func(string) (int, soloBody) {
		return http.StatusOK, soloBody{Solo: true, Project: beta, Message: soloOnMessage(beta)}
	})
	machineFile := machineWithPort(t, port, alpha, beta)
	before := readMachineConfig(t, machineFile)

	code, stdout, stderr := runCommand(t, "project", "solo", "beta")
	if code != 0 {
		t.Fatalf("project solo beta ended %d:\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if words := asked(); len(words) != 1 || words[0] != "beta" {
		t.Errorf("the server was told %v, want the one word beta", words)
	}
	for _, want := range []string{"solo is on", beta, "nothing was written"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout = %q, want %q in it", stdout, want)
		}
	}

	// The promise of the command: it is a running server's memory, so the machine's file comes
	// back exactly as it went in.
	if got := readMachineConfig(t, machineFile); got != before {
		t.Errorf("the machine's config changed:\n%s\nwant\n%s", got, before)
	}
}

// TestProjectSoloRefusesAProjectTheMachineDoesNotList pins the half that works with no server at
// all, which is the half a person meets first on a machine where they have mistyped a name - and the
// half that would otherwise print a socket error over a typo.
func TestProjectSoloRefusesAProjectTheMachineDoesNotList(t *testing.T) {
	alpha := namedProject(t, t.TempDir(), "alpha")
	machineWithPort(t, freePort(t), alpha)

	code, stdout, stderr := runCommand(t, "project", "solo", "gamm")
	if code == 0 {
		t.Fatalf("project solo gamm ended 0:\nstdout %s\nstderr %s", stdout, stderr)
	}
	for _, want := range []string{"gamm", alpha} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to name %q", stderr, want)
		}
	}
}

// TestProjectSoloSaysThereIsNoServerToTell is the other refusal: the name is on the list and nothing
// is running to be told. The message has to say what is missing - the server - because a connection
// refused is not a thing anyone can do anything about.
func TestProjectSoloSaysThereIsNoServerToTell(t *testing.T) {
	alpha := namedProject(t, t.TempDir(), "alpha")
	port := freePort(t)
	machineWithPort(t, port, alpha)

	code, stdout, stderr := runCommand(t, "project", "solo", filepath.Base(alpha))
	if code == 0 {
		t.Fatalf("solo with no server answering ended 0:\nstdout %s\nstderr %s", stdout, stderr)
	}
	for _, want := range []string{"nothing answering", fmt.Sprintf("127.0.0.1:%d", port), "orc.ai serve"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to say %q", stderr, want)
		}
	}
}

// TestProjectSoloOffIsAnsweredEvenWithNothingSoloed: ending a solo that is not on is not a fault, so
// the command ends 0 and says there was nothing to end. A script that runs `solo off` after every
// run of a ticket is a script that must not stop on the second one.
func TestProjectSoloOffIsAnsweredEvenWithNothingSoloed(t *testing.T) {
	port := freePort(t)
	asked := soloStub(t, port, func(string) (int, soloBody) {
		return http.StatusOK, soloBody{Message: "solo was off; nothing to end"}
	})
	machineWithPort(t, port, t.TempDir())

	code, stdout, stderr := runCommand(t, "project", "solo", "off")
	if code != 0 {
		t.Fatalf("project solo off ended %d:\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "nothing to end") {
		t.Errorf("stdout = %q, want the server's sentence in it", stdout)
	}
	if words := asked(); len(words) != 1 || words[0] != soloOffWord {
		t.Errorf("the server was told %v, want the one word off", words)
	}
	if strings.Contains(stdout, "nothing was written") {
		t.Errorf("stdout = %q: the note that solo is memory belongs to a solo that is on", stdout)
	}
}

// TestProjectSoloWantsAName is the usage end: no name is a command line that is wrong, and 2 is how
// this program says so - not a request shouted at a server that would only refuse it.
func TestProjectSoloWantsAName(t *testing.T) {
	machineWithPort(t, freePort(t), t.TempDir())

	code, stdout, stderr := runCommand(t, "project", "solo")
	if code != 2 {
		t.Errorf("project solo with no name ended %d, want 2:\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "orc.ai project solo <name>") {
		t.Errorf("stderr = %q, want the usage in it", stderr)
	}
	// The asking names what the verb takes, which is a name: a refusal that said "one path" would
	// send whoever has a project's name looking for its directory.
	if !strings.Contains(stderr, "orc.ai project solo: needs one project name or path") {
		t.Errorf("stderr = %q, want it to ask for a project name", stderr)
	}
}

// TestProjectListAddsTheSoloLineOnlyWhenSoloIsOn is the report half: the paths are the file's and are
// printed whatever the server says, and one more line comes when - and only when - a solo is on. A
// shell that reads this output line by line gains nothing it did not ask for.
func TestProjectListAddsTheSoloLineOnlyWhenSoloIsOn(t *testing.T) {
	root := t.TempDir()
	alpha, beta := namedProject(t, root, "alpha"), namedProject(t, root, "beta")

	solo := true
	port := freePort(t)
	soloStub(t, port, func(string) (int, soloBody) {
		if !solo {
			return http.StatusOK, soloBody{}
		}
		return http.StatusOK, soloBody{Solo: true, Project: beta}
	})
	machineWithPort(t, port, alpha, beta)

	code, stdout, stderr := runCommand(t, "project", "list")
	if code != 0 {
		t.Fatalf("project list ended %d:\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("project list printed %d lines:\n%s\nwant the two paths and the solo line", len(lines), stdout)
	}
	if lines[0] != alpha || lines[1] != beta {
		t.Errorf("the paths came out %q and %q, want %s and %s in the file's order", lines[0], lines[1], alpha, beta)
	}
	if !strings.Contains(lines[2], "solo is on") || !strings.Contains(lines[2], beta) {
		t.Errorf("the third line is %q, want the solo naming %s", lines[2], beta)
	}

	solo = false
	code, stdout, stderr = runCommand(t, "project", "list")
	if code != 0 {
		t.Fatalf("project list with solo off ended %d: %s", code, stderr)
	}
	if strings.Contains(stdout, "solo") {
		t.Errorf("stdout = %q, want the paths alone with solo off", stdout)
	}
	if lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n"); len(lines) != 2 {
		t.Errorf("project list printed %d lines with solo off:\n%s", len(lines), stdout)
	}
}

// TestProjectListPrintsThePathsWhenNothingAnswers is the case that matters for a machine whose server
// is down: the list is the file's, and a question that gets no answer is not a reason to print
// nothing.
func TestProjectListPrintsThePathsWhenNothingAnswers(t *testing.T) {
	alpha := namedProject(t, t.TempDir(), "alpha")
	machineWithPort(t, freePort(t), alpha)

	code, stdout, stderr := runCommand(t, "project", "list")
	if code != 0 {
		t.Fatalf("project list with no server ended %d:\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if strings.TrimSpace(stdout) != alpha {
		t.Errorf("stdout = %q, want the one path and no complaint about the server", stdout)
	}
}

// namedProject is a directory that can be a project on a list and be named by the last part of its
// path, which is what a person types. t.TempDir hands out numbered directories, and a test that
// typed "alpha" into a machine whose projects are called 001 and 002 would be testing the fixture.
//
// It is given the empty config.yaml that makes a directory a project rather than a directory on a
// list, because a directory with none is set aside as unservable and `project list` prints it with
// `!` and the fault beside it. A solo test that printed those lines would be reading the fault
// marking, which is another ticket's subject, and a report of a soloed machine whose every line
// carries a complaint is not the report this file is about.
func namedProject(t *testing.T, root, name string) string {
	t.Helper()

	dir := filepath.Join(root, name)
	writeProjectConfigFile(t, dir)
	return dir
}

// TestStatusSaysWhichProjectIsClaimedFromAlone is the report half a person reads when their queue is
// not moving: one line, above the blocks, naming the project the server is claiming from alone - and
// said differently depending on whether the report is standing in that project or behind it.
//
// The last half is the one that matters most: solo off, or with no server to ask, the report is the
// report it was before this feature existed, line for line. A reader who has never heard of solo must
// not be told about a server they are not running.
func TestStatusSaysWhichProjectIsClaimedFromAlone(t *testing.T) {
	root := t.TempDir()
	alpha, beta := namedProject(t, root, "alpha"), namedProject(t, root, "beta")
	writeProjectFile(t, alpha)
	writeProjectFile(t, beta)
	emptyMachine(t)

	soloed := beta
	port := freePort(t)
	soloStub(t, port, func(string) (int, soloBody) {
		if soloed == "" {
			return http.StatusOK, soloBody{}
		}
		return http.StatusOK, soloBody{Solo: true, Project: soloed}
	})
	machineFile := machineWithPort(t, port, alpha, beta)

	code, stdout, stderr := runCommand(t, "status", "-config", machineFile, "-C", alpha)
	if code != 0 {
		t.Fatalf("status -C alpha ended %d:\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	for _, want := range []string{"solo is on", beta, "this project waits behind it"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("status -C alpha =\n%s\nwant %q in it", stdout, want)
		}
	}
	if strings.Count(stdout, "solo is on") != 1 {
		t.Errorf("status -C alpha said solo more than once:\n%s", stdout)
	}

	// Standing in the soloed project, the same line names the same project and drops the tail:
	// nothing is in front of this queue, and the queue in front is the one to go and look at.
	code, stdout, stderr = runCommand(t, "status", "-config", machineFile, "-C", beta)
	if code != 0 {
		t.Fatalf("status -C beta ended %d:\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "solo is on") || !strings.Contains(stdout, beta) {
		t.Errorf("status -C beta =\n%s\nwant the solo naming %s", stdout, beta)
	}
	if strings.Contains(stdout, "waits behind") {
		t.Errorf("status -C beta =\n%s\nwant no claim that this project waits, since it is the one claimed from",
			stdout)
	}

	// `-all` is the server's view, so it answers the server's question: one line for the whole
	// report, naming no project as the one the reader is standing in. The exit code is not asserted
	// here: a `-all` over empty queues ends 1 over the buckets, which says nothing about solo.
	_, stdout, _ = runCommand(t, "status", "-config", machineFile, "-all")
	if got := strings.Count(stdout, "solo is on"); got != 1 {
		t.Errorf("status -all printed the solo line %d times, want it once over the blocks:\n%s", got, stdout)
	}
	if strings.Contains(stdout, "waits behind") {
		t.Errorf("status -all =\n%s\nwant no per-project tail, since every project in it names itself", stdout)
	}

	// Solo off, nothing is printed about it.
	soloed = ""
	code, stdout, stderr = runCommand(t, "status", "-config", machineFile, "-C", alpha)
	if code != 0 {
		t.Fatalf("status with solo off ended %d:\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if strings.Contains(stdout, "solo") {
		t.Errorf("status with solo off =\n%s\nwant no mention of solo at all", stdout)
	}
}

// TestStatusSaysNothingWhenNoServerAnswers is the same promise from the other direction: the port in
// the config belongs to a server that is not running, and the report goes on as if solo had never
// been mentioned - because as far as this report can tell, it was not.
func TestStatusSaysNothingWhenNoServerAnswers(t *testing.T) {
	root := t.TempDir()
	alpha := namedProject(t, root, "alpha")
	writeProjectFile(t, alpha)
	emptyMachine(t)

	machineFile := machineWithPort(t, freePort(t), alpha)

	code, stdout, stderr := runCommand(t, "status", "-config", machineFile, "-C", alpha)
	if code != 0 {
		t.Fatalf("status with no server ended %d:\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if strings.Contains(stdout, "solo") {
		t.Errorf("stdout =\n%s\nwant the report it would have been without solo, and no complaint about the server",
			stdout)
	}
}

// TestASoloIsRefusedOverAProjectTheServerHoldsButDoesNotPoll is the difference between the projects
// on the machine's list and the queues the server is rotating. A solo ends when the named queue says
// it has nothing left to claim, and a queue with no loop is never asked - so a solo over such a
// project would hold every other project's new claims behind a mailbox nothing reads, with nothing
// on the machine to end it. The server says so rather than starting a wait nobody can finish, and
// the same word is taken the moment there is a loop polling that queue.
func TestASoloIsRefusedOverAProjectTheServerHoldsButDoesNotPoll(t *testing.T) {
	f := newServedPair(t, "")
	stubMailboxLoop(t, func(ctx context.Context, holder *configHolder, root string,
		subs *submissions, runs *runMap) {
		<-ctx.Done()
	})
	f.ps.load() // on the list, and nothing polling it

	code, body := postSolo(t, f.ps, loopback, `{"project":"beta"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("solo beta over a project with no loop answered %d %+v, want a refusal", code, body)
	}
	for _, want := range []string{"not being polled", f.beta} {
		if !strings.Contains(body.Error, want) {
			t.Errorf("error = %q, want it to say %q", body.Error, want)
		}
	}
	if dir, on := f.ps.soloState(); on {
		t.Errorf("the refused solo is on over %s", dir)
	}

	// The same word, with the loops going: what the refusal was about was there being no queue to
	// ask, and that is now put right.
	f.ps.watch()
	code, body = postSolo(t, f.ps, loopback, `{"project":"beta"}`)
	if code != http.StatusOK || !body.Solo {
		t.Fatalf("solo beta over a polled project answered %d %+v, want it on", code, body)
	}
	if dir, on := f.ps.soloState(); !on || projectIdentity(dir) != projectIdentity(f.beta) {
		t.Errorf("solo is %q on %v, want it over %s", dir, on, f.beta)
	}
}

// TestProjectSoloReadsItsNameAgainstTheListTheServerWorks is the two ends of the command agreeing
// about a machine whose file lists one project twice - the path, and a symlink to it, which is how a
// project comes to be listed twice by accident. The server watches that directory once and so holds
// one project called alpha; a command reading the file's raw list sees two and refuses a name the
// server would have taken, pointing at a path that would then work. The name is read against the
// list with every directory once, which is the list the server holds.
func TestProjectSoloReadsItsNameAgainstTheListTheServerWorks(t *testing.T) {
	root := t.TempDir()
	alpha := namedProject(t, root, "alpha")
	link := filepath.Join(root, "alpha-again")
	if err := os.Symlink(alpha, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, alpha, err)
	}

	port := freePort(t)
	asked := soloStub(t, port, func(string) (int, soloBody) {
		return http.StatusOK, soloBody{Solo: true, Project: alpha, Message: soloOnMessage(alpha)}
	})
	machineWithPort(t, port, alpha, link)

	code, stdout, stderr := runCommand(t, "project", "solo", "alpha")
	if code != 0 {
		t.Fatalf("project solo alpha ended %d with one project listed twice:\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if words := asked(); len(words) != 1 || words[0] != "alpha" {
		t.Errorf("the server was told %v, want the one word alpha", words)
	}
	if !strings.Contains(stdout, soloOnMessage(alpha)) {
		t.Errorf("stdout = %q, want the server's own sentence about %s", stdout, alpha)
	}
}
