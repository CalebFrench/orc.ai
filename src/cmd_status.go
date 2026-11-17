// This file is the `status` command: what is where in the mailbox, counted,
// and the tasks of one bucket with the size and age of each one's newest log.
// It answers "what is going on" from the two places the answer lives - the
// three mailbox directories and the daemon's containers labelled
// managed-by=orc-ai - and it reads both without touching either: no ticket
// moves, no history entry is written, no container is started and the MCP
// server is never asked, so the answer is the same with the server down.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
)

const statusUsage = `Usage:
  orc.ai status             what is in the mailbox, one line per non-empty bucket
  orc.ai status <bucket>    the tasks of one bucket, with each one's newest log
  orc.ai status help

  <bucket>  executing, executing <agent>, queued, waiting, stuck, draft,
            blocked or complete

The buckets, in the order the summary prints them:

  executing <agent>  a container is running for the task, one bucket per agent
  queued             claimed into active/ and waiting for a slot on its agent
  waiting            in active/ but held by a depends-on that is not met yet;
                     the line names the dependency still unmet
  stuck              a .wip in active/ with no container behind it: a run that
                     ended without the server recording it, the one bucket
                     somebody has to act on
  draft              a .draft in blocked/
  blocked            a plain task file in blocked/
  complete           a task file in complete/

Each line of a bucket carries the id, the agent, the run id when there is one
in flight, and the size and age of the task's newest log, or - for both where
there is none. Sizes are one decimal and a human unit, and ages are coarse,
because the question is the order of magnitude. Nothing is started and nothing
is written - no ticket moves, no history entry, no container, no request to
the server: the mailbox directories and the daemon's containers labelled
managed-by=orc-ai are the whole input.

Exit codes:
  0  the buckets were printed; an empty mailbox prints one line saying so
  1  the named bucket names nothing; the buckets that do are listed
  2  usage

Flags:
  -config path  config file (default ./config.yaml)
`

// runStatus is the top-level "status" subcommand: the glance at the mailbox
// that replaces the five remembered commands - one directory read per state
// and a label query per run.
func runStatus(args []string) {
	// No arguments at all is the whole command: the glance, every bucket.
	if len(args) > 0 && args[0] == "help" {
		fmt.Print(statusUsage)
		return
	}

	fs := flag.NewFlagSet("orc.ai status", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config file")
	fs.Usage = func() { fmt.Fprint(os.Stderr, statusUsage) }
	fs.Parse(args)
	if fs.NArg() > 2 {
		fmt.Fprintln(os.Stderr, "orc.ai status: at most one bucket, executing <agent>")
		fs.Usage()
		os.Exit(2)
	}
	if fs.NArg() == 1 && fs.Arg(0) == "help" {
		fmt.Print(statusUsage)
		return
	}

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}

	// The two-argument form is the one bucket with an agent: executing coder.
	bucket := strings.Join(fs.Args(), " ")
	code, err := statusReport(context.Background(), cfg, bucket, statusOptions{}, os.Stdout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai status: %v\n", err)
	}
	os.Exit(code)
}

// statusRunState is the daemon's answer to "is this run live right now":
// docker.RunState behind a package variable, the way runContainer is, so a
// test supplies its own and no daemon is needed. It is the same label query
// watch asks, so whether a run exists has one way to be decided.
var statusRunState = docker.RunState

// statusOptions tunes the report.
type statusOptions struct {
	// Now is the clock the log ages are measured against; nil is time.Now.
	Now func() time.Time

	// Warn is where the report says what it could not answer - a label query
	// that failed - rather than what it did; nil is os.Stderr.
	Warn io.Writer
}

// statusReport prints the mailbox: every non-empty bucket with its count when
// bucket is empty, or the tasks of the one bucket named. It returns 0 when it
// printed - an empty mailbox prints one line rather than nothing - and 1 when
// the named bucket names nothing, whether the name is wrong or the state holds
// no task, with the buckets that do exist listed in the error. A stuck bucket
// does not change the code: reporting is not a failure.
func statusReport(ctx context.Context, cfg *OrcAiConfig, bucket string, opts statusOptions, out io.Writer) (int, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Warn == nil {
		opts.Warn = os.Stderr
	}

	b := scanMailbox(ctx, cfg, opts.Warn)
	if bucket == "" {
		b.printSummary(out)
		return 0, nil
	}

	tasks, err := b.named(bucket)
	if err != nil {
		return 1, err
	}
	printTasks(tasks, cfg, opts.Now(), out)
	return 0, nil
}

