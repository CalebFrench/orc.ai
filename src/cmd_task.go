package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
)

// New tasks start life as drafts, which the watcher never picks up: a task only
// becomes work when `task send` moves it to the active directory, or
// `approve <ref> <agent>` undrafts and moves it in one step. `approve <ref>` with
// no agent is the state in between - undrafted, still blocked, running nothing -
// so that a person can agree to a ticket now and send it later.
const (
	defaultTaskAgent = "human"
	defaultTaskPrio  = 5
)

// The usage texts all say a task reference is "the task's full id, or a
// pattern with *" - the same sentence in each, on purpose: one resolver serves
// every command, so every command takes the same references.
const taskUsage = `Usage:
  orc.ai task new [-config file] [-agent name] [-priority n] <name>
  orc.ai task send [-config file] <ref> <agent>
  orc.ai task cancel [-config file] <ref>
  orc.ai task remove [-config file] [-f] <ref>
  orc.ai task help

new        create <id><ext>.draft in the mailbox's blocked directory and print
           its path, where <id> is the name plus 8 random hex chars, <ext> the
           mailbox's first task extension (default .md), and the name is one
           word containing only [a-zA-Z0-9_-]
send       set the task's agent, then move it into the mailbox's active
           directory, which hands it to that agent. <ref> is the task's full
           id, or a pattern with *. A pattern that matches several tasks is
           refused, with the full id of each on its own line.
cancel     stop the run for <ref>, the way a timeout stops one: SIGTERM to the
           container, and, still running, killed after the grace. The run
           records itself as cancelled and the ticket comes back to the blocked
           directory. A task with no running container is reported as such and
           nothing is changed. <ref> is the task's full id, or a pattern with
           *.

remove     take the task and everything that belongs to it away: the ticket
           file, its log directory <agent.logDir>/<id>, its worktree
           <git.worktreeDir>/<id> and its branch <id>. <ref> is the task's full
           id, or a pattern with *, and it resolves across the mailbox's
           blocked, active and complete directories. A task in flight, a ticket
           in complete/ and a worktree with uncommitted changes are refused;
           -f is the only way past a refusal, and it never stops a run. Without
           -f the command asks once, naming the ticket, the worktree, the
           branch and the logs it is about to take. The reasons, in full:
           orc.ai task remove -h.

Exit codes for cancel: 0 one or more containers were stopped, 1 nothing was
running for the task (said so, nothing changed), 2 usage.

Exit codes for remove: 0 the task is gone and what went with it is listed, 1
refused or something could not be removed (named), 2 usage.

Flags:
  -config path       config file, for the mailbox directories (default ./config.yaml)
  -agent string      first agent to run it (default "human")
  -priority int      priority, 1 is highest (default 5)
  -f                 task remove only: past every refusal, and ask nothing
`

// taskRemoveUsage is the long form of the one task command with refusals of its
// own: the reasons are worth reading before someone reaches for -f, so they are
// all in one place rather than a paragraph compressed into taskUsage.
const taskRemoveUsage = `Usage:
  orc.ai task remove [-config file] [-f] <ref>

Take a task and what belongs to it away: the ticket file, its log directory
<agent.logDir>/<id>, its worktree <git.worktreeDir>/<id> and its branch <id>.
A log directory that was never made is not an error and is not mentioned.

<ref> is the task's full id, or a pattern with *, resolved across the mailbox's
blocked, active and complete directories. A bare prefix or a bare hex tail
matches nothing. A reference that matches more than one task is refused with
every id it matched, one per line: a remove is not a place to guess. A
reference that matches nothing is an error naming the reference.

What is refused. -f is the only way past every refusal:

  - a task in flight. .wip, .frozen or a run id in the name means a container
    may be writing to it. Remove never stops a run, with -f or without: the
    refusal names the run and points at "orc.ai task cancel <ref>", which is
    the command that stops one.
  - a ticket in complete/, whose work is in main. Taking the ticket away loses
    the record of what was done and why.
  - a worktree with uncommitted changes, which is the one thing a task's
    directory is ever the only copy of. The files are named.

A draft is removable without -f and without a question about a run: a draft is
the ticket written by mistake, and there is nothing running behind it.

Without -f the command asks once, naming the task and everything that will go
with it, and reads the answer from its standard input: "y" or "yes" removes it,
anything else - including no answer at all - removes nothing.

Nothing is made writable and nothing is forced at the filesystem level: the
worktree goes through git worktree remove, the same removal orc.ai complete
uses, and a worktree that removal cannot take away stops the command with what
is left behind named. The ticket file goes last, after the worktree, the branch
and the logs, so a command that stops partway leaves the task findable, and the
same command run again after the obstruction is cleared finishes it.

One thing is left behind rather than waited for: a branch git will not delete,
because another worktree has it checked out. That refusal is git's, reported and
never overridden, with the git command that takes the branch once the other
checkout lets go. The ticket still goes, since a ticket this command can never
remove is worse than a branch a person can.

Exit codes:
  0  the task is gone, and what went with it is listed
  1  refused, or something could not be removed (which is named)
  2  usage

Flags:
  -config path       config file, for the mailbox directories (default ./config.yaml)
  -f                 past every refusal, and ask nothing
`

