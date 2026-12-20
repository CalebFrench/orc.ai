package main

// `orc.ai project solo <name>`, and the endpoint it talks to.
//
// Solo is one project claimed from alone: the server starts no new claims in any other queue
// until the named project's queue has nothing left that its own scan could start, at which point
// the solo ends by itself and says so. rotation.go is the rule and the reason that is the test
// rather than "is there a file in there"; this file is the two ends of the wire.
//
// What makes this command unlike `project add`, `remove` and `list` is that it writes no file.
// Solo is a running server's memory - the same kind of thing its agent gates and its rotation
// cursor are - so there is nowhere else to put it, and a command that wrote it into the
// machine's config would be a setting that either lies to the next server that starts or does
// nothing until a restart. So the command asks the process, and the answer it gives when
// nothing is answering says what is missing.
//
// `list` and `status` read the same endpoint rather than a file, for the same reason: whether
// solo is on is a fact about a process, and a report that guessed it from a config would be a
// report that disagrees with the server running the work. Both print the line only when solo is
// on, so a machine in its ordinary state prints what it always printed - and so a script that
// reads `project list` a line at a time is not handed a line it has never seen, on a machine
// where nothing is soloed.
//
// Both endpoints are loopback-only, which is what POST /reload already is and for the same
// reason: they change what every project on this machine does next, and a server bound to a
// routable address must not have that open to the network.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

// soloOffWord is the one word that means "end it", in the CLI and on the wire alike. A project
// whose directory is really named that is soloed by its path, which is the other half of
// soloTarget and always has been.
const soloOffWord = "off"

// soloSwitch is what the listener needs from the process it serves in order to answer a solo:
// set it, end it, and say what it is. A process with no list of projects behind it - a
// single-holder server, which is what every mailbox test builds - does not implement it, and
// then the two endpoints are not mounted at all.
type soloSwitch interface {
	soloOn(word string) error
	soloOff() bool
	soloState() (dir string, on bool)
}

// soloTarget is the project a `project solo` argument names, chosen from the projects the
// machine lists.
//
// A bare name is matched the way a ticket reference spells one: the base name of the project's
// directory through every symlink, which is what projectName answers and what makes
// `alpha:fix-login` and `orc.ai project solo alpha` point at the same project. A word that is a
// path is matched by directory identity, the way `project remove` matches an entry it cannot
// resolve, so a project reached by another spelling is still the project it is.
//
// Two projects with one directory name cannot be told apart by name - which is what the
// machine's own rules already say about `<project>:<ref>` - so that answer is a refusal naming
// both, and the path is the way to finish the sentence.
func soloTarget(dirs []string, word string) (string, error) {
	word = strings.TrimSpace(word)

	var named []string
	for _, dir := range dirs {
		if projectName(dir) == word {
			named = append(named, dir)
		}
	}
	if len(named) == 1 {
		return named[0], nil
	}
	if len(named) > 1 {
		return "", fmt.Errorf("%d projects are named %q (%s): name the one you mean by its path",
			len(named), word, strings.Join(named, ", "))
	}

	// Nothing by name, so read it as a path - which is also the only way to name a project
	// nothing lists, and that is the refusal below.
	want := projectIdentity(word)
	for _, dir := range dirs {
		if projectIdentity(dir) == want {
			return dir, nil
		}
	}
	return "", fmt.Errorf("%s is no project on this machine's list: %s", word, listedWord(dirs))
}

// onceEach is a list of project directories with every directory once, in the order the list
// holds them.
//
// It is the list a `solo` argument has to be read against, on both ends. A server watches every
// directory one time (projectServer.listed) and so holds one project where the file has two
// entries - /work and a symlink to it, or the same path spelled twice by hand - and a name that
// matches both of those entries is a refusal the command would give and the server would not.
// Reading the name against the deduplicated list is what makes the two ends answer the same word
// the same way.
func onceEach(paths []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, entry := range paths {
		id := projectIdentity(entry)
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, entry)
	}
	return out
}

// listedWord is the projects to point at when a name matched none of them: names with their
// directories, since the name is what was wrong and the directory is what to type instead.
func listedWord(dirs []string) string {
	if len(dirs) == 0 {
		return "nothing is listed: orc.ai project add <path> watches one"
	}
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		out = append(out, fmt.Sprintf("%s (%s)", projectName(dir), dir))
	}
	return "the projects listed are " + strings.Join(out, ", ")
}