// statusTask is one task as the report sees it: the id and the agent who owns
// it, the run in flight when there is one, what the claim order needs - the
// settled priority and the mtime - and, for a waiting task, the dependencies
// still unmet.
type statusTask struct {
	id    string
	agent string
	run   string
	prio  int
	mod   time.Time
	unmet []string
}

// statusBuckets is the mailbox sorted: every task a report can name, in the
// state it is in.
type statusBuckets struct {
	executing map[string][]statusTask // keyed by the agent whose container is running
	queued    []statusTask
	waiting   []statusTask
	stuck     []statusTask
	draft     []statusTask
	blocked   []statusTask
	complete  []statusTask

	// daemonErr is the label query's refusal, kept so the reason for the runs
	// it left in stuck is said once on stderr instead of once per task.
	daemonErr error
}

// summaryOrder is the order the plain buckets are printed in, after the
// executing lines: the states in the order work moves through them, and
// complete last, where work ends.
var summaryOrder = []string{"queued", "waiting", "stuck", "draft", "blocked", "complete"}

// scanMailbox reads the three mailbox directories and the daemon's label
// query and counts every task into a bucket. It reads: no rename, no write,
// no start, no request to the server. What it could not answer is said on warn.
func scanMailbox(ctx context.Context, cfg *OrcAiConfig, warn io.Writer) *statusBuckets {
	b := &statusBuckets{executing: map[string][]statusTask{}}

	// The buckets are what the names say, and nothing else is counted: a run's
	// .log sitting in a mailbox directory is neither a task nor a state, and a
	// file in a directory that does not match its suffix is the mailbox's
	// trouble to report, not a bucket to invent.
	exts := cfg.Mailbox.TaskExt
	for _, e := range readTaskEntries(cfg.Mailbox.Active, exts) {
		switch {
		case strings.HasSuffix(e.name, task.WIPSuffix):
			b.activeInFlight(ctx, cfg, e, warn)
		// A .frozen is mid-claim - the rename a claim is in the middle of - so
		// the task is waiting for its slot like the bare file it is about to be.
		case task.Plain(e.name, exts), strings.HasSuffix(e.name, task.FrozenSuffix):
			b.activeQueued(cfg, e)
		}
	}
	for _, e := range readTaskEntries(cfg.Mailbox.Blocked, exts) {
		switch {
		case strings.HasSuffix(e.name, task.DraftSuffix):
			t, _ := taskFromEntry(cfg, e)
			b.draft = append(b.draft, t)
		case task.Plain(e.name, exts):
			t, _ := taskFromEntry(cfg, e)
			b.blocked = append(b.blocked, t)
		}
	}
	for _, e := range readTaskEntries(cfg.Mailbox.Complete, exts) {
		if !task.Plain(e.name, exts) {
			continue
		}
		t, _ := taskFromEntry(cfg, e)
		b.complete = append(b.complete, t)
	}

	// The claim order within every bucket but complete, which is by id:
	// priority no longer means anything for work that is done.
	slices.SortFunc(b.queued, byClaimOrder)
	slices.SortFunc(b.waiting, byClaimOrder)
	slices.SortFunc(b.stuck, byClaimOrder)
	slices.SortFunc(b.draft, byClaimOrder)
	slices.SortFunc(b.blocked, byClaimOrder)
	for agent := range b.executing {
		slices.SortFunc(b.executing[agent], byClaimOrder)
	}
	slices.SortFunc(b.complete, byID)
	return b
}

// dirEntry is one task file a mailbox directory holds: its name, its path and
// the mtime the claim order compares.
type dirEntry struct {
	path string
	name string
	mod  time.Time
}

// readTaskEntries is the task files of one mailbox directory, by name: a
// directory that is not there is an empty bucket, not an error, because a
// mailbox can be wiped while the report is running.
func readTaskEntries(dir string, exts []string) []dirEntry {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []dirEntry
	for _, e := range entries {
		if e.IsDir() || !task.IsTask(e.Name(), exts) {
			continue
		}
		var mod time.Time
		if info, err := e.Info(); err == nil {
			mod = info.ModTime()
		}
		out = append(out, dirEntry{path: filepath.Join(dir, e.Name()), name: e.Name(), mod: mod})
	}
	return out
}