const approveUsage = `Usage:
  orc.ai approve [-config file] <ref> <agent>
  orc.ai approve [-config file] <ref>

Take a task out of draft. <ref> is the task's full id, or a pattern with *. Both
forms print the path the ticket ends up at, and nothing else.

With an agent - approved and sent: exactly a rename off .draft and task send one
after the other, with nothing in between. The ticket lands in the mailbox's
active directory, where that agent's watcher claims it. <agent> must be a
configured agent; the header is not consulted, and the agent it names is
overwritten with the one given.

With no agent - approved only: the .draft suffix comes off and the ticket stays
in the blocked directory it was found in, its header untouched, including the
agent it already names. Nothing runs. This is the half for a ticket that has been
read and agreed with and must not start yet: the queue is full, it waits on
another, or it should go out in the morning. Send it later with task send.

A ticket that is not a draft is refused in either form, naming the state it is
in.

Exit codes:
  0  the ticket is undrafted; the path it ends up at is printed
  1  refused: the ticket cannot be read or is not a draft, the agent is not
     configured, or the reference matches nothing or more than one task
  2  usage

Flags:
  -config path       config file, for the mailbox directories (default ./config.yaml)
`

// runTask is the "task" subcommand: file-level operations on tasks.
func runTask(args []string) {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, taskUsage)
		os.Exit(2)
	}

	cmd, rest := args[0], args[1:]
	switch cmd {
	case "help":
		fmt.Print(taskUsage)
	case "new":
		taskNew(rest)
	case "send":
		taskSend(rest)
	case "cancel":
		taskCancel(rest)
	case "remove":
		taskRemove(rest)
	default:
		fmt.Fprintf(os.Stderr, "orc.ai task: unknown command %q\n\n", cmd)
		fmt.Fprint(os.Stderr, taskUsage)
		os.Exit(2)
	}
}

// runApprove is the "approve" subcommand: the one deliberate step between a
// finished draft and an agent running it. It is a top-level verb rather than a
// task command because it is what a person does, not what a tool does to a
// ticket's contents.
//
// It returns the exit code instead of exiting - 0 the ticket is undrafted, and
// sent when an agent was named, 1 the approve was refused, 2 the command line was
// wrong - so the dispatch in main is testable end to end through this return, and
// a command that sent its ticket can no longer end by reporting that its own name
// was an unexpected argument.
func runApprove(args []string) int {
	fs := flag.NewFlagSet("orc.ai approve", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "config file")
	fs.Usage = func() { fmt.Fprint(os.Stderr, approveUsage) }
	// ContinueOnError, not ExitOnError: the exit belongs to main, and a flag set
	// that exits takes the test process with it. The flag package has already
	// said which flag it refused and printed the usage by the time it returns, so
	// nothing here prints it again - and -h is a request for that usage, answered,
	// which is success and not a usage error.
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	// The agent is optional, and the difference between the two forms is the whole
	// point of the command: naming one says "start it now", leaving it off says no
	// more than "this is worth doing". An approve with no agent writes nothing and
	// sends nothing - the ticket keeps the header it arrived with, agent included,
	// and waits in blocked for task send or for an approve that names someone.
	// There is still no agent to default to: nothing here guesses at who runs a
	// ticket, which is why the second argument is a choice and never a fallback.
	if fs.NArg() < 1 || fs.NArg() > 2 {
		fmt.Fprintln(os.Stderr, "orc.ai approve: needs a task, and optionally the agent to send it to")
		fs.Usage()
		return 2
	}
	ref := fs.Arg(0)

	// A config that does not exist is a wrong command line, not a refused
	// ticket: the ticket never came into question.
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai approve: %v\n", err)
		return 2
	}

	// Two arguments undraft and send; one undrafts and leaves the ticket blocked.
	// Either way the one thing printed is the path the ticket ends up at.
	var to string
	if fs.NArg() == 2 {
		to, err = approveTask(cfg, ref, fs.Arg(1))
	} else {
		to, err = undraftTask(cfg, ref)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai approve: %v\n", err)
		return 1
	}
	fmt.Println(to)
	return 0
}

