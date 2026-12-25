// This file is the `watch` command: follow one task through the mailbox until
// it is no longer in flight, say what happens while it waits, and exit with a
// status a shell can branch on.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
	"github.com/fsnotify/fsnotify"
)

// The exit codes, written in the usage text so a script author reads them
// there rather than in the source. 2 is already spent on usage errors, 1 is
// the run's own failure, and 3 and 4 are the two ways the watch ends without
// a run ending.
const (
	watchExitOK          = 0   // the run finished with exit 0
	watchExitFailed      = 1   // the run finished non-zero
	watchExitNotFound    = 3   // no task matched the ref, or it never started
	watchExitTimeout     = 4   // -timeout elapsed and the task was still in flight
	watchExitInterrupted = 130 // the watch was interrupted
)

const watchUsage = `Usage:
  orc.ai watch [-C dir] [-config file] [-timeout d] <ref>
  orc.ai watch help

Follow one task through the mailbox until it is no longer in flight: which
run it is, that it started, that it is still going, and how it ended. A task
already finished prints its last run and returns.

  <ref>  the task's full id, or a pattern with *, in the project the command is
         about - the directory it was run in, or the one -C names. Spell it
         <project>:<ref> to follow another project's run without a cd; a bare
         reference is looked for in that project alone.

Exit codes:
  0    the run finished with exit 0
  1    the run finished non-zero
  3    no task matched <ref>, or the task never started
  4    -timeout elapsed and the task was still in flight
  130  the watch was interrupted

Flags:
  -C path       the project directory (default: the working directory)
  -config path  the machine's config file - the server's port, cap and list of
                projects (default ~/.config/orc.ai/config.yaml)
  -timeout d    give up after this long (default 0, wait forever)
`

// runStateFunc answers what Docker says a run is doing: docker.RunState is the
// real answer, and a test supplies its own so that no daemon is needed.
type runStateFunc func(ctx context.Context, run string) (*docker.RunInfo, error)

// watchOptions tunes the follow.
type watchOptions struct {
	// Timeout is how long the watch waits before giving up; 0 waits forever.
	Timeout time.Duration
	// Now is the clock for elapsed times and heartbeats; nil is time.Now.
	Now func() time.Time
	// RunState is the container query; nil is docker.RunState.
	RunState runStateFunc
	// Beat is the heartbeat interval; 0 is 10s.
	Beat time.Duration
}

// watchCommand is the top-level "watch" subcommand.
func watchCommand(args []string) {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, watchUsage)
		os.Exit(2)
	}
	switch args[0] {
	case "help":
		fmt.Print(watchUsage)
		return
	}

	fs := flag.NewFlagSet("orc.ai watch", flag.ExitOnError)
	machineFile, projectDir := projectFlags(fs)
	timeout := fs.Duration("timeout", 0, "give up after this long (0 waits forever)")
	fs.Usage = func() { fmt.Fprint(os.Stderr, watchUsage) }
	fs.Parse(args)
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "orc.ai watch: needs a task reference")
		fs.Usage()
		os.Exit(2)
	}

	// The project says whose mailbox the task is in and whose runs the log directory
	// holds, so both come from the selected one - including when the reference names
	// another project outright.
	sel, err := selectProject(*machineFile, *projectDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai watch: %v\n", err)
		os.Exit(2)
	}
	proj, ref, err := sel.refProject(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai watch: %v\n", err)
		os.Exit(2)
	}
	cfg := proj.cfg

	// Ctrl-C ends the wait, the same as it ends the server.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	code, err := watchTask(ctx, cfg, ref, watchOptions{Timeout: *timeout, RunState: docker.RunState}, os.Stdout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai watch: %v\n", err)
	}
	os.Exit(code)
}

