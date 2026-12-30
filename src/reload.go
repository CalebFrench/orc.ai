package main

// Reloading the config without restarting the server.
//
// The config is read once at startup and published from then on: the server runs on
// whatever configHolder holds, a run keeps the snapshot it claimed with, and every
// tick takes one at the top of the tick. A reload re-reads the same layers, validates
// the result the same way startup does, and swaps the pointer - so a prompt, a model,
// a next map, a timeout or an agent's max can be changed while the queue is running,
// which is exactly when a person wants to change them and exactly what a restart
// would destroy.
//
// Six settings are not reloadable, because they are not a value the loop reads but a
// fact the process is committed to: server.port and server.operatorPort (two bound
// sockets, and a reload opens no listener), docker.workDir (the repository every
// worktree is cut from) and the three mailbox directories (where the
// ticket files already are). A reload that moves one is refused with every one of them
// named and the reason given, and the live config keeps serving. The reasons live in
// restartOnly below, which is the list the doc of OrcAiConfig carries as well.
//
// A reload that is refused costs the running server nothing: the diff, the mount check
// and the rewriting of the files the containers read all happen before the swap, so a
// config that fails any of them is never the config anything runs on.
//
// The two entry points are the same call: SIGHUP, and POST /reload on the MCP
// listener, which answers with the config paths that differ.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"reflect"
	"sort"
	"strings"
	"sync"
	"syscall"
)

// configHolder is the config the server is running on: one pointer behind a mutex, so
// a reload can publish a new one while the runs already going keep the snapshot they
// claimed with.
//
// A published config is never written to. Every reader - the poll, a run, a request -
// takes the pointer it wants and holds it for its own duration, which is what makes a
// swap safe without stopping anything.
type configHolder struct {
	// load re-reads the layers this process started from, and is the reason a reload
	// reads what startup read rather than whatever the words `-config` and
	// `./config.yaml` mean to whoever sends the signal. The server's holder loads the
	// machine's file it was given and nothing else, since a server has no project of its
	// own; a test's holder loads the one project file it was handed. See newConfigHolder
	// and newServerConfigHolder.
	//
	// The files are remembered as a function rather than as paths because they are not
	// one path any more: -config names the machine's file, and the project is a
	// directory. A holder that stored a single path could not tell the two apart, and
	// reading a machine's file as a project's is refused outright.
	load func() (*OrcAiConfig, error)

	mu   sync.RWMutex
	cur  *OrcAiConfig
	hold *agentGateSet

	// wake is closed and replaced whenever a config is published. The poll waits on
	// it beside its timer, so a reload that made mailbox.poll shorter is felt at
	// once rather than when the interval it replaced runs out. A waiter takes the
	// channel before it reads the config, so a publish between the two is one the
	// wait sees as already over, and a wake nobody is waiting on costs nothing.
	wake chan struct{}

	// noAgentFiles says this holder's config owns no agent directory, so publishing a config
	// rewrites no files. The machine's holder is the one that sets it: its config is read with
	// no project to measure a relative docker.agentDir against, which leaves the working
	// directory as the base - and the working directory is the one place a server neither reads
	// nor acts on, since it is only where a person happened to stand. The projects on its list
	// each write their own pair, from their own holder, measured from themselves, so skipping
	// here costs a run nothing. See newServerConfigHolder.
	noAgentFiles bool

	// reloadMu serialises reloads, so a SIGHUP that lands beside a POST cannot have
	// either diff against a config the other has already replaced.
	reloadMu sync.Mutex

	// guard is what this holder asks of every new config before publishing it, beyond what
	// the config's own loading says: nil asks nothing, and an error refuses the new config
	// the way a file that will not parse does, so the holder keeps serving what it loaded
	// with. A watched project's holder is given one for the settings that only the machine's
	// set of projects can judge - see projectServer.dirGuard - because one project's reload
	// is the one moment it can come to share a directory with another without either file
	// being read again by anyone but the project that moved.
	guard func(*OrcAiConfig) error

	// claimStopped, runsUp and quiet are a project's holder being told its project has come
	// off the machine's list while a run of it was in flight: the flag that stops it claiming,
	// the runs it has up which are the only reason its mailbox loop is still turning, and the
	// one-shot notice that the last of them has gone. See projectServer.pendingRemoval. They
	// are guarded by mu rather than by a lock of their own because every reading of them is
	// about the same fact - is this project still here, and is anything of it still running -
	// and because the notice has to be read and cleared in the one step that decrements.
	claimStopped bool
	runsUp       int
	quiet        func()
}