// approveTask undrafts the ticket ref points at and hands it to agent: the
// same two things a rename and task send do, in the same order they would do
// them, with a step between them nothing is left half done.
//
// The order is load-bearing. The agent is checked before anything is renamed,
// and the id guard (setTaskAgent) runs before the rename as well, so a refused
// ticket is still the draft it arrived as. Only the publish can find a ticket
// already undrafted, and that one renames it back.
func approveTask(cfg *OrcAiConfig, ref, agent string) (string, error) {
	ext := cfg.Mailbox.TaskExt

	m, err := resolveOne([]string{cfg.Mailbox.Blocked}, ref, ext)
	if err != nil {
		return "", err
	}
	if err := notUndraftable(m.Path, ext); err != nil {
		return "", err
	}
	from := m.Path
	// A draft is the file approve exists for, so what is left is a plain ticket:
	// nothing to undraft, and the command that sends one without touching its name
	// is task send.
	if !strings.HasSuffix(from, task.DraftSuffix) {
		return "", fmt.Errorf("%s is not a draft; use task send to send a ticket that is already plain", filepath.Base(from))
	}

	if _, ok := cfg.Agents[agent]; !ok {
		if names := agentNames(cfg); len(names) == 0 {
			return "", fmt.Errorf("%q is not a configured agent, and no agents are configured", agent)
		} else {
			return "", fmt.Errorf("%q is not a configured agent; the configured agents are %s", agent, strings.Join(names, ", "))
		}
	}

	// The id in the frontmatter is filled or checked here, on the draft, by the
	// same guard task send uses: a file whose name and id disagree is refused
	// rather than renamed into an inconsistency.
	if err := setTaskAgent(from, agent, ext); err != nil {
		return "", err
	}

	frozen, err := freeze(from, cfg.Mailbox.Active, "", ext)
	if err != nil {
		return "", err
	}
	to, err := unfreeze(frozen, plainName(frozen, ext))
	if err != nil {
		// The publish refused: rename the ticket back to the draft it was rather
		// than leave it as an unsent plain ticket, or worse, under a frozen name.
		if rbErr := restoreDraft(frozen, from); rbErr != nil {
			return "", fmt.Errorf("%v; and the draft could not be restored: %w", err, rbErr)
		}
		return "", err
	}
	return to, nil
}

// undraftTask takes the ticket ref points at out of draft and leaves it where it
// was found: the one rename off .draft, in the blocked directory the resolver
// matched it in, with the header untouched. What it hands back is approved but
// not sent - a plain file, which nothing claims, since only the active directory
// is watched - waiting for task send or for an approve that names an agent.
//
// The rename goes through freeze and unfreeze like every other move, so the plain
// name it publishes under is checked rather than overwritten, and a publish that
// refuses renames the ticket back to the draft it arrived as, the way approveTask
// puts its ticket back when its own publish is refused.
//
// Nothing is written here, so the id guard setTaskAgent runs on the sending path
// never comes into it: the difference between approved and approved-and-sent is a
// name, and nothing else about the ticket moves.
func undraftTask(cfg *OrcAiConfig, ref string) (string, error) {
	ext := cfg.Mailbox.TaskExt

	m, err := resolveOne([]string{cfg.Mailbox.Blocked}, ref, ext)
	if err != nil {
		return "", err
	}
	from := m.Path
	if err := notUndraftable(from, ext); err != nil {
		return "", err
	}
	if !strings.HasSuffix(from, task.DraftSuffix) {
		return "", fmt.Errorf("%s is not a draft: it is approved already, plain in %s, waiting for task send",
			task.Stem(from, ext), m.Dir)
	}

	frozen, err := freeze(from, m.Dir, "", ext)
	if err != nil {
		return "", err
	}
	to, err := unfreeze(frozen, plainName(frozen, ext))
	if err != nil {
		// The publish refused: put the ticket back under its draft name rather than
		// leave it frozen, which is a name saying its contents are being edited when
		// nothing is.
		if rbErr := restoreDraft(frozen, from); rbErr != nil {
			return "", fmt.Errorf("%v; and the draft could not be restored: %w", err, rbErr)
		}
		return "", err
	}
	return to, nil
}

// notUndraftable is what both forms of approve refuse a ticket in: a wip is
// running in a container, and a frozen is being edited this very moment. Those
// two are refused in the same words whichever form was typed, because what to do
// about them has nothing to do with approve. A draft is the file approve exists
// for, and a plain ticket is refused by each form in its own words, since what to
// do next differs: the sending form points at task send, the undrafting one says
// the ticket is approved already.
func notUndraftable(path string, exts []string) error {
	switch {
	case strings.HasSuffix(path, task.WIPSuffix):
		return fmt.Errorf("%s is running; stop it first", task.Stem(path, exts))
	case strings.HasSuffix(path, task.FrozenSuffix):
		return fmt.Errorf("%s is being edited; try again", task.Stem(path, exts))
	}
	return nil
}

// restoreDraft puts a ticket back where it was undrafted from. A rename does it
// in the ordinary case; the copy covers the one freeze made for directories on
// different filesystems, where the original no longer exists to rename into.
func restoreDraft(frozen, draft string) error {
	if err := os.Rename(frozen, draft); err != nil {
		if !errors.Is(err, errCrossDevice) {
			return err
		}
		if err := copyFile(frozen, draft); err != nil {
			return err
		}
		return os.Remove(frozen)
	}
	return nil
}