// watchTask follows one task by ref until it is no longer in flight, printing
// its progress to out and returning the exit code. err is set only when the
// ref cannot be resolved; the caller prints it on stderr and still exits with
// the not-found code. What the watch prints:
//
//   - one line per state change - resolved, claimed with its run id, container
//     started, first output, container gone, file back - and
//   - in between, at most one line per beat carrying the elapsed time and the
//     last complete line of the run log, and no line when nothing is new.
//
// It reads the two mailbox directories, the task file's history and the
// daemon's label query, and it writes nothing - no rename, no send, no mkdir -
// because a command that reports on a run must not be able to change it.
func watchTask(ctx context.Context, cfg *OrcAiConfig, ref string, opts watchOptions, out io.Writer) (int, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.RunState == nil {
		opts.RunState = docker.RunState
	}
	if opts.Beat <= 0 {
		opts.Beat = 10 * time.Second
	}

	// The reference resolves where the task happens to be; the id is what the
	// follow keeps using, because the file keeps changing name under it between
	// the directories and their state suffixes.
	m, err := resolveOne([]string{cfg.Mailbox.Active, cfg.Mailbox.Blocked}, ref, cfg.Mailbox.TaskExt)
	if err != nil {
		return watchExitNotFound, err
	}

	w := &watcher{
		cfg:        cfg,
		id:         m.ID,
		out:        out,
		now:        opts.Now,
		runState:   opts.RunState,
		beat:       opts.Beat,
		timeout:    opts.Timeout,
		started:    opts.Now(),
		watchedDir: map[string]bool{},
	}
	w.say("watching %s at %s", w.id, m.Path)

	// A task already out of the active directory is already done: the last
	// entry of its history is the answer, and there is nothing to wait for.
	if filepath.Dir(m.Path) == cfg.Mailbox.Blocked && !strings.HasSuffix(m.Path, task.WIPSuffix) {
		header, err := readTaskHeader(m.Path)
		if err != nil {
			return watchExitNotFound, fmt.Errorf("%s: %v", m.Path, err)
		}
		if entry, ok := lastEntry(header.History); ok {
			code, _ := w.finish(entry)
			return code, nil
		}
		w.say("%s: never started (no run recorded)", w.id)
		return watchExitNotFound, nil
	}

	return w.run(ctx)
}

// watcher is one follow: the task id it follows, where the file has been seen,
// and what it has already said, so each state change is announced once and a
// heartbeat comes only when something is new.
type watcher struct {
	cfg      *OrcAiConfig
	id       string
	out      io.Writer
	now      func() time.Time
	runState runStateFunc
	beat     time.Duration
	timeout  time.Duration
	started  time.Time

	runID string // the in-flight run id, "" until the task is claimed
	agent string // who is running it: the container's label while it lives,
	// the file's header once the container is gone
	queued    bool // queued has been said
	claim     bool // the claim and its run id have been said
	ctr       bool // the container start has been said
	orphan    bool // the missing container has been said
	pending   bool // the file is back with no record yet has been said
	everWip   bool // a run went in flight during this watch
	daemonErr bool

	lastLine string // the last complete log line printed
	anyOut   bool   // first output has been said
	lastBeat time.Time

	watchedDir map[string]bool // the mailbox directories fsnotify is on
}

func (w *watcher) say(format string, args ...any) {
	fmt.Fprintf(w.out, format+"\n", args...)
}

func (w *watcher) warn(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}

// run is the wait: re-look at where the file is and what Docker says on every
// filesystem event in the two mailbox directories and on a one second tick,
// until the task stops being in flight.
func (w *watcher) run(ctx context.Context) (int, error) {
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		// fsnotify is what makes the follow responsive; the tick still re-looks,
		// so a failure here degrades it rather than breaking it.
		w.warn("orc.ai watch: fsnotify: %v", err)
	} else {
		defer fw.Close()
	}

	wakeup := make(chan struct{}, 1)
	if fw != nil {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-fw.Events:
					// Any event in a mailbox directory is a reason to look again;
					// which file it is about is the next eval's business.
					select {
					case wakeup <- struct{}{}:
					default:
					}
				case err, ok := <-fw.Errors:
					if !ok {
						return
					}
					w.warn("orc.ai watch: %v", err)
				}
			}
		}()
	}

	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for {
		if code, done := w.eval(ctx); done {
			return code, nil
		}
		if w.timeout > 0 && w.now().Sub(w.started) >= w.timeout {
			w.say("%s: still going after %s; giving up", w.id, w.timeout)
			return watchExitTimeout, nil
		}
		w.syncWatches(fw)
		select {
		case <-ctx.Done():
			w.say("%s: watch interrupted after %s", w.id, w.now().Sub(w.started).Round(time.Second))
			return watchExitInterrupted, nil
		case <-tick.C:
		case <-wakeup:
		}
	}
}

// eval looks at where the file is now and, if it is in flight, what Docker
// says the run is doing. It prints whatever has changed and reports
// (code, true) when the follow is over.
func (w *watcher) eval(ctx context.Context) (int, bool) {
	exts := w.cfg.Mailbox.TaskExt
	activePath := taskFileIn(w.cfg.Mailbox.Active, w.id, exts)
	blockedPath := taskFileIn(w.cfg.Mailbox.Blocked, w.id, exts)

	switch {
	case activePath != "" && strings.HasSuffix(activePath, task.WIPSuffix):
		w.everWip = true
		w.evalRunning(ctx, activePath)
	case activePath != "":
		// Plain in active - or in the freeze moment just before its name
		// changes: either way it is queued.
		if !w.queued {
			w.queued = true
			w.say("%s: queued, no run yet", w.id)
		}
	case blockedPath != "":
		return w.evalHandedBack(blockedPath)
	default:
		if w.runID == "" && !w.everWip {
			// In neither directory and never claimed: it left the queue without
			// running - moved away or deleted.
			w.say("%s: left the queue without starting a run", w.id)
			return watchExitNotFound, true
		}
		// Between leaving active and landing in blocked: the handback is mid
		// rename, and the next look finds it settled.
	}
	return 0, false
}

