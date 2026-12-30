// The operator endpoint.
//
// A run talks to this process with the identity the process gave it: the run id is minted
// here, written into the `.wip` name, put in the container's environment, and carried back
// in a header on every call. Nothing else on the machine can produce it, which is the whole
// of the authentication - and the whole of what it proves, which is "I am that run". It says
// nothing about who, if anyone, is holding the keyboard.
//
// A person is the other caller. They have no run id, they are not inside a container this
// machine started, and increasingly they are not at a keyboard either: they are somewhere
// with a phone, and a model is reading the answer off a message. What they can carry instead
// is a secret. So this is the second door: a second MCP listener on its own port, with no
// tools in common with the run-facing one, opened by a bearer token.
//
// Two doors rather than one door with two sets of tools, because a shared listener makes
// every mistake a routing mistake. On one port, a request that forgot its run header is
// indistinguishable from an operator's request; a run that learned the URL of the operator
// surface would be one header away from cancelling somebody else's ticket, and the check
// that keeps them apart would have to be written per tool, forever, on a socket whose whole
// job is to answer both. On two ports the check is the port: an agent's mcp.json names the
// run-facing one and has no idea the other exists, and nothing this process writes into a
// container says where the operator door is or what opens it.
//
// The key lives in a file, not in the config. The config is copied around - read into a
// process's memory, quoted in a bug report, committed by someone who wants their port set
// and did not look at the line above it - and a secret in a file that travels is a secret
// published. It is read on every request rather than once at startup, because the way to
// take back access to a machine you exposed is to rewrite one file, and a token cached in
// memory keeps working until a restart nobody was waiting for. Rewriting it revokes the old
// one with the next call; emptying the file locks the door from the inside.
//
// The three ways a request fails to open the door - no token, the wrong token, a token that
// worked until a minute ago - answer with the same bytes, in the same order, with nothing in
// the text to say which of them it was. That is not politeness. "Revoked" tells whoever sent
// it that the key they hold is real and known here, and that is a fact about this machine
// worth more than the refusal says.
package main

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// operatorPath is where the operator endpoint serves MCP. The same path as the
	// run-facing one on a different port: what tells the two apart is the socket, and a
	// person copying a URL from one machine's notes to another's changes one number.
	operatorPath = "/mcp"

	// operatorTokenPerm is the only mode the token file is read under. A file the group
	// or the world can read is not a secret, and the fix is one command, so this is a
	// refusal rather than a warning: a daemon that logged "permissions look wrong" next to
	// a token every user on the box can read would be describing the leak and serving it.
	operatorTokenPerm os.FileMode = 0o600

	// defaultOperatorTokenDir and operatorTokenFileName are where the refusals send the
	// reader: the machine's own config directory, spelled as a person writes it, with a
	// name that says what is in it. The file is never created here - a server that wrote
	// the thing that opens it would be handing out keys to whoever could start it.
	defaultOperatorTokenDir = "~/.config/orc.ai"
	operatorTokenFileName   = "operator.token"
)

// operatorAuthRefusal is the entire body of the answer to a request the token did not open,
// and the entire difference between that answer and any other. It says only that the request
// did not pass, which is the whole truth of the case, and nothing about what was expected,
// what arrived, or whether it ever arrived.
//
// It is a JSON-RPC error rather than prose because the caller is a model-driven client whose
// transport is speaking JSON-RPC, and a 401 with an unparseable body has a way of being
// retried forever by a client that cannot tell a refusal from a hiccup.
const operatorAuthRefusal = `{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"orc.ai: not authorized"}}` + "\n"

// operatorToken is the machine's bearer token, read off the file server.operatorTokenFile
// names.
//
// It is read again for every request, and that is the design rather than the expense: the
// file is one line, the read is a syscall, and the alternative - reading it once at startup -
// means revoking a leaked token needs a restart of the process that is also running other
// people's tickets. Replacing the file, emptying it, or taking it away all take effect on the
// next call.
//
// The file holds the token and nothing else: one line, an optional trailing newline. Anything
// more is a file somebody pasted into, and a token with a comment after it is a token that
// fails to match for a reason nobody can see in the file.
//
// The mode is checked on the same stat as the read, so a file that became group-readable
// between startup and now is refused now, not at the moment it was opened.
func operatorToken(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New(operatorTokenFileSetting + " names no file")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", operatorTokenFileSetting, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s: %s is not a regular file", operatorTokenFileSetting, path)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return "", fmt.Errorf("%s: %s is mode %04o: the operator token must be readable by its owner and nobody else, so chmod 600 it",
			operatorTokenFileSetting, path, perm)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", operatorTokenFileSetting, err)
	}
	line, rest, _ := strings.Cut(strings.TrimSpace(string(data)), "\n")
	if strings.TrimSpace(rest) != "" {
		return "", fmt.Errorf("%s: %s holds more than one line: the file is the token and nothing else",
			operatorTokenFileSetting, path)
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return "", fmt.Errorf("%s: %s holds no token", operatorTokenFileSetting, path)
	}
	return line, nil
}

// bearerToken is the token the request carried, "" when it carried none or carried it in a
// shape that is not the one this endpoint speaks.
//
// Only `Authorization: Bearer <token>` counts. The header the run-facing door uses is the run
// id and is not read here at all: a request that walked in from a container with its run id
// and no bearer token gets the same answer as one with no credentials whatsoever.
func bearerToken(r *http.Request) string {
	const prefix = "Bearer "
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if h == "" || len(h) < len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(h[len(prefix):])
}