// agentNames is the configured agents in sorted order, for the error that has
// to name all of them.
func agentNames(cfg *OrcAiConfig) []string {
	names := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// taskNew creates one task draft from a name.
func taskNew(args []string) {
	fs := flag.NewFlagSet("orc.ai task new", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config file")
	agent := fs.String("agent", defaultTaskAgent, "first agent to run it")
	priority := fs.Int("priority", defaultTaskPrio, "priority, 1 is highest")
	fs.Usage = func() { fmt.Fprint(os.Stderr, taskUsage) }
	fs.Parse(args)

	// The name is one argument, one word of [a-zA-Z0-9_-]: there is no
	// unquoted form of a longer name. Refusing the extra arguments here rather
	// than letting Slug complain about a space the caller never typed.
	if fs.NArg() > 1 {
		fmt.Fprintln(os.Stderr, "orc.ai task new: one name, one word, [a-zA-Z0-9_-]")
		fs.Usage()
		os.Exit(2)
	}
	name := fs.Arg(0)
	if name == "" {
		fmt.Fprintln(os.Stderr, "orc.ai task new: a name is required")
		fs.Usage()
		os.Exit(2)
	}

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}

	id, err := newTaskID(name)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task new: %v\n", err)
		os.Exit(2)
	}

	path, err := writeTaskDraft(cfg, id, name, *agent, *priority)
	if err != nil {
		log.Fatalf("orc.ai task new: %v", err)
	}
	fmt.Println(path) // stdout, so it can be used in a shell substitution
}

// taskSend hands a blocked task to an agent.
func taskSend(args []string) {
	fs := flag.NewFlagSet("orc.ai task send", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config file")
	fs.Usage = func() { fmt.Fprint(os.Stderr, taskUsage) }
	fs.Parse(args)

	if fs.NArg() != 2 {
		fmt.Fprintln(os.Stderr, "orc.ai task send: needs a task and an agent")
		fs.Usage()
		os.Exit(2)
	}
	ref, agent := fs.Arg(0), fs.Arg(1)

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}

	exts := cfg.Mailbox.TaskExt
	m, err := resolveOne([]string{cfg.Mailbox.Blocked}, ref, exts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task send: %v\n", err)
		os.Exit(2)
	}
	from := m.Path
	switch {
	case strings.HasSuffix(from, task.DraftSuffix):
		fmt.Fprintf(os.Stderr, "orc.ai task send: %s is still a draft; rename it to %s to send it\n",
			filepath.Base(from), task.Stem(from, exts)+taskFileExt(from, exts))
		os.Exit(2)
	case strings.HasSuffix(from, task.WIPSuffix):
		fmt.Fprintf(os.Stderr, "orc.ai task send: %s is running; stop it first\n", task.Stem(from, exts))
		os.Exit(2)
	case strings.HasSuffix(from, task.FrozenSuffix):
		fmt.Fprintf(os.Stderr, "orc.ai task send: %s is being edited; try again\n", task.Stem(from, exts))
		os.Exit(2)
	}

	// Freeze first: the header changes on the way in, already inside the watched
	// directory, and the unfreeze is the one event that starts the run. Nothing is
	// ever rewritten while it sits where a person is working.
	frozen, err := freeze(from, cfg.Mailbox.Active, "", exts)
	if err != nil {
		log.Fatalf("orc.ai task send: %v", err)
	}

	if err := setTaskAgent(frozen, agent, exts); err != nil {
		log.Fatalf("orc.ai task send: %v\n%s is frozen; fix it by hand, or move it back to %s",
			err, frozen, cfg.Mailbox.Blocked)
	}

	to, err := unfreeze(frozen, plainName(frozen, exts))
	if err != nil {
		log.Fatalf("orc.ai task send: %v\n%s is frozen; rename it to start the run", err, frozen)
	}
	fmt.Println(to)
}

// setTaskAgent rewrites a task file in place with a new agent. The body is
// copied verbatim, as is the rest of the header.
//
// It also settles the id. A task's id is minted once, by task new, and written to
// the frontmatter and the file name in the same moment; nothing is allowed to change
// it afterwards, so the two always say the same thing. This is where that is made
// true rather than assumed, because send is the first write a ticket gets after a
// person has had their hands on it:
//
//   - no id at all: a file written by hand, or one whose frontmatter was replaced.
//     Take it from the name, which is what the first save would have written.
//   - an id that is not the name: the file was renamed, or its frontmatter was, and
//     there is no safe guess about which is the real task. Stop, with the file frozen
//     and the reason said out loud, rather than run one task under another's name.
func setTaskAgent(path, agent string, exts []string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	header, body, err := task.Parse(data)
	if err != nil {
		return err
	}

	id := task.Stem(path, exts)
	switch have := strings.TrimSpace(header.ID); {
	case have == "":
		header.ID = id
	case have != id:
		return fmt.Errorf("%s: its frontmatter says task %q and its name says %q", filepath.Base(path), have, id)
	}

	header.Agent = agent

	out, err := task.Encode(header, body)
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o644)
}