// activeInFlight counts a .wip in the active directory: the container behind
// it and whether it is still running are the daemon's to answer, not the
// file's. With a running container it is executing, under the agent the
// container's label says it is; with none, or with one Docker says has ended,
// it is stuck - the run ended without the server recording it, and somebody
// has to act on that.
func (b *statusBuckets) activeInFlight(ctx context.Context, cfg *OrcAiConfig, e dirEntry, warn io.Writer) {
	t, _ := taskFromEntry(cfg, e)
	t.run = task.RunFromName(e.name, cfg.Mailbox.TaskExt)
	if t.run == "" {
		// A .wip whose name carries no run id has no run to look up: no
		// container can be labelled with it, so the daemon is not asked and the
		// file speaks for itself.
		b.stuck = append(b.stuck, t)
		return
	}

	// A daemon that cannot be asked cannot prove the container is gone, so the
	// task is reported as stuck with the reason said on stderr: the .wip is
	// the fact either way, and the stuck bucket is the one somebody acts on.
	info, err := statusRunState(ctx, t.run)
	switch {
	case err != nil:
		// The reason is said once per report: every .wip the same unreachable
		// daemon leaves stuck would otherwise repeat the identical line.
		if b.daemonErr == nil {
			b.daemonErr = err
			fmt.Fprintf(warn, "orc.ai status: cannot ask the daemon: %v\n", err)
		}
		b.stuck = append(b.stuck, t)
	case info == nil:
		b.stuck = append(b.stuck, t)
	case !runIsLive(info):
		// The container is in the daemon and Docker says it has ended, which is
		// the run that stopped without its ending being written: RunContainer
		// removes its container when it returns, so one that has stopped and
		// stayed is a container its server outlived - a SIGKILL, the host going
		// down, a daemon restarted without live-restore - and the .wip is all
		// that is left of the run. It is stuck, and the container's own line is
		// said on stderr because the code it ended with is the first thing
		// whoever acts on that reads. Said per run rather than once as the
		// unreachable daemon's line is: every ended container ends with a
		// different one, so repeating it is not the repetition that dedupe was
		// for.
		fmt.Fprintf(warn, "orc.ai status: run %s is not running: %s\n", t.run, endedAs(info))
		b.stuck = append(b.stuck, t)
	default:
		// Running, created, or one of the states in between: the container is
		// doing the run. The agent is who the container says it is: the label was
		// stamped at the start and the file's header is what was meant, not what
		// ran.
		if agent := info.Labels[docker.LabelAgent]; agent != "" {
			t.agent = agent
		}
		// The bucket needs a name, which the task may not have: see execBucket.
		agent := execBucket(t.agent)
		b.executing[agent] = append(b.executing[agent], t)
	}
}

// liveRunStates are the daemon's states that mean the run is happening:
// running, and created, which is a container made and not yet started - the
// moment between ContainerCreate and ContainerStart, where the run has begun
// and the .wip already names it. paused and restarting are in too: Docker has
// the process and it has not ended, and a state that is not an ending is not a
// run nobody recorded.
var liveRunStates = map[string]bool{"created": true, "running": true, "paused": true, "restarting": true}

// runIsLive is Docker's answer to "is this run happening". It has to be asked:
// RunState lists with All set, so a container that ended and was never removed
// answers the label query exactly as one mid-run does, and a run whose
// container has exited is a run over, not a run in flight.
func runIsLive(info *docker.RunInfo) bool {
	return liveRunStates[info.State]
}

// endedAs is Docker's line about a container that is not running: its human
// one where the listing gives it - "Exited (137) 3 hours ago" - the state word
// where it does not, and the absence named rather than printed blank.
func endedAs(info *docker.RunInfo) string {
	switch {
	case info.Status != "":
		return info.Status
	case info.State != "":
		return info.State
	default:
		return "state unknown"
	}
}

// statusUnknownAgent names the executing bucket of a run nobody named: the
// container's label is the agent's name and the header is only what was meant,
// and when neither has one the bucket still needs something to be listed under
// and to be typed back. "executing " plus nothing reads as a label that got cut
// off in the printing.
const statusUnknownAgent = "unknown"

// execBucket is the agent an executing bucket is keyed and printed by, which
// is the task's agent where it has one. The task keeps its own emptiness so
// the listing still prints - for an agent nobody named: the bucket needs a
// name, a task has no name to print.
func execBucket(agent string) string {
	if agent == "" {
		return statusUnknownAgent
	}
	return agent
}