// newConfigHolder publishes cfg and opens a gate per agent it configures. path is the
// project layer a reload re-reads, the machine's own layer being found by the usual
// route beside it.
//
// That is a holder for a test, and every caller here is one: a test holds one project's
// config file and wants a reload to re-read that file, which is what holderOf and the
// reload and workflow fixtures hand it. A running server is not one of them - it has no
// project, and reading a machine's file as a project's is refused by the level rules - so
// production goes through newServerConfigHolder, and a server started for real has no
// reason to name a project file at all.
func newConfigHolder(path string, cfg *OrcAiConfig) *configHolder {
	return &configHolder{
		load: func() (*OrcAiConfig, error) { return loadConfig(path) },
		cur:  cfg,
		hold: newAgentGateSet(cfg),
		wake: make(chan struct{}),
	}
}

// newServerConfigHolder is the holder a running server keeps: the machine's config file
// as its -config named it, which is the whole of what serveConfig read to start the
// process. A reload of this holder re-reads that same file, so a server started with
// `serve -config /srv/machine.yaml` reloads that file and not the machine's default one.
//
// It is a function rather than the project path newConfigHolder takes because the server
// has no project path: -config stopped naming one when a project became a directory, and
// reading a machine's file as though it were a project's is refused by the layer rules.
//
// The gate set it opens is never claimed on a server that serves a list: every claim goes
// through the gates of the project that claimed, one set per project. The machine's own
// `agents:` entries still bind a serve, but by the other route - capacity.reserve refuses a
// claim at the count of that agent's containers, which is machine-wide and needs no gate of
// this holder to do it.
//
// Nor does this holder write the two files the containers read. The machine has no agent
// directory of its own: docker.agentDir at the machine layer has no project to hang under, so it
// resolves against the working directory, which is the directory serve disowns - while every
// project reads the setting off this same layer and writes the pair under itself. A reload of the
// machine's file moves those files by reloading the projects, which is what
// projectServer.reload goes on to do, and writes nothing where the process happens to stand.
func newServerConfigHolder(machineFile string, cfg *OrcAiConfig) *configHolder {
	return &configHolder{
		load:         func() (*OrcAiConfig, error) { return serveConfig(machineFile) },
		cur:          cfg,
		hold:         newAgentGateSet(cfg),
		wake:         make(chan struct{}),
		noAgentFiles: true,
	}
}

// stopClaims tells a project's holder that its project has come off the machine's list: it is
// to claim nothing more. It answers how many runs the project has up, which is the number the
// pending removal's log line quotes and the whole of the other decision: zero means the mailbox
// loop can end now rather than at some later tick, which matters because a loop can be blocked
// inside the very poll that would have noticed.
//
// The flag and the count are read in the one step because they decide one thing together, and a
// run that came and went between the two would make "end it now" the answer to a question the
// holder no longer asks.
func (h *configHolder) stopClaims() (up int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.claimStopped = true
	return h.runsUp
}

// claimsStopped says this holder's project is off the list its server watches, and that its
// mailbox loop is turning for its in-flight runs and for nothing else.
func (h *configHolder) claimsStopped() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.claimStopped
}

// settledRemoval says the removal of this holder's project has finished waiting: it came off the
// list, and nothing of it is running any more. It is one question read in one step because the two
// halves decide one thing together - whether a container of this project can still be mounting the
// directories its config named - and reading them apart would let a run come and go between the
// flag and the count and answer the question of a project that is neither case.
//
// The count is the holder's own, so it sees the runs this process claimed and nobody else's; a run
// a previous server started leaves this answering true. projectServer.claimOf is where that matters,
// and its comment says what the harm amounts to there.
func (h *configHolder) settledRemoval() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.claimStopped && h.runsUp == 0
}