// newTaskID is the name, as Slug checked it, plus 8 random hex chars. That
// string is both the task ID and the file's basename.
func newTaskID(name string) (string, error) {
	checked, err := task.Slug(name)
	if err != nil {
		return "", err
	}

	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return checked + "-" + hex.EncodeToString(b[:]), nil
}

// writeTaskDraft writes <id><ext>.draft in the configured blocked directory, <ext>
// the mailbox's first task extension - a draft has to be a task file the moment it
// is sent. It refuses to overwrite a file, which should only happen if the random
// suffix collides.
func writeTaskDraft(cfg *OrcAiConfig, id, name, agent string, priority int) (string, error) {
	dir := cfg.Mailbox.Blocked
	path := filepath.Join(dir, id+cfg.Mailbox.TaskExt[0]+task.DraftSuffix)

	body, err := task.NewTicketBody(task.TicketData{
		ID:       id,
		Name:     name,
		Agent:    agent,
		Priority: priority,
		Now:      time.Now(),
	})
	if err != nil {
		return "", err
	}

	data, err := task.Encode(task.Header{ID: id, Agent: agent, Priority: priority}, body)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("%s already exists", path)
		}
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return path, nil
}

// listTaskRuns is how a cancel finds a task's containers: docker.TaskRuns is
// the answer - every container carrying the task's ai.orc.task label - and a
// test supplies its own so no daemon is needed.
var listTaskRuns = docker.TaskRuns

// taskCancel is the "task cancel" subcommand: what a person does by hand -
// find the task's container by its label and stop it - from the command
// line. The stop is the one a run's own timeout uses, so a cancel and a
// timeout leave the same shape behind: the container is gone, the run
// records itself as cancelled in the history, and the ticket is back in the
// blocked directory. What a cancel adds is that a person asked for it, and
// the line it prints says who stopped what, with the signal.
func taskCancel(args []string) {
	fs := flag.NewFlagSet("orc.ai task cancel", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config file")
	fs.Usage = func() { fmt.Fprint(os.Stderr, taskUsage) }
	fs.Parse(args)

	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "orc.ai task cancel: needs a task reference")
		fs.Usage()
		os.Exit(2)
	}
	ref := fs.Arg(0)

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}

	// Ctrl-C ends the command the way it ends the watch. A stop already asked
	// for keeps running in the daemon that received it, so the container is
	// still stopped even when the command goes first.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	code, err := cancelTask(ctx, cfg, ref, os.Stdout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task cancel: %v\n", err)
	}
	os.Exit(code)
}

// cancelTask stops the run the ref points at. The container is found by its
// ai.orc.task label - the same query the second server and the watch use -
// and stopped with the stop the run's own timeout uses: SIGTERM, then a
// kill after the grace. It writes nothing itself: the run's own completion
// path records the attempt and hands the ticket back, so a cancel is not a
// second way a run ends, and the ticket cannot be left frozen behind it.
//
// The exit code is 0 when a container was stopped and 1 when none was found,
// with the answer said rather than a success implied: a task with no
// container is queued, or a run that has ended has already gone with its
// removal, and a script that branches on the cancel needs to tell the two
// apart from a stopped one.
func cancelTask(ctx context.Context, cfg *OrcAiConfig, ref string, out io.Writer) (int, error) {
	m, err := resolveOne([]string{cfg.Mailbox.Active, cfg.Mailbox.Blocked}, ref, cfg.Mailbox.TaskExt)
	if err != nil {
		return 1, err
	}
	id, path := m.ID, m.Path

	runs, err := listTaskRuns(ctx, id)
	if err != nil {
		return 1, fmt.Errorf("cannot ask the daemon for %s's containers: %v", id, err)
	}
	if len(runs) == 0 {
		// Nothing is running. Say what the file says the task is, the way the
		// watch says it, rather than a bare "no container".
		switch {
		case strings.HasSuffix(path, task.WIPSuffix):
			run := task.RunFromName(path, cfg.Mailbox.TaskExt)
			fmt.Fprintf(out, "%s: nothing to cancel: run %s has no container; it just ended, or its server died\n", id, run)
		case filepath.Dir(path) == cfg.Mailbox.Active:
			fmt.Fprintf(out, "%s: nothing to cancel: queued, no run yet\n", id)
		default:
			fmt.Fprintf(out, "%s: nothing to cancel: no container carries the task's label\n", id)
		}
		return 1, nil
	}

	// More than one match is a container that outlived the run that started
	// it: stop every one of them, the way the timeout's stop does for the
	// run it owns.
	stopped := 0
	for _, r := range runs {
		run := r.Labels[docker.LabelRun]
		if run == "" {
			fmt.Fprintf(out, "%s: container %s has no run label; skipping\n", id, shortID(r.ID))
			continue
		}
		stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*docker.StopGrace)
		code, stopErr := stopRun(stopCtx, run, docker.StopGrace)
		stopCancel()
		if stopErr != nil {
			fmt.Fprintf(os.Stderr, "orc.ai task cancel: %s: run %s: %v\n", id, run, stopErr)
			continue
		}
		stopped++
		fmt.Fprintf(out, "%s: run %s cancelled: SIGTERM, killed after %s if still running; exit %d\n", id, run, docker.StopGrace, code)
	}
	if stopped == 0 {
		return 1, fmt.Errorf("%s: no container was stopped", id)
	}
	return 0, nil
}