// activeQueued counts a bare task file in the active directory, telling queued
// and waiting apart the way the claim path does: a depends-on resolved against
// the whole mailbox through task.Resolve, and a task with any reference not
// yet in the complete directory waits. A task can be both, and it says
// waiting, because a dependency is the longer wait.
func (b *statusBuckets) activeQueued(cfg *OrcAiConfig, e dirEntry) {
	t, deps := taskFromEntry(cfg, e)
	if len(deps) > 0 {
		t.unmet = unmetIDs(dependencyMatches(cfg, deps))
		if len(t.unmet) > 0 {
			b.waiting = append(b.waiting, t)
			return
		}
	}
	b.queued = append(b.queued, t)
}

// taskFromEntry is what the report reads out of one task file: the id from the
// name, and the agent and the settled priority from the frontmatter, with the
// depends-on for the queued/waiting split. A file that is gone or will not
// parse says nothing: it is still counted, at the priority a missing one
// settles to.
func taskFromEntry(cfg *OrcAiConfig, e dirEntry) (statusTask, []string) {
	t := statusTask{id: task.Stem(e.name, cfg.Mailbox.TaskExt), prio: 5, mod: e.mod}
	data, err := os.ReadFile(e.path)
	if err != nil {
		return t, nil
	}
	header, _, perr := task.Parse(data)
	if perr != nil {
		return t, nil
	}
	t.agent = header.Agent
	t.prio = settledPriority(header.Priority)
	return t, header.DependsOn
}

// byClaimOrder is the order the mailbox would claim the tasks in: lowest
// priority first, then oldest mtime, then id.
func byClaimOrder(a, b statusTask) int {
	if a.prio != b.prio {
		return a.prio - b.prio
	}
	if c := a.mod.Compare(b.mod); c != 0 {
		return c
	}
	return strings.Compare(a.id, b.id)
}

// byID is the complete bucket's order: the id, and nothing else, since
// priority no longer means anything where work ends.
func byID(a, b statusTask) int {
	return strings.Compare(a.id, b.id)
}

// lines is the summary: one entry per non-empty bucket, in the order the
// buckets are printed - the executing buckets first, sorted by agent.
func (b *statusBuckets) lines() [][2]string {
	var out [][2]string

	for _, a := range b.sortedExecAgents() {
		out = append(out, [2]string{"executing " + a, fmt.Sprint(len(b.executing[a]))})
	}

	plain := map[string][]statusTask{
		"queued": b.queued, "waiting": b.waiting, "stuck": b.stuck,
		"draft": b.draft, "blocked": b.blocked, "complete": b.complete,
	}
	for _, name := range summaryOrder {
		if len(plain[name]) > 0 {
			out = append(out, [2]string{name, fmt.Sprint(len(plain[name]))})
		}
	}
	return out
}

// printSummary is the glance: one line per non-empty bucket, the label padded
// so the counts read as a column, and one line saying so rather than nothing
// when every bucket is empty.
func (b *statusBuckets) printSummary(out io.Writer) {
	lines := b.lines()
	if len(lines) == 0 {
		fmt.Fprintln(out, "mailbox is empty")
		return
	}
	// The label column is the longest label plus three, and the count column is
	// two wide or the widest count, whichever is more: the counts are
	// right-justified in it, so they end in one column whether the mailbox
	// holds nine tasks or nine hundred.
	w, cw := 0, 2
	for _, l := range lines {
		if len(l[0]) > w {
			w = len(l[0])
		}
		if len(l[1]) > cw {
			cw = len(l[1])
		}
	}
	for _, l := range lines {
		fmt.Fprintf(out, "%-*s%*s\n", w+3, l[0], cw, l[1])
	}
}