// resumeClaims is a project that came back onto the list after coming off it: its queue may be
// claimed from again. The runs it has up were counted throughout, so nothing is restored but the
// flag - and a project that never left says nothing here at all.
//
// The armed quiet notice goes with the flag, on the same grounds the flag itself is cleared: a run
// that was up when the project came off the list is still up now, and it is the last run of a
// project that is *gone* that ends a mailbox loop, which a project that has come back is not.
//
// An armed notice left behind could not end anything on its own, because `downRuns` reads one only
// while the claims are stopped: the pair is what makes a notice that outlived its removal harmless,
// and neither half has to be trusted alone. Which of the two a change has broken is what the
// holder's own test says, since a test of the outcome passes with either in place - see
// TestAResumedProjectCarriesNoNoticeOfTheRemovalThatWasUndone.
func (h *configHolder) resumeClaims() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.claimStopped = false
	h.quiet = nil
}

// upRuns counts one claimed run of this holder's project, from the moment the claim has a run id
// to the cleanup that moves the ticket out of active.
func (h *configHolder) upRuns() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.runsUp++
}

// downRuns is that same run over, and is the moment a project that has come off the list can let
// go of its mailbox loop. `quiet` is called with no lock held, once, by whichever run turns out to
// be the last - which is the count reaching zero, and not merely a count going down. A notice
// fired at the first of two runs would end a loop with a run of that project still going, against
// the one promise a pending removal makes.
func (h *configHolder) downRuns() {
	h.mu.Lock()
	if h.runsUp > 0 {
		h.runsUp--
	}
	var notice func()
	if h.claimStopped && h.runsUp == 0 {
		notice, h.quiet = h.quiet, nil
	}
	h.mu.Unlock()

	if notice != nil {
		notice()
	}
}

// onQuiet arms the notice that a project off the list has just lost its last run. Whoever
// watches the project arms it, and it is held only until it fires: a notice that went off every
// time any run ended is a notice nobody asked for. It is set under the holder's own lock because
// a finishing run reads it from another goroutine.
func (h *configHolder) onQuiet(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.quiet = fn
}

// published is the current wait-for-the-next-config channel. See configHolder.wake.
func (h *configHolder) published() <-chan struct{} {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.wake
}

// current is the caller's snapshot of the live config. Nothing that takes one sees it
// change under it.
func (h *configHolder) current() *OrcAiConfig {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.cur
}

// gates are the per-agent limits that go with the live config. The set outlives every
// config in it: a run holds a slot through the gate its agent had at claim time, and
// a reload moves limits, not gates.
func (h *configHolder) gates() *agentGateSet { return h.hold }

// reloadResult is what a reload says it did: the config paths that differ, which is
// the record a reload leaves of itself.
//
// On a server that watches a list, a path is spelled with its project on the front of it -
// `project /srv/alpha: agents.coder.model` - because the same setting moved in two projects is
// two changes, and the one thing a person reading the report needs is which project to go and
// look at. The server's own settings, which no project owns, stand alone. The other two
// answers are about the list rather than about a setting: the projects this reload started
// watching, and the projects it could not read at all and left serving what they already had.
type reloadResult struct {
	Changed []string

	// Watched are the project directories this reload took on, having not had them
	// before: a project added to server.projects since the server came up is read and
	// polled from here.
	Watched []string

	// Faults are the projects whose config this reload could not read, each named with
	// what it said. Their holders kept the config they loaded with, so a fault is a report
	// about a file rather than a hole in the server.
	Faults []projectFault
}