// taskRemove is the "task remove" subcommand: the way to get rid of a ticket
// that is not wanted - written by mistake, superseded, finished and no longer
// worth keeping - without leaving its log directory, its worktree and its
// branch behind. It is the other end of approve: one verb turns a draft into
// work, this one takes work away.
//
// Unlike complete it never merges, never checks a tree and never moves a
// ticket: it deletes, which is why the refusals below are the command and why
// -f is the only thing that gets past them.
func taskRemove(args []string) {
	fs := flag.NewFlagSet("orc.ai task remove", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config file")
	force := fs.Bool("f", false, "past every refusal, and ask nothing")
	fs.Usage = func() { fmt.Fprint(os.Stderr, taskRemoveUsage) }
	fs.Parse(args)

	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "orc.ai task remove: needs a task reference")
		fs.Usage()
		os.Exit(2)
	}

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}

	code, err := removeTask(cfg, fs.Arg(0), *force, os.Stdin, os.Stdout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task remove: %v\n", err)
	}
	os.Exit(code)
}

// removal is the plan one `task remove` carries out: the ticket and everything
// that belongs to it, worked out in full before anything is deleted, so the
// question can name the whole of it and the deletion can run in one order. An
// empty field is a thing that is not there - a draft has no worktree, a mailbox
// with agent.logDir unset has no log directory - and says so in the question
// and in the report alike.
type removal struct {
	id       string
	file     string // the ticket, in whichever of the three mailbox directories it resolved
	dir      string // that directory, for the complete/ refusal
	worktree string // <git.worktreeDir>/<id>, when that directory is there
	branch   bool   // git has a branch named <id>
	logs     string // <agent.logDir>/<id>, when that directory is there
	repo     string // the repository the worktree and the branch live in; "" when there is no git here at all
}

// removeTask removes the task ref points at and everything that belongs to it.
//
// The order is the whole design, so it is stated once, here: resolve, refuse
// what must not be touched, collect what will go, ask, then take the worktree,
// the branch, the log directory and the ticket - in that order, the file last.
// Everything that can be refused is refused before a thing is deleted, and
// every step that can fail afterwards fails with the ticket still in place, so
// the task is either gone or findable and the same command finishes it.
func removeTask(cfg *OrcAiConfig, ref string, force bool, in io.Reader, out io.Writer) (int, error) {
	exts := cfg.Mailbox.TaskExt

	// The one resolver every task command uses, over the three directories a
	// ticket can sit in: a remove is asked for by a person who has the id, or a
	// pattern, and no idea which end of the mailbox the ticket is at.
	match, err := resolveOne([]string{cfg.Mailbox.Blocked, cfg.Mailbox.Active, cfg.Mailbox.Complete}, ref, exts)
	if err != nil {
		return 1, err
	}

	// In flight, and -f changes nothing here: this command never stops a run.
	if err := inFlightRefusal(match.Path, exts); err != nil {
		return 1, err
	}

	plan, err := planRemoval(cfg, match)
	if err != nil {
		return 1, err
	}

	// The worktree is the only copy of whatever is in it, so its uncommitted
	// files are named - and the removal refused - before anything is asked.
	if plan.worktree != "" && !force {
		files, err := dirtyFiles(plan.worktree)
		if err != nil {
			return 1, err
		}
		if len(files) > 0 {
			return 1, fmt.Errorf("the worktree at %s has uncommitted changes: %s; commit them, discard them, or pass -f to remove %s with them still in it",
				plan.worktree, strings.Join(files, ", "), plan.id)
		}
	}

	// A completed ticket is the record of work that is in main. The work
	// survives its removal; the reason for the work does not, which is why this
	// one needs -f and a draft does not.
	if plan.dir == cfg.Mailbox.Complete && !force {
		return 1, fmt.Errorf("%s is in %s: its work is in main, and the ticket is the record of what was done and why; pass -f to remove it anyway",
			plan.id, cfg.Mailbox.Complete)
	}

	if !force {
		yes, err := confirmRemove(in, out, plan)
		if err != nil {
			return 1, err
		}
		if !yes {
			return 1, fmt.Errorf("%s was not removed: the answer was no", plan.id)
		}
	}

	return carryOut(plan, force, out)
}

