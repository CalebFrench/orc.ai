// This file is the `status` command: what is where in the mailbox, counted,
// and the tasks of one bucket with the size and age of each one's newest log.
// It answers "what is going on" from the two places the answer lives - the
// three mailbox directories and the daemon's containers labelled
// managed-by=orc-ai - and it reads both without touching either: no ticket
// moves, no history entry is written, no container is started and nothing of the
// mailbox is asked of the MCP server, so the answer is the same with the server
// down.
//
// There is one exception, and it is one question put to the running server over the loopback port
// the machine's config names: whether solo is on, and which project. It is the exception because
// it is the only part of the answer in no file - solo is a process's memory - and it is asked once
// per report, for the one line that says whether to wait behind another project's queue or work
// this one. Nothing else here depends on it: a server that does not answer leaves the report
// exactly as it read before solo existed, the one line missing, which is the same line missing
// when there is no solo.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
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
  orc.ai status                 the project here, one line per non-empty bucket
  orc.ai status <bucket>        the tasks of one bucket, with each one's newest log
  orc.ai status -C <dir>        the same, for the project at that path
  orc.ai status <project>       the same, for a named project
  orc.ai status -all [bucket]   every project, each with its path
  orc.ai status help

  <bucket>   executing, executing <agent>, queued, waiting, stuck, draft,
             blocked or complete
  <project>  the name of a project's directory, one of the ones the machine's
             config lists, or such a path itself; <project> <bucket> is one
             bucket of it. The report of a named project says its name and path
             above the buckets, since it is not the one underfoot, and marks
             that path ! with the reason under it when the machine's list holds
             the project and cannot serve it

The project status reports is the directory it was run in, or the one -C names. It is the
one command that can look at more than one project: -all reports the projects the
machine's config lists along with this one, by name and path, and a per-task -all names
the project on each row. A bare bucket name never reaches outside one project.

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

The per-project view is the point of -all, so a project whose config will not read is
reported with the reason rather than left out: a machine whose list holds a directory
that moved is the case that needs saying.

When a running server has solo on, the report says it in one line - which project is claimed
from alone, and whether it is the one being reported - because a queue that is not moving has
one more reason it might not be moving, and that reason lives in the server and in no file. With
solo off, or with no server answering, the line is not printed and the report is the one it
always was.

Exit codes:
  0  the buckets were printed; an empty mailbox, and a -all with no project to
     report, each print one line saying so
  1  the named bucket names nothing; the buckets that do are listed. Under
     -all that means no project printed a row: a -all that printed a project
     which could not be read has printed the answer it was asked for, and ends
     0 with the reason in that project's block
  2  usage, and the project the line named: -C, <project> or a path it cannot
     read is a wrong command line, not a mailbox with nothing in it

Flags:
  -C path       the project directory (default: the working directory)
  -config path  the machine's config file - the server's port, cap and list of
                projects (default ~/.config/orc.ai/config.yaml)
  -all          every project the machine's config lists, and this one