// reload re-reads the config layers, validates the result, refuses anything the
// running process cannot change, and publishes. On any refusal the live config keeps
// serving and the error says why.
func (h *configHolder) reload() (reloadResult, error) {
	h.reloadMu.Lock()
	defer h.reloadMu.Unlock()

	next, err := h.load()
	if err != nil {
		return reloadResult{}, fmt.Errorf("the config does not load: %w", err)
	}
	// What the machine's set of projects has to say about this new config, asked before
	// anything is diffed or written: a project that may not hold the directories its new
	// config names writes nothing at all.
	if h.guard != nil {
		if err := h.guard(next); err != nil {
			return reloadResult{}, err
		}
	}

	live := h.current()
	changed := configDiff(live, next)

	if refusal := structuralRefusal(live, next, changed); refusal != nil {
		return reloadResult{}, refusal
	}

	// Everything a published config has to be able to do, done before it is
	// published: a mount whose source is missing and a model catalog that cannot be
	// written are refused here rather than met by a run that starts on the new
	// config and cannot be built.
	if err := next.checkMountSources(); err != nil {
		return reloadResult{}, err
	}
	// The two files the containers read are part of that set for a holder with an agent
	// directory of its own, and for no other: see configHolder.noAgentFiles.
	if !h.noAgentFiles {
		if err := rewriteAgentFiles(live, next, changed); err != nil {
			return reloadResult{}, fmt.Errorf("the agent files could not be rewritten: %w", err)
		}
	}

	h.mu.Lock()
	h.cur = next
	close(h.wake)
	h.wake = make(chan struct{})
	h.mu.Unlock()
	// The gates follow the config: an agent added gets one, an agent removed is
	// retired, and every max that moved takes effect for the next claim.
	h.hold.applyLimits(next)

	return reloadResult{Changed: changed}, nil
}

// structuralChange refuses a reload that moves a setting the process is committed to.
// It names each one and says a restart is what moves it.
type structuralChange struct {
	paths   []string
	reasons []string
}

func (e *structuralChange) Error() string {
	return strings.Join(e.reasons, "; ")
}

// restartOnly is the set a reload cannot move, with the reason for each. It is the
// same set the doc comment of OrcAiConfig lists and each restart field repeats.
var restartOnly = map[string]string{
	"server.port":         "it is a bound socket",
	"server.operatorPort": "it is a bound socket too, and no reload opens a listener",
	"docker.workDir":      "it is the repository every worktree is cut from",
	"mailbox.blocked":     "the ticket files are already there",
	"mailbox.active":      "the ticket files are already there",
	"mailbox.complete":    "the ticket files are already there",
}

// structuralRefusal compares the changed paths with the set a running server cannot
// move, and answers nil when none of them is in it.
func structuralRefusal(live, next *OrcAiConfig, changed []string) error {
	var paths, reasons []string
	for _, path := range changed {
		why, structural := restartOnly[path]
		if !structural {
			continue
		}
		paths = append(paths, path)
		reasons = append(reasons, fmt.Sprintf("%s changes from %s to %s: %s, so a reload cannot move it - restart orc.ai",
			path, configValueAt(live, path), configValueAt(next, path), why))
	}
	if len(paths) == 0 {
		return nil
	}
	return &structuralChange{paths: paths, reasons: reasons}
}

// reloadStatus is the answer POST /reload gives a refused reload: 409 for a setting
// that needs a new process, 400 for a config that would not have loaded at all.
func reloadStatus(err error) int {
	var structural *structuralChange
	if errors.As(err, &structural) {
		return http.StatusConflict
	}
	return http.StatusBadRequest
}

// rewriteAgentFiles rewrites the two files the server generates for the containers,
// when what they are built from changed. Runs read the catalog and the way back to
// this server out of those files, so a reload that moved docker.modelBaseURL or the
// model an agent points at has to rewrite them or the change never reaches a run.
//
// It is called before the new config is published, so a router that will not answer
// refuses the reload instead of leaving the next run with a catalog for a model that
// is not there.
//
// A holder whose config names no agent directory of its own does not call it: the directory it
// would write would be the working directory. See configHolder.noAgentFiles.
func rewriteAgentFiles(live, next *OrcAiConfig, changed []string) error {
	if changedAny(changed, "docker.agentDir") {
		// The URL inside it is built from server.port, which a reload cannot move, so
		// this only differs when the directory did.
		if err := writeMCPConfig(next); err != nil {
			return err
		}
	}
	if changedAny(changed, "docker.modelBaseURL", "agent.decision.model") || changedAnyPrefix(changed, "agents.", "model", "provider") {
		if err := writeModelsConfig(next); err != nil {
			return err
		}
	}
	return nil
}