// evalRunning is the file in flight as <id>.<run>.md.wip. The container's
// state comes from the daemon's label query rather than from the file's
// suffix, so a .wip whose container has gone is reported as having gone, not
// as running: the suffix says the file is claimed, the label says whether
// anything is actually doing the claiming.
func (w *watcher) evalRunning(ctx context.Context, path string) {
	run := task.RunFromName(path, w.cfg.Mailbox.TaskExt)
	if run != w.runID {
		// The first claim, or a new attempt after an earlier one came back
		// during this watch: everything said so far belongs to the old run.
		w.runID = run
		w.agent = ""
		w.claim, w.ctr, w.orphan, w.pending = false, false, false, false
		w.lastLine, w.anyOut = "", false
		w.lastBeat = w.now()
	}
	if !w.claim {
		w.claim = true
		w.say("%s: claimed, running as %s", w.id, run)
	}

	info, err := w.runState(ctx, run)
	switch {
	case err != nil:
		// No daemon to ask. The file name still says in flight, and the
		// handback still says how it ended; say it once and go on.
		if !w.daemonErr {
			w.daemonErr = true
			w.warn("orc.ai watch: cannot ask the daemon: %v", err)
		}
	case info == nil:
		if !w.orphan {
			w.orphan = true
			w.say("%s: run %s has no container; it just ended, or its server died - waiting for the file to come back", w.id, run)
		}
	default:
		w.agent = info.Labels[docker.LabelAgent]
		if !w.ctr {
			w.ctr = true
			w.say("%s: run %s container started (%s)", w.id, run, shortID(info.ID))
		}
	}

	w.heartbeat(path)
}

// evalHandedBack is the file back in blocked, under whatever state it is in.
// The history entry is written between the handback's two renames - freeze
// into blocked, record the attempt, unfreeze - so a file that is here with no
// entry for its run yet is mid-handback and is read again next look rather
// than announced. That window is also where a re-resolve finds nothing at
// all, which is why the follow matches on the id it already knows instead of
// on whatever a fresh lookup would offer.
func (w *watcher) evalHandedBack(path string) (int, bool) {
	if w.runID == "" {
		// It came back without a run this watch ever saw: the mailbox moved
		// it because its agent is not configured, or a person did. It never
		// started.
		w.say("%s: never started (no run was taken up)", w.id)
		return watchExitNotFound, true
	}
	header, err := readTaskHeader(path)
	if err != nil {
		return 0, false // unreadable this instant; look again
	}
	if entry, ok := lastEntryFor(header.History, w.runID); ok {
		return w.finish(entry)
	}
	if !w.pending {
		w.pending = true
		w.say("%s: file is back but has no record of run %s yet; waiting for it", w.id, w.runID)
	}
	return 0, false
}

// finish is how a run ended. The history entry is the only place a finished
// run's exit code, agent and elapsed time survive - its container is already
// removed - and the log path is named with that entry's agent, which the task
// file name never carries. A run the timeout stopped is said as such, with the
// deadline and the run named on the state line, and a run a person stopped is
// said as cancelled, with the signal named: a person watching sees the reason
// without opening the log, and does not read a stop's exit code as an answer.
func (w *watcher) finish(e task.HistoryEntry) (int, bool) {
	elapsed := e.End.Sub(e.Start).Round(time.Second)
	switch {
	case e.Timeout > 0:
		w.say("%s: run %s timed out after %s: exit %d in %s", w.id, e.Run, e.Timeout, e.Exit, elapsed)
	case e.Cancelled:
		w.say("%s: run %s cancelled with SIGTERM: exit %d in %s", w.id, e.Run, e.Exit, elapsed)
	default:
		w.say("%s: run %s finished: exit %d in %s", w.id, e.Run, e.Exit, elapsed)
	}
	// A timed-out run whose work arrived inside the grace window is not a lost run: the
	// exit code is still the stop's, and saying only "timed out" would read as though
	// nothing came of it.
	if e.Late {
		w.say("%s: run %s handed in results after the deadline; they are on the ticket", w.id, e.Run)
	}

	logPath, err := runLogPath(w.cfg, w.id, e.Agent, e.Run)
	switch {
	case err != nil:
		w.say("%s: log not recorded (%v)", w.id, err)
	case logPath == "":
		w.say("%s: log discarded, agent.logDir unset", w.id)
	default:
		w.say("%s: log %s", w.id, logPath)
	}

	if e.Exit == 0 {
		return watchExitOK, true
	}
	return watchExitFailed, true
}