// planRemoval collects what belongs to the task, touching nothing.
//
// The two git questions are separate because their answers do not always come
// from the same place: git.worktreeDir names the worktree's home whether or not
// a repository can be found, and the repository is what removing anything of
// git's needs. A mailbox with no repository and no worktree directory has
// nothing of git's at all - a draft, most often - and removing it is a file.
// What is not survivable is a worktree directory whose repository is gone: the
// tree is there, and nothing but git can take it away.
func planRemoval(cfg *OrcAiConfig, match task.Match) (removal, error) {
	plan := removal{id: match.ID, file: match.Path, dir: match.Dir}
	if dir := taskLogDir(cfg, match.ID); dir != "" && isDir(dir) {
		plan.logs = dir
	}

	// The tree is looked for first, and on its own: git.worktreeDir names its home
	// with no help from a repository, so a tree sitting on disk belongs in the plan
	// whatever the config says about where the code lives. Skipping the lookup
	// because the repository is unknown would report the ticket gone and leave
	// that tree standing behind it.
	root, rootErr := worktreeRoot(cfg)
	if rootErr == nil && isDir(filepath.Join(root, match.ID)) {
		plan.worktree = filepath.Join(root, match.ID)
	}

	repo, repoErr := removalRepo(cfg)
	if repoErr != nil {
		if plan.worktree != "" {
			return removal{}, fmt.Errorf("the worktree at %s belongs to a repository that cannot be found: %v", plan.worktree, repoErr)
		}
		return plan, nil
	}
	plan.repo = repo

	exists, err := branchExists(repo, match.ID)
	if err != nil {
		return removal{}, err
	}
	plan.branch = exists
	return plan, nil
}

// removalRepo is the repository a removal takes the worktree and the branch
// from, and the reason there is none to take them from. An empty docker.workDir
// means no repository was ever configured, and the question is not put to git:
// git with an empty -C directory answers for the current one, which is whatever
// repository the command happened to be run from. Everything of git's in a
// removal is gated on this answer, so an unset workDir asks git nothing at all
// rather than pruning and branch-deleting somewhere it has no business.
func removalRepo(cfg *OrcAiConfig) (string, error) {
	if strings.TrimSpace(cfg.Docker.WorkDir) == "" {
		return "", errors.New("docker.workDir is unset")
	}
	return repoRoot(cfg.Docker.WorkDir)
}

// carryOut takes the planned things away in the order that leaves the task
// findable: the worktree, the branch, the logs, and the ticket last.
//
// A worktree that git will not remove stops the command outright - the tree is
// what everything else here was collected for, and half a removal with the tree
// still standing is no removal. A branch git will not delete is a different
// shape of failure: the task is off the tree and out of the mailbox either
// way, so it is named on the way out and the exit code says the command did not
// finish cleanly. That is git's own refusal, the branch checked out in another
// worktree, reported rather than overridden: this command does not reach into
// someone else's checkout.
//
// Which is why the ticket still goes when the branch stays. Stopping there
// would leave a ticket that can never be removed by this command for as long as
// someone else holds the branch, and the branch is the one leftover that has a
// git command of its own, so the message says what survived and names it.
//
// Every message that follows a step which did its work says what is left, never
// "nothing else was removed": the line above it has just said otherwise.
func carryOut(plan removal, force bool, out io.Writer) (int, error) {
	code := 0
	if plan.worktree != "" {
		if err := removeTaskWorktree(plan.repo, plan.worktree, force); err != nil {
			return 1, fmt.Errorf("the worktree at %s was not removed: %v; nothing else was removed and the ticket is still at %s - clear what git is refusing and run this again",
				plan.worktree, err, plan.file)
		}
		fmt.Fprintf(out, "orc.ai task remove: worktree %s removed\n", plan.worktree)
	}

	if plan.repo != "" {
		// Forget registrations whose directories are gone - a hand-deleted tree -
		// so the branch deletion below is not refused for a tree that is not
		// there, the way complete's cleanup does it.
		if err := pruneTaskWorktrees(plan.repo); err != nil {
			if plan.worktree != "" {
				// The tree went above, and was reported going, so what is left is
				// named rather than counted as nothing.
				return 1, fmt.Errorf("git worktree prune: %v; the worktree is gone and the branch, the logs and the ticket are still there - the ticket is at %s, so clearing what git is refusing and running this again finishes the removal",
					err, plan.file)
			}
			return 1, fmt.Errorf("git worktree prune: %v; nothing else was removed and the ticket is still at %s - clear what git is refusing and run this again",
				err, plan.file)
		}
		if plan.branch {
			if err := deleteTaskBranch(plan.repo, plan.id, true); err != nil {
				// Git's refusal, with the only handle left named: once the ticket is
				// gone this command cannot be pointed at the branch again, so the
				// git command that finishes the job is said out loud.
				fmt.Fprintf(out, "orc.ai task remove: branch %s was not deleted: %v; the ticket still goes, so this command cannot be pointed at the branch again - take it with `git -C %s branch -D %s` once whatever has it checked out lets go\n",
					plan.id, err, plan.repo, plan.id)
				code = 1
			} else {
				fmt.Fprintf(out, "orc.ai task remove: branch %s deleted\n", plan.id)
			}
		}
	}

	if plan.logs != "" {
		if err := os.RemoveAll(plan.logs); err != nil {
			return 1, fmt.Errorf("the log directory %s was not removed: %v; the ticket is still at %s and everything already taken is gone - clear what is refusing the directory and run this again to finish",
				plan.logs, err, plan.file)
		}
		fmt.Fprintf(out, "orc.ai task remove: logs %s removed\n", plan.logs)
	}

	// The file last: until this moment the task resolves to the same reference
	// it did before, so every failure above left it findable, and a rerun finds
	// the work still to do.
	if err := os.Remove(plan.file); err != nil {
		return 1, fmt.Errorf("the ticket %s was not removed: %v", plan.file, err)
	}
	fmt.Fprintf(out, "orc.ai task remove: ticket %s removed\n", plan.file)
	return code, nil
}