// changedAny reports whether any changed path is one of these.
func changedAny(changed []string, paths ...string) bool {
	for _, got := range changed {
		for _, want := range paths {
			if got == want {
				return true
			}
		}
	}
	return false
}

// changedAnyPrefix reports whether a changed path is one of these fields of any agent:
// agents.<name>.model and agents.<name>.provider are what the model catalog is built
// from, and so is an agent appearing or going, which is reported as agents.<name>.
func changedAnyPrefix(changed []string, prefix string, fields ...string) bool {
	for _, got := range changed {
		rest, ok := strings.CutPrefix(got, prefix)
		if !ok {
			continue
		}
		parts := strings.Split(rest, ".")
		if len(parts) == 1 || changedAny(parts[1:], fields...) {
			return true
		}
	}
	return false
}

// reloadHandler is POST /reload: what SIGHUP does, answered with the paths that
// changed. It rides the same listener as /mcp, so it inherits the port and the bind
// address, and it is the reason the reload is checked for coming from the loopback
// interface: this endpoint rewrites what every future run will do, and a server bound
// to a routable address must not have that open to the network.
//
// It reloads the whole of what the process serves - the machine's file, its list, and every
// project's config - and says so per project, including the projects it refused. A 200 that
// quietly left one out would be the worst kind of yes: whoever typed it is deciding whether a
// restart follows.
func reloadHandler(rl reloader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !fromLoopback(r) {
			log.Printf("reload: refused a request from %s: only the loopback interface may reload", r.RemoteAddr)
			writeReloadJSON(w, http.StatusForbidden, reloadBody{
				Error: "reload is only allowed from the loopback interface",
			})
			return
		}

		res, err := rl.reload()
		if err != nil {
			log.Printf("reload: refused: %v", err)
			body := reloadBody{Error: err.Error()}
			var structural *structuralChange
			if errors.As(err, &structural) {
				body.Structural = structural.paths
			}
			writeReloadJSON(w, reloadStatus(err), body)
			return
		}

		log.Printf("reload: %s", describeReload(res))
		writeReloadJSON(w, http.StatusOK, reloadBody{
			Reloaded: true,
			Changed:  res.Changed,
			Watched:  res.Watched,
			Refused:  refusedBody(res.Faults),
		})
	}
}

// reloadBody is POST /reload's answer: whether it happened, what changed when it did,
// and why not when it did not - with the settings named that need a restart.
//
// `watched` and `refused` are the two answers a list adds: the projects this reload took on,
// and the projects whose config it could not read. A refusal is a list item rather than the
// body's `error`, because a reload that read three of four projects did something; `error` is
// for the reload that did nothing at all.
type reloadBody struct {
	Reloaded   bool             `json:"reloaded"`
	Changed    []string         `json:"changed,omitempty"`
	Structural []string         `json:"structural,omitempty"`
	Error      string           `json:"error,omitempty"`
	Watched    []string         `json:"watched,omitempty"`
	Refused    []refusedProject `json:"refused,omitempty"`
}

// refusedProject is one project a reload could not read, in the answer: the directory, and what
// its config said.
type refusedProject struct {
	Project string `json:"project"`
	Error   string `json:"error"`
}

// refusedBody is the faults of a reload as the answer spells them.
func refusedBody(faults []projectFault) []refusedProject {
	if len(faults) == 0 {
		return nil
	}
	out := make([]refusedProject, 0, len(faults))
	for _, f := range faults {
		out = append(out, refusedProject{Project: f.Project, Error: f.Err.Error()})
	}
	return out
}