// heartbeat is the line between state changes: the last complete line of the
// run log, at most one per beat and only when it has changed - a model that
// is thinking and one that is stuck both look like silence, and the watch
// does not say there is news when there isn't. The agent's name for the log
// path comes from the container's label while the container lives and from
// the file's header once it is gone.
func (w *watcher) heartbeat(taskPath string) {
	if w.runID == "" {
		return
	}
	agent := w.agent
	if agent == "" {
		agent = headerAgent(taskPath)
	}
	logPath, err := runLogPath(w.cfg, w.id, agent, w.runID)
	if err != nil || logPath == "" {
		return // agent.logDir unset: the run's output is not saved
	}
	line, ok := lastCompleteLine(logPath)
	if !ok || line == w.lastLine {
		return
	}
	w.lastLine = line
	if !w.anyOut {
		w.anyOut = true
		w.say("%s: first output: %s", w.id, line)
		return
	}
	if w.now().Sub(w.lastBeat) < w.beat {
		return
	}
	w.lastBeat = w.now()
	w.say("%s: %s elapsed, run %s: %s", w.id, w.now().Sub(w.started).Round(time.Second), w.runID, line)
}

// taskFileIn is the task file named by id in dir, in whatever state it is in -
// including .frozen, which task.Resolve deliberately hides - or "" when it is
// not there. A directory that is not there is not an error: a mailbox can be
// wiped while a watch is going.
func taskFileIn(dir, id string, exts []string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() || !task.IsTask(e.Name(), exts) {
			continue
		}
		if task.Stem(e.Name(), exts) == id {
			return filepath.Join(dir, e.Name())
		}
	}
	return ""
}

// readTaskHeader is a task file's frontmatter, or the reason it could not be
// read.
func readTaskHeader(path string) (task.Header, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return task.Header{}, err
	}
	header, _, err := task.Parse(data)
	return header, err
}

// headerAgent is the file's agent: field, "" when it cannot be read. The
// header's agent is who is running the file, which is where the log's name
// comes from once the container - and its label - is gone.
func headerAgent(path string) string {
	header, err := readTaskHeader(path)
	if err != nil {
		return ""
	}
	return header.Agent
}

// lastEntry is the history's answer to "how did this task's last run end",
// whichever run it was.
func lastEntry(h []task.HistoryEntry) (task.HistoryEntry, bool) {
	if len(h) == 0 {
		return task.HistoryEntry{}, false
	}
	return h[len(h)-1], true
}

// lastEntryFor is the history's answer to the same question about one run:
// the newest entry that records it, or none.
func lastEntryFor(h []task.HistoryEntry, run string) (task.HistoryEntry, bool) {
	for i := len(h) - 1; i >= 0; i-- {
		if h[i].Run == run {
			return h[i], true
		}
	}
	return task.HistoryEntry{}, false
}

// lastCompleteLine is the last line of a log that ends in a newline. The log
// is written straight to the file, unbuffered, so its tail can be mid-write,
// and a torn tail is not a line to quote.
func lastCompleteLine(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	end := bytes.LastIndexByte(data, '\n')
	if end <= 0 {
		return "", false
	}
	start := bytes.LastIndexByte(data[:end], '\n') + 1
	line := strings.TrimSpace(string(data[start:end]))
	if line == "" {
		return "", false
	}
	return line, true
}

// shortID is a container id short enough to print on a line, whole when it is
// already short.
func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// syncWatches keeps fsnotify on the two mailbox directories. Both are flat
// and non-recursive, the tick re-looks anyway, and a directory that goes away
// and comes back is added again - fsnotify drops a watch whose directory is
// gone.
func (w *watcher) syncWatches(fw *fsnotify.Watcher) {
	if fw == nil {
		return
	}
	for _, dir := range []string{w.cfg.Mailbox.Active, w.cfg.Mailbox.Blocked} {
		if isDir(dir) && !w.watchedDir[dir] {
			if err := fw.Add(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
				w.warn("orc.ai watch: %v", err)
				continue
			}
			w.watchedDir[dir] = true
		}
		if !isDir(dir) {
			delete(w.watchedDir, dir)
		}
	}
}