// inFlightRefusal is remove's answer to a task a container may be writing to.
// Three shapes say so, the same three the watcher and the cancel read out of a
// name: .wip, .frozen, and a run id carried between the task id and the
// extension.
//
// It is a refusal and never a stop, with -f or without. Stopping a run is task
// cancel's one job; a remove that acquired a second way to do it would be a
// second way to leave a frozen ticket behind a container, and the removal path
// is one thing that only ever deletes what nothing is writing to. So the
// refusal names the run when the name carries one, and points at the command
// that ends it.
func inFlightRefusal(path string, exts []string) error {
	run := task.RunFromName(path, exts)
	frozen := strings.HasSuffix(path, task.FrozenSuffix)
	if !strings.HasSuffix(path, task.WIPSuffix) && !frozen && run == "" {
		return nil
	}

	id := task.Stem(path, exts)
	what := "a run may still be writing to it"
	extra := ""
	switch {
	case run != "":
		what = "run " + run + " may still be writing to it"
	case frozen:
		// A claim freezes the name the run is in, so a frozen file with no run id
		// in it is frozen by an edit, not by a claim - and cancel answers that one
		// with "nothing to cancel". The command is still the pointer, because a
		// freeze can be a claim that had its run id taken off it; the aside says
		// what to do when it is not, and is parenthesised so the shared tail - the
		// ticket comes off once that is done - reads as belonging to the command.
		what = "it is frozen, mid-claim or mid-edit"
		extra = " (or let the edit finish, if nothing claimed it)"
	}
	return fmt.Errorf("%s is in flight: %s; task remove never stops a run, not even with -f; run `orc.ai task cancel %s`%s and remove the ticket once that has finished",
		id, what, id, extra)
}

// confirmRemove asks once, naming the task and everything that will go with it,
// and reads the answer from in. -f skips it entirely, so this is the one place
// a remove ever asks, and the only non-interactive form of the command is -f.
//
// The answer is yes or no: "y" and "yes", in either case, mean yes, and anything
// else means no. An input that gives no answer at all - a pipe with nothing on
// it, a command run from a script with no terminal behind it - is a no with the
// reason said out loud, because a remove that got no answer is a remove that did
// not happen, not a success.
func confirmRemove(in io.Reader, out io.Writer, plan removal) (bool, error) {
	fmt.Fprintf(out, "remove task %s?\n", plan.id)
	fmt.Fprintf(out, "  ticket   %s\n", plan.file)
	if plan.worktree != "" {
		fmt.Fprintf(out, "  worktree %s\n", plan.worktree)
	}
	if plan.branch {
		fmt.Fprintf(out, "  branch   %s\n", plan.id)
	}
	if plan.logs != "" {
		fmt.Fprintf(out, "  logs     %s\n", plan.logs)
	}
	fmt.Fprint(out, "[y/N] ")

	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		if errors.Is(err, io.EOF) {
			return false, fmt.Errorf("no answer was given; %s was not removed - pass -f to remove without asking", plan.id)
		}
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	}
	return false, nil
}

// taskLogDir is the log directory a task's runs write to: <agent.logDir>/<id>,
// one directory per task, the way runLogPath lays it out and from the same
// root. The empty string is agent.logDir unset, which is a mailbox whose runs
// save nothing - and so, a task with no log directory to remove, which is not an
// error.
func taskLogDir(cfg *OrcAiConfig, id string) string {
	root := taskLogRoot(cfg)
	if root == "" {
		return ""
	}
	return filepath.Join(root, id)
}