func writeReloadJSON(w http.ResponseWriter, code int, body reloadBody) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// describeReload is the log line a reload leaves: what moved, or that nothing did.
//
// The projects a reload could not read are named at the end of the line. Last because it is the
// part that needs doing: the settings that came through are already known to whoever edited
// them, and the project that did not is the one they have to be told about. Named by directory,
// and not with the fault after it, because the fault has been said already - once, as a warning
// naming the project, at the moment the reload reached it, which is the same line startup leaves
// for a project that will not read. Repeating it here would end every SIGHUP with each refusal
// twice over.
func describeReload(res reloadResult) string {
	line := "nothing changed"
	if len(res.Changed) > 0 {
		line = fmt.Sprintf("%d setting(s) changed: %s", len(res.Changed), strings.Join(res.Changed, ", "))
	}
	if len(res.Watched) > 0 {
		line += fmt.Sprintf("; watching %d new project(s): %s", len(res.Watched), strings.Join(res.Watched, ", "))
	}
	if len(res.Faults) > 0 {
		dirs := make([]string, 0, len(res.Faults))
		for _, f := range res.Faults {
			dirs = append(dirs, f.Project)
		}
		line += fmt.Sprintf("; %d project(s) refused: %s", len(res.Faults), strings.Join(dirs, ", "))
	}
	return line
}

// fromLoopback reports whether the request reached us from the machine the server is
// on. A listener reports its peer as an IP:port, so that is what is read: loopback in
// either family, the v4-in-v6 form a dual-stack listener hands out, and localhost
// spelled out. An address that cannot be read is not an address to reload for,
// whatever wrote those bytes into the request.
func fromLoopback(r *http.Request) bool {
	host := strings.TrimSpace(r.RemoteAddr)
	if withoutPort, _, err := net.SplitHostPort(host); err == nil {
		host = withoutPort
	}
	if host == "localhost" {
		return true // a peer spelled rather than numbered
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false // an address we cannot read is not one we will reload for
	}
	return addr.Unmap().IsLoopback()
}

// reloadOnSIGHUP reloads whenever the process is sent SIGHUP, which is the same call
// POST /reload makes and the reason a reload works without an HTTP client. What it
// did, or why it did not, goes to the log, and the process keeps running either way:
// a bad edit to the config is a log line, not a server that stops.
func reloadOnSIGHUP(ctx context.Context, rl reloader) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGHUP)
	defer signal.Stop(sig)

	for {
		select {
		case <-ctx.Done():
			return
		case <-sig:
			res, err := rl.reload()
			if err != nil {
				log.Printf("reload: refused: %v", err)
				continue
			}
			log.Printf("reload: %s", describeReload(res))
		}
	}
}

// configDiff lists the config paths where two configs disagree, spelled the way the
// config spells them: agents.coder.prompt, agents.review.next, agent.decision.model,
// docker.image. An entry of a map that is there on one side only is reported as the
// entry - agents.intern, added or removed whole - and a list is one path rather than
// one per element, since a replaced list says nothing element by element.
//
// Fields the config file cannot say - Name, Instance, the files that were read - are
// not paths and are left out.
func configDiff(live, next *OrcAiConfig) []string {
	var out []string
	diffValue(reflect.ValueOf(*live), reflect.ValueOf(*next), "", &out)
	sort.Strings(out)
	return out
}

// mountListType is the one config value that is a struct and a setting at once: a
// mount list carries its entries and the tag they arrived under, and a reload names
// the list - docker.mounts, agents.coder.mounts - rather than a path per half of it.
var mountListType = reflect.TypeOf(MountList{})

// mountListChanged answers whether two mount lists give a container anything different.
// The tag is not part of the answer: it says how the layer wrote the list, and a file
// that drops its !override over a list nobody else touched still mounts what it did.
func mountListChanged(a, b MountList) bool {
	return !sameValue(reflect.ValueOf(a.Entries), reflect.ValueOf(b.Entries))
}