// named is one bucket by name: executing for every agent's runs, executing
// <agent> for one, and the six plain buckets. A bucket that names nothing is
// refused, whether the name is misspelt, names an agent with no runs or names
// a state no task is in - printing nothing answers a question nobody asked,
// and the refusal lists the buckets that do exist.
func (b *statusBuckets) named(bucket string) ([]statusTask, error) {
	refuse := func() ([]statusTask, error) {
		var names []string
		for _, l := range b.lines() {
			names = append(names, l[0])
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("no bucket %q: the mailbox is empty", bucket)
		}
		return nil, fmt.Errorf("no bucket %q; the buckets that exist are: %s", bucket, strings.Join(names, ", "))
	}

	var tasks []statusTask
	switch {
	case bucket == "executing":
		for _, a := range b.sortedExecAgents() {
			tasks = append(tasks, b.executing[a]...)
		}
		slices.SortFunc(tasks, byClaimOrder)
	case strings.HasPrefix(bucket, "executing "):
		// The narrowed form: one agent's runs, and only that agent's.
		tasks = b.executing[strings.TrimPrefix(bucket, "executing ")]
	case bucket == "queued":
		tasks = b.queued
	case bucket == "waiting":
		tasks = b.waiting
	case bucket == "stuck":
		tasks = b.stuck
	case bucket == "draft":
		tasks = b.draft
	case bucket == "blocked":
		tasks = b.blocked
	case bucket == "complete":
		tasks = b.complete
	default:
		return refuse()
	}
	if len(tasks) == 0 {
		return refuse()
	}
	return tasks, nil
}

// sortedExecAgents is the executing buckets' agents, the order the summary
// prints them in - an agent whose bucket is empty has no line.
func (b *statusBuckets) sortedExecAgents() []string {
	agents := make([]string, 0, len(b.executing))
	for agent, tasks := range b.executing {
		if len(tasks) > 0 {
			agents = append(agents, agent)
		}
	}
	sort.Strings(agents)
	return agents
}

// printTasks is one bucket's tasks: id, agent, the run id when there is one in
// flight, and the size and age of the task's newest log, or - for both where
// there is none. A waiting task also names the dependency still unmet,
// because waiting without the reason is only half an answer.
func printTasks(tasks []statusTask, cfg *OrcAiConfig, now time.Time, out io.Writer) {
	tw := tabwriter.NewWriter(out, 0, 8, 2, ' ', 0)
	for _, t := range tasks {
		size, age := "-", "-"
		if s, a, ok := newestLog(cfg, t.id, now); ok {
			size, age = s, a
		}
		cols := []string{t.id, orDash(t.agent), orDash(t.run), size, age}
		if len(t.unmet) > 0 {
			cols = append(cols, "waiting on "+strings.Join(t.unmet, ", "))
		}
		fmt.Fprintln(tw, strings.Join(cols, "\t"))
	}
	tw.Flush()
}

// orDash is the empty field as it is printed: a task with no agent or no run
// in flight reads as -, the absence made visible.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// newestLog is the newest of the task's run logs, in <agent.logDir>/<task
// id>/, the directory runLogPath writes to: the file with the latest
// modification time, which needs no guess about which agent ran last. No
// directory, no files, or an unset logDir is no log: both columns are -.
func newestLog(cfg *OrcAiConfig, id string, now time.Time) (size, age string, ok bool) {
	dir := strings.TrimSpace(cfg.Agent.LogDir)
	if dir == "" {
		return "", "", false
	}
	entries, err := os.ReadDir(filepath.Join(dir, id))
	if err != nil {
		return "", "", false
	}
	var newest time.Time
	var found bool
	var n int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if !found || info.ModTime().After(newest) {
			found = true
			newest = info.ModTime()
			n = info.Size()
		}
	}
	if !found {
		return "", "", false
	}
	return humanSize(n), humanAge(now.Sub(newest)), true
}

// sizeUnits are the human units a log size is read in, from KiB up: under a
// KiB the byte is the magnitude, so the number stands alone.
var sizeUnits = []string{"KiB", "MiB", "GiB", "PiB", "EiB"}

// humanSize is a file size at the order of magnitude, one decimal and a
// binary unit, as in 412.3 KiB or 1.2 MiB. The unit boundary is drawn where
// the reader sees it: a number that would print as a full 1024.0 is one of
// the next unit up, so 1048575 bytes reads 1.0 MiB rather than 1024.0 KiB.
func humanSize(n int64) string {
	if n < 0 {
		n = 0
	}
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	v := float64(n) / 1024 // at or above a KiB, so KiB or bigger
	i := 0
	for i < len(sizeUnits)-1 && math.Round(v*10)/10 >= 1024 {
		v /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %s", v, sizeUnits[i])
}

// humanAge is how long ago at the order of magnitude, as in 2m ago, 3h ago,
// 4d ago: the whole number of the largest unit that has begun, and not the
// byte of seconds.
func humanAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "0m ago"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours())/24)
	}
}