`

// runStatus is the top-level "status" subcommand: the glance at the mailbox
// that replaces the five remembered commands - one directory read per state
// and a label query per run - of one project, or of every project the machine's
// config holds.
//
// It answers with the exit code rather than exiting, the way approve does: -C and
// -config can both be wrong before a bucket is ever named, and a command that reads a
// project has to be able to say which one it failed on without taking the test process
// - or the shell's last command - down with it.
func runStatus(args []string) int {
	// No arguments at all is the whole command: the glance, every bucket.
	if len(args) > 0 && args[0] == "help" {
		fmt.Print(statusUsage)
		return 0
	}

	fs := flag.NewFlagSet("orc.ai status", flag.ContinueOnError)
	machineFile, projectDir := projectFlags(fs)
	all := fs.Bool("all", false, "every project the machine's config lists, and this one")
	fs.Usage = func() { fmt.Fprint(os.Stderr, statusUsage) }
	// ContinueOnError, as approve does: the exit belongs to main, and -h is a request
	// for the usage answered, not a usage error.
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	// The most a line can carry is one project and the two words of the narrowed bucket:
	// `status beta executing coder`. The rest of the arity is checked once the project is
	// off the front, since which word is the project is not known until it has been looked
	// for - and a line over this limit is refused before anything is read.
	if fs.NArg() > 3 {
		fmt.Fprintln(os.Stderr, "orc.ai status: at most one project, then one bucket, executing <agent>")
		fs.Usage()
		return 2
	}
	if fs.NArg() == 1 && fs.Arg(0) == "help" {
		fmt.Print(statusUsage)
		return 0
	}

	sel, err := selectProject(*machineFile, *projectDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai status: %v\n", err)
		return 2
	}

	// The first word is a bucket or a project, and a bucket wins: the names are the ones the
	// summary prints, so a project called queued is the pathological case, and "status
	// queued" has meant one thing here until now.
	words := fs.Args()
	subject := sel
	// head names the project the line pointed at, on the one report that is not of the
	// project underfoot. It is part of the report, so it is printed with it - see below.
	var head string
	if len(words) > 0 && !isStatusBucket(words[0]) {
		named, found, err := sel.projectByName(words[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "orc.ai status: %v\n", err)
			return 2
		}
		if found {
			if *all {
				// -all says which projects; a name says one of them. Both at once has no
				// answer that is not a guess.
				fmt.Fprintf(os.Stderr, "orc.ai status -all %s: the projects are the machine's list; name one of them without -all\n", words[0])
				return 2
			}
			subject = named
			// The bucket moves to the words behind it, which is the only place left for it -
			// and `executing <agent>` is two words, so this is what lets a named project
			// have one agent's runs reported.
			words = words[1:]
			if len(words) > 2 {
				fmt.Fprintln(os.Stderr, "orc.ai status: at most one bucket, executing <agent>")
				fs.Usage()
				return 2
			}
			// The report of a project the argument named, rather than of the one underfoot,
			// says which it is: `draft 3` on its own would be either project's answer, and the
			// person asking about beta needs to see that they got beta. It goes in front of the
			// report in the buffer below rather than straight at stdout, for the reason given
			// there.
			//
			// And it carries the mark of a project the machine's list holds and the machine does
			// not serve, with the reason on the line under it - the same two answers `-all` gives,
			// because pointing `status` at one project by name is how a person reaches the one they
			// think is broken, and a heading there that reads exactly as a watched project's does is
			// the silence this mark exists to end. The reading is of the list in the file's order,
			// which is the only order that decides a shared directory, joined to the project named
			// by identity. A plain `status` - and one run with `-C`, whose project is the one under
			// foot - prints no path at all, so it has nothing to mark and says nothing: the mark goes
			// where a path is printed, which is here, in `-all`, and in `project list`.
			head = subject.name() + "  " + subject.dir
			if r, listed := readingOf(readListedProjects(sel.machineFile, sel.projects()), subject.dir); listed && r.fault != nil {
				head = invalidMark + " " + head + "\n  " + projectFaultLine(r)
			}
			head += "\n"
		}
		// Not a project either: the word goes to the report as the bucket it is not,
		// which is the refusal that lists the buckets that are.
	}
	bucket := strings.Join(words, " ")

	// The report is rendered whole and printed only if it was answered, which is how `-all`
	// has always rendered its blocks. A refusal prints nothing on stdout: a project heading
	// standing above `no bucket "executing review"` reads as a report that lost its rows,
	// and the refusal is meant to be the whole answer.
	var buf strings.Builder
	if head != "" {
		buf.WriteString(head)
	}
	code, err := statusOne(context.Background(), subject, bucket, *all, statusOptions{}, &buf)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai status: %v\n", err)
		return code
	}
	fmt.Fprint(os.Stdout, buf.String())
	return code
}

// statusBucketNames is what one argument can name as a state, which is also the answer
// to "is this word a project or a bucket" - a bucket wins, because the seven of them are
// the same words they have always been.
//
// It is summaryOrder with one name in front, and derived rather than spelled out again:
// `executing` is the bucket the summary prints per agent, so it is not in the summary's
// own order, and a list written twice is a list that drifts. A state added to one and not
// the other is a bucket the report counts and the argument position refuses, or one the
// argument position offers and the report has nothing to print.
var statusBucketNames = append([]string{"executing"}, summaryOrder...)

// isStatusBucket says whether word names a bucket, in the argument position where a
// project's name could also stand.
func isStatusBucket(word string) bool { return slices.Contains(statusBucketNames, word) }

// statusOne is the report of one project, or of every project the machine's list holds
// when -all said so.
func statusOne(ctx context.Context, sel *project, bucket string, all bool, opts statusOptions, out io.Writer) (int, error) {
	// The solo line goes above the blocks rather than under them: it is the reason a queue in
	// this report may be sitting there with a container free, and a person reading the rows
	// needs it before they draw the conclusion the rows invite. It is one line, it is printed
	// only when solo is on, and it is asked once - the same question for every block of a -all,
	// since which project the server claims from alone is one fact about the server.
	//
	// A -all does not say whose project the report is standing in, because every project in it
	// is named on its own block; one project's report says whether it is *this* one being
	// claimed from, which is the half that changes what the reader does next.
	// The two spellings of the question are asked apart because they are two questions: a -all
	// reports a machine and names no project as the one being stood in, and one project's report
	// has to say whether this queue is behind the solo or is the solo. Asking both and keeping one
	// would be two requests to the same port for the one line.
	line := ""
	if all {
		line = soloReportLine(sel.cfg.Server.Port)
	} else {
		line = soloReportFor(sel.cfg.Server.Port, sel.dir)
	}
	if line != "" {
		fmt.Fprintln(out, line)
	}

	if !all {
		return statusReport(ctx, sel.cfg, bucket, opts, out)
	}
	return statusAllProjects(ctx, sel, bucket, opts, out)
}

// statusAllProjects is `status -all`: one block per project - the one this command is
// about first, since it is the one the person is standing in or pointed at, then the
// rest of the machine's list - each headed by the project's name and its path.
//
// Every project is read before any of it is printed, because a bucket named across
// projects has to answer "no such bucket here" for all of them together rather than
// half a report, and because a project whose config will not read is reported with the
// reason instead of dropped: a list that quietly loses entries is a list nobody trusts.
//
// The per-task form names the project on each row - the one thing a summary spread over
// several projects cannot leave out, and the thing a single project's per-task view has
// no use for.
func statusAllProjects(ctx context.Context, sel *project, bucket string, opts statusOptions, out io.Writer) (int, error) {
	dirs := knownProjects(sel)

	// A machine with nothing to report is the one case -all used to answer with silence:
	// a directory that holds no config.yaml, and a server's list with nothing in it. Plain
	// `status` in the same spot prints "mailbox is empty", and a report that prints no line
	// at all cannot be told from a command that was never run.
	if len(dirs) == 0 {
		fmt.Fprintln(out, "no projects to report: this directory holds no "+projectConfigName+
			", and server.projects is empty. orc.ai project add <path> lists one")
		return 0, nil
	}

	var (
		blocks  []statusProjectBlock
		refused error // the first bucket that named nothing, to quote if all of them did
		printed int
	)

	// Every listed project read the way the server reads it, in one pass: the faults that are
	// about the machine's set of projects - a name two projects have, a directory two projects
	// name - cannot be answered project by project, and this loop would otherwise read every
	// config twice to ask them.
	//
	// The read is of the list in the order the file holds it, and the loop below is in the
	// report's order, which is not the same: -all prints the project under foot first, while the
	// file's order is what decides who keeps a contested directory. Asking the questions of the
	// report's order would mark whichever project the person happened to be standing in, and send
	// them off to mend a fault their own file does not have - and it would let a directory that is
	// a project only because someone is standing in it, listed nowhere, take a claim out from
	// under a project the machine does watch and report the watched one as unserved. The two
	// orders are joined below by project identity.
	readings := readListedProjects(sel.machineFile, sel.projects())

	for _, dir := range dirs {
		r, listed := readingOf(readings, dir)
		if !listed {
			// The project under foot, which the machine's list holds nowhere. Its config is the one
			// this command already read to get here, and it has no set-level fault to report: an
			// unlisted directory claims nothing over the listed ones, and no server is watching a
			// project that is not on its list to be refused by one.
			r = projectReading{entry: dir, cfg: sel.cfg}
		}

		// The heading is the name a reference spells plus the path that name is for, and
		// a mark on the one the command was run in or pointed at: on a machine holding a
		// list, which of these blocks is "here" is the first thing asked.
		// One derivation of the name, for the heading and for the column the per-task rows
		// carry: a block headed `alpha` whose rows say `alpha-link` is one project printed
		// under two names, and only the heading's is the name a reference takes.
		name := projectName(dir)
		header := name + "  " + dir
		if sameProject(sel.dir, dir) {
			header += "  (in hand)"
		}
		// And the mark of a project this machine holds on its list and does not serve, in
		// front of the path the person reading has to go and look at. The report is where it
		// goes and the config file is not: see invalidMark.
		if r.fault != nil {
			header = invalidMark + " " + header
		}
		b := statusProjectBlock{header: header}
		if r.fault != nil {
			// Which of the two voices the reason is said in - the project's own file, or the
			// machine's whole list - is projectFaultLine's to know, and the mailbox under a project
			// this machine does not serve is not reported beside it: the reason is the whole of the
			// news, and a tidy queue under a project nobody is watching is the thing a person
			// misreads as "fine".
			b.problem = projectFaultLine(r)
			blocks = append(blocks, b)
			continue
		}
		var buf strings.Builder
		projectOpts := opts
		projectOpts.Project = name
		if _, err := statusReport(ctx, r.cfg, bucket, projectOpts, &buf); err != nil {
			if refused == nil {
				refused = err
			}
			blocks = append(blocks, b)
			continue
		}
		b.body = buf.String()
		blocks = append(blocks, b)
	}

	for _, b := range blocks {
		// A per-task view of a project with nothing of that bucket adds a header over
		// nothing; the summary of an empty project still says it is empty.
		if bucket != "" && b.body == "" && b.problem == "" {
			continue
		}
		if printed > 0 {
			fmt.Fprintln(out)
		}
		fmt.Fprintln(out, b.header)
		if b.problem != "" {
			fmt.Fprintf(out, "  %s\n", b.problem)
		} else {
			fmt.Fprint(out, indentLines(b.body, "  "))
		}
		printed++
	}

	if bucket != "" && printed == 0 {
		if refused != nil {
			return 1, fmt.Errorf("%q in none of the %d projects: %w", bucket, len(blocks), refused)
		}
		return 1, fmt.Errorf("no bucket %q in any of the %d projects", bucket, len(blocks))
	}
	return 0, nil
}

// readingOf is one project's reading among the machine's listed projects, matched by identity
// rather than by spelling - the way every comparison between a report and the list is made -
// along with whether the list holds that project at all.
func readingOf(readings []projectReading, dir string) (projectReading, bool) {
	for _, r := range readings {
		if sameProject(r.entry, dir) {
			return r, true
		}
	}
	return projectReading{}, false
}

// statusProjectBlock is one project's part of a `-all` report: the heading it is printed
// under - name, path, and "(in hand)" on the one the command was run in or pointed at -
// the buckets it printed, and the reason it printed none when there is one. A project that
// cannot be read is a block with a problem and no body rather than a project missing from
// the report.
type statusProjectBlock struct {
	header  string
	body    string
	problem string
}

// indentLines hangs prefix on every non-empty line of body, which is how a project's
// buckets and rows sit under its heading without every printer learning about it.
func indentLines(body, prefix string) string {
	lines := strings.SplitAfter(body, "\n")
	for i, l := range lines {
		if l == "" || l == "\n" {
			continue
		}
		lines[i] = prefix + l
	}
	return strings.Join(lines, "")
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

	// Project names the project each row belongs to, which is only what `status -all`
	// prints: one project's per-task view says the same thing in every row, so it says
	// it in none of them. The summary takes the name from its heading instead.
	Project string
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
	printTasks(tasks, cfg, opts.Now(), out, opts)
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
//
// opts.Project goes in front of every row when it is not empty, which is `status -all`
// and nothing else: past one project, a row has to say where it came from, and inside
// one project the column would say the same thing on every line. It comes in on opts
// rather than as an argument of its own because the report already carries it there.
func printTasks(tasks []statusTask, cfg *OrcAiConfig, now time.Time, out io.Writer, opts statusOptions) {
	tw := tabwriter.NewWriter(out, 0, 8, 2, ' ', 0)
	for _, t := range tasks {
		size, age := "-", "-"
		if s, a, ok := newestLog(cfg, t.id, now); ok {
			size, age = s, a
		}
		cols := []string{t.id, orDash(t.agent), orDash(t.run), size, age}
		if opts.Project != "" {
			cols = append([]string{opts.Project}, cols...)
		}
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