func diffValue(a, b reflect.Value, path string, out *[]string) {
	for a.Kind() == reflect.Pointer {
		if a.IsNil() || b.IsNil() {
			if a.IsNil() != b.IsNil() {
				*out = append(*out, path)
			}
			return
		}
		a, b = a.Elem(), b.Elem()
	}

	switch a.Kind() {
	case reflect.Struct:
		if a.Type() == mountListType {
			if mountListChanged(a.Interface().(MountList), b.Interface().(MountList)) {
				*out = append(*out, path)
			}
			return
		}
		for i := 0; i < a.NumField(); i++ {
			field := a.Type().Field(i)
			name, ok := configFieldName(field)
			if !ok {
				continue
			}
			child := name
			if path != "" {
				child = path + "." + name
			}
			diffValue(a.Field(i), b.Field(i), child, out)
		}

	case reflect.Map:
		if a.Type().Elem().Kind() != reflect.Struct {
			// A map of values - agents.<name>.next - is one setting: the whole of it
			// is what changed, and a path per key would read as five.
			if !sameValue(a, b) {
				*out = append(*out, path)
			}
			return
		}
		// A map of entries - the agents - is compared entry by entry, so a reload
		// names the field rather than the map.
		for _, key := range unionOfKeys(a, b) {
			child := path + "." + key
			av, bv := a.MapIndex(reflect.ValueOf(key)), b.MapIndex(reflect.ValueOf(key))
			if !av.IsValid() || !bv.IsValid() {
				*out = append(*out, child)
				continue
			}
			diffValue(av, bv, child, out)
		}

	default:
		if !sameValue(a, b) {
			*out = append(*out, path)
		}
	}
}

// sameValue answers whether two config values say the same thing. A list or map that
// is unset and one that is set to nothing say the same thing - neither names anything -
// and everything else is compared by value, which for a pointer means what it points
// at rather than where.
func sameValue(a, b reflect.Value) bool {
	switch a.Kind() {
	case reflect.Slice, reflect.Map:
		if a.Len() == 0 && b.Len() == 0 {
			return true
		}
	}
	return reflect.DeepEqual(a.Interface(), b.Interface())
}

// configFieldName is what a field is called in the config file: its yaml tag, and not
// at all when the file cannot say it - an unexported field, or one tagged "-", which
// is filled in at run time rather than read.
func configFieldName(field reflect.StructField) (string, bool) {
	if field.PkgPath != "" {
		return "", false
	}
	name, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
	switch name {
	case "-":
		return "", false
	case "":
		return strings.ToLower(field.Name), true
	default:
		return name, true
	}
}

// unionOfKeys is the keys of both maps, sorted, so a diff reads the same way twice.
func unionOfKeys(a, b reflect.Value) []string {
	seen := map[string]bool{}
	var keys []string
	for _, m := range []reflect.Value{a, b} {
		for _, k := range m.MapKeys() {
			key := fmt.Sprint(k.Interface())
			if !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
	}
	sort.Strings(keys)
	return keys
}

// configValueAt spells the value a config holds at a dotted path, for the refusal that
// has to say what changed from what to what. Everything reads as %v, with the two
// answers a person needs to tell apart: nothing where the config says nothing, and
// unset where the field has no value at all.
func configValueAt(cfg *OrcAiConfig, path string) string {
	v := reflect.ValueOf(cfg)
	for _, seg := range strings.Split(path, ".") {
		for v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return "unset"
			}
			v = v.Elem()
		}
		switch v.Kind() {
		case reflect.Struct:
			found := false
			for i := 0; i < v.NumField(); i++ {
				if name, ok := configFieldName(v.Type().Field(i)); ok && name == seg {
					v, found = v.Field(i), true
					break
				}
			}
			if !found {
				return "unset"
			}
		case reflect.Map:
			mv := v.MapIndex(reflect.ValueOf(seg).Convert(v.Type().Key()))
			if !mv.IsValid() {
				return "unset"
			}
			v = mv
		default:
			return "unset"
		}
	}
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return "unset"
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Map, reflect.Slice:
		if v.Len() == 0 {
			return "nothing"
		}
	}
	return fmt.Sprintf("%v", v.Interface())
}