// soloBody is what POST /solo and GET /solo answer with: whether solo is on, the project it
// names, and either a sentence about what just happened or the reason it did not.
type soloBody struct {
	Solo    bool   `json:"solo"`
	Project string `json:"project,omitempty"`
	Message string `json:"message,omitempty"`
	Error   string `json:"error,omitempty"`
}

// soloHandler is POST /solo: what `orc.ai project solo <name>` and `orc.ai project solo off`
// do to the running server.
//
// The body is optional, and so is an empty one - `{"project":"off"}`, `{"project":""}` and no
// body at all each end solo - because the two halves are one verb, and an endpoint that
// refused the emptier of the two would be a command nobody can type by hand with curl, which is
// how a person finds out what an endpoint actually does.
func soloHandler(sw soloSwitch) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !fromLoopback(r) {
			log.Printf("solo: refused a request from %s: only the loopback interface may set it", r.RemoteAddr)
			writeSoloJSON(w, http.StatusForbidden, soloBody{
				Error: "solo is only allowed from the loopback interface",
			})
			return
		}

		var body soloBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeSoloJSON(w, http.StatusBadRequest, soloBody{
				Error: fmt.Sprintf("the request is not the JSON this endpoint takes: %v", err),
			})
			return
		}

		word := strings.TrimSpace(body.Project)
		if word == "" || word == soloOffWord {
			if !sw.soloOff() {
				// Not a fault: ending a solo that is not on is what `solo off` means on a
				// machine with nothing to end, and the answer says so rather than inventing
				// an error for a command line that is not wrong.
				writeSoloJSON(w, http.StatusOK, soloBody{Message: "solo was off; nothing to end"})
				return
			}
			writeSoloJSON(w, http.StatusOK, soloBody{
				Message: "solo is off; every project listed is claimed from again",
			})
			return
		}

		if err := sw.soloOn(word); err != nil {
			// The refusal is the list's own words - a name nothing has, or a name two
			// projects share - and it comes back as a 400: whoever typed it has a typo to
			// fix, not a server to restart.
			log.Printf("solo: refused: %v", err)
			writeSoloJSON(w, http.StatusBadRequest, soloBody{Error: err.Error()})
			return
		}

		dir, on := sw.soloState()
		writeSoloJSON(w, http.StatusOK, soloBody{Solo: on, Project: dir, Message: soloOnMessage(dir)})
	}
}

// soloStateHandler is GET /solo: whether solo is on and which project it names, which is what
// `project list` and `status` ask on their way to printing something else.
func soloStateHandler(sw soloSwitch) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !fromLoopback(r) {
			writeSoloJSON(w, http.StatusForbidden, soloBody{
				Error: "solo is only allowed from the loopback interface",
			})
			return
		}
		dir, on := sw.soloState()
		writeSoloJSON(w, http.StatusOK, soloBody{Solo: on, Project: dir})
	}
}

func writeSoloJSON(w http.ResponseWriter, code int, body soloBody) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// soloOnMessage is the sentence that says a solo is on - the one line POST /solo answers with,
// the one `project list` prints and the one `status` prints. The directory is in it because two
// projects can share a name, and because it is the directory a person has to go and look at if
// this solo is not the one they meant.
//
// It says what the solo waits on rather than that the queue will be empty, because a queue can hold
// a ticket nobody will ever start and the solo ends on that all the same - which is what a person
// reading this line needs to expect, since the queue is the thing they can see.
func soloOnMessage(dir string) string {
	return fmt.Sprintf("solo is on: %s (%s) is claimed from alone until its own scan finds nothing left to start from; the other projects wait",
		projectName(dir), dir)
}

// soloTimeout is how long either direction waits for the server. It is short because the answer
// comes from a process on this machine: one that has not replied within it is not replying, and a
// `status` that hung for the length of the default client timeout would be a `status` nobody can
// run in front of a server that is wedged - which is when it gets run.
const soloTimeout = 2 * time.Second

// soloClient is the HTTP client both directions use, bounded by soloTimeout - and the same bound
// goes on every request, which is what actually covers the body read. See soloRoundTrip.
var soloClient = &http.Client{Timeout: soloTimeout}

// soloURL is the machine's own endpoint, on the one port its config names.
func soloURL(port int16) string { return fmt.Sprintf("http://127.0.0.1:%d/solo", port) }