// refuseOperator answers a request the token did not open.
//
// One function, one body, one set of headers, called for every way a request can fail to
// authenticate: that is what makes the three of them - none, wrong, revoked - one answer from
// the outside. Nothing about which of them happened is written here, in the body or in the
// log, because a log line that says "token revoked" is a signal to whoever sent it that they
// had once been right.
func refuseOperator(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", fmt.Sprint(len(operatorAuthRefusal)))
	h.Set("WWW-Authenticate", `Bearer realm="orc.ai"`)
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = io.WriteString(w, operatorAuthRefusal)
}

// operatorGate wraps the operator handler with the token check and the reading of the file
// the token comes from.
//
// The path is asked of the live config for every request rather than captured once, because
// server.operatorTokenFile is reloadable: pointing it at a different file is how a rotated
// secret is put to work, and a gate holding the path it started with would keep checking the
// old file after the reload that was supposed to stop it.
type operatorGate struct {
	side operatorSide

	// next is what a request that passed goes to: the operator mux. Set with the gate,
	// never swapped, which is why it is not an argument of check.
	next http.Handler

	// The last fault the file gave, and when it was said. A broken token file fails every
	// request, and a client that retries - which a model-driven client does - turns that
	// into a line per retry for a fault that is one line long and will not change until
	// somebody fixes the file. Said once, and again when it changes or after a minute, is
	// what a person reading the log at the other end needs.
	faultMu   sync.Mutex
	lastFault string
	saidAt    time.Time
}

// check answers whether this request opened the door, and reports the reason it did not to
// the machine's log - never to the caller, which is the point of the whole arrangement.
func (g *operatorGate) check(r *http.Request) bool {
	want, err := operatorToken(g.side.current().Server.OperatorTokenFile)
	got := bearerToken(r)
	if err == nil && got != "" && subtle.ConstantTimeCompare([]byte(want), []byte(got)) == 1 {
		return true
	}
	if err != nil {
		// The file is the fault, not the request. Worth saying, since every call is about to
		// be refused and the operator's question will be why.
		g.noteFault(err)
	}
	return false
}

// noteFault says the token file's fault at most once a minute, and at once when it is a
// different fault than the last one said.
func (g *operatorGate) noteFault(err error) {
	g.faultMu.Lock()
	defer g.faultMu.Unlock()
	if g.lastFault == err.Error() && time.Since(g.saidAt) < time.Minute {
		return
	}
	g.lastFault, g.saidAt = err.Error(), time.Now()
	log.Printf("operator endpoint: %v", err)
}

// ServeHTTP answers every request on the operator port, and every method: the streamable
// transport opens a GET stream as well as posting to the same path, and a GET that skipped
// the token check would be a way to watch an operator session without the key.
func (g *operatorGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !g.check(r) {
		refuseOperator(w)
		return
	}
	g.next.ServeHTTP(w, r)
}

// newOperatorServer builds the second listener, or nil when this machine has not asked for
// one. It does not start serving; see serve.
//
// The port comes from the config the process started on, exactly as the run-facing one does:
// a socket is bound once, and no reload opens a listener. The token path is not read here -
// the gate reads it off the live config per request - with one exception: the file has to be
// readable now, or the endpoint that opens cannot answer anyone, and a server that started
// with an unusable key file is a server that should have said so at startup rather than
// forty refusals later.
func newOperatorServer(s operatorSide, machineFile string) (*http.Server, error) {
	cfg := s.current()
	if cfg.Server.OperatorPort == 0 {
		return nil, nil
	}
	if _, err := operatorToken(cfg.Server.OperatorTokenFile); err != nil {
		return nil, err
	}

	// A server per session, as the run-facing listener does. There is no identity to bind
	// into the handlers this time - the gate above has already decided the caller is the
	// operator, and every tool says which project it means - so the factory always hands back
	// the same tool set, and a second session is a second key holder rather than a second
	// surface.
	handler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return newOperatorMCPServer(newOperatorTools(s, machineFile))
	}, nil)

	mux := http.NewServeMux()
	mux.Handle(operatorPath, handler)

	gate := &operatorGate{side: s}
	gate.next = mux
	return &http.Server{Addr: fmt.Sprintf(":%d", cfg.Server.OperatorPort), Handler: gate}, nil
}

// operatorSide is what the operator surface asks of the process it is mounted on: the live
// config, for the project list and the token path, and a reload, for the one tool that changes
// the list. It is narrower than serverSide on purpose - the run-facing half of that interface
// answers "which project owns this run id", and nothing on this port has a run id. A project
// server satisfies it and so does one config holder, which is what lets a test drive the whole
// surface without a mailbox running behind it.
type operatorSide interface {
	current() *OrcAiConfig
	reload() (reloadResult, error)
}

// newOperatorMCPServer is the operator's tool set: the twelve of operator_tools.go, and
// nothing else. It is a function of its own so a test can list what the surface exposes
// without binding a port.
func newOperatorMCPServer(tools *operatorTools) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "orc.ai-operator", Version: operatorVersion()}, &mcp.ServerOptions{
		Instructions: operatorInstructions,
	})
	tools.register(srv)
	return srv
}

// operatorInstructions is the short brief every operator session opens with: what the answers
// look like, and the three habits that follow from that.
const operatorInstructions = `This is orc.ai, a queue of tickets that software agents work on. Every answer is prose
written for a phone screen: read it out rather than reformat it, and pass it on as it came.
Every call names its project; project_list says what there is to name, agents says who a named
project can send work to, and project_add adds to the list. A call that comes back as an error is an answer, not a crash: its text says what was
refused and what would have been accepted, so quote it rather than retrying the same call.`

// versionLine is the build this process is; the run-facing server hands the SDK a bare
// "v1.0.0" and has done for as long as nobody looked. The operator surface is the one a
// person's client will report a version of back to them when something goes wrong, so it
// reports the build that is actually answering.
func operatorVersion() string {
	line := strings.TrimSpace(versionLine())
	if line == "" {
		return "dev"
	}
	return line
}