// soloRoundTrip sends the request and reads the answer. The HTTP status is not the answer here:
// a 400 carries the refusal in the same field a 200 carries its news, so the caller reads the
// body and not the code.
//
// The bound goes on the request as well as on the client, and is cancelled with the answer read:
// the request's context is what governs the body read, so a deadline only the client carries stops
// being the bound at the moment the answer starts arriving, and it is the answer half-written on a
// server that has stopped talking which these reports must not be waiting on.
func soloRoundTrip(req *http.Request) (soloBody, error) {
	var out soloBody

	ctx, cancel := context.WithTimeout(req.Context(), soloTimeout)
	defer cancel()

	resp, err := soloClient.Do(req.WithContext(ctx))
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()

	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return out, fmt.Errorf("the answer from %s is not the JSON this endpoint writes: %v", req.URL, err)
	}
	return out, nil
}

// soloQuery asks the running server whether solo is on. An error means there was no answer to
// be had - no server, or one that did not reply in time - and every caller of this prints what
// it would have printed without it, rather than failing over a fact about somebody else's
// process.
func soloQuery(port int16) (soloBody, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, soloURL(port), nil)
	if err != nil {
		return soloBody{}, err
	}
	return soloRoundTrip(req)
}

// soloTell sets solo to one project, or ends it when word is `off`.
func soloTell(port int16, word string) (soloBody, error) {
	payload, err := json.Marshal(soloBody{Project: word})
	if err != nil {
		// A struct of strings does not fail to marshal; the error is kept rather than
		// dropped so that the day it is a different struct the caller hears about it.
		return soloBody{}, err
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, soloURL(port), bytes.NewReader(payload))
	if err != nil {
		return soloBody{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	return soloRoundTrip(req)
}

// projectSoloCommand is `orc.ai project solo <name>` and `orc.ai project solo off`.
//
// The name is checked against the machine's list before anything is sent, so a project that is
// not on the list is refused in the same words whether or not a server is up - and a server that
// is up answers the same, because it resolves the name against the projects it holds.
func projectSoloCommand(args []string) int {
	paths, code, ok := parseProjectArgs("solo", args, 1)
	if !ok {
		return code
	}
	word := paths[0]

	cfg, err := serveConfig("")
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai project solo: %v\n", err)
		return 1
	}

	if word != soloOffWord {
		// Checked against the list the server would resolve from, which is this file's list with
		// every directory once - see onceEach.
		if _, err := soloTarget(onceEach(cfg.Server.Projects), word); err != nil {
			fmt.Fprintf(os.Stderr, "orc.ai project solo: %v\n", err)
			return 1
		}
	}

	body, err := soloTell(cfg.Server.Port, word)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai project solo: %v\n", soloNoServer(err, cfg.Server.Port))
		return 1
	}
	if body.Error != "" {
		fmt.Fprintf(os.Stderr, "orc.ai project solo: %s\n", body.Error)
		return 1
	}

	fmt.Fprintln(os.Stdout, "orc.ai project solo: "+body.Message)
	if body.Solo {
		fmt.Fprintln(os.Stdout,
			"orc.ai project solo: nothing was written to a config file: solo is this server's memory, and it ends with the process, with `solo off`, or when that project's own scan finds nothing left to start from - which is not the same as its queue being empty")
	}
	return 0
}

// soloNoServer is what a failed request means, said as the fault rather than as the socket
// error: solo lives in a running server, so what is missing is that server, and a refused
// connection is not the thing a person can act on.
func soloNoServer(err error, port int16) error {
	return fmt.Errorf("nothing answering on 127.0.0.1:%d: solo is a running server's memory, so start it (orc.ai serve) and ask again (%v)",
		port, err)
}

// soloReportLine is the line `project list` adds when the running server says solo is on, and
// "" when there is nothing to add - solo off, or no server to ask. It cannot fail: these
// commands report on a machine, and a machine whose server is down is reported on anyway.
func soloReportLine(port int16) string {
	body, err := soloQuery(port)
	if err != nil || !body.Solo || body.Project == "" {
		return ""
	}
	return soloOnMessage(body.Project)
}

// soloReportFor is the same line told from inside one project's report, where the question is
// whether it is *this* project being claimed from - the answer that decides whether to wait or
// to go and look at the queue in front. A report with no server to ask says nothing, which is
// what it said before solo existed.
func soloReportFor(port int16, dir string) string {
	body, err := soloQuery(port)
	if err != nil || !body.Solo || body.Project == "" {
		return ""
	}
	line := soloOnMessage(body.Project)
	if projectIdentity(body.Project) == projectIdentity(dir) {
		return line
	}
	return line + "; this project waits behind it"
}
